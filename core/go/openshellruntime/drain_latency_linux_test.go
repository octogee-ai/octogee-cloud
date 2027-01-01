package openshellruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type delayedCleanup struct {
	completionAuthority
	probe, start, release, settled chan struct{}
	checks                         atomic.Int32
	startOnce, settledOnce         sync.Once
}

func (h *delayedCleanup) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if h.probe != nil && h.checks.Add(1) == 5 {
		close(h.probe)
		<-ctx.Done()
		<-h.release
	}
	return ctx.Err()
}

func (h *delayedCleanup) Placement(ctx context.Context, id string, epoch uint64, n int64) (pool.Placement, error) {
	if h.start != nil && n == 1 {
		h.startOnce.Do(func() { close(h.start) })
		<-h.release
	}
	if n == 4 {
		h.settledOnce.Do(func() { close(h.settled) })
	}
	return h.completionAuthority.Placement(ctx, id, epoch, n)
}

func TestPersistBeforeSlowCleanup(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"monitor", "confirmation"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, p := concurrentOwner(t)
			h := &delayedCleanup{completionAuthority: completionAuthority{p}, release: make(chan struct{}), settled: make(chan struct{})}
			barrier := make(chan struct{})
			if mode == "monitor" {
				h.probe = barrier
			} else {
				h.start = barrier
			}
			q := Request{PlacementID: p.PlacementID, Epoch: p.Epoch, TenantID: p.TenantID, BuilderID: p.BuilderID, WorkspaceID: p.WorkspaceID, WorkloadID: "work", SessionID: "session"}
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			err := Run(ctx, cfg, h, func(ctx context.Context, r *Runtime) error {
				job, cancel := context.WithCancel(ctx)
				defer cancel()
				done := make(chan error, 1)
				var entered atomic.Bool
				go func() {
					done <- r.Do(job, q, func(job context.Context) error {
						entered.Store(true)
						if h.probe == nil {
							return errors.New("entered after cancellation")
						}
						select {
						case <-h.probe:
							return nil
						case <-job.Done():
							return job.Err()
						}
					})
				}()
				select {
				case <-barrier:
				case <-ctx.Done():
					close(h.release)
					return ctx.Err()
				case err := <-done:
					close(h.release)
					return errors.Join(errors.New("missed barrier"), err)
				}
				persisted := false
				if h.start != nil {
					cancel()
					for ctx.Err() == nil {
						pending, err := r.state.owner.Staged()
						if err == nil && len(pending) == 2 && pending[1].Kind == usage.WorkloadStop {
							persisted = true
							break
						}
						time.Sleep(time.Millisecond)
					}
				} else {
					// The fourth lookup only signals that confirmation
					// started. Hold the monitor until both stops have
					// committed and the owner reports no open work.
					for ctx.Err() == nil {
						status, err := r.state.owner.Status()
						if err == nil && status.Confirmed == 4 && status.OpenSessions == 0 && status.RunningWorkloads == 0 {
							persisted = true
							break
						}
						time.Sleep(time.Millisecond)
					}
				}
				// Leave a slot that is released too early time to go.
				time.Sleep(100 * time.Millisecond)
				r.state.mu.Lock()
				_, busy := r.state.active[q.PlacementID]
				r.state.mu.Unlock()
				close(h.release)
				err := <-done
				if !persisted || !busy {
					return errors.New("stop stalled or slot released before cleanup")
				}
				if h.start != nil {
					if entered.Load() || err != context.Canceled {
						return errors.New("expected cancellation without callback")
					}
					return nil
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
