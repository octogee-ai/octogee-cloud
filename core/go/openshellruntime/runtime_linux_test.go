package openshellruntime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type authority struct {
	mu     sync.Mutex
	lease  pool.Placement
	check  func()
	lookup func(int64) error
}

func (a *authority) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id != a.lease.PlacementID || epoch != a.lease.Epoch {
		return pool.Placement{}, pool.ErrStale
	}
	return a.lease, ctx.Err()
}
func (a *authority) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if a.check != nil {
		a.check()
	}
	return ctx.Err()
}
func (a *authority) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	if a.lookup != nil {
		if err := a.lookup(seq); err != nil {
			return pool.Placement{}, err
		}
	}
	return a.Admit(ctx, id, epoch)
}

func setupRuntime(t *testing.T) (live.Config, *authority, live.Request) {
	t.Helper()
	if !producer.ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires a dedicated non-root UID")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.MkdirTemp("", "runtime-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	for _, s := range []string{"journal", "evidence", "observer"} {
		if err := os.Mkdir(filepath.Join(d, s), 0700); err != nil {
			t.Fatal(err)
		}
	}
	uid := uint32(65532)
	if os.Geteuid() == 65532 {
		uid = 59244
	}
	cfg := live.Config{Lifecycle: producer.LifecycleConfig{Enabled: true, WorkerID: "node", BootID: strings.TrimSpace(string(boot)), JournalDir: filepath.Join(d, "journal"), Socket: filepath.Join(d, "observer", "meter.sock"), MeterUID: uid}, EvidenceDir: filepath.Join(d, "evidence"), Realm: "r", MaxConcurrent: 2}
	req := live.Request{PlacementID: "placement", Epoch: 2, WorkspaceID: "space", TenantID: "tenant", BuilderID: "builder", WorkloadID: "job", SessionID: "session"}
	lease := pool.Placement{WorkerID: "node", Realm: "r", PlacementID: req.PlacementID, Epoch: req.Epoch, WorkspaceID: req.WorkspaceID, TenantID: req.TenantID, BuilderID: req.BuilderID, ConfirmedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Minute), Phase: "active"}
	return cfg, &authority{lease: lease}, req
}
func retained(t *testing.T, c live.Config, n int64) []producer.Confirmation {
	t.Helper()
	o, err := producer.OpenOwner(t.Context(), c.Lifecycle, c.EvidenceDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	s, err := o.Status()
	if err != nil || s.Confirmed != n || s.OpenSessions != 0 || s.RunningWorkloads != 0 {
		t.Fatalf("unexpected retained status: %+v %v", s, err)
	}
	var out []producer.Confirmation
	for i := int64(1); i <= n; i++ {
		a, err := o.Confirmation(t.Context(), c.Lifecycle.BootID, i)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func TestStalePreflightNeverStarts(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		invalid := q
		invalid.BuilderID = "somebody-else"
		checked, called := false, false
		h.check = func() { checked = true }
		job := func(context.Context) error { called = true; return nil }
		if err := r.Do(ctx, invalid, job); !errors.Is(err, pool.ErrStale) || called || checked {
			return errors.New("wrong Builder reached workspace verification")
		}
		h.check = func() { checked = true; h.lease.FencedAt = time.Now(); h.lease.Phase = "fenced" }
		if err := r.Do(ctx, q, job); !errors.Is(err, pool.ErrStale) || called || !checked {
			return errors.New("workspace fence was not checked")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, c, 0)
}

func TestStopDuringAnotherAdmission(t *testing.T) {
	cfg, source, a := setupRuntime(t)
	b := a
	b.PlacementID, b.WorkspaceID = "second", "other"
	p := source.lease
	p.PlacementID, p.WorkspaceID = b.PlacementID, b.WorkspaceID
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	entered, waiting := make(chan struct{}), make(chan struct{})
	finished := make(chan time.Time, 1)
	h := dispatchHistory{inventory{a.PlacementID: source.lease, b.PlacementID: p}, func(ctx context.Context, id string) error {
		if id != b.PlacementID {
			return nil
		}
		raw, err := os.ReadFile(filepath.Join(cfg.EvidenceDir, "head"))
		if err != nil {
			return err
		}
		// The session ID appears only once the second dispatch has synced.
		if strings.Contains(string(raw), "waiting-session") {
			select {
			case <-waiting:
				return nil
			default:
			}
			close(waiting)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		return nil
	}}
	b.SessionID = "waiting-session"
	err := live.Run(ctx, cfg, h, func(ctx context.Context, r *live.Runtime) error {
		done := make(chan error, 1)
		go func() {
			done <- r.Do(ctx, a, func(ctx context.Context) error {
				close(entered)
				select {
				case <-waiting:
					finished <- time.Now()
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
		select {
		case <-entered:
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := r.Do(ctx, b, func(context.Context) error { return nil }); err != nil {
			return err
		}
		return <-done
	})
	if err != nil {
		t.Fatal(err)
	}
	when := <-finished
	seen := 0
	events := retained(t, cfg, 8)
	for _, e := range events {
		if e.Kind == usage.SessionStart && e.PlacementID == b.PlacementID && seen != 2 {
			t.Fatal("effective dispatch overtook an earlier captured stop")
		}
		if (e.Kind == usage.SessionStop || e.Kind == usage.WorkloadStop) && e.PlacementID == a.PlacementID {
			if delay := e.UnixMS - when.UnixMilli(); delay > 200 || delay < -5 {
				t.Fatalf("%s charged another placement's admission delay: %d ms", e.Kind, delay)
			}
			seen++
		}
	}
	if seen != 2 {
		t.Fatal("missing paired stops")
	}
}
func TestCancellationOwnsSlotThroughCleanup(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	var released time.Time
	err := live.Run(ctx, c, h, func(ctx context.Context, r *live.Runtime) error {
		task, cancel := context.WithCancel(ctx)
		defer cancel()
		entered, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- r.Do(task, q, func(ctx context.Context) error {
				close(entered)
				<-ctx.Done()
				select {
				case <-release:
				case <-time.After(4 * time.Second):
					return errors.New("cleanup timeout")
				}
				released = time.Now()
				return nil
			})
		}()
		select {
		case <-entered:
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
		cancel()
		if err := r.Do(ctx, q, func(context.Context) error { return errors.New("ran duplicate") }); !errors.Is(err, pool.ErrCapacity) {
			close(release)
			return errors.New("released before cleanup")
		}
		close(release)
		if err := <-done; !errors.Is(err, context.Canceled) {
			return errors.New("cancellation lost")
		}
		return r.Do(ctx, q, func(context.Context) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	events := retained(t, c, 8)
	if events[2].Kind != usage.SessionStop || events[2].UnixMS < released.UnixMilli()-1 || events[3].Kind != usage.WorkloadStop || events[0].AttemptID == events[4].AttemptID || events[1].AttemptID == events[5].AttemptID {
		t.Fatal(events)
	}
}

func TestCallbackFailureAndSameBootRestart(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	for _, work := range []func(context.Context) error{
		func(context.Context) error { panic("unexpected") },
		func(context.Context) error { runtime.Goexit(); return nil },
		func(context.Context) error { return errors.New("job failed") },
	} {
		if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error { return r.Do(ctx, q, work) }); err == nil {
			t.Fatal("callback failure lost")
		}
	}
	retained(t, c, 12)
}

func TestFailedConfirmationBlocksRestart(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	h.lookup = func(seq int64) error {
		if seq == 3 {
			return errors.New("unavailable")
		}
		return nil
	}
	var receipt usage.AuditReceipt
	if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		var err error
		receipt, err = r.AuditPlacement(ctx, q)
		return err
	}); err == nil || receipt != (usage.AuditReceipt{}) {
		t.Fatal("failed stop reported as successful work", receipt)
	}
	o, err := producer.OpenOwner(t.Context(), c.Lifecycle, c.EvidenceDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	stops, err := o.Staged()
	o.Close()
	if err != nil || len(stops) != 2 || stops[0].Kind != usage.SessionStop || stops[1].Kind != usage.WorkloadStop ||
		stops[0].Sequence != 3 || stops[1].Sequence != 4 || stops[0].UnixMS <= 0 || stops[0].UnixMS > stops[1].UnixMS {
		t.Fatal("lost original cleanup timestamps", stops, err)
	}
	h.lookup = nil
	started := false
	if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error { started = true; return nil }); !errors.Is(err, pool.ErrConflict) || started {
		t.Fatal("expected unresolved session conflict before serving", err)
	}
	assertUnchangedCheckpoint(t, c, stops)
}

func assertUnchangedCheckpoint(t *testing.T, cfg live.Config, want []producer.Confirmation) {
	t.Helper()
	o, err := producer.OpenOwner(t.Context(), cfg.Lifecycle, cfg.EvidenceDir, nil)
	if err != nil {
		t.Fatal("cannot read original checkpoint after refused restart", err)
	}
	defer o.Close()
	if got, err := o.Staged(); err != nil || !slices.Equal(got, want) {
		t.Fatal("refused restart changed checkpoint", got, want, err)
	}
}

func TestUnconfirmedFirstEventBlocksAdmissionAfterRestart(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	h.lookup = func(int64) error { return pool.ErrStale }
	if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { return errors.New("unexpected dispatch") })
	}); !errors.Is(err, pool.ErrStale) {
		t.Fatal("missing confirmation failure", err)
	}
	o, err := producer.OpenOwner(t.Context(), c.Lifecycle, c.EvidenceDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := o.Staged()
	o.Close()
	if err != nil || len(pending) != 2 || pending[0].Kind != usage.WorkloadStart || pending[1].Kind != usage.WorkloadStop ||
		pending[0].AttemptID != pending[1].AttemptID || pending[0].UnixMS <= 0 || pending[1].UnixMS < pending[0].UnixMS {
		t.Fatal("unconfirmed workload lost its end", pending, err)
	}
	h.lookup = nil
	if err := live.Run(t.Context(), c, h, func(context.Context, *live.Runtime) error { return nil }); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("ignored unconfirmed evidence", err)
	}
	assertUnchangedCheckpoint(t, c, pending)
}

// Simulate an authority change while a session waits to dispatch. Once
// the local start has synced the final check must still see withdrawal.
type dispatchHistory struct {
	inventory
	gate func(context.Context, string) error
}

func (h dispatchHistory) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	if err := h.gate(ctx, id); err != nil {
		return pool.Placement{}, err
	}
	return h.inventory.Admit(ctx, id, epoch)
}

func TestDispatchRechecksAfterStaging(t *testing.T) {
	t.Parallel()
	for _, why := range []error{pool.ErrStale, context.Canceled} {
		t.Run(why.Error(), func(t *testing.T) {
			t.Parallel()
			cfg, source, first := setupRuntime(t)
			second := first
			second.PlacementID, second.WorkspaceID = "other", "workspace-2"
			p := source.lease
			p.PlacementID, p.WorkspaceID = second.PlacementID, second.WorkspaceID
			job, cancel := context.WithCancel(t.Context())
			defer cancel()
			leases := inventory{first.PlacementID: source.lease, second.PlacementID: p}
			history := dispatchHistory{leases, func(ctx context.Context, id string) error {
				if id != second.PlacementID {
					return nil
				}
				// Inspect the persisted checkpoint, without production hooks.
				b, err := os.ReadFile(filepath.Join(cfg.EvidenceDir, "head"))
				if err != nil {
					return err
				}
				if strings.Contains(string(b), "second-session") {
					if why == context.Canceled {
						cancel()
						<-ctx.Done()
						return nil
					}
					return why
				}
				return nil
			}}
			second.SessionID = "second-session"
			err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
				return r.Do(ctx, first, func(other context.Context) error {
					err := r.Do(job, second, func(context.Context) error { return errors.New("entered withdrawn job") })
					if !errors.Is(err, why) {
						return errors.Join(errors.New("second dispatch missed rejection cause"), err)
					}
					return other.Err()
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range retained(t, cfg, 6) {
				if e.SessionID == second.SessionID {
					t.Fatal("reported a session that never started", e)
				}
			}
			if err := live.Run(t.Context(), cfg, leases, func(context.Context, *live.Runtime) error { return nil }); err != nil {
				t.Fatal("restart blocked", err)
			}
		})
	}
}

func TestAdmissionDeadlines(t *testing.T) {
	t.Parallel()
	cfg, h, q := setupRuntime(t)
	h.lease.ExpiresAt = time.Now().Add(2 * time.Second)
	var calls int
	history := dispatchHistory{inventory{q.PlacementID: h.lease}, func(ctx context.Context, _ string) error {
		calls++
		d, ok := ctx.Deadline()
		if !ok || calls == 1 && time.Until(d) > 5*time.Second || calls == 2 && d.After(h.lease.ExpiresAt) {
			return errors.New("unbounded admission")
		}
		return nil
	}}
	err := live.Run(t.Context(), cfg, history, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { return nil })
	})
	if err != nil || calls < 2 {
		t.Fatal(calls, err)
	}
}

func TestShutdownDrainsAcceptedWorkAndFencesNewJobs(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	c.MaxConcurrent = 1
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	completed := make(chan error, 1)
	cleaning, release := make(chan struct{}), make(chan struct{})
	returned := make(chan error, 1)
	var worker *live.Runtime
	go func() {
		returned <- live.Run(ctx, c, h, func(ctx context.Context, r *live.Runtime) error {
			worker = r
			active := make(chan struct{})
			go func() {
				completed <- r.Do(context.Background(), q, func(job context.Context) error {
					close(active)
					<-job.Done()
					close(cleaning)
					<-release
					return job.Err()
				})
			}()
			select {
			case <-active:
			case <-ctx.Done():
				return ctx.Err()
			case e := <-completed:
				return e
			}
			other := q
			other.PlacementID = "second"
			other.WorkspaceID = "second-space"
			if err := r.Do(ctx, other, func(context.Context) error { return nil }); !errors.Is(err, pool.ErrCapacity) {
				return errors.New("worker slot not enforced")
			}
			return nil
		})
	}()
	select {
	case <-cleaning:
	case err := <-returned:
		close(release)
		t.Fatal("Run returned before cleanup", err)
	case <-ctx.Done():
		close(release)
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-returned:
		close(release)
		t.Fatal("Run returned during cleanup", err)
	case <-time.After(100 * time.Millisecond):
		close(release)
	}
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	if err := <-completed; !errors.Is(err, context.Canceled) {
		t.Fatalf("active work survived drain: %v", err)
	}
	if err := worker.Do(ctx, q, func(context.Context) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale handle admitted a job: %v", err)
	}
	retained(t, c, 4)
}

func TestCancellationBeforeDispatchAndAfterCompletion(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	second, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	h.lookup = func(seq int64) error {
		switch seq {
		case 1:
			cancelFirst()
		case 6:
			cancelSecond()
		}
		return nil
	}
	err := live.Run(ctx, c, h, func(ctx context.Context, r *live.Runtime) error {
		if err := r.Do(first, q, func(context.Context) error { return errors.New("started cancelled work") }); !errors.Is(err, context.Canceled) {
			return errors.New("pre-dispatch cancellation ignored")
		}
		// As the ledger commits the final stop, the task has already completed.
		// A late cancellation must not invite a duplicate retry.
		return r.Do(second, q, func(context.Context) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	events := retained(t, c, 6)
	if events[0].Kind != usage.WorkloadStart || events[1].Kind != usage.WorkloadStop || events[3].Kind != usage.SessionStart {
		t.Fatal(events)
	}
}

func TestSameWorkspaceCannotBeUsedAcrossActivePlacements(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(ctx context.Context) error {
			other := q
			other.PlacementID = "different"
			if err := r.Do(ctx, other, func(context.Context) error { return nil }); !errors.Is(err, pool.ErrCapacity) {
				return errors.New("workspace reservation not enforced")
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	retained(t, c, 4)
}

func TestShutdownPreservesFailedStop(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fault := errors.New("archive unavailable during cleanup")
	h.lookup = func(seq int64) error {
		if seq == 3 {
			return fault
		}
		return nil
	}
	err := live.Run(ctx, c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { cancel(); return nil })
	})
	if !errors.Is(err, fault) {
		t.Fatalf("cancellation concealed failed persistence: %v", err)
	}
}
func TestRestartKeepsBootRealm(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	if err := live.Run(t.Context(), c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(context.Context) error { return nil })
	}); err != nil {
		t.Fatal(err)
	}
	c.Realm = "other"
	if err := live.Run(t.Context(), c, h, func(context.Context, *live.Runtime) error { return nil }); !errors.Is(err, pool.ErrConflict) {
		t.Fatalf("reused boot under different realm: %v", err)
	}
}
func TestLeaseExpiryCancelsUntilWorkReturns(t *testing.T) {
	t.Parallel()
	c, h, q := setupRuntime(t)
	h.lease.ExpiresAt = time.Now().Add(time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	err := live.Run(ctx, c, h, func(ctx context.Context, r *live.Runtime) error {
		return r.Do(ctx, q, func(job context.Context) error {
			<-job.Done()
			return nil
		})
	})
	if !errors.Is(err, pool.ErrStale) {
		t.Fatalf("expiry: %v", err)
	}
	events := retained(t, c, 4)
	if events[2].UnixMS < h.lease.ExpiresAt.UnixMilli()-1 {
		t.Fatal("session stopped before expiry")
	}
}
