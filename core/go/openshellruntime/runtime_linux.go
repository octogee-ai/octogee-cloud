// Package openshellruntime meters fixed, trusted in-process work on one Linux
// worker. It has no command protocol. Never pass user code, a shell or a
// gateway-controlled function to this package. Work must cooperate with
// cancellation, join its children before returning and retain no handles.
package openshellruntime

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"sync"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// History belongs to the trusted controller. Admit reads the current lease,
// CheckWorkspace authorizes the exact live placement and provider grant in
// one guarded check. The controller must serialize grant removal with this
// decision and reject a competing fence. A cached inventory probe cannot
// satisfy this contract. Placement resolves historical attribution.
// Methods must be safe for concurrent use and respect cancellation.
type History interface {
	producer.PlacementHistory
	Admit(context.Context, string, uint64) (pool.Placement, error)
	CheckWorkspace(context.Context, pool.Placement) error
}

type Config struct {
	Lifecycle     producer.LifecycleConfig
	EvidenceDir   string
	Realm         string
	MaxConcurrent int
}

// Request pins the assignment expected by the trusted caller. Attribution
// comes exclusively from the independent controller. A new Do on resume
// always generates fresh attempt identities.
type Request struct {
	PlacementID, WorkspaceID, TenantID, BuilderID string
	Epoch                                         uint64
	WorkloadID, SessionID                         string
}

// Submit is a synchronous, bounded call into one fixed operation. The
// trusted dispatcher can supply assignment identities only. It cannot
// select code or inject placement history, clocks or usage events.
type Submit func(context.Context, Request) error

// Serve binds a worker once to the controller's PlacementAuthority method
// and a trusted operation compiled into the host. The dispatcher must join
// its submissions and return on cancellation. Never export Submit over RPC.
func Serve[A History](ctx context.Context, cfg Config, bind func(string, string) (A, error),
	operation func(context.Context, Request) error, dispatch func(context.Context, Submit) error) error {
	if bind == nil || operation == nil || dispatch == nil || !cfg.Lifecycle.Enabled {
		return pool.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	authority, err := bind(cfg.Lifecycle.WorkerID, cfg.Realm)
	if err != nil {
		return err
	}
	return Run(ctx, cfg, authority, func(ctx context.Context, r *Runtime) error {
		return dispatch(ctx, func(job context.Context, q Request) error {
			return r.Do(job, q, func(leased context.Context) error { return operation(leased, q) })
		})
	})
}

var (
	visible      = regexp.MustCompile(`^[!-~]{1,256}$`)
	placementID  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
	drained      = errors.New("OpenShell worker drained")
	leaseExpired = errors.Join(pool.ErrStale, context.DeadlineExceeded)
	interrupted  = errors.New("OpenShell trusted callback interrupted")
)

// Runtime is valid only during Run's serve callback. Copies share admission,
// capacity and sequence state.
type Runtime struct{ state *worker }
type slot struct {
	workspace string
	cancel    context.CancelCauseFunc
}
type worker struct {
	fault   error
	cfg     Config
	history *witnessHistory
	owner   *producer.Owner
	ctx     context.Context
	cancel  context.CancelCauseFunc

	mu        sync.Mutex
	clock     sync.Mutex
	tail      chan struct{}
	active    map[string]slot
	remaining int64
	jobs      sync.WaitGroup
	sequence  int64
	records   chan record
}

// Run starts the private owner, resumes delivery of committed evidence and
// serves jobs until shutdown. A crash with outstanding attempts requires
// independent reconciliation. Restart never guesses their completion times.
func Run(ctx context.Context, cfg Config, history History, serve func(context.Context, *Runtime) error) error {
	if history == nil || serve == nil || !pool.ValidWorkerID(cfg.Lifecycle.WorkerID) || !pool.ValidWorkerID(cfg.Realm) || cfg.MaxConcurrent < 1 || cfg.MaxConcurrent > 32 {
		return pool.ErrInvalid
	}
	bindings := &witnessHistory{History: history}
	var watcherFailure error
	err := producer.RunOwner(ctx, cfg.Lifecycle, cfg.EvidenceDir, bindings, func(ctx context.Context, o *producer.Owner) error {
		s, err := o.Status()
		if err != nil {
			return err
		}
		pending, err := o.Staged()
		if err != nil {
			return err
		}
		if len(pending) != 0 || s.OpenSessions != 0 || s.RunningWorkloads != 0 {
			return pool.ErrConflict
		}
		if s.Confirmed > 0 {
			last, err := o.Confirmation(ctx, cfg.Lifecycle.BootID, s.Confirmed)
			if err != nil {
				return err
			}
			if last.Realm != cfg.Realm {
				return pool.ErrConflict
			}
		}
		run, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		w := &worker{
			cfg: cfg, history: bindings, owner: o, ctx: run, cancel: cancel,
			active: make(map[string]slot), remaining: s.AvailableStarts,
			sequence: s.Confirmed, records: make(chan record, 3*cfg.MaxConcurrent),
		}
		bindings.revoke = w.revoke
		flushed := make(chan error, 1)
		go func() { flushed <- w.persist() }()
		err = invoke(func() error { return serve(run, &Runtime{state: w}) })
		// Fence registration before waiting. Even on shutdown the owner stays
		// open until every running callback has actually returned.
		w.mu.Lock()
		err = combine(err, context.Cause(run))
		cancel(nil)
		w.mu.Unlock()
		w.jobs.Wait()
		close(w.records)
		watcherFailure = combine(err, <-flushed)
		if watcherFailure != nil {
			return watcherFailure
		}
		if err == nil {
			return drained
		}
		return err
	})
	// Cancellation can win the watcher race. Preserve both a failed stop
	// and any independent checkpoint or descriptor failure from Close.
	if err == drained {
		return nil
	}
	return combine(err, watcherFailure)
}

// Preserve the original error when possible. Cancellation, callback,
// confirmation and shutdown can each supply an independent cause.
func combine(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil || errors.Is(first, second) {
		return first
	}
	if errors.Is(second, first) {
		return second
	}
	return errors.Join(first, second)
}

// invoke isolates panic and runtime.Goexit. Return only after the callback's
// own cleanup has run, never on expiry or cancellation alone.
func invoke(f func() error) error {
	done := make(chan error, 1)
	go func() {
		err := interrupted
		defer func() { _ = recover(); done <- err }()
		err = f()
	}()
	return <-done
}

func (w *worker) acquire(q Request, cancel context.CancelCauseFunc) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return context.Cause(w.ctx)
	}
	if _, busy := w.active[q.PlacementID]; busy || len(w.active) >= w.cfg.MaxConcurrent {
		return pool.ErrCapacity
	}
	for _, s := range w.active {
		if s.workspace == q.WorkspaceID {
			return pool.ErrCapacity
		}
	}
	if w.remaining < 2 {
		return producer.ErrFull
	}
	w.remaining -= 2
	w.active[q.PlacementID] = slot{q.WorkspaceID, cancel}
	w.jobs.Add(1)
	return nil
}

// A slot remains occupied until its last confirmation. Use its own
// cancellation function so a fence never cancels a peer or a later job.
func (w *worker) revoke(id string) {
	w.mu.Lock()
	cancel := w.active[id].cancel
	w.mu.Unlock()
	if cancel != nil {
		cancel(pool.ErrStale)
	}
}

func (w *worker) release(id string, unused int64) {
	w.mu.Lock()
	w.remaining += unused
	// The final stop has recorded the fence in the owner, or this
	// worker has failed closed. Never carry a cache across slots.
	w.history.fences.Delete(id)
	delete(w.active, id)
	w.mu.Unlock()
	w.jobs.Done()
}

// On Linux, time.Time comparisons between two monotonic readings exclude
// suspend. Round(0) retains the absolute cutoff without the monotonic reading.
// Require both clocks so neither suspend nor a wall rollback extends a job.
func deadlinePassed(deadline time.Time) bool {
	now := time.Now()
	return !now.Before(deadline) || !now.Before(deadline.Round(0))
}

// A caller's deadline can precede the controller lease. Timer delivery
// may lag the clock, including on a child inheriting an earlier deadline.
func contextFailure(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return combine(err, ctx.Err())
	}
	if until, ok := ctx.Deadline(); ok && deadlinePassed(until) {
		return context.DeadlineExceeded
	}
	return nil
}

// A custom caller may notify derived contexts asynchronously. Retain
// the original context through all child probes and ordered writer waits.
type submissionKey struct{}
type submission struct {
	caller   context.Context
	deadline time.Time
}

func (w *worker) cancellation(ctx context.Context) error {
	err := combine(contextFailure(ctx), contextFailure(w.ctx))
	if job, ok := ctx.Value(submissionKey{}).(submission); ok {
		err = combine(err, contextFailure(job.caller))
		if !job.deadline.IsZero() && deadlinePassed(job.deadline) {
			err = combine(err, leaseExpired)
		}
	}
	return err
}

func (w *worker) checkWorkspace(ctx context.Context, p pool.Placement) error {
	if err := w.cancellation(ctx); err != nil {
		return err
	}
	return combine(w.history.CheckWorkspace(ctx, p), w.cancellation(ctx))
}

func (w *worker) admit(ctx context.Context, q Request) (pool.Placement, error) {
	if err := w.cancellation(ctx); err != nil {
		return pool.Placement{}, err
	}
	if _, revoked := w.history.fences.Load(q.PlacementID); revoked {
		return pool.Placement{}, pool.ErrStale
	}
	p, err := w.history.Admit(ctx, q.PlacementID, q.Epoch)
	if err = combine(err, w.cancellation(ctx)); err != nil {
		return pool.Placement{}, err
	}
	now := time.Now()
	_, revoked := w.history.fences.Load(q.PlacementID)
	if revoked || p.TenantID != q.TenantID || p.BuilderID != q.BuilderID || p.PlacementID != q.PlacementID || p.Epoch != q.Epoch ||
		p.WorkspaceID != q.WorkspaceID || p.Realm != w.cfg.Realm || p.WorkerID != w.cfg.Lifecycle.WorkerID ||
		p.Phase != "active" || !p.FencedAt.IsZero() || p.ConfirmedAt.IsZero() || p.ConfirmedAt.After(now) || p.ExpiresAt.UnixMilli() <= now.UnixMilli() {
		return pool.Placement{}, pool.ErrStale
	}
	return p, nil
}

// A caller can report a deadline before delivering cancellation. Keep
// its Done channel, cause and values, but always arm our own timer
// at the earlier cutoff, even when the caller would supply the deadline.
type timerParent struct{ context.Context }

func (timerParent) Deadline() (time.Time, bool) { return time.Time{}, false }

func boundedProbe(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return boundedDeadline(parent, time.Now().Add(limit), context.DeadlineExceeded)
}

func boundedDeadline(parent context.Context, cutoff time.Time, cause error) (context.Context, context.CancelFunc) {
	if d, ok := parent.Deadline(); ok && d.Before(cutoff) {
		cutoff, cause = d, context.DeadlineExceeded
	}
	return context.WithDeadlineCause(timerParent{parent}, cutoff, cause)
}

// Do reserves one placement slot for a single bounded job. It returns only
// after work and its deferred cleanup have exited and evidence has settled.
// Callers must not automatically retry a failed job as new work.
func (r *Runtime) Do(ctx context.Context, q Request, work func(context.Context) error) error {
	// Tenant, Builder and worker IDs share the pool identifier grammar.
	if r == nil || r.state == nil || work == nil || int64(q.Epoch) <= 0 || !placementID.MatchString(q.PlacementID) ||
		!pool.ValidWorkerID(q.BuilderID) || !pool.ValidWorkerID(q.TenantID) {
		return pool.ErrInvalid
	}
	for _, v := range []string{q.WorkspaceID, q.SessionID, q.WorkloadID} {
		if !visible.MatchString(v) {
			return pool.ErrInvalid
		}
	}
	if err := contextFailure(ctx); err != nil {
		return err
	}
	w := r.state
	child, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if err := w.acquire(q, cancel); err != nil {
		return err
	}
	unused := int64(2)
	defer func() { w.release(q.PlacementID, unused) }()
	detach := context.AfterFunc(w.ctx, func() { cancel(context.Cause(w.ctx)) })
	defer detach()
	// Include preflight in the same monotonic slot budget as execution.
	anchor := time.Now()
	preflight := context.WithValue(child, submissionKey{}, submission{caller: ctx})
	first, done := boundedProbe(preflight, 3*time.Second)
	initial, err := w.admit(first, q)
	done()
	if err != nil {
		return err
	}
	// Anchor the original controller cutoff once, including preflight.
	// Add preserves both the absolute cutoff and a monotonic budget.
	// Later reads may observe renewals but cannot move either limit.
	deadline := anchor.Add(min(pool.LeaseDuration, initial.ExpiresAt.Sub(anchor), initial.ExpiresAt.Round(0).Sub(anchor)))
	job := context.WithValue(child, submissionKey{}, submission{caller: ctx, deadline: deadline})
	// This timer also covers the wait for workload confirmation before
	// the periodic monitor starts. Completion still checks the lease
	// independently if cleanup outlasts an earlier caller cutoff.
	leased, expire := boundedDeadline(job, deadline, leaseExpired)
	defer expire()
	provider, finish := boundedProbe(leased, 3*time.Second)
	err = w.checkWorkspace(provider, initial)
	var p pool.Placement
	if err == nil {
		p, err = w.admit(provider, q)
	}
	finish()
	if err != nil {
		return err
	}
	if !sameBinding(initial, p) || p.ExpiresAt.Round(0).Before(initial.ExpiresAt) {
		return pool.ErrStale
	}
	base := producer.Confirmation{WorkerID: p.WorkerID, BootID: w.cfg.Lifecycle.BootID, PlacementID: p.PlacementID, Epoch: p.Epoch, Realm: p.Realm, WorkspaceID: p.WorkspaceID, WorkloadID: q.WorkloadID, AttemptID: rand.Text()}
	// Revalidate after all waits for the ordered writer and local sync.
	validate := func() error {
		probe, end := boundedProbe(leased, 10*time.Second)
		defer end()
		fresh, err := w.admit(probe, q)
		if err != nil {
			return err
		}
		if !sameBinding(fresh, p) || fresh.ExpiresAt.Round(0).Before(deadline) {
			return pool.ErrStale
		}
		// The lease can stay active after a grant is withdrawn during
		// a writer wait. Reject before recording any running time.
		return w.checkWorkspace(probe, fresh)
	}
	started, err := w.observe(leased, p, base, usage.WorkloadStart, validate)
	if err != nil {
		return err
	}
	unused--
	// A canceled job cannot dispatch a session. Record its end now,
	// before waiting for history, but retain the slot until both
	// observations have settled.
	ack := started
	select {
	case err = <-started:
		ack = nil
	case <-leased.Done():
	case <-ctx.Done():
	case <-w.ctx.Done():
	}
	err = combine(err, w.cancellation(leased))
	if err != nil {
		stopped, stopErr := w.observe(leased, p, base, usage.WorkloadStop, nil)
		if ack != nil {
			err = combine(err, <-ack)
		}
		if stopped != nil {
			stopErr = combine(stopErr, <-stopped)
		}
		return combine(err, stopErr)
	}
	var stopped <-chan error
	var leaseErr, workerErr, callerErr, stopErr error
	var expired bool
	err = invoke(func() error {
		session := base
		session.AttemptID = rand.Text()
		session.SessionID = q.SessionID
		final := func() error {
			probe, end := boundedProbe(leased, 10*time.Second)
			defer end()
			return w.verifyWorkspace(probe, q, initial, deadline)
		}
		if _, err := w.observe(leased, p, session, usage.SessionStart, final); err != nil {
			return err
		}
		unused--
		probe, stop := context.WithCancel(leased)
		checked := make(chan struct{})
		go func() { defer close(checked); w.watchLease(probe, cancel, q, initial, deadline) }()
		defer func() {
			// Snapshot completion even on panic or Goexit. A timer can
			// fire late, and cancellation during persistence must not
			// retroactively change the outcome of completed work.
			expired = deadlinePassed(deadline)
			// The child only retains the first cancellation cause.
			callerErr = contextFailure(ctx)
			leaseErr, workerErr = contextFailure(leased), contextFailure(w.ctx)
			stop()
			stopped, stopErr = w.write(leased, p, session, usage.SessionStop, nil, &base)
			// The monitor may still be unwinding a canceled provider
			// call. Join it outside the writer, before releasing the slot.
			<-checked
		}()
		return w.execute(leased, deadline, work)
	})
	err = combine(combine(combine(err, leaseErr), workerErr), callerErr)
	if expired {
		err = combine(err, leaseExpired)
	}
	if stopped == nil && stopErr == nil {
		stopped, stopErr = w.observe(leased, p, base, usage.WorkloadStop, nil)
	}
	if stopErr != nil {
		return combine(err, stopErr)
	}
	return combine(err, <-stopped)
}

// The worker can fail while an accepted dispatch installs its cleanup
// handlers. Its cancellation propagates asynchronously to caller contexts.
func (w *worker) execute(leased context.Context, deadline time.Time, work func(context.Context) error) error {
	err := w.cancellation(leased)
	if deadlinePassed(deadline) {
		return combine(err, leaseExpired)
	}
	if err != nil {
		return err
	}
	return work(leased)
}

// Re-read the assignment after the provider probe. The grant can be
// withdrawn during that read, so both dispatch and monitoring must end
// with the controller's guarded check on the fresh placement.
func (w *worker) verifyWorkspace(ctx context.Context, q Request, p pool.Placement, deadline time.Time) error {
	for range 2 {
		if deadlinePassed(deadline) || deadlinePassed(p.ExpiresAt) {
			return leaseExpired
		}
		fresh, err := w.admit(ctx, q)
		if err != nil {
			return err
		}
		if !sameBinding(p, fresh) || fresh.ExpiresAt.Round(0).Before(deadline) {
			return pool.ErrStale
		}
		if err := w.checkWorkspace(ctx, fresh); err != nil {
			return err
		}
		if deadlinePassed(deadline) || deadlinePassed(p.ExpiresAt) {
			return leaseExpired
		}
	}
	return nil
}

func (w *worker) watchLease(ctx context.Context, cancel context.CancelCauseFunc, q Request, p pool.Placement, deadline time.Time) {
	// A provider probe can be in flight when Linux resumes. Check wall
	// expiry independently, and join the probe before returning the slot.
	probes, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.watchProvider(probes, cancel, q, p, deadline)
	}()
	defer func() { stop(); <-done }()

	local := time.NewTicker(250 * time.Millisecond)
	defer local.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-local.C:
			if deadlinePassed(deadline) || deadlinePassed(p.ExpiresAt) {
				cancel(leaseExpired)
				return
			}
			if err := w.cancellation(ctx); err != nil {
				cancel(err)
				return
			}
		}
	}
}

func (w *worker) watchProvider(ctx context.Context, cancel context.CancelCauseFunc, q Request, p pool.Placement, deadline time.Time) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe, end := boundedProbe(ctx, 3*time.Second)
			err := w.verifyWorkspace(probe, q, p, deadline)
			end()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				cancel(err)
				return
			}
		}
	}
}
