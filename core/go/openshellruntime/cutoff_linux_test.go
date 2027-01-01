package openshellruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

// The caller observes cancellation immediately. Propagation to its children
// is scheduled through AfterFunc and deliberately delayed until Do returns.
type delayedCaller struct {
	context.Context
	done, release chan struct{}
}

func (c delayedCaller) Done() <-chan struct{} { return c.done }
func (c delayedCaller) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.Context, func() { <-c.release; f() })
}

type cancelDuringGrant struct {
	completionAuthority
	checks   atomic.Int32
	cancelAt int32
	cancel   func()
}

func (h *cancelDuringGrant) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if h.checks.Add(1) == h.cancelAt {
		h.cancel()
	}
	return ctx.Err()
}

func TestCallerWithdrawalBeforeDispatch(t *testing.T) {
	t.Parallel()
	for name, check := range map[string]int32{"preflight": 1, "workload": 2, "dispatch": 3, "final": 4} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			q := Request{PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, Epoch: p.Epoch, WorkloadID: "job", SessionID: "session"}
			parent, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			caller := delayedCaller{parent, make(chan struct{}), make(chan struct{})}
			defer close(caller.release)
			withdrawal := errors.New("caller withdrew")
			h := &cancelDuringGrant{completionAuthority: completionAuthority{p}, cancelAt: check, cancel: func() { cancel(withdrawal); close(caller.done) }}
			entered := false
			err := Run(t.Context(), cfg, h, func(_ context.Context, r *Runtime) error {
				return r.Do(caller, q, func(context.Context) error { entered = true; return nil })
			})
			if entered || h.checks.Load() != check || !errors.Is(err, withdrawal) || !errors.Is(err, context.Canceled) {
				t.Fatal("continued admission after caller withdrew", entered, h.checks.Load(), err)
			}
		})
	}
}

func TestRenewalCannotReplaceSuspendedLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Model a resume after the original wall expiry with budget
		// remaining on the monotonic clock and a renewed controller lease.
		p := pool.Placement{WorkerID: "worker", Realm: "realm", Phase: "active", ConfirmedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Second), PlacementID: "one", Epoch: 1}
		renewed := p
		renewed.ExpiresAt = time.Now().Add(time.Minute)
		w := worker{ctx: t.Context(), history: &witnessHistory{History: completionAuthority{renewed}}}
		w.cfg.Lifecycle.WorkerID, w.cfg.Realm = p.WorkerID, p.Realm
		job, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch}
		budget := time.Now().Add(30 * time.Second)
		go w.watchLease(job, cancel, q, p, budget)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !errors.Is(context.Cause(job), pool.ErrStale) || !errors.Is(context.Cause(job), context.DeadlineExceeded) {
			t.Error("monitor ignored original expiry", context.Cause(job))
		}
		if err := w.verifyWorkspace(t.Context(), q, p, budget); !errors.Is(err, pool.ErrStale) || !errors.Is(err, context.DeadlineExceeded) {
			t.Error("admitted renewal past original expiry", err)
		}
	})
}

func TestExpiredCompletionKeepsBothCauses(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	entered := false
	p.ExpiresAt = time.Now().Add(1125 * time.Millisecond).UTC()
	checkCompletion(t, cfg, p, func(ctx context.Context, r *Runtime, q Request) error {
		// When the two cutoffs coincide, retain the lease attribution.
		caller := unsignaledDeadline{ctx, p.ExpiresAt}
		return r.Do(caller, q, func(leased context.Context) error {
			entered = true
			select {
			case <-leased.Done():
				if cause := context.Cause(leased); !errors.Is(cause, pool.ErrStale) || !errors.Is(cause, context.DeadlineExceeded) {
					t.Error("missing lease timer cause", cause)
				}
				return nil
			case <-time.After(2 * time.Second):
				err := errors.New("lease timer did not cancel work")
				t.Error(err)
				return err
			}
		})
	}, pool.ErrStale, context.DeadlineExceeded)
	if !entered {
		t.Fatal("did not exercise lease timer during work")
	}
}
