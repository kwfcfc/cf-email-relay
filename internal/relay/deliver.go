package relay

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/smtpc"
	"github.com/kwfcfc/cf-email-relay/internal/spool"
)

func (r *Relay) isInflight(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inflight[id]
}

func (r *Relay) setInflight(id string, v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v {
		r.inflight[id] = true
	} else {
		delete(r.inflight, id)
	}
}

func (r *Relay) deliveryLoop(ctx context.Context) {
	jobs := make(chan spool.Entry)
	var wg sync.WaitGroup
	for range r.cfg.DeliveryWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range jobs {
				r.deliver(ctx, e)
				r.setInflight(e.ID, false)
			}
		}()
	}
	defer wg.Wait()
	defer close(jobs)

	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		due, err := r.spool.Due(r.now(), r.isInflight, 0)
		if err != nil {
			r.log.Error("scan spool", "err", err)
		}
		for _, e := range due {
			r.setInflight(e.ID, true)
			select {
			case jobs <- e:
			case <-ctx.Done():
				r.setInflight(e.ID, false)
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.wake:
		}
	}
}

// Backoff returns the delay after n failed attempts: 1m, 2m, 4m, ... up to
// 1h, with ±10% jitter.
func Backoff(n int) time.Duration {
	d := time.Minute << min(max(n-1, 0), 6)
	d = min(d, time.Hour)
	jitter := time.Duration(rand.Int64N(int64(d/5))) - d/10
	return d + jitter
}

func receivedHeader(e spool.Entry, helo string) string {
	return fmt.Sprintf("Received: from cloudflare-email-routing (Cloudflare Email Worker)\r\n"+
		"\tby %s (cf-email-relay) id %s\r\n\tfor <%s>; %s\r\n",
		helo, e.ID, e.To, e.ReceivedAt.Format(time.RFC1123Z))
}

func (r *Relay) deliver(ctx context.Context, e spool.Entry) {
	log := r.log.With("id", e.ID, "to", e.To)
	f, err := r.spool.Raw(spool.Queued, e.ID)
	if err != nil {
		log.Error("spooled message unreadable; dropping entry", "err", err)
		_ = r.spool.Complete(e.ID)
		return
	}
	defer f.Close()

	var data io.Reader = f
	size := e.Size
	if r.cfg.AddReceived {
		h := receivedHeader(e, r.smtp.Helo)
		data = io.MultiReader(strings.NewReader(h), f)
		size += int64(len(h))
	}
	err = smtpc.Deliver(ctx, r.smtp, e.From, e.To, size, data)
	now := r.now().UTC()
	if err == nil {
		if cerr := r.spool.Complete(e.ID); cerr != nil {
			log.Error("delivered but could not clear spool entry", "err", cerr)
		}
		r.mu.Lock()
		r.status.LastDelivered = now
		r.status.LastDeliverErr = ""
		r.mu.Unlock()
		log.Info("delivered", "attempts", e.Attempts+1, "delay", now.Sub(e.ReceivedAt).Round(time.Second).String())
		return
	}
	if ctx.Err() != nil {
		return // shutting down; retry on next start
	}

	r.mu.Lock()
	r.status.LastDeliverErr = err.Error()
	r.mu.Unlock()
	e.Attempts++
	e.LastError = err.Error()
	if smtpc.IsPermanent(err) {
		log.Error("permanent delivery failure; moved to failed/", "err", err)
		if ferr := r.spool.Fail(e); ferr != nil {
			log.Error("could not move to failed/", "err", ferr)
		}
		if r.rules != nil {
			signal(r.kickRules) // recipient may have been removed: refresh rules
		}
		return
	}
	if now.Sub(e.SpooledAt) > r.cfg.DeliveryMaxAge {
		log.Error("giving up after max age; moved to failed/", "err", err, "attempts", e.Attempts)
		if ferr := r.spool.Fail(e); ferr != nil {
			log.Error("could not move to failed/", "err", ferr)
		}
		return
	}
	e.NextAttempt = now.Add(Backoff(e.Attempts))
	log.Warn("temporary delivery failure; will retry", "err", err, "attempt", e.Attempts, "next", e.NextAttempt.Format(time.RFC3339))
	if uerr := r.spool.Update(e); uerr != nil {
		log.Error("could not reschedule", "err", uerr)
	}
}
