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

// The lease and the provider grant can change independently. The last
// lease read blocks after session verification and still returns active.
type revokingGrant struct {
	inventory
	checks           atomic.Int32
	reading, revoked chan struct{}
}

func (h *revokingGrant) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	h.checks.Add(1)
	select {
	case <-h.revoked:
		return pool.ErrStale
	default:
		return h.inventory.CheckWorkspace(ctx, p)
	}
}

func (h *revokingGrant) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if h.checks.CompareAndSwap(3, -1) {
		close(h.reading)
		select {
		case <-h.revoked:
		case <-ctx.Done():
			return pool.Placement{}, ctx.Err()
		}
	}
	return h.inventory.Admit(ctx, id, epoch)
}

func TestWithdrawGrantDuringFinalRead(t *testing.T) {
	t.Parallel()
	cfg, source, q := setupRuntime(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h := &revokingGrant{inventory: inventory{q.PlacementID: source.lease}, reading: make(chan struct{}), revoked: make(chan struct{})}
	go func() {
		select {
		case <-h.reading:
			close(h.revoked)
		case <-ctx.Done():
		}
	}()
	called := false
	err := live.Run(ctx, cfg, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { called = true; return nil })
	})
	if called || !errors.Is(err, pool.ErrStale) {
		t.Fatal("dispatched after provider withdrawal during lease read", called, err)
	}
	retained(t, cfg, 2)
}
