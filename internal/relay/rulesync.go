package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/cfapi"
	"github.com/kwfcfc/cf-email-relay/internal/rules"
	"github.com/kwfcfc/cf-email-relay/internal/stalwart"
)

// RulesSyncer builds the rules document from Stalwart and/or a local file and
// writes it to KV when it differs from the stored one.
type RulesSyncer struct {
	CF            *cfapi.Client
	Namespace     string
	Key           string
	File          string
	Stalwart      *stalwart.Client
	IncludeMasked bool
	Log           *slog.Logger
}

// SyncResult describes one sync.
type SyncResult struct {
	Rules  rules.Rules
	Hash   string
	Pushed bool
}

// Build assembles the desired rules document.
func (s *RulesSyncer) Build(ctx context.Context) (rules.Rules, error) {
	out := rules.Rules{Version: 1}
	if s.Stalwart == nil && s.File == "" {
		return out, errors.New("no rules source configured")
	}
	if s.Stalwart != nil {
		r, err := s.Stalwart.Rules(ctx, s.IncludeMasked)
		if err != nil {
			return out, fmt.Errorf("stalwart: %w", err)
		}
		out = rules.Merge(out, r)
	}
	if s.File != "" {
		r, err := rules.Load(s.File)
		if err != nil {
			return out, fmt.Errorf("rules file: %w", err)
		}
		if r.Source == "" {
			r.Source = "file"
		}
		out = rules.Merge(out, r)
	}
	return out, out.Validate()
}

// Sync pushes the rules if they differ from what KV holds. With force, the
// document is written even if unchanged or if it would accept nobody.
func (s *RulesSyncer) Sync(ctx context.Context, force bool) (SyncResult, error) {
	r, err := s.Build(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	if !force && !r.AcceptsSomething() {
		return SyncResult{Rules: r}, rules.ErrAcceptsNothing
	}
	hash, err := r.Hash()
	if err != nil {
		return SyncResult{}, err
	}
	res := SyncResult{Rules: r, Hash: hash}

	if !force {
		current, err := s.CF.KVGet(ctx, s.Namespace, s.Key)
		switch {
		case err == nil:
			if old, perr := rules.Parse(current); perr == nil {
				if oldHash, herr := old.Hash(); herr == nil && oldHash == hash {
					return res, nil
				}
			}
		case errors.Is(err, cfapi.ErrNotFound):
		default:
			return res, fmt.Errorf("read current rules: %w", err)
		}
	}

	r.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	b, err := r.Marshal()
	if err != nil {
		return res, err
	}
	if err := s.CF.KVPut(ctx, s.Namespace, s.Key, b, 0); err != nil {
		return res, fmt.Errorf("write rules: %w", err)
	}
	res.Rules = r
	res.Pushed = true
	if s.Log != nil {
		s.Log.Info("rules pushed", "key", s.Key, "recipients", len(r.Recipients), "domains", len(r.Domains), "hash", hash[:12])
	}
	return res, nil
}

func (r *Relay) syncRules(ctx context.Context) {
	res, err := r.rules.Sync(ctx, false)
	r.mu.Lock()
	r.status.LastRulesSync = r.now().UTC()
	if err != nil {
		r.status.RulesError = err.Error()
	} else {
		r.status.RulesError = ""
	}
	r.mu.Unlock()
	if err != nil {
		r.log.Error("rules sync failed (Worker keeps the previous rules)", "err", err)
		return
	}
	if !res.Pushed {
		r.log.Debug("rules unchanged", "recipients", len(res.Rules.Recipients))
	}
}

func (r *Relay) rulesLoop(ctx context.Context) {
	r.syncRules(ctx)
	var tick <-chan time.Time
	if r.cfg.RulesSyncInterval > 0 {
		t := time.NewTicker(r.cfg.RulesSyncInterval)
		defer t.Stop()
		tick = t.C
	}
	lastKick := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			r.syncRules(ctx)
		case <-r.kickRules:
			// Rate-limit failure-triggered syncs to protect KV write quota.
			if time.Since(lastKick) < time.Minute {
				continue
			}
			lastKick = time.Now()
			r.syncRules(ctx)
		}
	}
}
