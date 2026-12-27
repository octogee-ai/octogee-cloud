package openshellproducer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// PlacementHistory is supplied only by the trusted runtime. Resolve the
// original placement at the confirmed ordinal, even for a late cleanup.
// Never resolve against the current owner of a mutable workspace name.
type PlacementHistory interface {
	Placement(context.Context, string, uint64, int64) (pool.Placement, error)
}

// Owner implements LifecycleOwner for one private Linux worker boot.
// A trusted backend confirms one ordered change at a time. The adapter may
// read and replay the committed prefix concurrently. Never copy an Owner.
type Owner struct {
	mu            sync.Mutex
	cfg           LifecycleConfig
	history       PlacementHistory
	watch         func(context.Context, *Owner) error
	root          *os.Root
	lock, events  *os.File
	notify        chan struct{}
	err           error
	head          ownerHead
	withdrawal    atomic.Pointer[withdrawalStamp]
	dispatchDirty bool // accepted dispatch awaiting the next atomic checkpoint
	index         []recordIndex
	issued        map[int64]Confirmation
	correction    *stopCorrection
	state         activityState
}

// Direct observations sample before taking the admission mutex. Bind the
// generation to its ordinal so it cannot carry over to a later withdrawal.
type withdrawalStamp struct {
	ordinal    int64
	generation uint64
}

func (o *Owner) syncWithdrawal(h ownerHead) {
	if h.Withdrawal == 0 {
		o.withdrawal.Store(nil)
		return
	}
	o.withdrawal.Store(&withdrawalStamp{h.Count + int64(len(h.Pending)) + 1, h.Withdrawal})
}

var _ LifecycleOwner = (*Owner)(nil)

// RunOwner couples one trusted runtime callback stream to one source.
// watch is called only after the receipt and pending journal agree with
// committed evidence. It owns admissions, must honor cancellation and
// must return upon failure. Neither a gateway nor a client calls watch.
func RunOwner(ctx context.Context, c LifecycleConfig, dir string, history PlacementHistory, watch func(context.Context, *Owner) error) (result error) {
	if history == nil || watch == nil {
		return errInvalid
	}
	o, err := OpenOwner(ctx, c, dir, history)
	if err != nil {
		return err
	}
	defer func() {
		if err := o.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}()
	o.watch = watch
	return RunLifecycle(ctx, c, o)
}

func (o *Owner) checkPrefix(cfg LifecycleConfig, tail int64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil || cfg != o.cfg || o.head.Count < tail {
		return errStorage
	}
	return nil
}

// OpenOwner binds an exclusive log to the actual boot. Use a directory
// distinct from the source and meter journals. A nil history selects same-boot
// recovery only. The retained log cannot accept callbacks in this mode.
func OpenOwner(ctx context.Context, c LifecycleConfig, dir string, history PlacementHistory) (*Owner, error) {
	uid := uint32(os.Geteuid())
	boot, err := bootID()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.Enabled || !ValidPeerUID(uid) || err != nil || boot != c.BootID || !workerIDPattern.MatchString(c.WorkerID) {
		return nil, errInvalid
	}
	if !filepath.IsAbs(dir) || dir != filepath.Clean(dir) || dir == c.JournalDir || dir == filepath.Dir(c.Socket) || checkParent(dir, uid) != nil {
		return nil, errInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errStorage
	}
	lock, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, errStorage
	}
	st, err := lock.Stat()
	if err != nil || st.Mode().Perm() != 0700 || st.Sys().(*syscall.Stat_t).Uid != uid || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		root.Close()
		return nil, errStorage
	}
	o := &Owner{cfg: c, history: history, root: root, lock: lock, notify: make(chan struct{})}
	if err := o.recover(ctx); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

func (o *Owner) stop(err error) error {
	if o.err == nil {
		o.err = err
		close(o.notify)
	}
	return o.err
}

func (o *Owner) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.root == nil {
		return nil
	}
	var err error
	if o.dispatchDirty && o.err == nil {
		err = o.publish(o.head)
	}
	o.stop(errStorage)
	if o.events != nil {
		err = errors.Join(err, o.events.Close())
	}
	err = errors.Join(err, o.root.Close(), o.lock.Close())
	o.root = nil
	return err
}

// Witness timestamps a confirmed backend transition for direct Confirm.
// The backend must retain the stamp until Confirm succeeds and reuse it
// on retries. Use WitnessForStage instead when the owner retains evidence.
func (o *Owner) Witness(a Confirmation) (Confirmation, error) {
	return o.witness(a, false)
}

// WitnessForStage timestamps a transition for Stage or StageDispatch.
// Confirm cannot consume it until staging succeeds. ErrFull returns no
// stamp until earlier confirmations advance the bounded staging window.
func (o *Owner) WitnessForStage(a Confirmation) (Confirmation, error) {
	return o.witness(a, true)
}

func (o *Owner) witness(a Confirmation, stage bool) (Confirmation, error) {
	a.Withdrawal = 0
	if w := o.withdrawal.Load(); w != nil && w.ordinal == a.Sequence {
		a.Withdrawal = w.generation
	}
	elapsed, offset, err := clockReader(linuxClock).sample()
	if err != nil {
		return Confirmation{}, err
	}
	return o.witnessAt(a, stage, elapsed, offset)
}

func (o *Owner) witnessAt(a Confirmation, stage bool, elapsed, offset int64) (Confirmation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return Confirmation{}, o.err
	}
	if o.head.intent || o.history == nil || a.BootID != o.cfg.BootID || a.WorkerID != o.cfg.WorkerID || a.Sequence <= o.head.Count+int64(len(o.head.Pending)) || a.Sequence > maxRecords || a.UnixMS != 0 || a.MonotonicMS != 0 || !activity(a.Kind) {
		return Confirmation{}, errInvalid
	}
	if stage || a.Sequence != o.head.Count+int64(len(o.head.Pending))+1 {
		a.Withdrawal = 0
	} else if a.Withdrawal != o.head.Withdrawal {
		return Confirmation{}, errInvalid
	}
	correcting := o.correction != nil && o.correction.rejected.Sequence == a.Sequence
	if correcting {
		if !stage || !validStageIDs(a) || !o.canCorrectStop(a) {
			return Confirmation{}, errInvalid
		}
		elapsed = o.correction.rejected.MonotonicMS
	}
	if stage {
		if _, outstanding := o.issued[a.Sequence]; outstanding {
			// A captured time is single-use. A second witness must not
			// overwrite an observation still waiting to be staged.
			return Confirmation{}, errInvalid
		}
		// Never issue a stamp that cannot follow the retained tail.
		// The caller must serialize capture with dispatch acceptance.
		// Moving a real stop forward would overstate running time.
		tail := o.state.elapsed
		if n := len(o.head.Pending); n != 0 {
			tail = o.head.Pending[n-1].MonotonicMS
		}
		if elapsed < tail {
			return Confirmation{}, errInvalid
		}
		if !validStageIDs(a) {
			return Confirmation{}, errInvalid
		}
		// Every staged stamp must fit the bounded issuance map, even
		// when earlier observations are awaiting placement lookups.
		if a.Sequence > o.head.Count+maxPending {
			return Confirmation{}, ErrFull
		}
	}
	// More transitions may be acknowledged while the first placement
	// lookup is outstanding. Pin one offset at the first observation,
	// before any commit. Only Confirm advances the durable sequence.
	if o.state.offset == 0 {
		// A later ordinal may be witnessed on a restarted process before
		// the backend retries Confirm(1). Do not expose the first stamp
		// until its exact offset is durable across that restart.
		next := o.head
		next.Offset = offset
		if err := o.publish(next); err != nil {
			return Confirmation{}, o.stop(err)
		}
		o.head = next
		o.state.offset = offset
	} else if !matchesClock(o.state.offset, offset) {
		return Confirmation{}, ErrClockOffset
	}
	a.MonotonicMS, a.UnixMS = elapsed, o.state.offset+elapsed
	a.StageID = ""
	a.RequiresStage = stage
	if stage {
		a.StageID = rand.Text()
		if o.issued == nil {
			o.issued = make(map[int64]Confirmation)
		}
		o.issued[a.Sequence] = a
		if correcting {
			o.correction = nil
		}
	}
	return a, nil
}

// Issuance reserves an ordinal for staging. Only an exact pending head
// can confirm it. Keep the direct path for independently retained facts,
// never for a provisional stamp or a withdrawn reservation.
func (o *Owner) accepts(a Confirmation) bool {
	if len(o.head.Pending) == 0 {
		_, reserved := o.issued[a.Sequence]
		correcting := o.correction != nil && o.correction.rejected.Sequence == a.Sequence
		return !reserved && !correcting && !a.RequiresStage && a.StageID == "" && a.Withdrawal == o.head.Withdrawal
	}
	return o.head.Pending[0] == a && (!o.head.intent || len(o.head.Pending) > 1)
}

// Confirm commits an ordered authoritative callback and its independent
// placement snapshot together. No gateway, user, CLI or socket supplies it.
func (o *Owner) Confirm(ctx context.Context, a Confirmation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.history == nil || a.Sequence <= 0 || a.WorkerID != o.cfg.WorkerID || a.BootID != o.cfg.BootID || a.Epoch == 0 || !activity(a.Kind) || !bootIDPattern.MatchString(a.PlacementID) {
		return errInvalid
	}
	o.mu.Lock()
	if o.err != nil || a.Sequence != o.head.Count+1 {
		defer o.mu.Unlock()
		return o.replay(a)
	}
	if !o.accepts(a) {
		o.mu.Unlock()
		return errInvalid
	}
	o.mu.Unlock()

	p, err := o.history.Placement(ctx, a.PlacementID, a.Epoch, a.Sequence)
	if err != nil {
		return err
	}
	// Store only the authoritative fields needed for attribution.
	p = pool.Placement{
		PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, WorkspaceID: p.WorkspaceID,
		Epoch: p.Epoch, TenantID: p.TenantID, BuilderID: p.BuilderID, Phase: p.Phase,
		ConfirmedAt: p.ConfirmedAt.UTC(), ExpiresAt: p.ExpiresAt.UTC(), FencedAt: p.FencedAt.UTC(),
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.err != nil || a.Sequence != o.head.Count+1 {
		return o.replay(a)
	}
	elapsed, offset, err := clockReader(linuxClock).sample()
	if err != nil {
		return err
	}
	if a.MonotonicMS > elapsed || !matchesClock(offset, a.UnixMS-a.MonotonicMS) {
		return ErrClockOffset
	}
	return o.append(ownerRecord{a, p})
}

func (o *Owner) replay(a Confirmation) error {
	if o.err != nil {
		return o.err
	}
	if a.Sequence > o.head.Count {
		return errInvalid
	}
	r, err := o.read(a.Sequence)
	if err != nil {
		return o.stop(err)
	}
	if r.Change != a {
		return errInvalid
	}
	return nil
}

// Confirmation waits only for the next ordinal. A gap is never live tail.
func (o *Owner) Confirmation(ctx context.Context, boot string, seq int64) (Confirmation, error) {
	for {
		o.mu.Lock()
		if err := ctx.Err(); err != nil {
			o.mu.Unlock()
			return Confirmation{}, err
		}
		if o.err != nil {
			err := o.err
			o.mu.Unlock()
			return Confirmation{}, err
		}
		if boot != o.cfg.BootID || seq < 1 || seq > o.head.Count+1 {
			o.mu.Unlock()
			return Confirmation{}, errInvalid
		}
		if seq <= o.head.Count {
			defer o.mu.Unlock()
			row, err := o.read(seq)
			if err != nil {
				return Confirmation{}, o.stop(err)
			}
			return row.Change, nil
		}
		notify := o.notify
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return Confirmation{}, ctx.Err()
		case <-notify:
		}
	}
}

func (o *Owner) Placement(ctx context.Context, id string, epoch uint64, seq int64) (pool.Placement, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return pool.Placement{}, err
	}
	if o.err != nil {
		return pool.Placement{}, o.err
	}
	if seq < 1 || seq > o.head.Count {
		return pool.Placement{}, errInvalid
	}
	r, err := o.read(seq)
	if err != nil {
		return pool.Placement{}, o.stop(err)
	}
	if r.Binding.PlacementID != id || r.Binding.Epoch != epoch {
		return pool.Placement{}, errInvalid
	}
	return r.Binding, nil
}

// OwnerStatus counts evidence, not time. AvailableStarts reserves one
// matching stop for every live activity. The runtime serializes admission
// against this budget, including its own not-yet-confirmed transitions.
type OwnerStatus struct {
	Confirmed, RunningWorkloads, OpenSessions, AvailableStarts int64
}

func (o *Owner) status() OwnerStatus {
	s := OwnerStatus{Confirmed: o.head.Count, RunningWorkloads: int64(len(o.state.workloads)), OpenSessions: int64(len(o.state.sessions))}
	s.AvailableStarts = (maxRecords - s.Confirmed - s.RunningWorkloads - s.OpenSessions) / 2
	return s
}

// Status is an instantaneous snapshot and never grants permission to start.
func (o *Owner) Status() (OwnerStatus, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return OwnerStatus{}, o.err
	}
	return o.status(), nil
}

type ownerKey = [sha256.Size]byte
type leaseState struct {
	binding  ownerKey
	endpoint ownerKey
	fenced   bool
}
type activeWork struct {
	attempt  ownerKey
	sessions int
}
type activeSession struct{ work, attempt ownerKey }

type activityState struct {
	elapsed, offset int64
	placements      map[ownerKey]leaseState
	attempts        map[ownerKey]struct{}
	workloads       map[ownerKey]activeWork
	sessions        map[ownerKey]activeSession
}

// All IDs here have already passed the visible ASCII wire contract.
func identity(parts ...string) ownerKey {
	h := sha256.New()
	for _, v := range parts {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return ownerKey(h.Sum(nil))
}

func isOpening(kind string) bool { return kind == usage.WorkloadStart || kind == usage.SessionStart }

// Apply only fully validated transitions. A session belongs to a running
// workload. Pause is a confirmed stop. Resume must use a new attempt.
func (s *activityState) apply(c LifecycleConfig, r ownerRecord, seq int64) error {
	a, p := r.Change, r.Binding
	if _, err := c.boundEvent(a, p, seq); err != nil {
		return err
	}
	if !bootIDPattern.MatchString(a.Realm) || !bootIDPattern.MatchString(a.WorkspaceID) || a.MonotonicMS < s.elapsed || s.offset != 0 && a.UnixMS-a.MonotonicMS != s.offset {
		return errInvalid
	}
	if s.placements == nil {
		s.placements = make(map[ownerKey]leaseState)
		s.attempts = make(map[ownerKey]struct{})
		s.workloads = make(map[ownerKey]activeWork)
		s.sessions = make(map[ownerKey]activeSession)
	}
	placement := identity(p.PlacementID)
	b := identity(p.TenantID, p.BuilderID, p.WorkerID, p.Realm, p.WorkspaceID, p.ConfirmedAt.UTC().Format(time.RFC3339Nano), fmt.Sprint(p.Epoch))
	prior, known := s.placements[placement]
	fenced := p.Phase != "active" || !p.FencedAt.IsZero()
	if known && (prior.binding != b || prior.fenced && !fenced) {
		return errInvalid
	}
	isStart := isOpening(a.Kind)
	if isStart && fenced {
		return errInvalid
	}
	if err := s.transition(a); err != nil {
		return err
	}
	s.placements[placement] = leaseState{binding: b, endpoint: stageEndpoint(a), fenced: fenced}
	s.elapsed, s.offset = a.MonotonicMS, a.UnixMS-a.MonotonicMS
	return nil
}

func activityKeys(a Confirmation) (work, session, attempt ownerKey) {
	activity := "workload"
	if a.SessionID != "" {
		activity = "session"
	}
	return identity(a.PlacementID, a.WorkloadID), identity(a.PlacementID, a.SessionID), identity(a.PlacementID, activity, a.AttemptID)
}

func (s *activityState) transition(a Confirmation) error {
	isStart := isOpening(a.Kind)
	work, session, attempt := activityKeys(a)
	if _, seen := s.attempts[attempt]; isStart && seen {
		return errInvalid
	}
	w, running := s.workloads[work]
	switch a.Kind {
	case usage.WorkloadStart:
		if running {
			return errInvalid
		}
		s.workloads[work] = activeWork{attempt: attempt}
	case usage.WorkloadStop:
		if !running || w.attempt != attempt || w.sessions != 0 {
			return errInvalid
		}
		delete(s.workloads, work)
	case usage.SessionStart:
		if _, active := s.sessions[session]; !running || active {
			return errInvalid
		}
		s.sessions[session] = activeSession{work, attempt}
		w.sessions++
		s.workloads[work] = w
	case usage.SessionStop:
		saved, active := s.sessions[session]
		if !running || !active || saved != (activeSession{work, attempt}) {
			return errInvalid
		}
		delete(s.sessions, session)
		w.sessions--
		s.workloads[work] = w
	default:
		return errInvalid
	}
	if isStart {
		s.attempts[attempt] = struct{}{}
	}
	return nil
}
