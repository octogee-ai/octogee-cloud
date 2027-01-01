package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

func TestLeaseTimerIndependentOfCaller(t *testing.T) {
	t.Parallel()
	cfg, p := concurrentOwner(t)
	p.ExpiresAt = time.Now().Add(time.Second)
	checkCompletion(t, cfg, p, func(ctx context.Context, r *Runtime, q Request) error {
		caller := unsignaledDeadline{ctx, p.ExpiresAt.Add(time.Second)}
		return r.Do(caller, q, func(leased context.Context) error {
			select {
			case <-leased.Done():
				return context.Cause(leased)
			case <-time.After(2 * time.Second):
				t.Error("lease did not independently stop cooperative work")
				return nil
			}
		})
	}, pool.ErrStale)
}

func TestHistoryNotificationSurvivesTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := blockedHistory{p: pool.Placement{PlacementID: "other"}, lookup: make(chan struct{}), release: make(chan struct{})}
		w := witnessHistory{History: h}
		defer func() { <-h.release }()
		go func() {
			<-h.lookup
			time.Sleep(6 * time.Second)
			close(h.release)
		}()
		defer func() {
			if v := recover(); v != nil {
				t.Errorf("lookup retry repeated one-time notification: %v", v)
			}
		}()
		if _, err := w.Placement(t.Context(), "retry", 1, 1); !errors.Is(err, pool.ErrStale) {
			t.Fatal("unexpected lookup result", err)
		}
	})
}
