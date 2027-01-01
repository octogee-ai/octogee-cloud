package openshellruntime

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
)

type completionAuthority struct{ p pool.Placement }

func (a completionAuthority) Admit(ctx context.Context, _ string, _ uint64) (pool.Placement, error) {
	return a.p, ctx.Err()
}
func (a completionAuthority) CheckWorkspace(ctx context.Context, _ pool.Placement) error {
	return ctx.Err()
}
func (a completionAuthority) Placement(ctx context.Context, _ string, _ uint64, _ int64) (pool.Placement, error) {
	return a.p, ctx.Err()
}

func checkCompletion(t *testing.T, cfg Config, p pool.Placement, run func(context.Context, *Runtime, Request) error, want ...error) {
	t.Helper()
	q := Request{PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, TenantID: p.TenantID, BuilderID: p.BuilderID, Epoch: p.Epoch, WorkloadID: "job", SessionID: "session"}
	var jobErr error
	err := Run(t.Context(), cfg, completionAuthority{p}, func(ctx context.Context, r *Runtime) error {
		jobErr = run(ctx, r, q)
		return jobErr
	})
	for _, cause := range want {
		if !errors.Is(jobErr, cause) || !errors.Is(err, cause) {
			t.Errorf("lost %v on completion: job=%v run=%v", cause, jobErr, err)
		}
	}
	o, err := producer.OpenOwner(t.Context(), cfg.Lifecycle, cfg.EvidenceDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	status, err := o.Status()
	if err != nil || status.Confirmed != 4 || status.OpenSessions != 0 || status.RunningWorkloads != 0 {
		t.Fatal("missing stop evidence", status, err)
	}
}

func TestInterruptedCompletionKeepsCancellation(t *testing.T) {
	t.Parallel()
	for _, exit := range []string{"panic", "Goexit"} {
		t.Run(exit, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			withdrawal, shutdown := errors.New("withdrawn"), errors.New("shutdown")
			checkCompletion(t, cfg, p, func(ctx context.Context, r *Runtime, q Request) error {
				job, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				return r.Do(job, q, func(leased context.Context) error {
					defer func() {
						r.state.cancel(shutdown)
						if exit == "panic" {
							panic("cleanup")
						}
						runtime.Goexit()
					}()
					cancel(withdrawal)
					<-leased.Done()
					return leased.Err()
				})
			}, interrupted, withdrawal, shutdown)
		})
	}
}

// Simulate a parent with an earlier deadline whose cancellation delivery
// is delayed. The lease deadline must still apply synchronously at exit.
type unsignaledDeadline struct {
	context.Context
	at time.Time
}

func (d unsignaledDeadline) Deadline() (time.Time, bool) { return d.at, true }

func TestCompletionEnforcesDeadlineWithoutTimer(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{nil, errors.New("callback failed")} {
		name := "success"
		want := []error{pool.ErrStale, context.DeadlineExceeded}
		if failure != nil {
			name = "failure"
			want = append(want, failure)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			p.ExpiresAt = time.Now().Add(time.Second)
			checkCompletion(t, cfg, p, func(ctx context.Context, r *Runtime, q Request) error {
				job := unsignaledDeadline{ctx, p.ExpiresAt.Add(-time.Millisecond)}
				return r.Do(job, q, func(leased context.Context) error {
					<-time.After(time.Until(p.ExpiresAt))
					if leased.Err() != nil && !errors.Is(context.Cause(leased), context.DeadlineExceeded) {
						t.Error("unexpected cancellation at lease expiry", context.Cause(leased))
					}
					return failure
				})
			}, want...)
		})
	}
}
