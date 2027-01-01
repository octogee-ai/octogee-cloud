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
	t.Parallel()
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
	peer                         string
	holding, queued              chan struct{}
	revoked                      atomic.Bool
	calls, peerReads, peerChecks atomic.Int32
	fence                        bool
}

func (h *grantWhileQueued) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if p.PlacementID != h.peer {
		return h.inventory.CheckWorkspace(ctx, p)
	}
	h.peerChecks.Add(1)
	// The fence case retains its grant. The provider must not reject
	// the placement on behalf of the controller admission check.
	if !h.fence && h.revoked.Load() {
		return pool.ErrStale
	}
	return ctx.Err()
}

func (h *grantWhileQueued) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if id == h.peer {
		p, err := h.inventory.Admit(ctx, id, epoch)
		// Both preflight reads see an active lease. Only the post-wait
		// read observes the fence, independent of historical confirmation.
		if h.peerReads.Add(1) == 2 {
			close(h.queued)
		} else if h.fence && h.revoked.Load() {
			p.Phase, p.FencedAt = "fenced", time.Now()
		}
		return p, err
	}
	// Withdraw exactly one permission while the first workload holds
	// the writer and the peer has finished its preflight reads.
	if h.calls.Add(1) == 3 {
		close(h.holding)
		select {
		case <-h.queued:
			h.revoked.Store(true)
		case <-ctx.Done():
			return pool.Placement{}, ctx.Err()
		}
	}
	return h.inventory.Admit(ctx, id, epoch)
}

func TestGrantWithdrawalDuringWriterWait(t *testing.T) {
	t.Parallel()
	for _, fence := range []bool{false, true} {
		t.Run(map[bool]string{false: "grant", true: "fence"}[fence], func(t *testing.T) {
			t.Parallel()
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
				entered := false
				rejection := r.Do(ctx, b, func(context.Context) error { entered = true; return errors.New("unexpected dispatch") })
				if entered || !errors.Is(rejection, pool.ErrStale) {
					return errors.Join(errors.New("missing refusal"), rejection)
				}
				return <-done
			})
			end()
			if err != nil {
				t.Fatalf("peer interrupted: %v", err)
			}
			wantChecks := int32(2)
			if fence {
				wantChecks = 1 // The stale placement must not reach the provider.
			}
			if h.peerReads.Load() != 3 || h.peerChecks.Load() != wantChecks {
				t.Fatalf("unexpected admission path: %d reads, %d grant checks", h.peerReads.Load(), h.peerChecks.Load())
			}
			retained(t, cfg, 4)
			if err := live.Run(t.Context(), cfg, leases, func(context.Context, *live.Runtime) error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}
