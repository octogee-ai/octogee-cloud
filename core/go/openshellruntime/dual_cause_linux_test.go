package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestIndependentCancellationsDuringCleanup(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"worker", "caller"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			caller, shutdown := errors.New("caller withdrew"), errors.New("worker stopped")
			checkCompletion(t, cfg, p, func(_ context.Context, r *Runtime, q Request) error {
				job, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				return r.Do(job, q, func(leased context.Context) error {
					if first == "worker" {
						r.state.cancel(shutdown)
						<-leased.Done()
						cancel(caller)
					} else {
						cancel(caller)
						<-leased.Done()
						r.state.cancel(shutdown)
					}
					return leased.Err()
				})
			}, context.Canceled, caller, shutdown)
		})
	}
}

type withdrawingMonitor struct {
	completionAuthority
	checked   bool
	withdrawn bool
}

func (m *withdrawingMonitor) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	m.checked = true
	if m.withdrawn {
		return pool.ErrStale
	}
	return ctx.Err()
}

func (m *withdrawingMonitor) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if m.checked {
		time.Sleep(200 * time.Millisecond)
		m.withdrawn = true
	}
	return m.completionAuthority.Admit(ctx, id, epoch)
}

func TestMonitorDetectsWithdrawalDuringFinalRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := pool.Placement{WorkerID: "worker", Realm: "realm", Phase: "active", ConfirmedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Minute), PlacementID: "one", Epoch: 1}
		h := &withdrawingMonitor{completionAuthority: completionAuthority{p}}
		w := worker{ctx: t.Context(), history: &witnessHistory{History: h}}
		w.cfg.Lifecycle.WorkerID, w.cfg.Realm = p.WorkerID, p.Realm
		job, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		go w.watchLease(job, cancel, Request{PlacementID: p.PlacementID, Epoch: p.Epoch}, p, p.ExpiresAt)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if !h.withdrawn || !errors.Is(context.Cause(job), pool.ErrStale) {
			t.Fatal("missed withdrawal in first probe", h.withdrawn, context.Cause(job))
		}
	})
}
