package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type waitingPreflight struct {
	completionAuthority
	canceled bool
}

func (a *waitingPreflight) Admit(ctx context.Context, _ string, _ uint64) (pool.Placement, error) {
	select {
	case <-ctx.Done():
		a.canceled = true
		return pool.Placement{}, ctx.Err()
	case <-time.After(4 * time.Second):
		return pool.Placement{}, errors.New("admission did not receive cancellation")
	}
}

func TestIndependentPreflightTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, limit := range []time.Duration{time.Second, time.Minute} {
			h := &waitingPreflight{}
			w := &worker{ctx: t.Context(), history: &witnessHistory{History: h}, cfg: Config{MaxConcurrent: 1}, active: make(map[string]slot), remaining: 2}
			r := Runtime{state: w}
			q := Request{TenantID: "tenant", BuilderID: "builder", PlacementID: "first", Epoch: 1, WorkspaceID: "workspace", WorkloadID: "job", SessionID: "session"}
			start := time.Now()
			caller := unsignaledDeadline{t.Context(), start.Add(limit)}
			err := r.Do(caller, q, func(context.Context) error { t.Error("unexpected dispatch"); return nil })
			if !h.canceled || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != min(limit, 3*time.Second) || len(w.active) != 0 || w.remaining != 2 {
				t.Fatalf("preflight exceeded its bound or leaked the slot: %v, elapsed %v, canceled %t", err, time.Since(start), h.canceled)
			}
		}
	})
}
