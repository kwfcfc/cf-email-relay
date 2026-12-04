package relay

import (
	"context"
	"encoding/json"
	"time"
)

// healthyConsumer reports whether the relay is actively draining the queue.
func (r *Relay) healthyConsumer() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.Paused || r.status.LastPullOK.IsZero() {
		return false
	}
	return r.now().Sub(r.status.LastPullOK) < 2*r.cfg.PullIntervalMax+time.Minute
}

func (r *Relay) heartbeatLoop(ctx context.Context) {
	beat := func() bool {
		if !r.healthyConsumer() {
			return false
		}
		b, _ := json.Marshal(map[string]any{"at": r.now().Unix(), "version": Version})
		if err := r.cf.KVPut(ctx, r.cfg.KVNamespace, r.cfg.HeartbeatKey, b, 0); err != nil {
			r.log.Warn("heartbeat write failed", "err", err)
			return false
		}
		r.mu.Lock()
		r.status.LastHeartbeat = r.now().UTC()
		r.mu.Unlock()
		r.log.Debug("heartbeat written")
		return true
	}
	// First beat as soon as a pull has succeeded.
	for ctx.Err() == nil && !beat() {
		sleepCtx(ctx, r.cfg.PullIntervalMin)
	}
	t := time.NewTicker(r.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			beat()
		}
	}
}
