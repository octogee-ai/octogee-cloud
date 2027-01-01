package openshellruntime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// Only the first historical read sees the fence. All other reads, including
// admission and the eventual stop, return a stale active replica.
type firstFence struct{ inventory }

func (h firstFence) Placement(ctx context.Context, id string, epoch uint64, n int64) (pool.Placement, error) {
	p, err := h.inventory.Placement(ctx, id, epoch, n)
	if n == 1 {
		p.Phase, p.FencedAt = "fenced", time.Now().Add(-100*time.Millisecond)
	}
	return p, err
}

func TestFenceAtWorkloadConfirmation(t *testing.T) {
	t.Parallel()
	cfg, source, q := setupRuntime(t)
	leases := inventory{q.PlacementID: source.lease}
	for _, history := range []live.History{firstFence{leases}, leases} {
		called := false
		err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
			return r.Do(ctx, q, func(context.Context) error { called = true; return nil })
		})
		if called || !errors.Is(err, pool.ErrStale) {
			t.Fatal("session admitted after historical fence", called, err)
		}
		events := retained(t, cfg, 2)
		if events[0].Kind != usage.WorkloadStart || events[1].Kind != usage.WorkloadStop {
			t.Fatal("lost the admitted workload interval")
		}
	}
}

type delayedWorkspace struct {
	inventory
	peer                   string
	waiting                chan struct{}
	peerChecks, lateChecks atomic.Int32
	returned               atomic.Bool
}

func (h *delayedWorkspace) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if p.PlacementID == h.peer {
		if h.peerChecks.Add(1) == 3 {
			// Hold the ordered writer for a full lease check interval.
			close(h.waiting)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5500 * time.Millisecond):
			}
		}
	} else if h.returned.Load() {
		h.lateChecks.Add(1)
	}
	return h.inventory.CheckWorkspace(ctx, p)
}

func TestNoMonitorDuringStopPersistence(t *testing.T) {
	t.Parallel()
	cfg, source, a := setupRuntime(t)
	b := a
	b.WorkspaceID, b.PlacementID = "space-b", "peer"
	p := source.lease
	p.WorkspaceID, p.PlacementID = b.WorkspaceID, b.PlacementID
	h := &delayedWorkspace{inventory: inventory{a.PlacementID: source.lease, b.PlacementID: p}, peer: b.PlacementID, waiting: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	err := live.Run(ctx, cfg, h, func(ctx context.Context, r *live.Runtime) error {
		peer := make(chan error, 1)
		first := r.Do(ctx, a, func(job context.Context) error {
			go func() { peer <- r.Do(ctx, b, func(context.Context) error { return nil }) }()
			select {
			case <-job.Done():
				return job.Err()
			case <-h.waiting:
				h.returned.Store(true)
				return nil
			}
		})
		if first != nil {
			return first
		}
		return <-peer
	})
	if err != nil || !h.returned.Load() || h.lateChecks.Load() != 0 {
		t.Fatal("workspace probes after completion", h.lateChecks.Load(), err)
	}
	retained(t, cfg, 8)
}
