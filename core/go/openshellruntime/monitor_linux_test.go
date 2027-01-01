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

type watchedGrant struct {
	*authority
	withdrawn atomic.Bool
}

func (g *watchedGrant) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if g.withdrawn.Load() {
		return pool.ErrStale
	}
	return g.authority.CheckWorkspace(ctx, p)
}

func TestLiveProviderWithdrawal(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	grant := &watchedGrant{authority: h}
	err := live.Run(t.Context(), c, grant, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(job context.Context) error {
			grant.withdrawn.Store(true)
			select {
			case <-job.Done():
				return job.Err()
			case <-time.After(8 * time.Second):
				return errors.New("continued after workspace grant withdrawal")
			}
		})
	})
	if !errors.Is(err, pool.ErrStale) || !errors.Is(err, context.Canceled) || !grant.withdrawn.Load() {
		t.Fatal(err)
	}
	retained(t, c, 4)
}

func TestCallbackAndStopFailuresSurvive(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	operation := errors.New("failed operation")
	receipt := errors.New("stop not confirmed")
	h.lookup = func(n int64) error {
		if n == 3 {
			return receipt
		}
		return nil
	}
	var invokeErr error
	err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		invokeErr = r.Do(ctx, q, func(context.Context) error { return operation })
		return invokeErr
	})
	for _, e := range []error{invokeErr, err} {
		if !errors.Is(e, operation) || !errors.Is(e, receipt) {
			t.Fatal("lost operation or stop failure", e)
		}
	}
}

func TestExpiryKeepsCallbackError(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	h.lease.ExpiresAt = time.Now().Add(time.Second)
	err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(job context.Context) error { <-job.Done(); return job.Err() })
	})
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, pool.ErrStale) {
		t.Fatal("lost expiry or callback failure", err)
	}
	retained(t, c, 4)
}

func TestTransientControllerLookup(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	var attempts []int64
	h.lookup = func(seq int64) error {
		attempts = append(attempts, seq)
		if seq == 3 && len(attempts) == 3 {
			return context.DeadlineExceeded
		}
		return nil
	}
	calls := 0
	if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { calls++; return nil })
	}); err != nil {
		t.Fatal("single controller timeout fenced boot", err)
	}
	if calls != 1 || len(attempts) != 5 || attempts[2] != 3 || attempts[3] != 3 {
		t.Fatal(calls, attempts)
	}
	if err := live.Run(t.Context(), c, h, func(context.Context, *live.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	retained(t, c, 4)
}
