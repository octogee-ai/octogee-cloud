package openshellruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

type cancelAdmission struct {
	completionAuthority
	revoke   func()
	provider bool
}

func (a cancelAdmission) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if !a.provider {
		a.revoke()
		<-ctx.Done()
	}
	return a.completionAuthority.Admit(ctx, id, epoch)
}

func (a cancelAdmission) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	a.revoke()
	<-ctx.Done()
	return ctx.Err()
}

func TestAdmissionKeepsCancellationCause(t *testing.T) {
	t.Parallel()
	for _, provider := range []bool{false, true} {
		cfg, p := concurrentOwner(t)
		job, cancel := context.WithCancelCause(t.Context())
		reason := errors.New("owner withdrew submission")
		h := cancelAdmission{completionAuthority{p}, func() { cancel(reason) }, provider}
		entered := false
		q := Request{PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, Epoch: p.Epoch, WorkloadID: "work", SessionID: "session"}
		err := Run(t.Context(), cfg, h, func(_ context.Context, r *Runtime) error {
			return r.Do(job, q, func(context.Context) error { entered = true; return errors.New("unexpected dispatch") })
		})
		cancel(nil)
		if entered {
			t.Errorf("provider=%t entered canceled callback", provider)
		}
		if !errors.Is(err, context.Canceled) || !errors.Is(err, reason) {
			t.Errorf("provider=%t lost cancellation cause: %v", provider, err)
		}
	}
}

func TestDispatchRespectsEarlierDeadline(t *testing.T) {
	t.Parallel()
	w := worker{ctx: t.Context()}
	called := false
	job := unsignaledDeadline{t.Context(), time.Now().Add(-time.Millisecond)}
	err := w.execute(job, time.Now().Add(time.Minute), func(context.Context) error { called = true; return nil })
	if called || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("entered work after caller deadline", called, err)
	}
}
