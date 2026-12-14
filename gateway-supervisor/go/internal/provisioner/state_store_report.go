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
	for ctx.Err() == nil {
		anchor, err := r.ops.ReadPostgresAgentAnchor(ctx, r.file)
		if err == nil && anchor != nil && runtimerestore.IsPostgresAnchorValid(*anchor) {
			r.known.Store(anchor)
			return
		}
		if err != nil && r.log != nil {
			r.log("[state-store] local state anchor unreadable: " + err.Error())
		}
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
}
