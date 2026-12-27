package provisioner

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type stateStoreReport struct {
	ops   runtimerestore.AnchorOps
	file  string
	log   func(string)
	known atomic.Pointer[runtimerestore.PostgresAnchor]
}

func (r *stateStoreReport) current() *runtimerestore.PostgresAnchor {
	return r.known.Load()
}

func (r *stateStoreReport) run(ctx context.Context, interval time.Duration) {
	// A restore can replace the store while the supervisor stays alive.
	// Bound each background read and withdraw the report on any bad sample.
	unreadable := false
	for ctx.Err() == nil {
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		anchor, err := r.ops.ReadPostgresAgentAnchor(read, r.file)
		cancel()
		if err != nil || anchor == nil || !runtimerestore.IsPostgresAnchorValid(*anchor) {
			anchor = nil
		}
		r.known.Store(anchor)
		if err != nil && !unreadable && r.log != nil && ctx.Err() == nil {
			r.log("[state-store] local state anchor unreadable")
		}
		unreadable = err != nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
