package loops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

func (s *fakeReaperStore) DatabaseTime(context.Context) (int64, error) {
	if s.dbNow != nil {
		return s.dbNow(), nil
	}
	return 1798220005000, nil
}

type fakeReaperStore struct {
	dbNow                  func() int64
	dueQueryTime           int64
	mu                     sync.Mutex
	candidates             []SleepCandidate
	roots                  map[string]*platformstate.GatewayRoot
	getRootFn              func(gatewayID string) (*platformstate.GatewayRoot, error)
	getSleepStateFn        func(gatewayID string) (*platformstate.GatewaySleepState, error)
	liveStates             map[string]*platformstate.GatewaySleepState
	expired                []platformstate.GatewaySleepState
	dueWakes               []platformstate.GatewaySleepState
	authoritativeNextWake  *int64
	onScheduleRead         func()
	listCandidatesCalls    int
	beginPrepCalls         int
	commitSleepingCalls    int
	commitSleepingErr      error
	lastCommitNextWake     *int64
	lastCommitSnapRef      string
	lastCommitPosts        map[string]string
	abortPrepCalls         int
	claimPrepCalls         int
	claimPrepFenceMismatch bool
	claimPrepNowMs         []int64
	lastClaimOwner         string
	claimWakingCalls       int
	claimWakingFn          func(gatewayID string, expectedEpoch int64) (int64, error)
	claimOwnedCleanupCalls int
	claimOwnedCleanupFn    func(gatewayID string, expectedEpoch int64, expectedOwner, cleanupOwner string) (int64, error)
	claimRecoveryCalls     int
	claimRecoveryFn        func(gatewayID, expectedState string, expectedEpoch int64) (int64, error)
	claimCleanupCalls      int
	claimCleanupFn         func(gatewayID string, expectedSleepingEpoch int64, owner string) (int64, string, error)
	bindCleanupCalls       int
	bindCleanupFn          func(gatewayID string, expectedEpoch int64, reason, deploymentUID string) (int64, error)
	commitAwakeAttempts    int
	warmCommitNames        []string
	warmCommitUIDs         []string
	commitAwakeCalls       int
	commitAwakeErr         error
	lastCommitAwakeEpoch   int64
	lastCommitAwakeOrigin  string
	abortWakeCalls         int
	abortWakeFn            func(ctx context.Context, gatewayID string, expectedEpoch int64, wakeMode string) error
	lastAbortWakeEpoch     int64
	lastAbortWakeMode      string
	abortPrepFenceMismatch bool
}

func (s *fakeReaperStore) ListIdleSleepCandidates(_ context.Context, _, _ int64) ([]SleepCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCandidatesCalls++
	return append([]SleepCandidate(nil), s.candidates...), nil
}

func (s *fakeReaperStore) GetGatewayRoot(_ context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	s.mu.Lock()
	fn := s.getRootFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID)
	}
	defer s.mu.Unlock()
	if s.roots != nil {
		return s.roots[gatewayID], nil
	}
	return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}, nil
}

func (s *fakeReaperStore) ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason, origin string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error {
	state, err := s.GetSleepState(ctx, gatewayID)
	if err != nil {
		return err
	}
	root, err := s.GetGatewayRoot(ctx, gatewayID)
	if err != nil {
		return err
	}
	through, _ := s.DatabaseTime(ctx)
	if err := resume(root, state, through); err != nil {
		return err
	}
	return s.AbortSleepPrep(ctx, gatewayID, epoch, time.Now().UnixMilli(), reason)
}

func (s *fakeReaperStore) GetSleepState(_ context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	fn := s.getSleepStateFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		if st, ok := s.liveStates[gatewayID]; ok && st != nil {
			cp := *st
			return &cp, nil
		}
		return nil, nil
	}
	return nil, nil
}

func (s *fakeReaperStore) ResolveNextScheduledWakeAt(_ context.Context, _, _ string, _ int64) (*int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onScheduleRead != nil {
		s.onScheduleRead()
	}
	if s.authoritativeNextWake == nil {
		return nil, nil
	}
	v := *s.authoritativeNextWake
	return &v, nil
}

func (s *fakeReaperStore) BeginSleepPrep(_ context.Context, _ string, _ string, _, _ int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beginPrepCalls++
	return int64(10 + s.beginPrepCalls), nil
}

func (s *fakeReaperStore) CommitSleeping(_ context.Context, _ string, _ int64, snapRef, _ string, _ int64, nextWakeAt *int64, lastSeenPosts map[string]string, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitSleepingCalls++
	s.lastCommitSnapRef = snapRef
	s.lastCommitNextWake = nextWakeAt
	s.lastCommitPosts = lastSeenPosts
	return s.commitSleepingErr
}

func (s *fakeReaperStore) AbortSleepPrep(_ context.Context, gatewayID string, _, _ int64, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.abortPrepFenceMismatch {
		return &platformstate.FenceMismatchError{Record: platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID}}
	}
	s.abortPrepCalls++
	return nil
}

func sleepFenceErr(gatewayID, expected string, st *platformstate.GatewaySleepState) error {
	actual := ""
	if st != nil {
		actual = st.SleepState
	}
	return &platformstate.FenceMismatchError{
		Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
		Fence:    "sleepState",
		Expected: expected,
		Actual:   actual,
	}
}

func (s *fakeReaperStore) liveMatch(id, wantState string, wantEp int64) (*platformstate.GatewaySleepState, error) {
	if s.liveStates == nil {
		return nil, nil
	}
	st := s.liveStates[id]
	if st == nil || st.SleepState != wantState || st.SleepEpoch != wantEp {
		return nil, sleepFenceErr(id, wantState, st)
	}
	return st, nil
}

func (s *fakeReaperStore) GuardWarmDiscard(ctx context.Context, id string, epoch int64, name, uid, ref string, remove func(context.Context) error) error {
	if _, err := s.liveMatch(id, stWaking, epoch); err != nil {
		return err
	}
	return remove(ctx)
}

func (s *fakeReaperStore) GuardWarmFreeze(context.Context, string, int64, string, string, string, func(context.Context) error) error {
	return errors.New("unexpected paused warm freeze")
}

func (s *fakeReaperStore) CommitRecoveredWarmHome(context.Context, platformstate.GatewaySleepState, string) error {
	return errors.New("unexpected warm home commit")
}

func (s *fakeReaperStore) RecoverWarmPreparation(context.Context, platformstate.GatewaySleepState, int64, int64, string, string) error {
	return errors.New("unexpected warm preparation recovery")
}

func (s *fakeReaperStore) ClaimExpiredSleepPrep(_ context.Context, id string, ep int64, owner string, nowMs, dl int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimPrepCalls++
	s.claimPrepNowMs = append(s.claimPrepNowMs, nowMs)
	if s.claimPrepFenceMismatch {
		return 0, sleepFenceErr(id, stPrep, &sleepRow{SleepState: stSleeping})
	}
	st, err := s.liveMatch(id, stPrep, ep)
	if err != nil {
		return 0, err
	}
	if st != nil {
		st.SleepState, st.SleepEpoch, st.WakeMode = stWaking, ep+1, wmBoot
		o, d := owner, dl
		st.TransitionOwner, st.TransitionDeadlineAt = &o, &d
	}
	return ep + 1, nil
}

func (s *fakeReaperStore) ClaimExpiredWaking(ctx context.Context, id string, ep int64, owner string, nowMs, dl int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.claimWakingCalls++
	s.lastClaimOwner = owner
	if fn := s.claimWakingFn; fn != nil {
		s.mu.Unlock()
		return fn(id, ep)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, stWaking, ep)
	if err != nil {
		return 0, err
	}
	if st != nil {
		if st.TransitionDeadlineAt != nil && *st.TransitionDeadlineAt > nowMs {
			return 0, sleepFenceErr(id, stWaking, st)
		}
		st.SleepEpoch++
		o, d := owner, dl
		st.TransitionOwner, st.TransitionDeadlineAt = &o, &d
		return st.SleepEpoch, nil
	}
	return ep + 1, nil
}

func (s *fakeReaperStore) ClaimOwnedCleanup(ctx context.Context, id string, ep int64, wantOwner, cleanupOwner string, _, dl int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.claimOwnedCleanupCalls++
	if fn := s.claimOwnedCleanupFn; fn != nil {
		s.mu.Unlock()
		return fn(id, ep, wantOwner, cleanupOwner)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, stWaking, ep)
	if err != nil {
		return 0, err
	}
	if st != nil {
		cur := ""
		if st.TransitionOwner != nil {
			cur = *st.TransitionOwner
		}
		if cur != wantOwner || isCleanupScaleDownOwner(st.TransitionOwner) {
			return 0, sleepFenceErr(id, stWaking, st)
		}
		st.SleepEpoch++
		o, d := cleanupOwner, dl
		st.TransitionOwner, st.TransitionDeadlineAt = &o, &d
		return st.SleepEpoch, nil
	}
	return ep + 1, nil
}

func (s *fakeReaperStore) ClaimRecoveryWake(_ context.Context, id, wantState string, ep int64, owner string, _, _ int64) (int64, error) {
	s.mu.Lock()
	s.claimRecoveryCalls++
	if fn := s.claimRecoveryFn; fn != nil {
		s.mu.Unlock()
		return fn(id, wantState, ep)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, wantState, ep)
	if err != nil {
		return 0, err
	}
	if st != nil {
		if isCleanupScaleDownOwner(st.TransitionOwner) {
			return 0, sleepFenceErr(id, wantState, st)
		}
		st.SleepState = stWaking
		st.SleepEpoch++
		if st.WakeMode != wmUpgrade {
			st.WakeMode = wmBoot
		}
		o := owner
		st.TransitionOwner = &o
		return st.SleepEpoch, nil
	}
	return ep + 1, nil
}

func (s *fakeReaperStore) ClaimSleepingCleanup(ctx context.Context, id string, ep int64, owner string, _, _ int64) (int64, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	s.mu.Lock()
	s.claimCleanupCalls++
	if fn := s.claimCleanupFn; fn != nil {
		s.mu.Unlock()
		return fn(id, ep, owner)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, stSleeping, ep)
	if err != nil {
		return 0, "", err
	}
	if st != nil {
		st.SleepState = stWaking
		st.SleepEpoch++
		if st.WakeMode == "" {
			st.WakeMode = wmBoot
		}
		o := owner
		st.TransitionOwner = &o
		return st.SleepEpoch, st.WakeMode, nil
	}
	return ep + 1, wmBoot, nil
}

func (s *fakeReaperStore) BindCleanupOwner(ctx context.Context, id string, ep int64, reason, uid string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.bindCleanupCalls++
	if fn := s.bindCleanupFn; fn != nil {
		s.mu.Unlock()
		return fn(id, ep, reason, uid)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, stWaking, ep)
	if err != nil {
		return 0, err
	}
	if st != nil {
		unbound, bound := platformstate.FormatCleanupOwner(reason, ""), platformstate.FormatCleanupOwner(reason, uid)
		cur := ""
		if st.TransitionOwner != nil {
			cur = *st.TransitionOwner
		}
		if cur != unbound && cur != bound {
			return 0, sleepFenceErr(id, stWaking, st)
		}
		st.SleepEpoch++
		o := bound
		st.TransitionOwner = &o
		return st.SleepEpoch, nil
	}
	return ep + 1, nil
}

func (s *fakeReaperStore) CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error {
	s.mu.Lock()
	s.warmCommitNames = append(s.warmCommitNames, name)
	s.warmCommitUIDs = append(s.warmCommitUIDs, uid)
	s.mu.Unlock()
	return s.CommitAwake(ctx, id, epoch, origin, time.Now().UnixMilli())
}

func (s *fakeReaperStore) CommitAwake(ctx context.Context, id string, ep int64, origin string, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitAwakeAttempts++
	if s.commitAwakeErr != nil {
		return s.commitAwakeErr
	}
	st, err := s.liveMatch(id, stWaking, ep)
	if err != nil {
		return err
	}
	if st != nil {
		st.SleepState, st.TransitionOwner = stAwake, nil
		o := origin
		st.ActiveEndpointOrigin = &o
	}
	s.commitAwakeCalls++
	s.lastCommitAwakeEpoch, s.lastCommitAwakeOrigin = ep, origin
	return nil
}

func (s *fakeReaperStore) AbortWake(ctx context.Context, id string, ep, _ int64, mode, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if fn := s.abortWakeFn; fn != nil {
		s.mu.Unlock()
		return fn(ctx, id, ep, mode)
	}
	defer s.mu.Unlock()
	st, err := s.liveMatch(id, stWaking, ep)
	if err != nil {
		return err
	}
	if st != nil {
		st.SleepState, st.TransitionOwner = stSleeping, nil
		if st.WakeMode != wmUpgrade {
			st.WakeMode = mode
		}
		mode = st.WakeMode
	}
	s.abortWakeCalls++
	s.lastAbortWakeEpoch, s.lastAbortWakeMode = ep, mode
	return nil
}

func (s *fakeReaperStore) ListExpiredTransitions(_ context.Context, _ int64, _ int) ([]platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]platformstate.GatewaySleepState(nil), s.expired...), nil
}

func (s *fakeReaperStore) ListDueScheduledWakes(_ context.Context, at int64, _ int) ([]platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dueQueryTime = at
	return append([]platformstate.GatewaySleepState(nil), s.dueWakes...), nil
}

type mockDriver struct {
	name          string
	freezeCalls   int
	freezeErr     error
	restoreCalls  int
	restoreErr    error
	restoreFn     func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error)
	deleteCalls   int
	snapRefToSend sleepdriver.SnapshotRef
}

type retainedHomeDriver struct {
	*mockDriver
	exists bool
}

func (d *retainedHomeDriver) HasWarmHome(context.Context, string, string) (bool, error) {
	return d.exists, nil
}

func (d *mockDriver) Name() string { return d.name }
func (d *mockDriver) Freeze(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	d.freezeCalls++
	if d.freezeErr != nil {
		return sleepdriver.SnapshotRef{}, d.freezeErr
	}
	ref := d.snapRefToSend
	if ref.ID == "" {
		ref.ID = "snap-" + target.GatewayID
	}
	ref.Driver = d.name
	ref.Release = target.Release
	return ref, nil
}
func (d *mockDriver) Restore(ctx context.Context, target sleepdriver.GatewaySleepTarget, _ sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
	d.restoreCalls++
	if d.restoreFn != nil {
		return d.restoreFn(ctx, target)
	}
	if d.restoreErr != nil {
		return sleepdriver.WakeResult{}, d.restoreErr
	}
	return sleepdriver.WakeResult{Origin: "http://10.4.2.88:3001", PodName: "restored-" + target.GatewayID}, nil
}
func (d *mockDriver) DeleteSnapshot(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) error {
	d.deleteCalls++
	return nil
}

type mockSupervisor struct {
	mu            sync.Mutex
	forceFlags    []bool
	prepareFn     func(req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error)
	postWakeCalls int
	postWakeFn    func(ctx context.Context, origin string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error)
}

func (m *mockSupervisor) PrepareSleep(_ context.Context, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
	m.mu.Lock()
	m.forceFlags = append(m.forceFlags, req.Force)
	fn := m.prepareFn
	m.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: req.Epoch}, nil
}

func (m *mockSupervisor) PostWake(ctx context.Context, origin string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
	m.mu.Lock()
	m.postWakeCalls++
	fn := m.postWakeFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, origin, req)
	}
	return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
}

func makeIdleCandidate(gwID, ownerUID string, lastActivityAt int64) SleepCandidate {
	rel := 2
	return SleepCandidate{
		Root: platformstate.GatewayRoot{
			GatewayID:      gwID,
			GatewayClass:   "isolated",
			DesiredStatus:  "running",
			OwnerUID:       &ownerUID,
			DesiredRelease: rel,
			LiveRelease:    &rel,
		},
		SleepState: platformstate.GatewaySleepState{
			GatewayID:      gwID,
			SleepState:     platformstate.SleepStateAwake,
			SleepDriver:    "gke-pod-snapshot",
			LastActivityAt: lastActivityAt,
		},
		Owner: &platformstate.PlatformUserRecord{
			UID:     ownerUID,
			Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: gwID},
		},
		Release: &platformstate.GatewayRelease{
			GatewayID:   gwID,
			Release:     rel,
			PayloadHash: "hash-v2",
		},
	}
}

func TestIdleSleepNoopDriverDoesNothing(t *testing.T) {
	store := &fakeReaperStore{
		candidates: []SleepCandidate{makeIdleCandidate("gw-1", "u-1", 1000)},
	}
	reaper := NewSleepReaper(SleepReaperDeps{
		Store:  store,
		Driver: sleepdriver.NewNoopDriver(),
		Now:    func() time.Time { return time.UnixMilli(2_000_000) },
	})
	res, err := reaper.RunIdleSleepTick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Evaluated != 0 || store.listCandidatesCalls != 0 || store.beginPrepCalls != 0 {
		t.Fatalf("noop driver should not scan or freeze: res=%+v listCalls=%d", res, store.listCandidatesCalls)
	}
}

func TestIdleSleepDeadlinePassesDuringScheduleLookup(t *testing.T) {
	now := int64(2_000_000)
	due := now + 500
	store := &fakeReaperStore{candidates: []SleepCandidate{makeIdleCandidate("iso", "builder", now-1_000_000)}, authoritativeNextWake: &due, dbNow: func() int64 { return now }, onScheduleRead: func() { now = due + 1 }}
	r := NewSleepReaper(SleepReaperDeps{Store: store, Driver: &mockDriver{name: "gke-pod-snapshot"}, Now: func() time.Time { return time.UnixMilli(now) }})
	if result, err := r.RunIdleSleepTick(t.Context()); err != nil || result.Deferred != 1 || store.beginPrepCalls != 0 {
		t.Fatalf("lease granted despite overdue work: %+v %v", result, err)
	}
}

func TestIdleSleepUsesAuthoritativePGScheduleNotUntrustedContainerTimestamp(t *testing.T) {
	const now = int64(2_000_000)
	untrustedContainerWake := now + 500 // Malicious UID 1000 trying to cause a wake storm!
	authoritativePGWake := now + 3_600_000

	store := &fakeReaperStore{
		candidates:            []SleepCandidate{makeIdleCandidate("gw-1", "u-1", now-1_000_000)},
		authoritativeNextWake: &authoritativePGWake,
	}
	drv := &mockDriver{name: "gke-pod-snapshot"}
	sup := &mockSupervisor{
		prepareFn: func(req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
			return sleepdriver.PrepareSleepResponse{
				Ready:                 true,
				Epoch:                 req.Epoch,
				LastSeenPostByChannel: map[string]string{"ch_1": "post_99"},
				NextScheduledWakeAt:   &untrustedContainerWake,
				WALCheckpointed:       true,
				DatabaseSuspended:     true,
				MattermostSuspended:   true,
			}, nil
		},
	}
	reaper := NewSleepReaper(SleepReaperDeps{
		Store: store,
		Driver: &pausingFreezeDriver{mockDriver: drv, onFreeze: func(ctx context.Context, target sleepTgt) (sleepdriver.SnapshotRef, error) {
			// An owner adds an automation during the freeze.
			store.authoritativeNextWake = &authoritativePGWake
			return drv.Freeze(ctx, target)
		}},
		Supervisor: sup,
		Now:        func() time.Time { return time.UnixMilli(now) },
	})

	due := now
	store.authoritativeNextWake = &due
	deferred, err := reaper.RunIdleSleepTick(t.Context())
	if err != nil || deferred.Deferred != 1 || drv.freezeCalls != 0 {
		t.Fatalf("froze a gateway with work due now: %+v, %v", deferred, err)
	}
	store.authoritativeNextWake = nil
	res, err := reaper.RunIdleSleepTick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Slept != 1 || drv.freezeCalls != 1 || store.commitSleepingCalls != 1 {
		t.Fatalf("unexpected sleep result: res=%+v freeze=%d commit=%d", res, drv.freezeCalls, store.commitSleepingCalls)
	}
	if store.lastCommitNextWake == nil || *store.lastCommitNextWake != authoritativePGWake {
		t.Fatalf("next_scheduled_wake_at = %v, want authoritative PG value %d (must ignore untrusted %d)",
			store.lastCommitNextWake, authoritativePGWake, untrustedContainerWake)
	}
	if store.lastCommitPosts["ch_1"] != "post_99" {
		t.Fatalf("lastSeenPosts = %v, want ch_1=post_99", store.lastCommitPosts)
	}
}

func TestIdleSleepCapsConsecutiveBusyDeferralsAndSerializesCompetingOps(t *testing.T) {
	const now = int64(2_000_000)
	busyCand := makeIdleCandidate("gw-busy", "u-busy", now-1_000_000)
	competingCand := makeIdleCandidate("gw-op", "u-op", now-1_000_000)
	competingCand.HasCompetingOps = true

	store := &fakeReaperStore{
		candidates: []SleepCandidate{busyCand, competingCand},
	}
	drv := &mockDriver{name: "gke-pod-snapshot"}
	sup := &mockSupervisor{
		prepareFn: func(req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
			if !req.Force {
				return sleepdriver.PrepareSleepResponse{}, &sleepdriver.PrepareSleepBusyError{
					Reason: "busy",
					Active: []string{"terminal_pty"},
					Detail: "rogue pty",
				}
			}
			return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: req.Epoch}, nil
		},
	}
	reaper := NewSleepReaper(SleepReaperDeps{
		Store:                       store,
		Driver:                      drv,
		Supervisor:                  sup,
		MaxConsecutiveBusyDeferrals: 2,
		Now:                         func() time.Time { return time.UnixMilli(now) },
	})

	// Ticks 1 and 2: deferred with force=false; competingCand skipped every time.
	for i := 0; i < 2; i++ {
		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if res.Deferred != 1 || res.Skipped != 1 || res.Slept != 0 {
			t.Fatalf("tick %d: got %+v, want Deferred=1 Skipped=1 Slept=0", i+1, res)
		}
	}
	// Tick 3: cap reached -> force=true succeeds and freezes gw-busy!
	res, err := reaper.RunIdleSleepTick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Slept != 1 || res.Skipped != 1 || drv.freezeCalls != 1 {
		t.Fatalf("tick 3: got %+v freeze=%d, want Slept=1 Skipped=1 freeze=1", res, drv.freezeCalls)
	}
	if len(sup.forceFlags) != 3 || sup.forceFlags[0] || sup.forceFlags[1] || !sup.forceFlags[2] {
		t.Fatalf("force flags = %v, want [false false true]", sup.forceFlags)
	}
}

func TestExpiredTransitionReaperRecoversStuckPrepAndWaking(t *testing.T) {
	k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-wake-snap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-wake-snap", "uid": "dep-uid-snap", "resourceVersion": "rv-snap-1"},
				"spec":     map[string]any{"replicas": 0},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-wake-upgrade":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-wake-upgrade", "uid": "dep-uid-upg", "resourceVersion": "rv-upg-1"},
				"spec":     map[string]any{"replicas": 0},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	store := &fakeReaperStore{
		expired: []platformstate.GatewaySleepState{
			{GatewayID: "gw-prep", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 5},
			{GatewayID: "gw-wake-snap", SleepState: platformstate.SleepStateWaking, SleepEpoch: 9, WakeMode: platformstate.WakeModeSnapshot},
			{GatewayID: "gw-wake-upgrade", SleepState: platformstate.SleepStateWaking, SleepEpoch: 11, WakeMode: platformstate.WakeModeColdUpgrade},
		},
	}
	reaper := NewSleepReaper(SleepReaperDeps{
		Store:      store,
		KubeClient: newFakeReaperKubeClient(t, k8sHandler, "prod"),
		Namespace:  "prod",
		Now:        func() time.Time { return time.UnixMilli(5_000_000) },
	})
	res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 3 || res.ReapedPrep != 1 || res.ReapedWake != 2 {
		t.Fatalf("reap result = %+v, want Scanned=3 ReapedPrep=1 ReapedWake=2", res)
	}
	if store.abortPrepCalls != 1 || store.abortWakeCalls != 2 || store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade {
		t.Fatalf("store calls: prep=%d wake=%d lastMode=%q", store.abortPrepCalls, store.abortWakeCalls, store.lastAbortWakeMode)
	}
}

func TestDueScheduledWakesBoundedConcurrencyAndJitter(t *testing.T) {
	due := make([]platformstate.GatewaySleepState, 8)
	for i := range due {
		due[i] = platformstate.GatewaySleepState{
			GatewayID:  "gw-due-" + string(rune('a'+i)),
			SleepState: platformstate.SleepStateSleeping,
		}
	}
	store := &fakeReaperStore{dueWakes: due}

	var active atomic.Int32
	var maxSeen atomic.Int32
	var jitterCalls atomic.Int32
	reaper := NewSleepReaper(SleepReaperDeps{
		Store:                       store,
		MaxConcurrentScheduledWakes: 2,
		MaxScheduledWakeJitter:      5 * time.Millisecond,
		JitterFn: func(_ string, _ time.Duration) time.Duration {
			jitterCalls.Add(1)
			return time.Millisecond
		},
		WakeGateway: func(_ context.Context, gwID, reason string) error {
			if reason != "schedule" {
				return errors.New("wrong reason: " + reason)
			}
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			return nil
		},
	})

	res, err := reaper.RunDueScheduledWakesTick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if dbNow, _ := store.DatabaseTime(t.Context()); store.dueQueryTime != dbNow {
		t.Fatalf("poll used %d, want the database clock %d", store.dueQueryTime, dbNow)
	}
	if res.Due != 8 || res.Succeeded != 8 || res.Failed != 0 {
		t.Fatalf("scheduled wake result = %+v, want Due=8 Succeeded=8", res)
	}
	if maxSeen.Load() > 2 {
		t.Fatalf("max concurrent wakes = %d, exceeded semaphore bound 2", maxSeen.Load())
	}
	if jitterCalls.Load() != 8 {
		t.Fatalf("jitter calls = %d, want 8", jitterCalls.Load())
	}
}

func TestSleepReaperPrunesStaleDeferralsAndAbortsPrepOnCommitFailure(t *testing.T) {
	nowMs := int64(1_798_220_000_000)
	cand := makeIdleCandidate("gw-leak-1", "u1", nowMs-20*60_000)
	store := &fakeReaperStore{candidates: []SleepCandidate{cand}}
	drv := &mockDriver{name: "gke-pod-snapshot"}
	sup := &mockSupervisor{
		prepareFn: func(_ sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
			return sleepdriver.PrepareSleepResponse{}, &sleepdriver.PrepareSleepBusyError{Reason: "busy", Active: []string{"edge_ws"}}
		},
	}

	reaper := NewSleepReaper(SleepReaperDeps{
		Store:      store,
		Driver:     drv,
		Supervisor: sup,
		Now:        func() time.Time { return time.UnixMilli(nowMs) },
	})

	// 1. Busy deferral records an entry for gw-leak-1.
	res, err := reaper.RunIdleSleepTick(context.Background())
	if err != nil || res.Deferred != 1 {
		t.Fatalf("deferred tick = (%+v, %v), want Deferred=1", res, err)
	}
	reaper.mu.Lock()
	deferralCount := len(reaper.deferrals)
	reaper.mu.Unlock()
	if deferralCount != 1 {
		t.Fatalf("deferrals len = %d, want 1", deferralCount)
	}

	// 2. When gw-leak-1 leaves idle candidates (active or retired), deferrals map is pruned.
	store.candidates = nil
	if _, err := reaper.RunIdleSleepTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	reaper.mu.Lock()
	deferralCount = len(reaper.deferrals)
	reaper.mu.Unlock()
	if deferralCount != 0 {
		t.Fatalf("expected stale deferral pruned, got %d entries", deferralCount)
	}

	// 3. Non-fence CommitSleeping failure preserves snapshot and sleeping_prep
	// so the gateway is never marked awake while the Deployment is at 0 replicas.
	store.candidates = []SleepCandidate{cand}
	store.commitSleepingErr = errors.New("transient pg write error")
	store.abortPrepCalls = 0
	sup.prepareFn = nil
	res, err = reaper.RunIdleSleepTick(context.Background())
	if err != nil || res.Failed != 1 {
		t.Fatalf("commit-fail tick = (%+v, %v), want Failed=1", res, err)
	}
	if drv.deleteCalls != 0 {
		t.Fatalf("deleteCalls = %d, want 0 (must preserve snapshot after Freeze scaled deployment to 0)", drv.deleteCalls)
	}
	if store.abortPrepCalls != 0 {
		t.Fatalf("abortPrepCalls = %d, want 0 (must leave row in sleeping_prep until recovery restores deployment)", store.abortPrepCalls)
	}

	// 4. Expired sleeping_prep reaper fences via ClaimExpiredSleepPrep BEFORE
	// calling driver.Restore: if CommitSleeping already won after ListExpiredTransitions,
	// driver.Restore must NOT be called on the committed sleeping gateway.
	store.expired = []platformstate.GatewaySleepState{
		{GatewayID: "gw-leak-1", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 11},
	}
	store.claimPrepFenceMismatch = true
	reapRes, err := reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.FenceRaces != 1 || reapRes.ReapedPrep != 0 || drv.restoreCalls != 0 {
		t.Fatalf("concurrent-commit reap = (%+v, %v) restore=%d, want FenceRaces=1 ReapedPrep=0 restore=0",
			reapRes, err, drv.restoreCalls)
	}

	// 5. When ClaimExpiredSleepPrep wins and Restore fails with a deterministic
	// Kubernetes API 4xx rejection (proving no scale-up occurred), reaper reverts
	// waking -> sleeping (cold_boot) via AbortWake immediately. An ambiguous error
	// instead leaves the row in waking for subsequent reconciliation.
	store.claimPrepFenceMismatch = false
	drv.restoreErr = errors.New("kube api unavailable")
	reapRes, err = reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.ReapedPrep != 0 || store.commitAwakeCalls != 0 || store.abortWakeCalls != 0 || drv.restoreCalls != 1 {
		t.Fatalf("ambiguous-restore reap = (%+v, %v) commitAwake=%d abortWake=%d restore=%d, want ReapedPrep=0 commitAwake=0 abortWake=0 restore=1",
			reapRes, err, store.commitAwakeCalls, store.abortWakeCalls, drv.restoreCalls)
	}
	drv.restoreErr = &kube.APIError{StatusCode: http.StatusForbidden, Path: "/apis/apps/v1/namespaces/default/deployments/octogee-gateway-gw-leak-1", Body: "forbidden"}
	reapRes, err = reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.ReapedPrep != 0 || store.commitAwakeCalls != 0 || store.abortWakeCalls != 1 || drv.restoreCalls != 2 {
		t.Fatalf("deterministic-reject-restore reap = (%+v, %v) commitAwake=%d abortWake=%d restore=%d, want ReapedPrep=0 commitAwake=0 abortWake=1 restore=2",
			reapRes, err, store.commitAwakeCalls, store.abortWakeCalls, drv.restoreCalls)
	}

	// 6. When ClaimExpiredSleepPrep and Restore both succeed, reaper runs PostWake
	// before CommitAwake so a quiesced still-running pod resumes Mattermost/DB/cron.
	drv.restoreErr = nil
	var postWakeSawBeforeCommit bool
	sup.postWakeFn = func(_ context.Context, origin string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		store.mu.Lock()
		postWakeSawBeforeCommit = store.commitAwakeCalls == 0
		store.mu.Unlock()
		if origin != "http://10.4.2.88:3001" || req.Epoch != 12 {
			return sleepdriver.PostWakeResponse{}, errors.New("unexpected post-wake args")
		}
		return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
	}
	reapRes, err = reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.ReapedPrep != 1 || store.commitAwakeCalls != 1 || !postWakeSawBeforeCommit ||
		sup.postWakeCalls != 1 || store.lastCommitAwakeEpoch != 12 || store.lastCommitAwakeOrigin != "http://10.4.2.88:3001" || drv.restoreCalls != 3 {
		t.Fatalf("successful-restore reap = (%+v, %v) commitAwake=%d postWake=%d beforeCommit=%v epoch=%d origin=%q restore=%d",
			reapRes, err, store.commitAwakeCalls, sup.postWakeCalls, postWakeSawBeforeCommit, store.lastCommitAwakeEpoch, store.lastCommitAwakeOrigin, drv.restoreCalls)
	}

	// 7. PostWake failure after successful Restore leaves the row in waking
	// (never calling AbortWake back to sleeping while a live pod is running).
	sup.postWakeFn = func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		return sleepdriver.PostWakeResponse{}, errors.New("supervisor post-wake failed")
	}
	reapRes, err = reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.ReapedPrep != 0 || store.commitAwakeCalls != 1 || store.abortWakeCalls != 1 {
		t.Fatalf("post-wake-fail reap = (%+v, %v) commitAwake=%d abortWake=%d, want ReapedPrep=0 commitAwake=1 abortWake=1 (leave in waking)",
			reapRes, err, store.commitAwakeCalls, store.abortWakeCalls)
	}

	// 8. Expired sleeping_prep for a stopped/retiring gateway aborts prep without calling driver.Restore.
	stoppedStore := &fakeReaperStore{
		roots: map[string]*platformstate.GatewayRoot{
			"gw-stopped": {GatewayID: "gw-stopped", DesiredStatus: "stopped"},
		},
		expired: []platformstate.GatewaySleepState{
			{GatewayID: "gw-stopped", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 4},
		},
	}
	stoppedDrv := &mockDriver{name: "gke-pod-snapshot"}
	stoppedReaper := NewSleepReaper(SleepReaperDeps{
		Store:  stoppedStore,
		Driver: stoppedDrv,
		Now:    func() time.Time { return time.UnixMilli(nowMs) },
	})
	stoppedRes, err := stoppedReaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || stoppedRes.ReapedPrep != 1 || stoppedStore.abortPrepCalls != 1 || stoppedDrv.restoreCalls != 0 || stoppedStore.claimPrepCalls != 0 {
		t.Fatalf("stopped-gateway reap = (%+v, %v) abortPrep=%d restore=%d claim=%d, want ReapedPrep=1 abortPrep=1 restore=0 claim=0",
			stoppedRes, err, stoppedStore.abortPrepCalls, stoppedDrv.restoreCalls, stoppedStore.claimPrepCalls)
	}

	// 9. Gateway lock contention skips expired sleeping_prep without claiming or restoring,
	// and a stalled Restore on row 1 hits its bounded sub-context timeout without blocking row 2.
	var clockMs atomic.Int64
	clockMs.Store(2_000_000)
	lockedStore := &fakeReaperStore{
		expired: []platformstate.GatewaySleepState{
			{GatewayID: "gw-locked", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 1},
			{GatewayID: "gw-stalled", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 2},
			{GatewayID: "gw-healthy", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 3},
		},
	}
	boundedDrv := &mockDriver{
		name: "gke-pod-snapshot",
		restoreFn: func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
			if target.GatewayID == "gw-stalled" {
				<-ctx.Done()
				clockMs.Add(500)
				return sleepdriver.WakeResult{}, ctx.Err()
			}
			return sleepdriver.WakeResult{Origin: "http://10.4.2.99:3001", PodName: "restored-" + target.GatewayID}, nil
		},
	}
	boundedReaper := NewSleepReaper(SleepReaperDeps{
		Store:       lockedStore,
		Driver:      boundedDrv,
		Supervisor:  &mockSupervisor{},
		PrepLeaseMs: 80, // recoveryBudget = 40ms
		Now:         func() time.Time { return time.UnixMilli(clockMs.Load()) },
		TryLockGateway: func(gatewayID string) func() {
			if gatewayID == "gw-locked" {
				return nil
			}
			return func() {}
		},
	})
	boundedRes, err := boundedReaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil {
		t.Fatalf("bounded reap err = %v", err)
	}
	// Stalled Restore timeout on gw-stalled must NOT call AbortWake (scale-to-1
	// may already have committed), while gw-healthy still completes recovery.
	if boundedRes.ReapedPrep != 1 || lockedStore.claimPrepCalls != 2 || lockedStore.abortWakeCalls != 0 || lockedStore.commitAwakeCalls != 1 {
		t.Fatalf("bounded reap = %+v claims=%d abortWake=%d commitAwake=%d, want ReapedPrep=1 claims=2 abortWake=0 commitAwake=1",
			boundedRes, lockedStore.claimPrepCalls, lockedStore.abortWakeCalls, lockedStore.commitAwakeCalls)
	}
	if len(lockedStore.claimPrepNowMs) != 2 || lockedStore.claimPrepNowMs[1] <= lockedStore.claimPrepNowMs[0] {
		t.Fatalf("expected fresh per-row timestamps on claims, got %v", lockedStore.claimPrepNowMs)
	}
}

const (
	stAwake    = platformstate.SleepStateAwake
	stWaking   = platformstate.SleepStateWaking
	stSleeping = platformstate.SleepStateSleeping
	stPrep     = platformstate.SleepStateSleepingPrep
	wmBoot     = platformstate.WakeModeColdBoot
	wmUpgrade  = platformstate.WakeModeColdUpgrade
	wmSnap     = platformstate.WakeModeSnapshot
)

type (
	sleepRow = platformstate.GatewaySleepState
	wakeRes  = sleepdriver.WakeResult
	sleepTgt = sleepdriver.GatewaySleepTarget
	pwReq    = sleepdriver.PostWakeRequest
	pwResp   = sleepdriver.PostWakeResponse
)

type pausingFreezeDriver struct {
	*mockDriver
	onFreeze func(context.Context, sleepTgt) (sleepdriver.SnapshotRef, error)
}

func (d *pausingFreezeDriver) Freeze(ctx context.Context, t sleepTgt) (sleepdriver.SnapshotRef, error) {
	return d.onFreeze(ctx, t)
}

type reaperHandlerRT struct{ h http.Handler }

func (h reaperHandlerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func newFakeReaperKubeClient(t *testing.T, h http.Handler, ns string) *kube.Client {
	t.Helper()
	tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", reaperHandlerRT{h: h}, nil)
	if err != nil {
		t.Fatalf("transport: %v", err)
	}
	return kube.NewClient(ns, tr)
}

func readyPodItem(name, uid, ip string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "uid": uid},
		"status":   map[string]any{"phase": "Running", "podIP": ip, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
}

type fakeKubeWorkload struct {
	mu                                     sync.Mutex
	gwID, depUID, depRV                    string
	replicas                               int
	podName, podUID, podIP, podPhase       string
	podReady, checkBound, keepPodAfterZero bool
	customPods                             []any
	getStatus, patchStatus, keepPodFor     int
	getCalls, patchCalls, podListCalls     int
	postPatchPolls                         int
	zeroPodsObserved                       atomic.Bool
	lastPatchUID, lastPatchRV              string
	lastPatchErr                           error
	onDepGet                               func(*fakeKubeWorkload)
	onDepPatch                             func(*fakeKubeWorkload) bool
}

func newWK(gwID string, rep int, ip string) *fakeKubeWorkload {
	return &fakeKubeWorkload{
		gwID: gwID, depUID: "dep-uid-" + gwID, depRV: "rv-" + gwID + "-1", replicas: rep,
		podName: "octogee-gateway-" + gwID + "-pod", podUID: "uid-" + gwID, podIP: ip, podPhase: "Running", podReady: true,
	}
}

func (f *fakeKubeWorkload) setRep(n int) { f.mu.Lock(); f.replicas = n; f.mu.Unlock() }
func (f *fakeKubeWorkload) setGet(c int) { f.mu.Lock(); f.getStatus = c; f.mu.Unlock() }
func (f *fakeKubeWorkload) setDep(uid, rv string, ps int) {
	f.mu.Lock()
	f.depUID, f.depRV, f.patchStatus = uid, rv, ps
	f.mu.Unlock()
}
func (f *fakeKubeWorkload) wakeRes() wakeRes {
	f.mu.Lock()
	defer f.mu.Unlock()
	return wakeRes{Origin: "http://" + f.podIP + ":3001", PodName: f.podName, PodUID: f.podUID}
}
func (f *fakeKubeWorkload) stats() (rep, patches, lists int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replicas, f.patchCalls, f.podListCalls
}

func (f *fakeKubeWorkload) client(t *testing.T) *kube.Client {
	t.Helper()
	depName := "octogee-gateway-" + f.gwID
	depPath := "/apis/apps/v1/namespaces/prod/deployments/" + depName
	rsName := depName + "-rs"
	rsUID := "rs-uid-" + f.gwID
	rsPath := "/apis/apps/v1/namespaces/prod/replicasets/" + rsName
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == depPath:
			f.mu.Lock()
			f.getCalls++
			if f.onDepGet != nil {
				f.onDepGet(f)
			}
			st, uid, rv, rep := f.getStatus, f.depUID, f.depRV, f.replicas
			f.mu.Unlock()
			if st != 0 && st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": depName, "uid": uid, "resourceVersion": rv}, "spec": map[string]any{"replicas": rep}})
		case r.Method == http.MethodGet && r.URL.Path == rsPath:
			f.mu.Lock()
			uid := f.depUID
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{
					"name": rsName,
					"uid":  rsUID,
					"ownerReferences": []any{
						map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": depName, "uid": uid, "controller": true},
					},
				},
			})
		case r.Method == http.MethodPatch && r.URL.Path == depPath:
			var body struct {
				Metadata struct {
					UID             string `json:"uid"`
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
				Spec struct {
					Replicas *int `json:"replicas"`
				} `json:"spec"`
			}
			decErr := json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.patchCalls++
			f.lastPatchUID, f.lastPatchRV = body.Metadata.UID, body.Metadata.ResourceVersion
			if decErr != nil {
				f.lastPatchErr = decErr
			} else if body.Spec.Replicas == nil || *body.Spec.Replicas != 0 {
				f.lastPatchErr = errors.New("expected explicit spec.replicas == 0")
			}
			onPatch := f.onDepPatch
			f.mu.Unlock()
			if onPatch != nil && onPatch(f) {
				_ = json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			f.mu.Lock()
			if f.checkBound && (body.Metadata.UID != f.depUID || body.Metadata.ResourceVersion != f.depRV) {
				f.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
				return
			}
			if f.patchStatus != 0 && f.patchStatus != http.StatusOK {
				st := f.patchStatus
				f.mu.Unlock()
				w.WriteHeader(st)
				return
			}
			f.replicas, f.postPatchPolls = 0, 0
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
			f.mu.Lock()
			f.podListCalls++
			if f.customPods != nil {
				items := f.customPods
				f.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				return
			}
			if f.replicas == 0 && !f.keepPodAfterZero {
				f.postPatchPolls++
				if f.postPatchPolls > f.keepPodFor {
					f.zeroPodsObserved.Store(true)
					f.mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
			}
			ready := "False"
			if f.podReady {
				ready = "True"
			}
			item := map[string]any{
				"metadata": map[string]any{
					"name": f.podName,
					"uid":  f.podUID,
					"ownerReferences": []any{
						map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": rsName, "uid": rsUID, "controller": true},
					},
				},
				"status": map[string]any{"phase": f.podPhase, "podIP": f.podIP, "conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{item}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return newFakeReaperKubeClient(t, h, "prod")
}

func liveRow(id, state string, ep int64, mode, desired string, owner ...string) (*fakeReaperStore, *sleepRow) {
	row := sleepRow{GatewayID: id, SleepState: state, SleepEpoch: ep, WakeMode: mode}
	if len(owner) > 0 && owner[0] != "" {
		o := owner[0]
		row.TransitionOwner = &o
	}
	s := &fakeReaperStore{liveStates: map[string]*sleepRow{id: &row}, expired: []sleepRow{row}}
	if desired != "" {
		s.roots = map[string]*platformstate.GatewayRoot{id: {GatewayID: id, DesiredStatus: desired}}
	}
	return s, &row
}

func staleStore(id, state string, ep int64, mode, actual string, nowMs int64) (*fakeReaperStore, *sleepRow) {
	s, row := liveRow(id, state, ep, mode, "")
	s.candidates = []SleepCandidate{makeIdleCandidate(id, "u-1", nowMs-1_000_000)}
	s.commitSleepingErr = sleepFenceErr(id, stPrep, &sleepRow{SleepState: actual})
	return s, row
}

func setRow(s *fakeReaperStore, row *sleepRow, state string, ep int64, mode string) {
	s.mu.Lock()
	row.SleepState, row.SleepEpoch, row.TransitionOwner = state, ep, nil
	if mode != "" {
		row.WakeMode = mode
	}
	s.mu.Unlock()
}

func restoreDrv(fn func(context.Context, sleepTgt) (wakeRes, error)) *mockDriver {
	return &mockDriver{name: "gke-pod-snapshot", restoreFn: fn}
}

func failSup(msg string) *mockSupervisor {
	return &mockSupervisor{postWakeFn: func(context.Context, string, pwReq) (pwResp, error) { return pwResp{}, errors.New(msg) }}
}

func failOnceSup() *mockSupervisor {
	var n atomic.Int32
	return &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req pwReq) (pwResp, error) {
		if n.Add(1) == 1 {
			return pwResp{}, errors.New("initial failed")
		}
		return pwResp{Ready: true, Epoch: req.Epoch}, nil
	}}
}

func mutableRoot(init string) (func(string) (*platformstate.GatewayRoot, error), func(string), func() string) {
	var mu sync.Mutex
	cur := init
	return func(id string) (*platformstate.GatewayRoot, error) {
			mu.Lock()
			st := cur
			mu.Unlock()
			return &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: st}, nil
		}, func(next string) { mu.Lock(); cur = next; mu.Unlock() },
		func() string { mu.Lock(); defer mu.Unlock(); return cur }
}

func retirableRoot() (func(string) (*platformstate.GatewayRoot, error), func()) {
	var retired atomic.Bool
	return func(id string) (*platformstate.GatewayRoot, error) {
		r := &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: "running"}
		if retired.Load() {
			r.RetirementClaim = map[string]any{"operationId": "op-retire-1"}
		}
		return r, nil
	}, func() { retired.Store(true) }
}

func mkReaper(t *testing.T, s *fakeReaperStore, drv sleepdriver.SandboxSleepDriver, kc *kube.Client, sup sleepdriver.SupervisorLifecycleClient, nowMs *int64, leaseMs ...int64) *SleepReaper {
	t.Helper()
	if drv == nil {
		drv = &mockDriver{name: "gke-pod-snapshot"}
	}
	var k sleepdriver.KubeRESTClient
	if kc != nil {
		k = kc
	}
	deps := SleepReaperDeps{Store: s, Driver: drv, KubeClient: k, Supervisor: sup, Namespace: "prod", PollInterval: 2 * time.Millisecond, Now: func() time.Time { return time.UnixMilli(*nowMs) }}
	if len(leaseMs) > 0 {
		deps.PrepLeaseMs = leaseMs[0]
	}
	return NewSleepReaper(deps)
}

func expectZeroPodsAbort(s *fakeReaperStore, wk *fakeKubeWorkload, row *sleepRow) *atomic.Bool {
	var seen atomic.Bool
	s.abortWakeFn = func(_ context.Context, _ string, ep int64, mode string) error {
		seen.Store(wk.zeroPodsObserved.Load())
		s.mu.Lock()
		row.SleepState, row.TransitionOwner, row.WakeMode = stSleeping, nil, mode
		s.abortWakeCalls++
		s.lastAbortWakeEpoch, s.lastAbortWakeMode = ep, mode
		s.mu.Unlock()
		return nil
	}
	return &seen
}

func waitSignal(t *testing.T, started, done <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-started:
	case <-done:
		t.Fatalf("exited before %s", label)
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s", label)
	}
}

func TestExpiredSleepPrepRestoreTimeoutAndPostWakeFailureWakingExpiry(t *testing.T) {
	bg := context.Background()

	t.Run("prep Restore timeout retains waking", func(t *testing.T) {
		s, row := liveRow("gw-timeout", stPrep, 7, "", "")
		var sawDL atomic.Bool
		drv := restoreDrv(func(ctx context.Context, _ sleepTgt) (wakeRes, error) {
			<-ctx.Done()
			sawDL.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
			return wakeRes{}, ctx.Err()
		})
		now := int64(3_000_000)
		res, err := mkReaper(t, s, drv, nil, &mockSupervisor{}, &now, 40).RunExpiredTransitionReaperTick(bg)
		if err != nil || res.ReapedPrep != 0 || drv.restoreCalls != 1 || !sawDL.Load() || s.claimPrepCalls != 1 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 0 || row.SleepState != stWaking || row.SleepEpoch != 8 {
			t.Fatalf("(%+v,%v) restore=%d dl=%v claims=%d abort=%d commit=%d row=%+v", res, err, drv.restoreCalls, sawDL.Load(), s.claimPrepCalls, s.abortWakeCalls, s.commitAwakeCalls, row)
		}
	})

	t.Run("PostWake fail tick1 then waking expiry tick2 commits awake", func(t *testing.T) {
		s, row := liveRow("gw-pw", stPrep, 20, "", "")
		var mu sync.Mutex
		var epochs []int64
		sup := &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req pwReq) (pwResp, error) {
			mu.Lock()
			epochs = append(epochs, req.Epoch)
			n := len(epochs)
			mu.Unlock()
			if n == 1 {
				return pwResp{}, errors.New("transient")
			}
			return pwResp{Ready: true, Epoch: req.Epoch}, nil
		}}
		now := int64(4_000_000)
		r := mkReaper(t, s, nil, nil, sup, &now)
		if r1, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r1.ReapedPrep != 0 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 0 || row.SleepState != stWaking || row.SleepEpoch != 21 {
			t.Fatalf("t1=(%+v,%v) row=%+v", r1, err, row)
		}
		now += 120_000
		s.expired = []sleepRow{*row}
		r2, err := r.RunExpiredTransitionReaperTick(bg)
		mu.Lock()
		got := append([]int64(nil), epochs...)
		mu.Unlock()
		if err != nil || r2.ReapedWake != 1 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 1 || s.lastCommitAwakeEpoch != 22 || row.SleepState != stAwake || len(got) != 2 || got[0] != 21 || got[1] != 22 {
			t.Fatalf("t2=(%+v,%v) epochs=%v row=%+v", r2, err, got, row)
		}
	})

	t.Run("no-KubeClient 403 retry after PostWake failure retains waking", func(t *testing.T) {
		s, row := liveRow("gw-nokube", stPrep, 60, "", "")
		drv := &mockDriver{name: "gke-pod-snapshot"}
		now := int64(4_500_000)
		r := mkReaper(t, s, drv, nil, failSup("post-wake failed"), &now)
		if r1, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r1.ReapedPrep != 0 || s.abortWakeCalls != 0 || drv.restoreCalls != 1 || row.SleepEpoch != 61 {
			t.Fatalf("t1=(%+v,%v) restore=%d row=%+v", r1, err, drv.restoreCalls, row)
		}
		now += 120_000
		drv.restoreErr = &kube.APIError{StatusCode: http.StatusForbidden, Path: "/deployments", Body: "forbidden"}
		s.expired = []sleepRow{*row}
		if r2, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r2.ReapedWake != 0 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 0 || drv.restoreCalls != 2 || row.SleepEpoch != 62 {
			t.Fatalf("t2=(%+v,%v) restore=%d row=%+v", r2, err, drv.restoreCalls, row)
		}
	})

	t.Run("cross-leader stale Freeze recovers with live epoch and origin", func(t *testing.T) {
		nowA, nowB := int64(5_000_000), int64(5_120_000)
		sA, row := staleStore("gw-stale", stPrep, 11, wmSnap, stAwake, nowA)
		started, resume, doneSig := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		defer release()
		var rep, restores atomic.Int32
		rep.Store(1)
		drv := restoreDrv(func(_ context.Context, tgt sleepTgt) (wakeRes, error) {
			rep.Store(1)
			orig := "http://10.4.2.77:3001"
			if restores.Add(1) >= 2 {
				orig = "http://10.4.2.99:3001"
			}
			return wakeRes{Origin: orig, PodName: "restored-" + tgt.GatewayID}, nil
		})
		pDrv := &pausingFreezeDriver{mockDriver: drv, onFreeze: func(_ context.Context, tgt sleepTgt) (sleepdriver.SnapshotRef, error) {
			close(started)
			<-resume
			rep.Store(0)
			return sleepdriver.SnapshotRef{Driver: "gke-pod-snapshot", ID: "snap-stale", Release: tgt.Release}, nil
		}}
		var mu sync.Mutex
		var epochs []int64
		sup := &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req pwReq) (pwResp, error) {
			mu.Lock()
			epochs = append(epochs, req.Epoch)
			mu.Unlock()
			return pwResp{Ready: true, Epoch: req.Epoch}, nil
		}}
		var resA IdleSleepResult
		go func() { resA, _ = mkReaper(t, sA, pDrv, nil, sup, &nowA).RunIdleSleepTick(bg); close(doneSig) }()
		waitSignal(t, started, doneSig, "leaderA Freeze")
		sB := &fakeReaperStore{liveStates: sA.liveStates, expired: []sleepRow{{GatewayID: "gw-stale", SleepState: stPrep, SleepEpoch: 11}}}
		if _, err := mkReaper(t, sB, drv, nil, sup, &nowB).RunExpiredTransitionReaperTick(bg); err != nil || sB.commitAwakeCalls != 1 || row.SleepEpoch != 12 {
			t.Fatalf("leaderB err=%v commit=%d row=%+v", err, sB.commitAwakeCalls, row)
		}
		release()
		<-doneSig
		mu.Lock()
		got := append([]int64(nil), epochs...)
		mu.Unlock()
		if resA.Failed != 1 || drv.deleteCalls != 1 || rep.Load() != 1 || len(got) != 2 || got[0] != 12 || got[1] != 13 ||
			row.SleepState != stAwake || row.SleepEpoch != 13 || row.ActiveEndpointOrigin == nil || *row.ActiveEndpointOrigin != "http://10.4.2.99:3001" {
			t.Fatalf("resA=%+v del=%d rep=%d epochs=%v row=%+v", resA, drv.deleteCalls, rep.Load(), got, row)
		}
	})

	t.Run("stale Freeze skips Restore when sleeping, already running, or awake inspect fails", func(t *testing.T) {
		for _, tc := range []struct {
			id, state, mode, actual string
			ep                      int64
			withKube                bool
			getStatus               int
		}{
			{"gw-now-sleeping", stSleeping, wmBoot, stWaking, 15, false, 0},
			{"gw-already-up", stAwake, wmSnap, stAwake, 360, true, 0},
			{"gw-awake-503", stAwake, wmSnap, stAwake, 361, true, http.StatusServiceUnavailable},
		} {
			now := int64(5_500_000)
			s, row := staleStore(tc.id, tc.state, tc.ep, tc.mode, tc.actual, now)
			var kc *kube.Client
			if tc.withKube {
				wk := newWK(tc.id, 1, "10.4.2.115")
				wk.getStatus = tc.getStatus
				kc = wk.client(t)
			}
			drv, sup := &mockDriver{name: "gke-pod-snapshot"}, &mockSupervisor{}
			if res, err := mkReaper(t, s, drv, kc, sup, &now).RunIdleSleepTick(bg); err != nil || res.Failed != 1 || drv.restoreCalls != 0 || s.claimRecoveryCalls != 0 || sup.postWakeCalls != 0 || row.SleepEpoch != tc.ep || (!tc.withKube && drv.deleteCalls != 1) {
				t.Fatalf("%s: (%+v,%v) restore=%d rec=%d pw=%d del=%d row=%+v", tc.id, res, err, drv.restoreCalls, s.claimRecoveryCalls, sup.postWakeCalls, drv.deleteCalls, row)
			}
		}
	})

	t.Run("stale Freeze ownership loss to sleeping scales back to 0 past reconcileCtx", func(t *testing.T) {
		for _, tc := range []struct {
			id     string
			ep     int64
			retErr bool
			wantEp int64
		}{
			{"gw-loss", 20, false, 23},
			{"gw-loss-to", 30, true, 33},
		} {
			now := int64(5_600_000)
			wk := newWK(tc.id, 0, "10.4.2.89")
			s, row := staleStore(tc.id, stAwake, tc.ep, wmSnap, stAwake, now)
			drv := restoreDrv(func(ctx context.Context, _ sleepTgt) (wakeRes, error) {
				<-ctx.Done()
				wk.setRep(1)
				setRow(s, row, stSleeping, tc.ep+2, "")
				if tc.retErr {
					return wakeRes{}, ctx.Err()
				}
				return wk.wakeRes(), nil
			})
			res, err := mkReaper(t, s, drv, wk.client(t), nil, &now, 40).RunIdleSleepTick(bg)
			if rep, patches, _ := wk.stats(); err != nil || res.Failed != 1 || rep != 0 || patches != 1 || s.claimCleanupCalls != 1 || s.abortWakeCalls != 1 || row.SleepState != stSleeping || row.SleepEpoch != tc.wantEp {
				t.Fatalf("%s: (%+v,%v) rep=%d p=%d cln=%d abort=%d row=%+v", tc.id, res, err, rep, patches, s.claimCleanupCalls, s.abortWakeCalls, row)
			}
		}
	})

	t.Run("concurrent BeginWake racing ClaimSleepingCleanup skips scale-to-0", func(t *testing.T) {
		now := int64(5_620_000)
		wk := newWK("gw-race-bw", 0, "10.4.2.88")
		s, row := staleStore("gw-race-bw", stAwake, 25, wmSnap, stAwake, now)
		s.claimCleanupFn = func(id string, ep int64, _ string) (int64, string, error) {
			setRow(s, row, stWaking, ep+1, "")
			return 0, "", sleepFenceErr(id, stSleeping, &sleepRow{SleepState: stWaking})
		}
		drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			wk.setRep(1)
			setRow(s, row, stSleeping, 27, "")
			return wk.wakeRes(), nil
		})
		if _, err := mkReaper(t, s, drv, wk.client(t), nil, &now).RunIdleSleepTick(bg); err != nil {
			t.Fatal(err)
		}
		if _, p, _ := wk.stats(); p != 0 || s.claimCleanupCalls != 1 || s.abortWakeCalls != 0 {
			t.Fatalf("p=%d cln=%d abort=%d", p, s.claimCleanupCalls, s.abortWakeCalls)
		}
	})

	t.Run("reconcileStaleFreezeReplicas scales down when stopped during Restore", func(t *testing.T) {
		now := int64(5_630_000)
		wk := newWK("gw-stop-rec", 0, "10.4.2.91")
		s, row := staleStore("gw-stop-rec", stAwake, 40, wmSnap, stAwake, now)
		rootFn, setSt, _ := mutableRoot("running")
		s.getRootFn = rootFn
		drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			setSt("stopped")
			wk.setRep(1)
			return wk.wakeRes(), nil
		})
		if _, err := mkReaper(t, s, drv, wk.client(t), &mockSupervisor{}, &now).RunIdleSleepTick(bg); err != nil {
			t.Fatal(err)
		}
		if rep, p, _ := wk.stats(); s.commitAwakeCalls != 0 || p != 1 || rep != 0 || s.abortWakeCalls != 1 || row.SleepState != stSleeping {
			t.Fatalf("commit=%d p=%d rep=%d abort=%d row=%+v", s.commitAwakeCalls, p, rep, s.abortWakeCalls, row)
		}
	})

	t.Run("reconcileStaleFreezeReplicas retries fence mismatch and transient DB errors", func(t *testing.T) {
		now := int64(5_700_000)
		s1, r1 := staleStore("gw-retry", stWaking, 12, wmBoot, stWaking, now)
		var att atomic.Int32
		s1.claimRecoveryFn = func(id, expSt string, expEp int64) (int64, error) {
			s1.mu.Lock()
			defer s1.mu.Unlock()
			if att.Add(1) == 1 {
				r1.SleepState = stAwake
				return 0, sleepFenceErr(id, expSt, r1)
			}
			if r1.SleepState != expSt || r1.SleepEpoch != expEp {
				return 0, sleepFenceErr(id, expSt, r1)
			}
			r1.SleepState = stWaking
			r1.SleepEpoch++
			return r1.SleepEpoch, nil
		}
		drv1 := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			return wakeRes{Origin: "http://10.4.2.95:3001", PodName: "p1"}, nil
		})
		if res, err := mkReaper(t, s1, drv1, nil, &mockSupervisor{}, &now).RunIdleSleepTick(bg); err != nil || res.Failed != 1 || att.Load() != 2 || drv1.restoreCalls != 1 || s1.commitAwakeCalls != 1 || r1.SleepState != stAwake || r1.SleepEpoch != 13 || r1.ActiveEndpointOrigin == nil || *r1.ActiveEndpointOrigin != "http://10.4.2.95:3001" {
			t.Fatalf("fence retry: (%+v,%v) att=%d row=%+v", res, err, att.Load(), r1)
		}

		s2, r2 := staleStore("gw-db-retry", stAwake, 250, wmUpgrade, stAwake, now)
		var gets, claims atomic.Int32
		s2.getSleepStateFn = func(string) (*sleepRow, error) {
			if gets.Add(1) == 1 {
				return nil, errors.New("transient pg reset")
			}
			s2.mu.Lock()
			cp := *r2
			s2.mu.Unlock()
			return &cp, nil
		}
		s2.claimRecoveryFn = func(id, expSt string, expEp int64) (int64, error) {
			s2.mu.Lock()
			defer s2.mu.Unlock()
			if r2.SleepState != expSt || r2.SleepEpoch != expEp {
				return 0, sleepFenceErr(id, expSt, r2)
			}
			if claims.Add(1) == 1 {
				r2.SleepEpoch++
				return 0, errors.New("transient pg serialization")
			}
			r2.SleepState = stWaking
			r2.SleepEpoch++
			o := platformstate.TransitionOwnerRecoveryRestore
			r2.TransitionOwner = &o
			return r2.SleepEpoch, nil
		}
		drv2 := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			return wakeRes{Origin: "http://10.4.2.100:3001", PodName: "p2"}, nil
		})
		if res, err := mkReaper(t, s2, drv2, nil, &mockSupervisor{}, &now).RunIdleSleepTick(bg); err != nil || res.Failed != 1 || gets.Load() != 3 || claims.Load() != 2 || drv2.restoreCalls != 1 || s2.commitAwakeCalls != 1 || r2.SleepState != stAwake || r2.SleepEpoch != 252 || r2.WakeMode != wmUpgrade {
			t.Fatalf("db retry: (%+v,%v) g=%d c=%d row=%+v", res, err, gets.Load(), claims.Load(), r2)
		}
	})
}

func TestExpiredWakingReaperKubeReconciliation(t *testing.T) {
	bg := context.Background()

	t.Run("tick1 PostWake fail then tick2 retries on running pod", func(t *testing.T) {
		wk := newWK("gw-k1", 1, "10.4.2.61")
		s, row := liveRow("gw-k1", stPrep, 30, "", "")
		drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) { return wk.wakeRes(), nil })
		var calls atomic.Int32
		sup := &mockSupervisor{postWakeFn: func(_ context.Context, orig string, req pwReq) (pwResp, error) {
			if calls.Add(1) == 1 {
				return pwResp{Ready: false, Epoch: req.Epoch}, nil
			}
			if orig != "http://10.4.2.61:3001" {
				return pwResp{}, errors.New("bad origin: " + orig)
			}
			return pwResp{Ready: true, Epoch: req.Epoch}, nil
		}}
		now := int64(6_000_000)
		r := mkReaper(t, s, drv, wk.client(t), sup, &now)
		if r1, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r1.ReapedPrep != 0 || sup.postWakeCalls != 1 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 0 {
			t.Fatalf("t1=(%+v,%v) pw=%d", r1, err, sup.postWakeCalls)
		}
		now += 120_000
		s.expired = []sleepRow{*row}
		r2, err := r.RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk.stats(); err != nil || r2.ReapedWake != 1 || sup.postWakeCalls != 2 || s.abortWakeCalls != 0 || s.commitAwakeCalls != 1 || s.lastCommitAwakeOrigin != "http://10.4.2.61:3001" || p != 0 || drv.restoreCalls != 1 {
			t.Fatalf("t2=(%+v,%v) pw=%d orig=%q p=%d restore=%d", r2, err, sup.postWakeCalls, s.lastCommitAwakeOrigin, p, drv.restoreCalls)
		}
	})

	t.Run("persistent PostWake failure scales to 0 and confirms zero pods", func(t *testing.T) {
		wk := newWK("gw-k2", 1, "10.4.2.62")
		wk.checkBound, wk.patchStatus, wk.keepPodFor = true, http.StatusInternalServerError, 1
		s, row := liveRow("gw-k2", stWaking, 41, wmBoot, "")
		zp := expectZeroPodsAbort(s, wk, row)
		now := int64(7_000_000)
		r := mkReaper(t, s, nil, wk.client(t), failSup("wedged"), &now)
		r1, err := r.RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk.stats(); err != nil || r1.ReapedWake != 0 || s.abortWakeCalls != 0 || p != 1 || row.SleepState != stWaking || row.SleepEpoch != 43 || !isCleanupScaleDownOwner(row.TransitionOwner) {
			t.Fatalf("t1=(%+v,%v) p=%d row=%+v", r1, err, p, row)
		}
		now += 120_000
		s.expired = []sleepRow{*row}
		wk.setDep(wk.depUID, wk.depRV, http.StatusOK)
		r2, err := r.RunExpiredTransitionReaperTick(bg)
		wk.mu.Lock()
		pErr, pUID, pRV := wk.lastPatchErr, wk.lastPatchUID, wk.lastPatchRV
		wk.mu.Unlock()
		if rep, p, _ := wk.stats(); err != nil || pErr != nil || pUID != wk.depUID || pRV != wk.depRV || r2.ReapedWake != 1 || s.abortWakeCalls != 1 || !zp.Load() || s.lastAbortWakeEpoch != 44 || rep != 0 || p != 2 || row.SleepState != stSleeping {
			t.Fatalf("t2=(%+v,%v) pErr=%v uid=%q rv=%q zp=%v ep=%d rep=%d p=%d row=%+v", r2, err, pErr, pUID, pRV, zp.Load(), s.lastAbortWakeEpoch, rep, p, row)
		}
	})

	t.Run("replicas=0 terminating Ready pod waits for 0 pods before AbortWake", func(t *testing.T) {
		wk := newWK("gw-k3", 0, "10.4.2.63")
		wk.keepPodFor = 1
		s, row := liveRow("gw-k3", stWaking, 51, wmBoot, "")
		zp := expectZeroPodsAbort(s, wk, row)
		sup, now := &mockSupervisor{}, int64(7_500_000)
		if res, err := mkReaper(t, s, nil, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedWake != 1 || s.abortWakeCalls != 1 || !zp.Load() || s.commitAwakeCalls != 0 || sup.postWakeCalls != 0 {
			t.Fatalf("(%+v,%v) abort=%d zp=%v commit=%d pw=%d", res, err, s.abortWakeCalls, zp.Load(), s.commitAwakeCalls, sup.postWakeCalls)
		}
	})

	t.Run("paused expired-wake reaper skips scale-to-0 when another leader commits awake", func(t *testing.T) {
		wk := newWK("gw-race", 1, "10.4.2.64")
		kc := wk.client(t)
		sA, row := liveRow("gw-race", stWaking, 40, wmBoot, "")
		started, resume, doneSig := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		defer release()
		supA := &mockSupervisor{postWakeFn: func(context.Context, string, pwReq) (pwResp, error) {
			close(started)
			<-resume
			return pwResp{}, errors.New("leader A failed")
		}}
		nowA, nowB := int64(8_100_000), int64(8_300_000)
		var resA ExpiredTransitionResult
		var errA error
		go func() {
			resA, errA = mkReaper(t, sA, nil, kc, supA, &nowA).RunExpiredTransitionReaperTick(bg)
			close(doneSig)
		}()
		waitSignal(t, started, doneSig, "leaderA PostWake")
		sB := &fakeReaperStore{liveStates: sA.liveStates, expired: []sleepRow{*row}}
		if rB, eB := mkReaper(t, sB, nil, kc, &mockSupervisor{}, &nowB).RunExpiredTransitionReaperTick(bg); eB != nil || rB.ReapedWake != 1 || row.SleepState != stAwake {
			t.Fatalf("leaderB=(%+v,%v) row=%+v", rB, eB, row)
		}
		release()
		<-doneSig
		if _, p, _ := wk.stats(); errA != nil || resA.FenceRaces != 1 || resA.ReapedWake != 0 || p != 0 || sA.abortWakeCalls != 0 {
			t.Fatalf("leaderA=(%+v,%v) p=%d abort=%d", resA, errA, p, sA.abortWakeCalls)
		}
	})

	t.Run("competing Ready pods defer reconciliation in both list orders", func(t *testing.T) {
		p1, p2 := readyPodItem("octogee-gateway-gw-ambig-old", "uid-old", "10.4.2.70"), readyPodItem("octogee-gateway-gw-ambig-new", "uid-new", "10.4.2.71")
		for _, tc := range []struct {
			name  string
			items []any
		}{{"old-first", []any{p1, p2}}, {"new-first", []any{p2, p1}}} {
			t.Run(tc.name, func(t *testing.T) {
				wk := newWK("gw-ambig", 1, "10.4.2.70")
				wk.customPods = tc.items
				s, _ := liveRow("gw-ambig", stWaking, 70, wmBoot, "")
				sup, now := &mockSupervisor{}, int64(8_300_000)
				res, err := mkReaper(t, s, nil, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg)
				if _, p, l := wk.stats(); err != nil || res.ReapedWake != 0 || l < 1 || sup.postWakeCalls != 0 || s.commitAwakeCalls != 0 || s.abortWakeCalls != 0 || p != 0 {
					t.Fatalf("(%+v,%v) l=%d pw=%d c=%d a=%d p=%d", res, err, l, sup.postWakeCalls, s.commitAwakeCalls, s.abortWakeCalls, p)
				}
			})
		}
	})

	t.Run("TryLockGateway blocks concurrent reaper while Freeze runs", func(t *testing.T) {
		now := int64(8_000_000)
		var lmu sync.Mutex
		locked := map[string]bool{}
		tryLock := func(id string) func() {
			lmu.Lock()
			defer lmu.Unlock()
			if locked[id] {
				return nil
			}
			locked[id] = true
			return func() { lmu.Lock(); delete(locked, id); lmu.Unlock() }
		}
		s := &fakeReaperStore{candidates: []SleepCandidate{makeIdleCandidate("gw-same", "u-1", now-1_000_000)}, expired: []sleepRow{{GatewayID: "gw-same", SleepState: stPrep, SleepEpoch: 11}}}
		started, resume, doneSig := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		defer release()
		base := &mockDriver{name: "gke-pod-snapshot"}
		drv := &pausingFreezeDriver{mockDriver: base, onFreeze: func(_ context.Context, tgt sleepTgt) (sleepdriver.SnapshotRef, error) {
			close(started)
			<-resume
			return sleepdriver.SnapshotRef{Driver: "gke-pod-snapshot", ID: "snap-same", Release: tgt.Release}, nil
		}}
		r := NewSleepReaper(SleepReaperDeps{Store: s, Driver: drv, Supervisor: &mockSupervisor{}, TryLockGateway: tryLock, Now: func() time.Time { return time.UnixMilli(now) }})
		var sRes IdleSleepResult
		go func() { sRes, _ = r.RunIdleSleepTick(bg); close(doneSig) }()
		waitSignal(t, started, doneSig, "Freeze")
		if rr, err := r.RunExpiredTransitionReaperTick(bg); err != nil || rr.ReapedPrep != 0 || s.claimPrepCalls != 0 || base.restoreCalls != 0 {
			t.Fatalf("locked=(%+v,%v) c=%d r=%d", rr, err, s.claimPrepCalls, base.restoreCalls)
		}
		release()
		<-doneSig
		if sRes.Slept != 1 || s.commitSleepingCalls != 1 {
			t.Fatalf("sleep=%+v commits=%d", sRes, s.commitSleepingCalls)
		}
	})

	t.Run("hanging PostWake completes rollback on fresh cleanup ctx", func(t *testing.T) {
		wk := newWK("gw-hang", 1, "10.4.2.72")
		s, row := liveRow("gw-hang", stWaking, 80, wmBoot, "")
		var sawDL atomic.Bool
		sup := &mockSupervisor{postWakeFn: func(ctx context.Context, _ string, _ pwReq) (pwResp, error) {
			<-ctx.Done()
			sawDL.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
			return pwResp{}, ctx.Err()
		}}
		now := int64(8_400_000)
		res, err := mkReaper(t, s, nil, wk.client(t), sup, &now, 120).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk.stats(); err != nil || res.ReapedWake != 1 || sup.postWakeCalls != 1 || !sawDL.Load() || s.claimWakingCalls != 1 || s.claimOwnedCleanupCalls != 1 || p != 1 || rep != 0 || s.abortWakeCalls != 1 || s.lastAbortWakeEpoch != 82 || row.SleepState != stSleeping {
			t.Fatalf("(%+v,%v) pw=%d dl=%v cw=%d oc=%d p=%d rep=%d a=%d ep=%d row=%+v", res, err, sup.postWakeCalls, sawDL.Load(), s.claimWakingCalls, s.claimOwnedCleanupCalls, p, rep, s.abortWakeCalls, s.lastAbortWakeEpoch, row)
		}
	})

	t.Run("ambiguous ScaleToZero or AbortWake timeout reconciles superseded awake row", func(t *testing.T) {
		// Case A: ScaleGatewayToZero timeout after another leader committed awake.
		wkA := newWK("gw-s0to", 1, "10.4.2.73")
		wkA.keepPodAfterZero = true
		sA, rA := liveRow("gw-s0to", stWaking, 90, wmBoot, "")
		var supA atomic.Bool
		wkA.onDepPatch = func(f *fakeKubeWorkload) bool {
			f.setRep(0)
			setRow(sA, rA, stAwake, 93, "")
			supA.Store(true)
			return true
		}
		drvA := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			wkA.mu.Lock()
			wkA.replicas, wkA.podIP = 1, "10.4.2.96"
			wkA.mu.Unlock()
			return wkA.wakeRes(), nil
		})
		nowA := int64(8_500_000)
		resA, errA := mkReaper(t, sA, drvA, wkA.client(t), failOnceSup(), &nowA, 60).RunExpiredTransitionReaperTick(bg)
		if rep, _, _ := wkA.stats(); errA != nil || resA.ReapedWake != 0 || resA.FenceRaces != 1 || !supA.Load() || rep != 1 || drvA.restoreCalls != 1 || rA.SleepState != stAwake || rA.SleepEpoch != 94 || rA.ActiveEndpointOrigin == nil || *rA.ActiveEndpointOrigin != "http://10.4.2.96:3001" {
			t.Fatalf("s0to=(%+v,%v) rep=%d r=%d row=%+v", resA, errA, rep, drvA.restoreCalls, rA)
		}

		// Case B: AbortWake timeout after another leader committed awake.
		wkB := newWK("gw-abort-to", 1, "10.4.2.83")
		sB, rB := liveRow("gw-abort-to", stWaking, 140, wmBoot, "")
		sB.abortWakeFn = func(_ context.Context, _ string, ep int64, _ string) error {
			setRow(sB, rB, stAwake, ep+1, "")
			return context.DeadlineExceeded
		}
		drvB := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			wkB.mu.Lock()
			wkB.replicas, wkB.podName, wkB.podUID, wkB.podIP = 1, "restored-gw-abort-to", "uid-ato-restored", "10.4.2.97"
			wkB.mu.Unlock()
			return wkB.wakeRes(), nil
		})
		nowB := int64(9_300_000)
		resB, errB := mkReaper(t, sB, drvB, wkB.client(t), failOnceSup(), &nowB).RunExpiredTransitionReaperTick(bg)
		if rep, _, _ := wkB.stats(); errB != nil || resB.ReapedWake != 0 || resB.FenceRaces != 1 || rep != 1 || drvB.restoreCalls != 1 || rB.SleepState != stAwake || rB.SleepEpoch != 144 || rB.ActiveEndpointOrigin == nil || *rB.ActiveEndpointOrigin != "http://10.4.2.97:3001" {
			t.Fatalf("abortTo=(%+v,%v) rep=%d r=%d row=%+v", resB, errB, rep, drvB.restoreCalls, rB)
		}
	})

	t.Run("revalidates desiredRunning after claim and inspection", func(t *testing.T) {
		wk1 := newWK("gw-stop", 1, "10.4.2.74")
		root1, set1, _ := mutableRoot("running")
		wk1.onDepGet = func(*fakeKubeWorkload) { set1("stopped") }
		s1, _ := liveRow("gw-stop", stWaking, 100, wmBoot, "")
		s1.getRootFn = root1
		sup1, now1 := &mockSupervisor{}, int64(8_600_000)
		res1, err := mkReaper(t, s1, nil, wk1.client(t), sup1, &now1).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk1.stats(); err != nil || res1.ReapedWake != 1 || sup1.postWakeCalls != 0 || s1.commitAwakeCalls != 0 || p != 1 || rep != 0 || s1.abortWakeCalls != 1 {
			t.Fatalf("stop=(%+v,%v) pw=%d c=%d p=%d rep=%d a=%d", res1, err, sup1.postWakeCalls, s1.commitAwakeCalls, p, rep, s1.abortWakeCalls)
		}

		wk2 := newWK("gw-resume", 1, "10.4.2.75")
		var checks atomic.Int32
		s2, r2 := liveRow("gw-resume", stWaking, 110, wmBoot, "")
		s2.getRootFn = func(id string) (*platformstate.GatewayRoot, error) {
			if checks.Add(1) == 1 {
				return &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: "stopped"}, nil
			}
			return &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: "running"}, nil
		}
		now2 := int64(8_700_000)
		rep2 := mkReaper(t, s2, nil, wk2.client(t), &mockSupervisor{}, &now2)
		res2, err := rep2.RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk2.stats(); err != nil || res2.ReapedWake != 0 || p != 0 || s2.abortWakeCalls != 0 || checks.Load() < 2 || r2.SleepState != stWaking || isCleanupScaleDownOwner(r2.TransitionOwner) {
			t.Fatalf("resume=(%+v,%v) ch=%d p=%d a=%d row=%+v", res2, err, checks.Load(), p, s2.abortWakeCalls, r2)
		}
		now2 += 120_000
		s2.expired = []sleepRow{*r2}
		if res3, err := rep2.RunExpiredTransitionReaperTick(bg); err != nil || res3.ReapedWake != 1 || s2.commitAwakeCalls != 1 || r2.SleepState != stAwake {
			t.Fatalf("followup=(%+v,%v) c=%d row=%+v", res3, err, s2.commitAwakeCalls, r2)
		}
	})

	t.Run("SleptAtMs preserved across multiple waking expiries", func(t *testing.T) {
		const orig = int64(7_123_456)
		wk := newWK("gw-sleptat", 1, "10.4.2.76")
		wk.getStatus = http.StatusInternalServerError
		s, row := liveRow("gw-sleptat", stWaking, 10, wmBoot, "")
		row.LastStateChangeAt, s.expired[0].LastStateChangeAt = orig, orig
		replayStart := orig - 10000
		row.ReplayFromMs, s.expired[0].ReplayFromMs = &replayStart, &replayStart
		var mu sync.Mutex
		var seen []int64
		sup := &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req pwReq) (pwResp, error) {
			mu.Lock()
			if req.WokeAtMs != 1798220005000 {
				t.Errorf("recovery used controller clock: %+v", req)
			}
			seen = append(seen, req.SleptAtMs)
			mu.Unlock()
			return pwResp{Ready: true, Epoch: req.Epoch}, nil
		}}
		now := int64(9_000_000)
		r := mkReaper(t, s, nil, wk.client(t), sup, &now)
		for ep := int64(11); ep <= 12; ep++ {
			if _, err := r.RunExpiredTransitionReaperTick(bg); err != nil || row.LastStateChangeAt != orig || row.SleepEpoch != ep {
				t.Fatalf("ep=%d err=%v row=%+v", ep, err, row)
			}
			now += 120_000
			s.expired = []sleepRow{*row}
		}
		wk.setGet(http.StatusOK)
		res3, err := r.RunExpiredTransitionReaperTick(bg)
		mu.Lock()
		got := append([]int64(nil), seen...)
		mu.Unlock()
		if err != nil || res3.ReapedWake != 1 || s.commitAwakeCalls != 1 || len(got) != 1 || got[0] != replayStart {
			t.Fatalf("t3=(%+v,%v) seen=%v", res3, err, got)
		}
	})

	t.Run("expired cleanup row resumes scale-down without PostWake", func(t *testing.T) {
		wk := newWK("gw-clean-resume", 1, "10.4.2.81")
		s, row := liveRow("gw-clean-resume", stWaking, 120, wmBoot, "", platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, wk.depUID))
		sup, now := &mockSupervisor{}, int64(9_100_000)
		res, err := mkReaper(t, s, nil, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk.stats(); err != nil || res.ReapedWake != 1 || sup.postWakeCalls != 0 || s.commitAwakeCalls != 0 || p != 1 || rep != 0 || s.abortWakeCalls != 1 || s.lastAbortWakeEpoch != 121 || row.SleepState != stSleeping {
			t.Fatalf("(%+v,%v) pw=%d c=%d p=%d rep=%d a=%d ep=%d row=%+v", res, err, sup.postWakeCalls, s.commitAwakeCalls, p, rep, s.abortWakeCalls, s.lastAbortWakeEpoch, row)
		}
	})

	t.Run("no-KubeClient waking retry retains waking when stopped during Restore", func(t *testing.T) {
		rootFn, setSt, getSt := mutableRoot("running")
		s, row := liveRow("gw-nk-stop", stWaking, 130, wmBoot, "")
		s.getRootFn = rootFn
		drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			setSt("stopped")
			return wakeRes{Origin: "http://10.4.2.82:3001", PodName: "p"}, nil
		})
		sup, now := &mockSupervisor{}, int64(9_200_000)
		if res, err := mkReaper(t, s, drv, nil, sup, &now).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedWake != 0 || drv.restoreCalls != 1 || getSt() != "stopped" || sup.postWakeCalls != 0 || s.commitAwakeCalls != 0 || s.abortWakeCalls != 0 || row.SleepState != stWaking {
			t.Fatalf("(%+v,%v) r=%d st=%q pw=%d c=%d a=%d row=%+v", res, err, drv.restoreCalls, getSt(), sup.postWakeCalls, s.commitAwakeCalls, s.abortWakeCalls, row)
		}
	})

	t.Run("retirement during Restore scales down including sleeping fence mismatch", func(t *testing.T) {
		for _, tc := range []struct {
			id            string
			ep            int64
			flipSleeping  bool
			wantCleanups  int
			wantAbortEp   int64
			wantAbortMode string
		}{
			{"gw-retire", 150, false, 0, 152, wmBoot},
			{"gw-stop-slp", 210, true, 1, 213, wmUpgrade},
		} {
			wk := newWK(tc.id, 0, "10.4.2.84")
			rootFn, retire := retirableRoot()
			s, row := liveRow(tc.id, stPrep, tc.ep, wmBoot, "")
			s.getRootFn = rootFn
			drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
				retire()
				wk.setRep(1)
				if tc.flipSleeping {
					setRow(s, row, stSleeping, tc.ep+2, wmUpgrade)
				}
				return wk.wakeRes(), nil
			})
			sup, now := &mockSupervisor{}, int64(9_400_000)
			if _, err := mkReaper(t, s, drv, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg); err != nil {
				t.Fatal(err)
			}
			if rep, p, _ := wk.stats(); sup.postWakeCalls != 0 || s.commitAwakeCalls != 0 || s.claimCleanupCalls != tc.wantCleanups || p != 1 || rep != 0 || s.abortWakeCalls != 1 || s.lastAbortWakeEpoch != tc.wantAbortEp || s.lastAbortWakeMode != tc.wantAbortMode || row.SleepState != stSleeping {
				t.Fatalf("%s: pw=%d c=%d cln=%d p=%d rep=%d a=%d ep=%d m=%q row=%+v", tc.id, sup.postWakeCalls, s.commitAwakeCalls, s.claimCleanupCalls, p, rep, s.abortWakeCalls, s.lastAbortWakeEpoch, s.lastAbortWakeMode, row)
			}
		}
	})

	t.Run("noop driver cleanup and ordinary waking rows", func(t *testing.T) {
		cln := platformstate.TransitionOwnerCleanupScaleDown
		for _, tc := range []struct {
			id, mode, desired, owner, wantSt                 string
			withKube, checkBound                             bool
			patchStatus                                      int
			wantReaped, wantP, wantPW, wantCommit, wantAbort int
			wantMode                                         string
		}{
			{"gw-noop-k", wmUpgrade, "", platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, "dep-uid-gw-noop-k"), stSleeping, true, false, 0, 1, 1, 0, 0, 1, wmUpgrade},
			{"gw-noop-nk", wmUpgrade, "", cln, stWaking, false, false, 0, 0, 0, 0, 0, 0, ""},
			{"gw-noop-run", wmBoot, "running", "", stAwake, true, false, 0, 1, 0, 1, 1, 0, ""},
			{"gw-noop-live", wmBoot, "stopped", "", stSleeping, true, true, 0, 1, 1, 0, 0, 1, wmBoot},
			{"gw-noop-409", wmBoot, "stopped", "", stWaking, true, false, http.StatusConflict, 0, 1, 0, 0, 0, ""},
			{"gw-noop-ord-nk", wmBoot, "", "", stWaking, false, false, 0, 0, 0, 0, 0, 0, ""},
		} {
			var kc *kube.Client
			var wk *fakeKubeWorkload
			if tc.withKube {
				wk = newWK(tc.id, 1, "10.4.2.90")
				wk.checkBound, wk.patchStatus = tc.checkBound, tc.patchStatus
				kc = wk.client(t)
			}
			s, row := liveRow(tc.id, stWaking, 200, tc.mode, tc.desired, tc.owner)
			sup, now := &mockSupervisor{}, int64(9_850_000)
			res, err := mkReaper(t, s, sleepdriver.NewNoopDriver(), kc, sup, &now).RunExpiredTransitionReaperTick(bg)
			p := 0
			var pErr error
			if wk != nil {
				_, p, _ = wk.stats()
				pErr = wk.lastPatchErr
			}
			if err != nil || pErr != nil || res.ReapedWake != tc.wantReaped || p != tc.wantP || sup.postWakeCalls != tc.wantPW || s.commitAwakeCalls != tc.wantCommit || s.abortWakeCalls != tc.wantAbort || row.SleepState != tc.wantSt || (tc.wantMode != "" && (s.lastAbortWakeMode != tc.wantMode || row.WakeMode != tc.wantMode)) {
				t.Fatalf("%s: (%+v,%v) pErr=%v p=%d pw=%d c=%d a=%d m=%q row=%+v", tc.id, res, err, pErr, p, sup.postWakeCalls, s.commitAwakeCalls, s.abortWakeCalls, s.lastAbortWakeMode, row)
			}
		}
	})

	t.Run("rollback acquires cleanup owner blocking ClaimRecoveryWake", func(t *testing.T) {
		wk := newWK("gw-rb-own", 1, "10.4.2.85")
		started, resume, doneSig := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		defer release()
		wk.onDepPatch = func(f *fakeKubeWorkload) bool { close(started); <-resume; f.setRep(0); return true }
		s, row := liveRow("gw-rb-own", stWaking, 170, wmBoot, "")
		now := int64(9_600_000)
		var tickErr error
		go func() {
			_, tickErr = mkReaper(t, s, nil, wk.client(t), failSup("failed"), &now).RunExpiredTransitionReaperTick(bg)
			close(doneSig)
		}()
		waitSignal(t, started, doneSig, "PATCH")
		s.mu.Lock()
		inOwn, inEp := row.TransitionOwner, row.SleepEpoch
		s.mu.Unlock()
		var fenceErr *platformstate.FenceMismatchError
		if !isCleanupScaleDownOwner(inOwn) {
			release()
			<-doneSig
			t.Fatalf("want cleanup owner, got %v", inOwn)
		}
		if _, err := s.ClaimRecoveryWake(bg, "gw-rb-own", stWaking, inEp, "other", 9_600_001, 9_690_001); !errors.As(err, &fenceErr) {
			release()
			<-doneSig
			t.Fatalf("ClaimRecoveryWake=%v, want FenceMismatchError", err)
		}
		release()
		<-doneSig
		if tickErr != nil || row.SleepState != stSleeping {
			t.Fatalf("err=%v row=%+v", tickErr, row)
		}
	})

	t.Run("two successive takeovers clean up and preserve cold_upgrade", func(t *testing.T) {
		wk := newWK("gw-2take", 1, "10.4.2.86")
		s, row := liveRow("gw-2take", stWaking, 180, wmBoot, "", platformstate.FormatCleanupOwner(platformstate.CleanupReasonSleepingCleanup, wk.depUID))
		var att atomic.Int32
		s.abortWakeFn = func(_ context.Context, id string, ep int64, mode string) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if att.Add(1) == 1 {
				row.SleepState, row.SleepEpoch, row.TransitionOwner = stAwake, ep+1, nil
				return sleepFenceErr(id, stWaking, row)
			}
			if row.SleepState != stWaking || row.SleepEpoch != ep {
				return sleepFenceErr(id, stWaking, row)
			}
			row.SleepState, row.TransitionOwner, row.WakeMode = stSleeping, nil, mode
			s.abortWakeCalls++
			s.lastAbortWakeEpoch, s.lastAbortWakeMode = ep, mode
			return nil
		}
		drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			wk.setRep(1)
			setRow(s, row, stSleeping, 184, wmUpgrade)
			return wk.wakeRes(), nil
		})
		now := int64(9_700_000)
		res, err := mkReaper(t, s, drv, wk.client(t), nil, &now).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk.stats(); err != nil || res.FenceRaces != 1 || p != 2 || rep != 0 || drv.restoreCalls != 1 || s.claimCleanupCalls != 1 || s.abortWakeCalls != 1 || s.lastAbortWakeEpoch != 185 || s.lastAbortWakeMode != wmUpgrade || row.SleepState != stSleeping || row.WakeMode != wmUpgrade {
			t.Fatalf("(%+v,%v) p=%d rep=%d r=%d cln=%d a=%d ep=%d m=%q row=%+v", res, err, p, rep, drv.restoreCalls, s.claimCleanupCalls, s.abortWakeCalls, s.lastAbortWakeEpoch, s.lastAbortWakeMode, row)
		}
	})

	t.Run("parent cancel during PostWake leaves waking untouched", func(t *testing.T) {
		wk := newWK("gw-ctx-cancel", 1, "10.4.2.90")
		s, row := liveRow("gw-ctx-cancel", stWaking, 190, wmBoot, "")
		pCtx, cancel := context.WithCancel(bg)
		sup := &mockSupervisor{postWakeFn: func(ctx context.Context, _ string, _ pwReq) (pwResp, error) {
			cancel()
			<-ctx.Done()
			return pwResp{}, ctx.Err()
		}}
		now := int64(9_800_000)
		res, err := mkReaper(t, s, nil, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(pCtx)
		if _, p, _ := wk.stats(); !errors.Is(err, context.Canceled) || s.claimWakingCalls != 1 || p != 0 || s.abortWakeCalls != 0 || row.SleepState != stWaking || isCleanupScaleDownOwner(row.TransitionOwner) {
			t.Fatalf("(%+v,%v) cw=%d p=%d a=%d row=%+v", res, err, s.claimWakingCalls, p, s.abortWakeCalls, row)
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping preserves cold_upgrade invalidated during inspect", func(t *testing.T) {
		wk := newWK("gw-inv-insp", 1, "10.4.2.93")
		s, row := liveRow("gw-inv-insp", stSleeping, 260, wmSnap, "")
		wk.onDepGet = func(*fakeKubeWorkload) { s.mu.Lock(); row.WakeMode = wmUpgrade; s.mu.Unlock() }
		now := int64(9_960_000)
		mkReaper(t, s, nil, wk.client(t), nil, &now).reconcileStaleRestoreOnSleeping("gw-inv-insp", 260, wmSnap, sleepTgt{GatewayID: "gw-inv-insp", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		if rep, p, _ := wk.stats(); p != 1 || rep != 0 || s.claimCleanupCalls != 1 || s.abortWakeCalls != 1 || s.lastAbortWakeMode != wmUpgrade || row.SleepState != stSleeping || row.WakeMode != wmUpgrade {
			t.Fatalf("p=%d rep=%d cln=%d a=%d m=%q row=%+v", p, rep, s.claimCleanupCalls, s.abortWakeCalls, s.lastAbortWakeMode, row)
		}
	})

	t.Run("bound cleanup PATCH rejects replacement Deployment with 409", func(t *testing.T) {
		wk := newWK("gw-repl", 1, "10.4.2.93")
		wk.depUID, wk.depRV, wk.checkBound = "dep-uid-orig", "rv-orig-1", true
		s, row := liveRow("gw-repl", stWaking, 220, wmBoot, "")
		sup := &mockSupervisor{postWakeFn: func(context.Context, string, pwReq) (pwResp, error) {
			wk.setDep("dep-uid-replacement", "rv-repl-2", 0)
			return pwResp{}, errors.New("post-wake failed")
		}}
		now := int64(9_910_000)
		r := mkReaper(t, s, nil, wk.client(t), sup, &now)
		res, err := r.RunExpiredTransitionReaperTick(bg)
		wk.mu.Lock()
		pUID, pRV, pErr := wk.lastPatchUID, wk.lastPatchRV, wk.lastPatchErr
		wk.mu.Unlock()
		if rep, p, _ := wk.stats(); err != nil || pErr != nil || pUID != "dep-uid-orig" || pRV != "rv-orig-1" || res.ReapedWake != 0 || p != 1 || rep != 1 || s.abortWakeCalls != 0 {
			t.Fatalf("t1=(%+v,%v) uid=%q rv=%q err=%v p=%d rep=%d a=%d", res, err, pUID, pRV, pErr, p, rep, s.abortWakeCalls)
		}
		now += 120_000
		s.expired = []sleepRow{*row}
		r2, err := r.RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk.stats(); err != nil || r2.ReapedWake != 0 || p != 1 || rep != 1 || s.abortWakeCalls != 0 {
			t.Fatalf("t2=(%+v,%v) p=%d rep=%d a=%d", r2, err, p, rep, s.abortWakeCalls)
		}
	})

	t.Run("prep 403 keeps waking and concurrent sleeping cleans up even on CommitAwake timeout", func(t *testing.T) {
		wkA := newWK("gw-prep-403", 1, "10.4.2.94")
		sA, rA := liveRow("gw-prep-403", stPrep, 230, "", "")
		drvA := &mockDriver{name: "gke-pod-snapshot", restoreErr: &kube.APIError{StatusCode: http.StatusForbidden, Path: "/deployments", Body: "forbidden"}}
		nA := int64(9_920_000)
		if res, err := mkReaper(t, sA, drvA, wkA.client(t), nil, &nA).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedPrep != 0 || drvA.restoreCalls != 1 || sA.abortWakeCalls != 0 || rA.SleepState != stWaking {
			t.Fatalf("403=(%+v,%v) r=%d a=%d row=%+v", res, err, drvA.restoreCalls, sA.abortWakeCalls, rA)
		}
		for _, tc := range []struct {
			id        string
			commitErr error
		}{
			{"gw-prep-slp", nil},
			{"gw-prep-cto", context.DeadlineExceeded},
		} {
			wkB := newWK(tc.id, 1, "10.4.2.95")
			sB, rB := liveRow(tc.id, stPrep, 235, "", "")
			sB.commitAwakeErr = tc.commitErr
			drvB := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
				setRow(sB, rB, stSleeping, 237, wmUpgrade)
				return wkB.wakeRes(), nil
			})
			nB := int64(9_930_000)
			resB, err := mkReaper(t, sB, drvB, wkB.client(t), nil, &nB).RunExpiredTransitionReaperTick(bg)
			if rep, p, _ := wkB.stats(); (tc.commitErr == nil && (err != nil || resB.FenceRaces != 1)) || (tc.commitErr != nil && !errors.Is(err, context.DeadlineExceeded)) || sB.claimCleanupCalls != 1 || p != 1 || rep != 0 || sB.abortWakeCalls != 1 || sB.lastAbortWakeMode != wmUpgrade || rB.SleepState != stSleeping {
				t.Fatalf("%s=(%+v,%v) cln=%d p=%d rep=%d a=%d m=%q row=%+v", tc.id, resB, err, sB.claimCleanupCalls, p, rep, sB.abortWakeCalls, sB.lastAbortWakeMode, rB)
			}
		}
	})

	t.Run("pod UID swap during PostWake defers CommitAwake across all recovery paths", func(t *testing.T) {
		mkSwap := func(wk *fakeKubeWorkload, next string) *mockSupervisor {
			return &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req pwReq) (pwResp, error) {
				wk.mu.Lock()
				wk.podUID = next
				wk.mu.Unlock()
				return pwResp{Ready: true, Epoch: req.Epoch}, nil
			}}
		}
		// Expired waking (same IP, UID changes).
		wk1 := newWK("gw-uid-swap", 1, "10.4.2.98")
		wk1.podUID = "uid-before"
		s1, r1 := liveRow("gw-uid-swap", stWaking, 240, wmBoot, "")
		sup1, n1 := mkSwap(wk1, "uid-after"), int64(9_940_000)
		if res, err := mkReaper(t, s1, nil, wk1.client(t), sup1, &n1).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedWake != 0 || sup1.postWakeCalls != 1 || s1.commitAwakeCalls != 0 || s1.abortWakeCalls != 0 || r1.SleepState != stWaking {
			t.Fatalf("waking=(%+v,%v) pw=%d c=%d a=%d row=%+v", res, err, sup1.postWakeCalls, s1.commitAwakeCalls, s1.abortWakeCalls, r1)
		}
		// Expired sleeping_prep (same IP, UID changes).
		wk2 := newWK("gw-prep-uid", 1, "10.4.2.101")
		wk2.podUID = "uid-prep-orig"
		s2, r2 := liveRow("gw-prep-uid", stPrep, 270, "", "")
		drv2, sup2, n2 := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) { return wk2.wakeRes(), nil }), mkSwap(wk2, "uid-prep-new"), int64(9_970_000)
		if res, err := mkReaper(t, s2, drv2, wk2.client(t), sup2, &n2).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedPrep != 0 || sup2.postWakeCalls != 1 || s2.commitAwakeCalls != 0 || r2.SleepState != stWaking {
			t.Fatalf("prep=(%+v,%v) pw=%d c=%d row=%+v", res, err, sup2.postWakeCalls, s2.commitAwakeCalls, r2)
		}
		// reconcileStaleFreezeReplicas (same IP, UID changes).
		wk3 := newWK("gw-rec-uid", 0, "10.4.2.102")
		wk3.podUID = "uid-rec-orig"
		s3, r3 := liveRow("gw-rec-uid", stAwake, 275, wmBoot, "")
		drv3, sup3, n3 := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) { wk3.setRep(1); return wk3.wakeRes(), nil }), mkSwap(wk3, "uid-rec-new"), int64(9_975_000)
		mkReaper(t, s3, drv3, wk3.client(t), sup3, &n3).reconcileStaleFreezeReplicas("gw-rec-uid", sleepTgt{GatewayID: "gw-rec-uid", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		if sup3.postWakeCalls != 1 || s3.commitAwakeCalls != 0 || r3.SleepState != stWaking {
			t.Fatalf("rec: pw=%d c=%d row=%+v", sup3.postWakeCalls, s3.commitAwakeCalls, r3)
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping fallback claim survives inspect timeout and never blindly scales unbound replacement", func(t *testing.T) {
		// Case A: K8s inspection times out (consumes recoveryBudget), fallback DB claim uses fresh ctx, then stopped retry scales down.
		wk1 := newWK("gw-insp-fail", 1, "10.4.2.103")
		wk1.onDepGet = func(*fakeKubeWorkload) { time.Sleep(40 * time.Millisecond) }
		wk1.getStatus = http.StatusServiceUnavailable
		s1, r1 := liveRow("gw-insp-fail", stSleeping, 280, wmUpgrade, "stopped")
		n1 := int64(9_980_000)
		rep1 := mkReaper(t, s1, nil, wk1.client(t), nil, &n1, 30)
		rep1.reconcileStaleRestoreOnSleeping("gw-insp-fail", 280, wmUpgrade, sleepTgt{GatewayID: "gw-insp-fail", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		if s1.claimCleanupCalls != 1 || r1.SleepState != stWaking || r1.SleepEpoch != 281 || !isCleanupScaleDownOwner(r1.TransitionOwner) {
			t.Fatalf("after timeout: cln=%d row=%+v", s1.claimCleanupCalls, r1)
		}
		wk1.onDepGet = nil
		wk1.setGet(http.StatusOK)
		n1 += 120_000
		s1.expired = []sleepRow{*r1}
		res1, err := mkReaper(t, s1, nil, wk1.client(t), nil, &n1).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk1.stats(); err != nil || res1.ReapedWake != 1 || p != 1 || rep != 0 || s1.abortWakeCalls != 1 || r1.SleepState != stSleeping || r1.WakeMode != wmUpgrade {
			t.Fatalf("stopped retry=(%+v,%v) p=%d rep=%d a=%d row=%+v", res1, err, p, rep, s1.abortWakeCalls, r1)
		}

		// Case B: failed inspection followed by replacement Deployment B on desired-running gateway -> 0 scale PATCHes against B!
		wk2 := newWK("gw-insp-repl", 1, "10.4.2.104")
		wk2.depUID, wk2.getStatus = "dep-uid-A", http.StatusServiceUnavailable
		s2, r2 := liveRow("gw-insp-repl", stSleeping, 285, wmBoot, "running")
		n2 := int64(9_982_000)
		rep2 := mkReaper(t, s2, nil, wk2.client(t), &mockSupervisor{}, &n2)
		rep2.reconcileStaleRestoreOnSleeping("gw-insp-repl", 285, wmBoot, sleepTgt{GatewayID: "gw-insp-repl", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		wk2.setDep("dep-uid-B", "rv-B-1", 0)
		wk2.setGet(http.StatusOK)
		n2 += 120_000
		s2.expired = []sleepRow{*r2}
		res2, err := rep2.RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wk2.stats(); err != nil || p != 0 || rep != 1 || s2.abortWakeCalls != 0 || res2.ReapedWake != 1 || r2.SleepState != stAwake {
			t.Fatalf("desired-running replacement=(%+v,%v) p=%d rep=%d a=%d row=%+v", res2, err, p, rep, s2.abortWakeCalls, r2)
		}
	})

	t.Run("ambiguous AbortWake followed by healthy independent wake is not disrupted", func(t *testing.T) {
		wk := newWK("gw-indep-wake", 1, "10.4.2.104")
		s, row := liveRow("gw-indep-wake", stAwake, 292, wmSnap, "")
		drv, sup, now := &mockDriver{name: "gke-pod-snapshot"}, &mockSupervisor{}, int64(9_985_000)
		if rec := mkReaper(t, s, drv, wk.client(t), sup, &now).reconcileIfSupersededAfterScaleDown(bg, "gw-indep-wake", 290, sleepTgt{GatewayID: "gw-indep-wake", Namespace: "prod"}, defaultMaxTakeoverReconciles); rec || s.claimRecoveryCalls != 0 || drv.restoreCalls != 0 || sup.postWakeCalls != 0 || row.SleepEpoch != 292 {
			t.Fatalf("rec=%v cr=%d r=%d pw=%d row=%+v", rec, s.claimRecoveryCalls, drv.restoreCalls, sup.postWakeCalls, row)
		}
	})

	t.Run("expired cleanup revalidates stop intent and authorized Deployment UID", func(t *testing.T) {
		stoppedOwn := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-old")
		for _, tc := range []struct{ id, uid string }{{"gw-cln-rev", "dep-uid-new"}, {"gw-cln-same", "dep-uid-old"}} {
			wk := newWK(tc.id, 1, "10.4.2.105")
			wk.depUID = tc.uid
			s, row := liveRow(tc.id, stWaking, 300, wmBoot, "running", stoppedOwn)
			sup, now := &mockSupervisor{}, int64(9_990_000)
			res, err := mkReaper(t, s, nil, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg)
			if _, p, _ := wk.stats(); err != nil || res.ReapedWake != 1 || p != 0 || sup.postWakeCalls != 1 || s.commitAwakeCalls != 1 || s.abortWakeCalls != 0 || row.SleepState != stAwake {
				t.Fatalf("%s=(%+v,%v) p=%d pw=%d c=%d row=%+v", tc.id, res, err, p, sup.postWakeCalls, s.commitAwakeCalls, row)
			}
		}
		wkB := newWK("gw-cln-uid", 1, "10.4.2.106")
		wkB.depUID = "dep-uid-new"
		sB, rB := liveRow("gw-cln-uid", stWaking, 305, wmBoot, "stopped", platformstate.FormatCleanupOwner(platformstate.CleanupReasonRollback, "dep-uid-old"))
		nB := int64(9_992_000)
		resB, err := mkReaper(t, sB, nil, wkB.client(t), nil, &nB).RunExpiredTransitionReaperTick(bg)
		if rep, p, _ := wkB.stats(); err != nil || resB.ReapedWake != 1 || p != 1 || rep != 0 || sB.abortWakeCalls != 1 || rB.SleepState != stSleeping {
			t.Fatalf("stopped replaced=(%+v,%v) p=%d rep=%d a=%d row=%+v", resB, err, p, rep, sB.abortWakeCalls, rB)
		}
	})

	t.Run("crashed recovery-restore or stopped cleanup at 0 replicas resumes Restore when running", func(t *testing.T) {
		for _, tc := range []struct {
			id, owner string
			ep        int64
		}{
			{"gw-rec-crash", platformstate.TransitionOwnerRecoveryRestore, 310},
			{"gw-stop-0-run", platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-gw-stop-0-run"), 370},
		} {
			wk := newWK(tc.id, 0, "10.4.2.107")
			s, row := liveRow(tc.id, stWaking, tc.ep, wmBoot, "running", tc.owner)
			drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) { wk.setRep(1); return wk.wakeRes(), nil })
			sup, now := &mockSupervisor{}, int64(9_995_000)
			if res, err := mkReaper(t, s, drv, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedWake != 1 || drv.restoreCalls != 1 || sup.postWakeCalls != 1 || s.commitAwakeCalls != 1 || s.abortWakeCalls != 0 || row.SleepState != stAwake || row.ActiveEndpointOrigin == nil || *row.ActiveEndpointOrigin != "http://10.4.2.107:3001" {
				t.Fatalf("%s=(%+v,%v) r=%d pw=%d c=%d a=%d row=%+v", tc.id, res, err, drv.restoreCalls, sup.postWakeCalls, s.commitAwakeCalls, s.abortWakeCalls, row)
			}
		}
	})

	t.Run("Restore omitting PodUID defers when inspect fails or ambiguous", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			pods   []any
		}{
			{"503", http.StatusServiceUnavailable, nil},
			{"ambiguous", http.StatusOK, []any{readyPodItem("pod-a", "uid-a", "10.4.2.110"), readyPodItem("pod-b", "uid-b", "10.4.2.111")}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wk := newWK("gw-omit-uid", 1, "10.4.2.110")
				wk.getStatus, wk.customPods = tc.status, tc.pods
				s, row := liveRow("gw-omit-uid", stPrep, 320, "", "")
				drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
					return wakeRes{Origin: "http://10.4.2.110:3001", PodName: "pod-a"}, nil
				})
				sup, now := &mockSupervisor{}, int64(10_000_000)
				if res, err := mkReaper(t, s, drv, wk.client(t), sup, &now).RunExpiredTransitionReaperTick(bg); err != nil || res.ReapedPrep != 0 || sup.postWakeCalls != 0 || s.commitAwakeCalls != 0 || row.SleepState != stWaking {
					t.Fatalf("(%+v,%v) pw=%d c=%d row=%+v", res, err, sup.postWakeCalls, s.commitAwakeCalls, row)
				}
			})
		}
	})

	t.Run("abortStoppedRecoveryWake skips cleanup on restart during inspect", func(t *testing.T) {
		wk := newWK("gw-restart-insp", 1, "10.4.2.112")
		rootFn, setSt, _ := mutableRoot("stopped")
		wk.onDepGet = func(*fakeKubeWorkload) { setSt("running") }
		s, row := liveRow("gw-restart-insp", stWaking, 330, wmBoot, "")
		s.getRootFn = rootFn
		now := int64(10_010_000)
		mkReaper(t, s, nil, wk.client(t), nil, &now).abortStoppedRecoveryWake("gw-restart-insp", 330, platformstate.TransitionOwnerRecoveryRestore, sleepTgt{GatewayID: "gw-restart-insp", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		if _, p, _ := wk.stats(); s.claimOwnedCleanupCalls != 0 || s.claimWakingCalls != 0 || p != 0 || s.abortWakeCalls != 0 || row.SleepEpoch != 330 {
			t.Fatalf("oc=%d cw=%d p=%d a=%d row=%+v", s.claimOwnedCleanupCalls, s.claimWakingCalls, p, s.abortWakeCalls, row)
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping binds Dep A UID so Dep B is never scaled", func(t *testing.T) {
		wk := newWK("gw-bind-uid", 1, "10.4.2.113")
		wk.depUID, wk.depRV, wk.patchStatus = "dep-uid-A", "rv-A-1", http.StatusInternalServerError
		s, row := liveRow("gw-bind-uid", stSleeping, 340, wmBoot, "running")
		now := int64(10_020_000)
		r := mkReaper(t, s, nil, wk.client(t), nil, &now)
		r.reconcileStaleRestoreOnSleeping("gw-bind-uid", 340, wmBoot, sleepTgt{GatewayID: "gw-bind-uid", Namespace: "prod"}, defaultMaxTakeoverReconciles)
		if s.claimCleanupCalls != 1 || row.TransitionOwner == nil {
			t.Fatalf("cln=%d row=%+v", s.claimCleanupCalls, row)
		}
		if ok, reason, uid := platformstate.ParseCleanupOwner(*row.TransitionOwner); !ok || reason != platformstate.CleanupReasonSleepingCleanup || uid != "dep-uid-A" {
			t.Fatalf("owner=%q", *row.TransitionOwner)
		}
		now += 120_000
		wk.setDep("dep-uid-B", "rv-B-1", http.StatusOK)
		s.expired = []sleepRow{*row}
		res, err := r.RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk.stats(); err != nil || p != 1 || s.abortWakeCalls != 0 {
			t.Fatalf("(%+v,%v) p=%d a=%d row=%+v", res, err, p, s.abortWakeCalls, row)
		}
	})

	t.Run("post-Restore root read error or parent cancel still runs sleeping cleanup", func(t *testing.T) {
		// Root read error after Restore (even when parent ctx is also cancelled).
		wk1 := newWK("gw-root-err", 0, "10.4.2.114")
		var rc atomic.Int32
		s1, r1 := liveRow("gw-root-err", stPrep, 350, "", "")
		pCtx1, cancel1 := context.WithCancel(bg)
		s1.getRootFn = func(id string) (*platformstate.GatewayRoot, error) {
			if rc.Add(1) == 1 {
				return &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: "running"}, nil
			}
			return nil, errors.New("pg root err")
		}
		drv1 := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) {
			wk1.setRep(1)
			setRow(s1, r1, stSleeping, 352, wmUpgrade)
			cancel1()
			return wk1.wakeRes(), nil
		})
		n1 := int64(10_030_000)
		_, err1 := mkReaper(t, s1, drv1, wk1.client(t), nil, &n1).RunExpiredTransitionReaperTick(pCtx1)
		if rep, p, _ := wk1.stats(); err1 == nil || s1.claimCleanupCalls != 1 || p != 1 || rep != 0 || s1.abortWakeCalls != 1 || s1.lastAbortWakeMode != wmUpgrade || r1.SleepState != stSleeping {
			t.Fatalf("rootErr=%v cln=%d p=%d rep=%d a=%d m=%q row=%+v", err1, s1.claimCleanupCalls, p, rep, s1.abortWakeCalls, s1.lastAbortWakeMode, r1)
		}

		// Parent context cancel after delayed Restore scale-up.
		wk2 := newWK("gw-cancel-slp", 0, "10.4.2.122")
		s2, r2 := liveRow("gw-cancel-slp", stPrep, 390, "", "")
		pCtx, cancel := context.WithCancel(bg)
		drv2 := restoreDrv(func(ctx context.Context, _ sleepTgt) (wakeRes, error) {
			wk2.setRep(1)
			setRow(s2, r2, stSleeping, 392, wmUpgrade)
			cancel()
			<-ctx.Done()
			return wakeRes{}, ctx.Err()
		})
		n2 := int64(10_070_000)
		_, err2 := mkReaper(t, s2, drv2, wk2.client(t), nil, &n2).RunExpiredTransitionReaperTick(pCtx)
		if rep, p, _ := wk2.stats(); !errors.Is(err2, context.Canceled) || s2.claimCleanupCalls != 1 || p != 1 || rep != 0 || s2.abortWakeCalls != 1 || s2.lastAbortWakeMode != wmUpgrade {
			t.Fatalf("cancelErr=%v cln=%d p=%d rep=%d a=%d m=%q row=%+v", err2, s2.claimCleanupCalls, p, rep, s2.abortWakeCalls, s2.lastAbortWakeMode, r2)
		}
	})

	t.Run("stopped cleanup revalidates intent after ClaimExpiredWaking", func(t *testing.T) {
		wk := newWK("gw-post-claim", 1, "10.4.2.121")
		rootFn, setSt, _ := mutableRoot("stopped")
		s, row := liveRow("gw-post-claim", stWaking, 380, wmBoot, "", platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, wk.depUID))
		s.getRootFn = rootFn
		s.claimWakingFn = func(_ string, ep int64) (int64, error) {
			s.mu.Lock()
			row.SleepEpoch = ep + 1
			next := row.SleepEpoch
			s.mu.Unlock()
			setSt("running")
			return next, nil
		}
		now := int64(10_060_000)
		res, err := mkReaper(t, s, nil, wk.client(t), &mockSupervisor{}, &now).RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk.stats(); err != nil || p != 0 || s.abortWakeCalls != 0 || res.ReapedWake != 1 || s.commitAwakeCalls != 1 || row.SleepState != stAwake {
			t.Fatalf("(%+v,%v) p=%d a=%d c=%d row=%+v", res, err, p, s.abortWakeCalls, s.commitAwakeCalls, row)
		}
	})

	t.Run("stopped cleanup skips AbortWake and recovers when restarted during scale-to-0 wait", func(t *testing.T) {
		for _, tc := range []struct {
			id    string
			owner string
		}{
			{"gw-re-scale-cln", platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-gw-re-scale-cln")},
			{"gw-re-scale-ord", ""},
		} {
			wk := newWK(tc.id, 1, "10.4.2.124")
			rootFn, setSt, _ := mutableRoot("stopped")
			wk.onDepPatch = func(f *fakeKubeWorkload) bool { setSt("running"); f.setRep(0); return true }
			s, row := liveRow(tc.id, stWaking, 410, wmBoot, "", tc.owner)
			s.getRootFn = rootFn
			drv := restoreDrv(func(context.Context, sleepTgt) (wakeRes, error) { wk.setRep(1); return wk.wakeRes(), nil })
			sup, now := &mockSupervisor{}, int64(10_090_000)
			r := mkReaper(t, s, drv, wk.client(t), sup, &now)
			if r1, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r1.ReapedWake != 0 || s.abortWakeCalls != 0 || row.SleepState != stWaking || !isCleanupScaleDownOwner(row.TransitionOwner) {
				t.Fatalf("%s t1=(%+v,%v) a=%d row=%+v", tc.id, r1, err, s.abortWakeCalls, row)
			}
			now += 120_000
			s.expired = []sleepRow{*row}
			if r2, err := r.RunExpiredTransitionReaperTick(bg); err != nil || r2.ReapedWake != 1 || s.abortWakeCalls != 0 || drv.restoreCalls != 1 || sup.postWakeCalls != 1 || s.commitAwakeCalls != 1 || row.SleepState != stAwake {
				t.Fatalf("%s t2=(%+v,%v) a=%d r=%d pw=%d c=%d row=%+v", tc.id, r2, err, s.abortWakeCalls, drv.restoreCalls, sup.postWakeCalls, s.commitAwakeCalls, row)
			}
		}
	})

	t.Run("recovery-restore with unready pod retains recovery ownership", func(t *testing.T) {
		wk := newWK("gw-rec-pending", 1, "10.4.2.123")
		wk.podPhase, wk.podReady = "Pending", false
		s, row := liveRow("gw-rec-pending", stWaking, 400, wmBoot, "running", platformstate.TransitionOwnerRecoveryRestore)
		now := int64(10_080_000)
		res, err := mkReaper(t, s, nil, wk.client(t), &mockSupervisor{}, &now).RunExpiredTransitionReaperTick(bg)
		if _, p, _ := wk.stats(); err != nil || res.ReapedWake != 0 || p != 0 || s.abortWakeCalls != 0 || row.SleepState != stWaking || row.SleepEpoch != 401 || row.TransitionOwner == nil || !platformstate.IsRecoveryRestoreOwner(*row.TransitionOwner) {
			t.Fatalf("(%+v,%v) p=%d a=%d row=%+v", res, err, p, s.abortWakeCalls, row)
		}
	})
}

func TestIdleSleepFailedFreezeRespectsCurrentLease(t *testing.T) {
	for _, tc := range []struct {
		owner, status string
		want          int
	}{
		{"leader", "lost-prepare", 1}, {"leader", "running", 1}, {"successor", "running", 0}, {"leader", "stopped", 0}, {"leader", "stop-during-read", 0},
	} {
		t.Run(tc.owner+"-"+tc.status, func(t *testing.T) {
			const now = int64(1798220000000)
			cand := makeIdleCandidate("iso", "builder", now-20*60_000)
			cand.SleepState.LastSeenPosts = map[string]string{"dm": "prior"}
			root := cand.Root
			root.DesiredStatus = tc.status
			if tc.status == "lost-prepare" {
				root.DesiredStatus = "running"
			}
			deadline := now + 5000
			store := &fakeReaperStore{candidates: []SleepCandidate{cand}, roots: map[string]*platformstate.GatewayRoot{"iso": &root},
				liveStates: map[string]*platformstate.GatewaySleepState{"iso": {GatewayID: "iso", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 11, TransitionOwner: &tc.owner, TransitionDeadlineAt: &deadline}}}
			boundary := now - 150
			store.liveStates["iso"].ReplayFromMs = &boundary
			if tc.status == "stop-during-read" {
				root.DesiredStatus = "running"
				store.getSleepStateFn = func(id string) (*platformstate.GatewaySleepState, error) {
					stopped := root
					stopped.DesiredStatus = "paused"
					store.roots[id] = &stopped
					return store.liveStates[id], nil
				}
			}
			sup := &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if tc.status == "lost-prepare" && req.LastSeenPostByChannel["dm"] != "prior" {
					t.Errorf("missing prior cursor: %v", req.LastSeenPostByChannel)
				}
				if req.SleptAtMs != boundary || req.WokeAtMs != 1798220005000 {
					t.Errorf("resume from %d, want %d", req.SleptAtMs, boundary)
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			}}
			if tc.status == "lost-prepare" {
				sup.prepareFn = func(sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
					return sleepdriver.PrepareSleepResponse{}, context.DeadlineExceeded
				}
			}
			reaper := NewSleepReaper(SleepReaperDeps{Store: store, Driver: &mockDriver{name: "gke-pod-snapshot", freezeErr: errors.New("freeze failed")}, Supervisor: sup, OwnerIdentity: "leader", Now: func() time.Time { return time.UnixMilli(now) }})
			if res, err := reaper.RunIdleSleepTick(t.Context()); err != nil || res.Failed != 1 || sup.postWakeCalls != tc.want || store.abortPrepCalls != tc.want {
				t.Fatalf("tick=%+v err=%v resumes=%d aborts=%d", res, err, sup.postWakeCalls, store.abortPrepCalls)
			}
		})
	}
}

func TestWarmReaperRejectsTerminatingBarePod(t *testing.T) {
	pod := &sleepdriver.GatewayPodInfo{UID: "uid-2", Terminating: true}
	if readyForWake(sleepdriver.GatewayWorkloadStatus{ActivePods: 1, ActivePod: pod, ReadyPod: pod}) {
		t.Fatal("terminating writer passed wake confirmation")
	}
}

func TestWarmReaperConfirmsBarePod(t *testing.T) {
	item := readyPodItem("octogee-warm-slot2", "uid-2", "10.0.0.55")
	item["metadata"].(map[string]any)["labels"] = map[string]string{"app": "octogee-gateway", "gateway-id": "gw-a", "gateway-instance": "gw-a", "octogee.ai/pool-state": "claimed", "octogee.ai/warm-pool": "s", "octogee.ai/warm-slot": "slot2"}
	client := newFakeReaperKubeClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/test/pods" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{item}})
			return
		}
		http.NotFound(w, r)
	}), "test")
	store, row := liveRow("gw-a", stWaking, 4, platformstate.WakeModeSnapshot, "running")
	row.SleepDriver = platformstate.SleepDriverWarmPoolGCS
	row.SnapshotRef = new("gs://homes/homes/gw-a/sleep-e3.tar.zst")
	store.roots["gw-a"].EphemeralWriter = map[string]any{"podName": "octogee-warm-slot2", "podUid": "uid-2"}
	store.roots["gw-a"].DesiredRelease = 8
	row.SnapshotRelease = new(int64(7))
	store.expired[0] = *row
	now := time.UnixMilli(1000)
	fail := true
	sup := &mockSupervisor{postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		if req.WakeMode != platformstate.WakeModeColdUpgrade {
			t.Errorf("recovered PostWake mode=%q across releases", req.WakeMode)
		}
		if fail {
			return sleepdriver.PostWakeResponse{}, errors.New("transient PostWake failure")
		}
		return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-2"}, nil
	}}
	reaper := NewSleepReaper(SleepReaperDeps{Store: store, Driver: &mockDriver{name: row.SleepDriver}, Supervisor: sup, KubeClient: client, Namespace: "test", EdgePort: 3001, PrepLeaseMs: 100, Now: func() time.Time { return now }})
	st, err := sleepdriver.InspectGatewayWorkload(t.Context(), client, "test", "gw-a", 3001)
	if err != nil || st.ReadyPod == nil || st.AmbiguousRollout || st.DeploymentExists {
		t.Fatalf("unexpected workload %+v, err=%v", st, err)
	}
	if _, ok := reaper.confirmPodBeforeCommit(t.Context(), "gw-a", "uid-1", ""); ok {
		t.Error("accepted previous UID")
	}
	if origin, ok := reaper.confirmPodBeforeCommit(t.Context(), "gw-a", "uid-2", ""); !ok || origin != "http://10.0.0.55:3001" {
		t.Errorf("reaper rejected verified bare pod, origin=%q", origin)
	}
	res, err := reaper.RunExpiredTransitionReaperTick(t.Context())
	if err != nil || res.ReapedWake != 0 || row.SleepState != stWaking || row.SleepEpoch != 5 || row.TransitionDeadlineAt == nil || *row.TransitionDeadlineAt <= now.UnixMilli() || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 || sup.postWakeCalls != 1 || row.SnapshotRef == nil {
		t.Fatalf("failed PostWake did not retain the lease: %+v err=%v", row, err)
	}
	fail = false
	now = now.Add(101 * time.Millisecond)
	store.expired[0] = *row
	res, err = reaper.RunExpiredTransitionReaperTick(t.Context())
	if len(store.warmCommitNames) != 1 || store.warmCommitNames[0] != "octogee-warm-slot2" || store.warmCommitUIDs[0] != "uid-2" || store.commitAwakeAttempts != 1 {
		t.Fatalf("wrong wake commit: %v %v attempts=%d", store.warmCommitNames, store.warmCommitUIDs, store.commitAwakeAttempts)
	}
	if err != nil || res.ReapedWake != 1 || row.SleepState != stAwake || sup.postWakeCalls != 2 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 1 || store.lastCommitAwakeOrigin != "http://10.0.0.55:3001" {
		t.Fatalf("reap=%+v post=%d row=%+v err=%v", res, sup.postWakeCalls, row, err)
	}
}

func TestWarmReaperLostFreezeFencePreservesHome(t *testing.T) {
	now := int64(1798216900000)
	store, _ := staleStore("gw-a", stWaking, 4, platformstate.WakeModeSnapshot, stWaking, now)
	store.candidates[0].SleepState.SleepDriver = platformstate.SleepDriverWarmPoolGCS
	driver := &mockDriver{name: platformstate.SleepDriverWarmPoolGCS}
	r := mkReaper(t, store, driver, nil, &mockSupervisor{}, &now)
	_, err := r.RunIdleSleepTick(t.Context())
	if err != nil || driver.freezeCalls != 1 || driver.deleteCalls != 0 || driver.restoreCalls != 0 {
		t.Fatalf("freeze=%d deletes=%d restores=%d err=%v", driver.freezeCalls, driver.deleteCalls, driver.restoreCalls, err)
	}
}

func TestWarmReaperPromotionDuringTakeover(t *testing.T) {
	const id = "gw-a"
	store, row := liveRow(id, stWaking, 4, platformstate.WakeModeSnapshot, "running")
	row.SleepDriver = platformstate.SleepDriverWarmPoolGCS
	row.SnapshotRef = new("gs://homes/homes/gw-a/sleep-e3.tar.zst")
	row.TransitionOwner = new("warm:restoring")
	store.expired[0] = *row
	var promoted, deleted atomic.Bool
	store.claimWakingFn = func(_ string, ep int64) (int64, error) {
		promoted.Store(true)
		row.TransitionOwner = &store.lastClaimOwner
		store.roots[id].EphemeralWriter = map[string]any{"podName": "octogee-warm-slot2", "podUid": "uid-2"}
		row.SleepEpoch = ep + 1
		return row.SleepEpoch, nil
	}
	client := newFakeReaperKubeClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "DELETE" && req.URL.Path == "/api/v1/namespaces/prod/pods/octogee-warm-slot2" {
			deleted.Store(true)
			w.WriteHeader(200)
			return
		}
		if req.URL.Path != "/api/v1/namespaces/prod/pods" {
			http.NotFound(w, req)
			return
		}
		items := []any{}
		if promoted.Load() {
			pod := readyPodItem("octogee-warm-slot2", "uid-2", "10.0.0.55")
			pod["metadata"].(map[string]any)["labels"] = map[string]string{"app": "octogee-gateway", "gateway-id": id, "gateway-instance": id, "octogee.ai/pool-state": "claimed", "octogee.ai/warm-pool": "s", "octogee.ai/warm-slot": "slot2"}
			pod["metadata"].(map[string]any)["resourceVersion"] = "17"
			pod["status"].(map[string]any)["conditions"] = []any{}
			items = append(items, pod)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}), "prod")
	now := int64(100000)
	r := mkReaper(t, store, &retainedHomeDriver{mockDriver: &mockDriver{name: row.SleepDriver}, exists: true}, client, &mockSupervisor{}, &now)
	if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || !promoted.Load() || row.TransitionOwner == nil || *row.TransitionOwner != "warm:restoring" || row.SleepState != stWaking || store.abortWakeCalls != 0 {
		t.Fatalf("promotion lost during takeover: state=%s owner=%s aborts=%d err=%v", row.SleepState, store.lastClaimOwner, store.abortWakeCalls, err)
	}
	store.claimWakingFn = nil
	row.TransitionDeadlineAt = new(now + 90000)
	store.expired[0] = *row
	now += 200000
	if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || !deleted.Load() {
		t.Fatalf("stalled slot retained: %v", err)
	}
}

func TestWarmReaperInterruptedClaim(t *testing.T) {
	for _, scenario := range []string{"claiming", "unready", "unready without archive", "lost commit", "lost response"} {
		t.Run(scenario, func(t *testing.T) { testWarmInterruptedClaim(t, scenario) })
	}
}

func testWarmInterruptedClaim(t *testing.T, scenario string) {
	const id = "gw-a"
	store, row := liveRow(id, stWaking, 4, platformstate.WakeModeSnapshot, "running")
	row.SleepDriver = platformstate.SleepDriverWarmPoolGCS
	row.SnapshotRef = new("gs://homes/homes/gw-a/sleep-e3.tar.zst")
	store.expired[0] = *row
	now := int64(100000)
	pod := readyPodItem("octogee-warm-slot2", "uid-2", "10.0.0.55")
	meta := pod["metadata"].(map[string]any)
	meta["resourceVersion"] = "20"
	meta["labels"] = map[string]string{"app": "octogee-gateway", "gateway-id": id, "octogee.ai/claiming-instance": id, "octogee.ai/pool-state": "claiming", "octogee.ai/warm-pool": "s", "octogee.ai/warm-slot": "slot2"}
	if scenario != "claiming" {
		meta["labels"] = map[string]string{"app": "octogee-gateway", "gateway-id": id, "gateway-instance": id, "octogee.ai/pool-state": "claimed", "octogee.ai/warm-pool": "s", "octogee.ai/warm-slot": "slot2"}
		pod["status"].(map[string]any)["conditions"] = []any{}
		store.roots[id].EphemeralWriter = map[string]any{"podUid": "uid-2", "podName": "octogee-warm-slot2"}
		row.TransitionOwner = new("warm:restoring")
		row.TransitionDeadlineAt = new(now - 1)
		if scenario == "unready without archive" {
			row.SnapshotRef = nil
		}
		store.expired[0] = *row
	}
	deleted := false
	client := newFakeReaperKubeClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/prod/pods":
			items := []any{}
			if !deleted {
				items = append(items, pod)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/api/v1/namespaces/prod/pods/octogee-warm-slot2":
			var opts struct{ Preconditions map[string]string }
			if r.Method != "DELETE" || json.NewDecoder(r.Body).Decode(&opts) != nil || opts.Preconditions["uid"] != "uid-2" || opts.Preconditions["resourceVersion"] != "20" {
				t.Errorf("unfenced claim cleanup: %v", opts)
			}
			deleted = true
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}), "prod")
	sup := &mockSupervisor{}
	driver := &retainedHomeDriver{mockDriver: &mockDriver{name: row.SleepDriver}}
	r := mkReaper(t, store, driver, client, sup, &now, 100)
	if scenario == "lost commit" || scenario == "lost response" {
		pod["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
		driver.exists = true
		if scenario == "lost commit" {
			store.commitAwakeErr = errors.New("commit failed")
		}
		sup.postWakeFn = func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
			if scenario == "lost response" {
				return sleepdriver.PostWakeResponse{}, errors.New("response lost")
			}
			return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "uid-2"}, nil
		}
		_, _ = r.RunExpiredTransitionReaperTick(t.Context())
		if row.SleepState != stWaking || sup.postWakeCalls != 1 || scenario == "lost commit" && store.commitAwakeAttempts != 1 {
			t.Fatalf("expected interrupted PostWake: %+v calls=%d commits=%d", row, sup.postWakeCalls, store.commitAwakeCalls)
		}
		pod["status"].(map[string]any)["conditions"] = []any{}
		store.expired[0] = *row
		now += 301
		if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || deleted || row.SleepState != stWaking {
			t.Fatalf("discarded resumed writer: deleted=%t err=%v", deleted, err)
		}
		return
	}
	if scenario != "claiming" {
		if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || deleted || store.claimWakingCalls != 0 {
			t.Fatalf("premature discard: err=%v deleted=%t", err, deleted)
		}
		now += 101
		if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || deleted || store.claimWakingCalls != 0 {
			t.Fatalf("discarded only home: err=%v deleted=%t", err, deleted)
		}
		if scenario == "unready without archive" {
			return
		}
		driver.exists = true
	}
	if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || !deleted || row.SleepState != stWaking || sup.postWakeCalls != 0 {
		t.Fatalf("err=%v deleted=%t state=%v postWake=%d", err, deleted, row.SleepState, sup.postWakeCalls)
	}
	now += 101
	store.expired[0] = *row
	if _, err := r.RunExpiredTransitionReaperTick(t.Context()); err != nil || row.SleepState != stSleeping || row.WakeMode != platformstate.WakeModeSnapshot || row.SnapshotRef == nil {
		t.Fatalf("err=%v row=%+v", err, row)
	}
}
