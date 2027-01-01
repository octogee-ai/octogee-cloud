package openshellruntime_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
)

func TestLocalRefusalLeavesPeerActive(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	other := q
	other.PlacementID, other.WorkspaceID = "other", "other-workspace"
	p := h.lease
	p.PlacementID, p.WorkspaceID = other.PlacementID, other.WorkspaceID
	leases := inventory{q.PlacementID: h.lease, other.PlacementID: p}
	// History records the fence before a stale admission reader sees it.
	history := fencedHistory{dispatchHistory{leases, func(ctx context.Context, _ string) error { return ctx.Err() }}, q.PlacementID}
	err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
		if err := r.Do(ctx, q, func(context.Context) error { return nil }); err != nil && !errors.Is(err, pool.ErrStale) {
			return err
		}
		return r.Do(ctx, other, func(job context.Context) error {
			err := r.Do(ctx, q, func(context.Context) error { return errors.New("entered fenced workload") })
			if !errors.Is(err, pool.ErrStale) {
				return errors.Join(errors.New("expected local refusal"), err)
			}
			if job.Err() != nil || ctx.Err() != nil {
				return errors.New("local refusal cancelled peer")
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, cfg, 8)
}

func TestWorkerCancelledBeforeReturn(t *testing.T) {
	// Minimize the opportunity for the asynchronous propagation callback
	// to run between cancel and the result capture.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	cfg, h, q := setupRuntime(t)
	worker, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("shutdown initiated by worker")
	var result error
	err := live.Run(worker, cfg, h, func(_ context.Context, r *live.Runtime) error {
		result = r.Do(context.Background(), q, func(context.Context) error {
			cancel(cause)
			return nil
		})
		return result
	})
	if !errors.Is(result, cause) || !errors.Is(err, cause) {
		t.Fatal("worker cancellation lost", result, err)
	}
	retained(t, cfg, 4)
}
