package relay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/cfapi"
	"github.com/kwfcfc/cf-email-relay/internal/envelope"
	"github.com/kwfcfc/cf-email-relay/internal/spool"
)

func (r *Relay) spoolFull() (bool, int, int64) {
	n, size, err := r.spool.Stats()
	if err != nil {
		r.log.Error("spool stats", "err", err)
		return true, n, size
	}
	return n >= r.cfg.SpoolMaxMessages || size >= r.cfg.SpoolMaxBytes, n, size
}

func (r *Relay) pullLoop(ctx context.Context) {
	interval := r.cfg.PullIntervalMin
	wasPaused := false
	for ctx.Err() == nil {
		full, n, size := r.spoolFull()
		r.mu.Lock()
		r.status.Paused = full
		r.status.Spooled, r.status.SpooledBytes = n, size
		r.mu.Unlock()
		if full {
			if !wasPaused {
				r.log.Warn("spool full: pausing pulls (mail stays in the Cloudflare queue)", "messages", n, "bytes", size)
			}
			wasPaused = true
			sleepCtx(ctx, r.cfg.PullIntervalMax)
			continue
		}
		if wasPaused {
			r.log.Info("spool has room again: resuming pulls")
			wasPaused = false
		}

		got, err := r.pullOnce(ctx)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			r.log.Warn("pull failed", "err", err)
			r.mu.Lock()
			r.status.LastPullError = err.Error()
			r.mu.Unlock()
			interval = min(interval*2, r.cfg.PullIntervalMax)
			var apiErr *cfapi.APIError
			if errors.As(err, &apiErr) && apiErr.RetryAfter > interval {
				interval = apiErr.RetryAfter
			}
		case got > 0:
			interval = r.cfg.PullIntervalMin
			continue // drain the backlog without waiting
		default:
			interval = min(interval*2, r.cfg.PullIntervalMax)
		}
		sleepCtx(ctx, interval)
	}
}

type ingestResult struct {
	ack          bool
	retrySeconds int
	kvKey        string
	spooled      bool
}

func (r *Relay) pullOnce(ctx context.Context) (int, error) {
	res, err := r.cf.Pull(ctx, r.cfg.QueueID, r.cfg.PullBatch, r.cfg.PullVisibility)
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	r.status.LastPullOK = r.now().UTC()
	r.status.LastPullError = ""
	r.status.Backlog = res.Backlog
	r.mu.Unlock()
	if len(res.Messages) == 0 {
		return 0, nil
	}

	var (
		acks    []string
		retries []cfapi.Retry
		kvKeys  []string
		spooled int
	)
	for _, m := range res.Messages {
		out := r.ingest(ctx, m)
		if out.ack {
			acks = append(acks, m.LeaseID)
			if out.kvKey != "" {
				kvKeys = append(kvKeys, out.kvKey)
			}
		} else {
			retries = append(retries, cfapi.Retry{LeaseID: m.LeaseID, DelaySeconds: out.retrySeconds})
		}
		if out.spooled {
			spooled++
		}
	}
	if spooled > 0 {
		signal(r.wake)
	}
	// If the ack fails, spooled messages come back after the visibility timeout
	// and are dropped as duplicates.
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := r.cf.Ack(ackCtx, r.cfg.QueueID, acks, retries); err != nil {
		return len(res.Messages), fmt.Errorf("ack: %w", err)
	}
	for _, k := range kvKeys {
		if err := r.cf.KVDelete(ackCtx, r.cfg.KVNamespace, k); err != nil {
			r.log.Warn("kv delete failed (blob will expire by TTL)", "key", k, "err", err)
		}
	}
	r.log.Debug("pulled", "messages", len(res.Messages), "spooled", spooled, "retries", len(retries), "backlog", res.Backlog)
	return len(res.Messages), nil
}

func (r *Relay) poison(m cfapi.Message, body []byte, err error) ingestResult {
	path, serr := r.spool.SavePoison(m.ID, body)
	r.log.Error("dropping undecodable queue message", "queue_id", m.ID, "err", err, "saved", path, "save_err", serr)
	return ingestResult{ack: true}
}

func (r *Relay) ingest(ctx context.Context, m cfapi.Message) ingestResult {
	body, err := m.DecodeBody()
	if err != nil {
		return r.poison(m, []byte(m.Body), err)
	}
	h, raw, err := envelope.Decode(body)
	if err != nil {
		return r.poison(m, body, err)
	}
	log := r.log.With("id", h.ID, "to", h.To)

	if r.spool.Has(h.ID) {
		log.Info("duplicate delivery from queue; acknowledging")
		return ingestResult{ack: true, kvKey: h.KVKey}
	}
	dedup := h.DedupKey()
	if dedup != "" && r.spool.Seen(dedup) {
		log.Info("same Message-ID already received for this recipient; dropping duplicate", "message_id", h.MessageID)
		return ingestResult{ack: true, kvKey: h.KVKey}
	}

	if h.Storage == envelope.KV {
		raw, err = r.cf.KVGet(ctx, r.cfg.KVNamespace, h.KVKey)
		if errors.Is(err, cfapi.ErrNotFound) {
			// KV is eventually consistent; give a fresh write time to appear.
			if m.Attempts < 3 {
				log.Warn("kv blob not visible yet; retrying", "key", h.KVKey, "attempt", m.Attempts)
				return ingestResult{retrySeconds: 60}
			}
			log.Error("kv blob missing (expired?); message lost", "key", h.KVKey, "from", h.From)
			_, _ = r.spool.SavePoison(h.ID+"-missing-blob", body)
			return ingestResult{ack: true}
		}
		if err != nil {
			log.Warn("kv fetch failed; retrying", "key", h.KVKey, "err", err)
			return ingestResult{retrySeconds: 30}
		}
		if int64(len(raw)) != h.Size {
			log.Warn("kv blob size differs from envelope", "want", h.Size, "got", len(raw))
		}
	}

	now := r.now().UTC()
	e := spool.Entry{
		ID:          h.ID,
		From:        h.From,
		To:          h.To,
		Size:        int64(len(raw)),
		ReceivedAt:  time.UnixMilli(h.ReceivedAt).UTC(),
		SpooledAt:   now,
		NextAttempt: now,
	}
	switch err := r.spool.Put(e, raw); {
	case errors.Is(err, spool.ErrExists):
		return ingestResult{ack: true, kvKey: h.KVKey}
	case err != nil:
		log.Error("spool write failed; leaving message in queue", "err", err)
		return ingestResult{retrySeconds: 60}
	}
	if dedup != "" {
		if err := r.spool.MarkSeen(dedup); err != nil {
			log.Warn("could not record dedup key", "err", err)
		}
	}
	log.Info("spooled", "from", h.From, "size", len(raw), "storage", h.Storage)
	return ingestResult{ack: true, kvKey: h.KVKey, spooled: true}
}
