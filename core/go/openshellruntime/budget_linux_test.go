package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type longLease struct {
	completionAuthority
	horizon time.Time
}

func (h longLease) CheckWorkspace(ctx context.Context, _ pool.Placement) error {
	if end, ok := ctx.Deadline(); !ok || end.After(h.horizon) {
		return errors.New("workspace probe outlives worker budget")
	}
	return ctx.Err()
}

func TestCapBeforeWorkspacePreflight(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	p.ExpiresAt = time.Now().Add(24 * time.Hour)
	q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkloadID: "work", SessionID: "session"}
	h := longLease{completionAuthority{p}, time.Now().Add(pool.LeaseDuration + time.Second)}
	err := Run(t.Context(), cfg, h, func(ctx context.Context, r *Runtime) error {
		return r.Do(ctx, q, func(job context.Context) error { return h.CheckWorkspace(job, p) })
	})
	if err != nil {
		t.Fatal(err)
	}
}

type fenceThenLag struct{ completionAuthority }

func (h fenceThenLag) Placement(ctx context.Context, _ string, _ uint64, n int64) (pool.Placement, error) {
	p := h.p
	if n == 1 {
		p.Phase, p.FencedAt = "fenced", p.ConfirmedAt.Add(time.Second)
	}
	return p, ctx.Err()
}

func TestCachedFenceUsesOriginalOpeningTime(t *testing.T) {
	t.Parallel()
	_, p := concurrentOwner(t)
	h := &witnessHistory{History: fenceThenLag{completionAuthority{p}}, expected: p, opening: p.ConfirmedAt}
	read := func(n int64) (pool.Placement, error) { return h.Placement(t.Context(), p.PlacementID, p.Epoch, n) }
	if _, err := read(1); err != nil {
		t.Fatal(err)
	}
	h.opening = p.ConfirmedAt.Add(500 * time.Millisecond)
	if got, err := read(2); err != nil || got != p {
		t.Fatal("lagging replica rejected earlier opening", err)
	}
	h.opening = p.ConfirmedAt.Add(4 * time.Second)
	if _, err := read(3); !errors.Is(err, pool.ErrStale) {
		t.Fatal("ignored cached cutoff", err)
	}
	h.opening = time.Time{}
	if got, err := read(4); err != nil || got.Phase != "fenced" {
		t.Fatal("lost fence during stop", err)
	}
}

type fenceOnStop struct {
	completionAuthority
	trySecond func() error
}

func (h *fenceOnStop) Placement(ctx context.Context, _ string, _ uint64, n int64) (pool.Placement, error) {
	p := h.p
	if n == 3 {
		// The previous session stop is staged. Try to reuse the slot
		// before this first fence has been returned to the owner.
		if err := h.trySecond(); !errors.Is(err, pool.ErrCapacity) {
			return pool.Placement{}, errors.New("overlapping placement accepted")
		}
		p.Phase, p.FencedAt = "fenced", time.Now()
	}
	return p, ctx.Err()
}

func TestPlacementHeldUntilStopConfirmed(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	h := &fenceOnStop{completionAuthority: completionAuthority{p}}
	a := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkloadID: "first", SessionID: "session"}
	b := a
	b.WorkloadID, b.SessionID = "second", "other"
	err := Run(t.Context(), cfg, h, func(ctx context.Context, r *Runtime) error {
		h.trySecond = func() error {
			job, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return r.Do(job, b, func(context.Context) error { return errors.New("entered overlapping operation") })
		}
		if err := r.Do(ctx, a, func(context.Context) error { return nil }); err != nil {
			return err
		}
		if !errors.Is(h.trySecond(), pool.ErrStale) || ctx.Err() != nil {
			return errors.New("fence failed to refuse placement locally")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
