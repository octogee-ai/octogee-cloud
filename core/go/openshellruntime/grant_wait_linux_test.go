package openshellruntime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
)

type confirmingFence struct {
	inventory
	entered chan struct{}
}

func (h confirmingFence) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	p, err := h.inventory.Placement(ctx, id, epoch, seq)
	if seq == 2 {
		select {
		case <-h.entered:
		case <-ctx.Done():
			return p, ctx.Err()
		}
		p.Phase, p.FencedAt = "fenced", time.Now()
	}
	return p, err
}

func TestConfirmationCancelsRunningJob(t *testing.T) {
	cfg, source, q := setupRuntime(t)
	h := confirmingFence{inventory{q.PlacementID: source.lease}, make(chan struct{})}
	err := live.Run(t.Context(), cfg, h, func(ctx context.Context, r *live.Runtime) error {
		err := r.Do(ctx, q, func(job context.Context) error {
			close(h.entered)
			select {
			case <-job.Done():
				return context.Cause(job)
			case <-time.After(2 * time.Second):
				return errors.New("missed confirmation fence")
			}
		})
		if !errors.Is(err, pool.ErrStale) || ctx.Err() != nil {
			return errors.Join(errors.New("expected immediate job-local cancellation"), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, cfg, 4)
}

type grantWhileQueued struct {
	inventory
	peer            string
	holding, queued chan struct{}
	revoked         atomic.Bool
	calls           atomic.Int32
	fence           bool
}

func (h *grantWhileQueued) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if p.PlacementID == h.peer {
		if h.revoked.Load() {
			return pool.ErrStale
		}
		close(h.queued)
	}
	return h.inventory.CheckWorkspace(ctx, p)
}

func (h *grantWhileQueued) Placement(ctx context.Context, id string, epoch uint64, n int64) (pool.Placement, error) {
	p, err := h.inventory.Placement(ctx, id, epoch, n)
	if id == h.peer && h.fence && h.revoked.Load() {
		p.Phase, p.FencedAt = "fenced", time.Now().Add(-2200*time.Millisecond)
	}
	return p, err
}

func (h *grantWhileQueued) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	// The third lease read is the first workload's admission with
	// the writer held. The peer still observes an active lease.
	if id != h.peer && h.calls.Add(1) == 3 {
		close(h.holding)
		select {
		case <-h.queued:
		case <-ctx.Done():
			return pool.Placement{}, ctx.Err()
		}
		h.revoked.Store(true)
		if h.fence {
			select {
			case <-time.After(2100 * time.Millisecond):
			case <-ctx.Done():
				return pool.Placement{}, ctx.Err()
			}
		}
	}
	return h.inventory.Admit(ctx, id, epoch)
}

func TestGrantWithdrawalDuringWriterWait(t *testing.T) {
	for _, fence := range []bool{false, true} {
		t.Run(map[bool]string{false: "grant", true: "fence"}[fence], func(t *testing.T) {
			cfg, source, a := setupRuntime(t)
			b := a
			b.PlacementID, b.WorkspaceID = "queued", "space-b"
			p := source.lease
			p.PlacementID, p.WorkspaceID = b.PlacementID, b.WorkspaceID
			p.ConfirmedAt = time.Now().Add(-time.Minute)
			leases := inventory{a.PlacementID: source.lease, b.PlacementID: p}
			h := &grantWhileQueued{inventory: leases, peer: b.PlacementID, holding: make(chan struct{}), queued: make(chan struct{}), fence: fence}
			ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
			err := live.Run(ctx, cfg, h, func(ctx context.Context, r *live.Runtime) error {
				done := make(chan error, 1)
				go func() { done <- r.Do(ctx, a, func(job context.Context) error { return job.Err() }) }()
				select {
				case <-h.holding:
				case <-ctx.Done():
					return ctx.Err()
				}
				rejection := r.Do(ctx, b, func(context.Context) error { return errors.New("unexpected dispatch") })
				if !errors.Is(rejection, pool.ErrStale) {
					return errors.Join(errors.New("missing refusal"), rejection)
				}
				return <-done
			})
			end()
			if err != nil {
				t.Fatalf("peer interrupted: %v", err)
			}
			retained(t, cfg, 4)
			if err := live.Run(t.Context(), cfg, leases, func(context.Context, *live.Runtime) error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}
