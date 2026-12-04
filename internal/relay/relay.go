// Package relay moves messages from the Cloudflare Queue through the local
// spool to Stalwart, and keeps the rules and heartbeat keys in KV current.
package relay

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/cfapi"
	"github.com/kwfcfc/cf-email-relay/internal/config"
	"github.com/kwfcfc/cf-email-relay/internal/smtpc"
	"github.com/kwfcfc/cf-email-relay/internal/spool"
)

// Version is set by main.
var Version = "dev"

const statusFile = "status.json"

// Status is persisted beside the spool for the `health` command.
type Status struct {
	PID            int       `json:"pid"`
	Version        string    `json:"version"`
	StartedAt      time.Time `json:"started_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	LastPullOK     time.Time `json:"last_pull_ok,omitzero"`
	LastPullError  string    `json:"last_pull_error,omitempty"`
	Backlog        int       `json:"queue_backlog"`
	LastDelivered  time.Time `json:"last_delivered,omitzero"`
	LastDeliverErr string    `json:"last_delivery_error,omitempty"`
	Spooled        int       `json:"spooled"`
	SpooledBytes   int64     `json:"spooled_bytes"`
	Paused         bool      `json:"paused"`
	LastHeartbeat  time.Time `json:"last_heartbeat,omitzero"`
	LastRulesSync  time.Time `json:"last_rules_sync,omitzero"`
	RulesError     string    `json:"rules_error,omitempty"`
}

// Relay wires the pieces together.
type Relay struct {
	cfg   config.Config
	cf    *cfapi.Client
	spool *spool.Spool
	rules *RulesSyncer // nil when no rules source is configured
	smtp  smtpc.Config
	log   *slog.Logger

	mu       sync.Mutex
	status   Status
	inflight map[string]bool

	wake      chan struct{}
	kickRules chan struct{}
	now       func() time.Time
}

// New creates a relay. rules may be nil.
func New(cfg config.Config, cf *cfapi.Client, sp *spool.Spool, rs *RulesSyncer, smtpCfg smtpc.Config, log *slog.Logger) *Relay {
	return &Relay{
		cfg:       cfg,
		cf:        cf,
		spool:     sp,
		rules:     rs,
		smtp:      smtpCfg,
		log:       log,
		inflight:  map[string]bool{},
		wake:      make(chan struct{}, 1),
		kickRules: make(chan struct{}, 1),
		now:       time.Now,
		status:    Status{PID: os.Getpid(), Version: Version, StartedAt: time.Now().UTC()},
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Run blocks until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	start := func(name string, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(ctx)
			r.log.Debug("loop stopped", "loop", name)
		}()
	}
	start("pull", r.pullLoop)
	start("deliver", r.deliveryLoop)
	start("housekeeping", r.housekeepingLoop)
	if r.rules != nil {
		start("rules", r.rulesLoop)
	}
	if r.cfg.HeartbeatInterval > 0 {
		start("heartbeat", r.heartbeatLoop)
	}
	r.log.Info("relay started", "version", Version, "smtp", r.smtp.Addr, "lmtp", r.smtp.LMTP, "spool", r.spool.Dir(),
		"rules_sync", r.rules != nil, "heartbeat", r.cfg.HeartbeatInterval.String())
	<-ctx.Done()
	wg.Wait()
	r.writeStatus()
	return nil
}

func (r *Relay) writeStatus() {
	r.mu.Lock()
	r.status.UpdatedAt = r.now().UTC()
	b, err := json.MarshalIndent(r.status, "", "  ")
	r.mu.Unlock()
	if err == nil {
		err = spool.WriteFileAtomic(r.spool.StatePath(statusFile), b)
	}
	if err != nil {
		r.log.Warn("write status", "err", err)
	}
}

func (r *Relay) housekeepingLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	lastPrune := time.Time{}
	for {
		r.writeStatus()
		if time.Since(lastPrune) > time.Hour {
			if n, err := r.spool.PruneDone(r.cfg.DoneRetention); err != nil {
				r.log.Warn("prune tombstones", "err", err)
			} else if n > 0 {
				r.log.Debug("pruned tombstones", "count", n)
			}
			lastPrune = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReadStatus loads the status written by a running relay.
func ReadStatus(sp *spool.Spool) (Status, error) {
	var s Status
	b, err := os.ReadFile(sp.StatePath(statusFile))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}
