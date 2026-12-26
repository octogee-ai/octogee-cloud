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

type fakeReaperStore struct {
	mu                     sync.Mutex
	candidates             []SleepCandidate
	roots                  map[string]*platformstate.GatewayRoot
	getRootFn              func(gatewayID string) (*platformstate.GatewayRoot, error)
	getSleepStateFn        func(gatewayID string) (*platformstate.GatewaySleepState, error)
	liveStates             map[string]*platformstate.GatewaySleepState
	expired                []platformstate.GatewaySleepState
	dueWakes               []platformstate.GatewaySleepState
	authoritativeNextWake  *int64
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

func (s *fakeReaperStore) ClaimExpiredSleepPrep(_ context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimPrepCalls++
	s.claimPrepNowMs = append(s.claimPrepNowMs, nowMs)
	if s.claimPrepFenceMismatch {
		return 0, &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
			Fence:    "sleepState",
			Expected: platformstate.SleepStateSleepingPrep,
			Actual:   platformstate.SleepStateSleeping,
		}
	}
	newEpoch := expectedEpoch + 1
	if s.liveStates != nil {
		if st, ok := s.liveStates[gatewayID]; ok && st != nil {
			if st.SleepState != platformstate.SleepStateSleepingPrep || st.SleepEpoch != expectedEpoch {
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: platformstate.SleepStateSleepingPrep,
					Actual:   st.SleepState,
				}
			}
			st.SleepState = platformstate.SleepStateWaking
			st.SleepEpoch = newEpoch
			st.WakeMode = platformstate.WakeModeColdBoot
			o := owner
			st.TransitionOwner = &o
			dl := deadlineMs
			st.TransitionDeadlineAt = &dl
		}
	}
	return newEpoch, nil
}

func (s *fakeReaperStore) ClaimExpiredWaking(ctx context.Context, gatewayID string, expectedEpoch int64, owner string, nowMs, deadlineMs int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.claimWakingCalls++
	fn := s.claimWakingFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID, expectedEpoch)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch ||
			(st.TransitionDeadlineAt != nil && *st.TransitionDeadlineAt > nowMs) {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return 0, &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateWaking,
				Actual:   actual,
			}
		}
		st.SleepEpoch++
		o := owner
		st.TransitionOwner = &o
		dl := deadlineMs
		st.TransitionDeadlineAt = &dl
		return st.SleepEpoch, nil
	}
	return expectedEpoch + 1, nil
}

func (s *fakeReaperStore) ClaimOwnedCleanup(ctx context.Context, gatewayID string, expectedEpoch int64, expectedOwner, cleanupOwner string, _, deadlineMs int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.claimOwnedCleanupCalls++
	fn := s.claimOwnedCleanupFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID, expectedEpoch, expectedOwner, cleanupOwner)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		curOwner := ""
		if st != nil && st.TransitionOwner != nil {
			curOwner = *st.TransitionOwner
		}
		if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch || curOwner != expectedOwner {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return 0, &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateWaking,
				Actual:   actual,
			}
		}
		st.SleepEpoch++
		o := cleanupOwner
		st.TransitionOwner = &o
		dl := deadlineMs
		st.TransitionDeadlineAt = &dl
		return st.SleepEpoch, nil
	}
	return expectedEpoch + 1, nil
}

func (s *fakeReaperStore) ClaimRecoveryWake(_ context.Context, gatewayID, expectedState string, expectedEpoch int64, owner string, _, _ int64) (int64, error) {
	s.mu.Lock()
	s.claimRecoveryCalls++
	fn := s.claimRecoveryFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID, expectedState, expectedEpoch)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		if st == nil || st.SleepState != expectedState || st.SleepEpoch != expectedEpoch || isCleanupScaleDownOwner(st.TransitionOwner) {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return 0, &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: expectedState,
				Actual:   actual,
			}
		}
		st.SleepState = platformstate.SleepStateWaking
		st.SleepEpoch++
		if st.WakeMode != platformstate.WakeModeColdUpgrade {
			st.WakeMode = platformstate.WakeModeColdBoot
		}
		o := owner
		st.TransitionOwner = &o
		return st.SleepEpoch, nil
	}
	return expectedEpoch + 1, nil
}

func (s *fakeReaperStore) ClaimSleepingCleanup(ctx context.Context, gatewayID string, expectedSleepingEpoch int64, owner string, _, _ int64) (int64, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	s.mu.Lock()
	s.claimCleanupCalls++
	fn := s.claimCleanupFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID, expectedSleepingEpoch, owner)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		if st == nil || st.SleepState != platformstate.SleepStateSleeping || st.SleepEpoch != expectedSleepingEpoch {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return 0, "", &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleeping,
				Actual:   actual,
			}
		}
		st.SleepState = platformstate.SleepStateWaking
		st.SleepEpoch++
		if st.WakeMode == "" {
			st.WakeMode = platformstate.WakeModeColdBoot
		}
		o := owner
		st.TransitionOwner = &o
		return st.SleepEpoch, st.WakeMode, nil
	}
	return expectedSleepingEpoch + 1, platformstate.WakeModeColdBoot, nil
}

func (s *fakeReaperStore) BindCleanupOwner(ctx context.Context, gatewayID string, expectedEpoch int64, reason, deploymentUID string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.bindCleanupCalls++
	fn := s.bindCleanupFn
	if fn != nil {
		s.mu.Unlock()
		return fn(gatewayID, expectedEpoch, reason, deploymentUID)
	}
	defer s.mu.Unlock()
	unbound := platformstate.FormatCleanupOwner(reason, "")
	bound := platformstate.FormatCleanupOwner(reason, deploymentUID)
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		curOwner := ""
		if st != nil && st.TransitionOwner != nil {
			curOwner = *st.TransitionOwner
		}
		if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch || (curOwner != unbound && curOwner != bound) {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return 0, &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateWaking,
				Actual:   actual,
			}
		}
		st.SleepEpoch++
		o := bound
		st.TransitionOwner = &o
		return st.SleepEpoch, nil
	}
	return expectedEpoch + 1, nil
}

func (s *fakeReaperStore) CommitAwake(ctx context.Context, gatewayID string, expectedEpoch int64, origin string, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitAwakeErr != nil {
		return s.commitAwakeErr
	}
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateWaking,
				Actual:   actual,
			}
		}
		st.SleepState = platformstate.SleepStateAwake
		st.TransitionOwner = nil
		o := origin
		st.ActiveEndpointOrigin = &o
	}
	s.commitAwakeCalls++
	s.lastCommitAwakeEpoch = expectedEpoch
	s.lastCommitAwakeOrigin = origin
	return nil
}

func (s *fakeReaperStore) AbortWake(ctx context.Context, gatewayID string, expectedEpoch, _ int64, wakeMode, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	fn := s.abortWakeFn
	if fn != nil {
		s.mu.Unlock()
		return fn(ctx, gatewayID, expectedEpoch, wakeMode)
	}
	defer s.mu.Unlock()
	if s.liveStates != nil {
		st := s.liveStates[gatewayID]
		if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch {
			actual := ""
			if st != nil {
				actual = st.SleepState
			}
			return &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateWaking,
				Actual:   actual,
			}
		}
		st.SleepState = platformstate.SleepStateSleeping
		st.TransitionOwner = nil
		if st.WakeMode != platformstate.WakeModeColdUpgrade {
			st.WakeMode = wakeMode
		}
		wakeMode = st.WakeMode
	}
	s.abortWakeCalls++
	s.lastAbortWakeEpoch = expectedEpoch
	s.lastAbortWakeMode = wakeMode
	return nil
}

func (s *fakeReaperStore) ListExpiredTransitions(_ context.Context, _ int64, _ int) ([]platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]platformstate.GatewaySleepState(nil), s.expired...), nil
}

func (s *fakeReaperStore) ListDueScheduledWakes(_ context.Context, _ int64, _ int) ([]platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
		Store:      store,
		Driver:     drv,
		Supervisor: sup,
		Now:        func() time.Time { return time.UnixMilli(now) },
	})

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

func TestExpiredSleepPrepRestoreTimeoutAndPostWakeFailureWakingExpiry(t *testing.T) {
	t.Run("rowCtx timeout during Restore leaves row in waking instead of calling AbortWake", func(t *testing.T) {
		live := map[string]*platformstate.GatewaySleepState{
			"gw-timeout": {
				GatewayID:  "gw-timeout",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 7,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-timeout"]},
		}
		var sawDeadlineExceeded atomic.Bool
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(ctx context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					sawDeadlineExceeded.Store(true)
				}
				return sleepdriver.WakeResult{}, ctx.Err()
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:       store,
			Driver:      drv,
			Supervisor:  &mockSupervisor{},
			PrepLeaseMs: 40,
			Now:         func() time.Time { return time.UnixMilli(3_000_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil {
			t.Fatalf("RunExpiredTransitionReaperTick: %v", err)
		}
		if res.ReapedPrep != 0 || drv.restoreCalls != 1 || !sawDeadlineExceeded.Load() ||
			store.claimPrepCalls != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 ||
			live["gw-timeout"].SleepState != platformstate.SleepStateWaking || live["gw-timeout"].SleepEpoch != 8 {
			t.Fatalf("timeout reap = %+v restore=%d deadline=%v claims=%d abortWake=%d commitAwake=%d live=%+v",
				res, drv.restoreCalls, sawDeadlineExceeded.Load(), store.claimPrepCalls, store.abortWakeCalls, store.commitAwakeCalls, live["gw-timeout"])
		}
	})

	t.Run("PostWake failure on tick 1 followed by waking-expiry tick 2 retries PostWake and commits awake instead of AbortWake", func(t *testing.T) {
		live := map[string]*platformstate.GatewaySleepState{
			"gw-pw": {
				GatewayID:  "gw-pw",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 20,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-pw"]},
		}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		var postAttempts atomic.Int32
		var postMu sync.Mutex
		var postEpochs []int64
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				postMu.Lock()
				postEpochs = append(postEpochs, req.Epoch)
				postMu.Unlock()
				if postAttempts.Add(1) == 1 {
					return sleepdriver.PostWakeResponse{}, errors.New("transient supervisor error")
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		nowMs := int64(4_000_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(nowMs) },
		})

		// Tick 1: expired sleeping_prep -> ClaimExpiredSleepPrep (epoch 21) -> Restore succeeds -> PostWake fails -> stays in waking.
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if res1.ReapedPrep != 0 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 ||
			live["gw-pw"].SleepState != platformstate.SleepStateWaking || live["gw-pw"].SleepEpoch != 21 {
			t.Fatalf("tick 1 = %+v abortWake=%d commitAwake=%d live=%+v", res1, store.abortWakeCalls, store.commitAwakeCalls, live["gw-pw"])
		}

		// Tick 2: advance clock past waking lease expiry and reload from persisted row ->
		// ClaimExpiredWaking bumps to epoch 22, retries PostWake with epoch 22, and commits awake.
		nowMs += 120_000
		store.expired = []platformstate.GatewaySleepState{*live["gw-pw"]}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		postMu.Lock()
		gotEpochs := append([]int64(nil), postEpochs...)
		postMu.Unlock()
		if res2.ReapedWake != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 1 || store.lastCommitAwakeEpoch != 22 ||
			live["gw-pw"].SleepState != platformstate.SleepStateAwake ||
			len(gotEpochs) != 2 || gotEpochs[0] != 21 || gotEpochs[1] != 22 {
			t.Fatalf("tick 2 = %+v abortWake=%d commitAwake=%d epoch=%d postEpochs=%v live=%+v",
				res2, store.abortWakeCalls, store.commitAwakeCalls, store.lastCommitAwakeEpoch, gotEpochs, live["gw-pw"])
		}
	})

	t.Run("without KubeClient a successful Restore + PostWake failure followed by rejected 403 retry Restore retains waking", func(t *testing.T) {
		live := map[string]*platformstate.GatewaySleepState{
			"gw-nokube": {
				GatewayID:  "gw-nokube",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 60,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-nokube"]},
		}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed")
			},
		}
		nowMs := int64(4_500_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(nowMs) },
		})

		// Tick 1: Restore starts a live pod, PostWake fails -> stays in waking (epoch 61).
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res1.ReapedPrep != 0 || store.abortWakeCalls != 0 || drv.restoreCalls != 1 ||
			live["gw-nokube"].SleepState != platformstate.SleepStateWaking || live["gw-nokube"].SleepEpoch != 61 {
			t.Fatalf("tick 1 = (%+v, %v) abortWake=%d restore=%d live=%+v", res1, err, store.abortWakeCalls, drv.restoreCalls, live["gw-nokube"])
		}

		// Tick 2: advance clock past lease expiry and reload persisted row; retry Restore gets 403 Forbidden ->
		// without KubeClient we cannot confirm the original pod stopped, so AbortWake MUST NOT be called.
		nowMs += 120_000
		drv.restoreErr = &kube.APIError{StatusCode: http.StatusForbidden, Path: "/apis/apps/v1/namespaces/default/deployments/octogee-gateway-gw-nokube", Body: "forbidden"}
		store.expired = []platformstate.GatewaySleepState{*live["gw-nokube"]}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 0 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 || drv.restoreCalls != 2 ||
			live["gw-nokube"].SleepState != platformstate.SleepStateWaking || live["gw-nokube"].SleepEpoch != 62 {
			t.Fatalf("tick 2 = (%+v, %v) abortWake=%d commitAwake=%d restore=%d live=%+v",
				res2, err, store.abortWakeCalls, store.commitAwakeCalls, drv.restoreCalls, live["gw-nokube"])
		}
	})

	t.Run("cross-leader stale Freeze hitting CommitSleeping fence mismatch fences recovery, forwards live epoch, and persists replacement origin", func(t *testing.T) {
		const now = int64(5_000_000)
		sharedLive := map[string]*platformstate.GatewaySleepState{
			"gw-stale": {
				GatewayID:  "gw-stale",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 11,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		storeA := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-stale", "u-1", now-1_000_000)},
			liveStates: sharedLive,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-stale"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		freezeStarted := make(chan struct{})
		resumeFreeze := make(chan struct{})
		var replicas atomic.Int32
		replicas.Store(1)
		var restoreCount atomic.Int32

		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				replicas.Store(1)
				n := restoreCount.Add(1)
				origin := "http://10.4.2.77:3001"
				if n >= 2 {
					// Compensating restore creates a replacement pod with a new IP.
					origin = "http://10.4.2.99:3001"
				}
				return sleepdriver.WakeResult{Origin: origin, PodName: "restored-" + target.GatewayID}, nil
			},
		}
		pausedDrv := &pausingFreezeDriver{
			mockDriver: drv,
			onFreeze: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				close(freezeStarted)
				<-resumeFreeze
				replicas.Store(0)
				return sleepdriver.SnapshotRef{Driver: "gke-pod-snapshot", ID: "snap-stale", Release: target.Release}, nil
			},
		}
		var postWakeEpochs []int64
		var postWakeMu sync.Mutex
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				postWakeMu.Lock()
				postWakeEpochs = append(postWakeEpochs, req.Epoch)
				postWakeMu.Unlock()
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		leaderA := NewSleepReaper(SleepReaperDeps{
			Store:      storeA,
			Driver:     pausedDrv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		var releaseFreezeOnce sync.Once
		releaseFreeze := func() { releaseFreezeOnce.Do(func() { close(resumeFreeze) }) }
		defer releaseFreeze()

		doneA := make(chan IdleSleepResult, 1)
		go func() {
			r, _ := leaderA.RunIdleSleepTick(context.Background())
			doneA <- r
		}()
		select {
		case <-freezeStarted:
		case res := <-doneA:
			t.Fatalf("leaderA completed before entering Freeze: %+v", res)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for leaderA to enter Freeze")
		}

		// Leader B reaps expired sleeping_prep (11 -> waking 12 -> awake 12 at 10.4.2.77).
		storeB := &fakeReaperStore{
			liveStates: sharedLive,
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-stale", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 11},
			},
		}
		leaderB := NewSleepReaper(SleepReaperDeps{
			Store:      storeB,
			Driver:     drv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(now + 120_000) },
		})
		if _, err := leaderB.RunExpiredTransitionReaperTick(context.Background()); err != nil {
			t.Fatalf("leaderB reap: %v", err)
		}
		if storeB.commitAwakeCalls != 1 || replicas.Load() != 1 || sharedLive["gw-stale"].SleepEpoch != 12 {
			t.Fatalf("leaderB commitAwake=%d replicas=%d live=%+v", storeB.commitAwakeCalls, replicas.Load(), sharedLive["gw-stale"])
		}

		// Now Leader A's stale Freeze resumes (at stale epoch 11), scales Deployment to 0,
		// hits FenceMismatchError(Actual=awake), deletes orphan snapshot, claims recovery
		// wake (12 -> 13), restores replacement pod (10.4.2.99), forwards LIVE epoch 13 to
		// PostWake, and persists replacement origin 10.4.2.99 via CommitAwake(13).
		releaseFreeze()
		resA := <-doneA
		if resA.Failed != 1 {
			t.Fatalf("leaderA result = %+v, want Failed=1", resA)
		}
		if drv.deleteCalls != 1 {
			t.Fatalf("deleteCalls = %d, want 1", drv.deleteCalls)
		}
		if replicas.Load() != 1 {
			t.Fatalf("replicas after stale Freeze fence mismatch = %d, want 1", replicas.Load())
		}
		postWakeMu.Lock()
		gotEpochs := append([]int64(nil), postWakeEpochs...)
		postWakeMu.Unlock()
		if len(gotEpochs) != 2 || gotEpochs[0] != 12 || gotEpochs[1] != 13 {
			t.Fatalf("PostWake epochs = %v, want [12, 13] (live monotonic epoch, not stale 11)", gotEpochs)
		}
		live := sharedLive["gw-stale"]
		if live.SleepState != platformstate.SleepStateAwake || live.SleepEpoch != 13 ||
			live.ActiveEndpointOrigin == nil || *live.ActiveEndpointOrigin != "http://10.4.2.99:3001" {
			t.Fatalf("live state after stale Freeze recovery = %+v, want awake epoch 13 origin http://10.4.2.99:3001", live)
		}
	})

	t.Run("stale Freeze skips compensating Restore when live row already transitioned to sleeping", func(t *testing.T) {
		const now = int64(5_500_000)
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-now-sleeping", "u-1", now-1_000_000)},
			liveStates: map[string]*platformstate.GatewaySleepState{
				"gw-now-sleeping": {
					GatewayID:  "gw-now-sleeping",
					SleepState: platformstate.SleepStateSleeping,
					SleepEpoch: 15,
					WakeMode:   platformstate.WakeModeColdBoot,
				},
			},
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-now-sleeping"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateWaking,
			},
		}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &mockSupervisor{},
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 {
			t.Fatalf("sleep tick = (%+v, %v), want Failed=1", res, err)
		}
		if drv.restoreCalls != 0 || store.claimRecoveryCalls != 0 || drv.deleteCalls != 1 {
			t.Fatalf("stale Freeze against now-sleeping row: restore=%d claimRecovery=%d delete=%d, want 0/0/1",
				drv.restoreCalls, store.claimRecoveryCalls, drv.deleteCalls)
		}
	})

	t.Run("stale Freeze compensating Restore scales back to 0 without BeginWake if CommitAwake loses ownership to sleeping even past reconcileCtx", func(t *testing.T) {
		const now = int64(5_600_000)
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-loss":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-loss", "uid": "dep-uid-loss", "resourceVersion": "rv-loss-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-loss":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-loss", "uid": "uid-loss-restored"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.89",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-loss": {
				GatewayID:  "gw-loss",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 20,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-loss", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-loss"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Simulate Restore scaling up and exceeding reconcileCtx while another leader aborts row to sleeping.
				<-ctx.Done()
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-loss"].SleepState = platformstate.SleepStateSleeping
				live["gw-loss"].SleepEpoch = 22
				store.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.89:3001", PodName: "restored-" + target.GatewayID, PodUID: "uid-loss-restored"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PrepLeaseMs:  40, // recoveryBudget = 20ms so Restore finishes after reconcileCtx expiry
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 {
			t.Fatalf("sleep tick = (%+v, %v), want Failed=1", res, err)
		}
		mu.Lock()
		gotReplicas, gotScale0 := replicas, scaleToZeroCalls
		mu.Unlock()
		// CommitAwake ran on fresh bounded context, detected FenceMismatchError(Actual=sleeping),
		// acquired ClaimSleepingCleanup (22 -> 23), scaled back to 0, and called AbortWake(23).
		if gotReplicas != 0 || gotScale0 != 1 || store.claimCleanupCalls != 1 || store.abortWakeCalls != 1 ||
			live["gw-loss"].SleepState != platformstate.SleepStateSleeping || live["gw-loss"].SleepEpoch != 23 {
			t.Fatalf("ownership loss cleanup: replicas=%d scale0=%d claimCleanup=%d abortWake=%d live=%+v",
				gotReplicas, gotScale0, store.claimCleanupCalls, store.abortWakeCalls, live["gw-loss"])
		}
	})

	t.Run("concurrent BeginWake racing with ClaimSleepingCleanup prevents ScaleGatewayToZero", func(t *testing.T) {
		const now = int64(5_620_000)
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race-bw":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-race-bw", "uid": "dep-uid-rbw", "resourceVersion": "rv-rbw-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race-bw":
				scaleToZeroCalls++
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-race-bw", "uid": "uid-rbw-restored"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.88",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-race-bw": {
				GatewayID:  "gw-race-bw",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 25,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-race-bw", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-race-bw"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		store.claimCleanupFn = func(gatewayID string, expectedSleepingEpoch int64, _ string) (int64, string, error) {
			// Simulate concurrent BeginWake winning before ClaimSleepingCleanup!
			store.mu.Lock()
			live[gatewayID].SleepState = platformstate.SleepStateWaking
			live[gatewayID].SleepEpoch = expectedSleepingEpoch + 1
			store.mu.Unlock()
			return 0, "", &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleeping,
				Actual:   platformstate.SleepStateWaking,
			}
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-race-bw"].SleepState = platformstate.SleepStateSleeping
				live["gw-race-bw"].SleepEpoch = 27
				store.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.88:3001", PodName: "restored-" + target.GatewayID, PodUID: "uid-rbw-restored"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(now) },
		})

		if _, err := reaper.RunIdleSleepTick(context.Background()); err != nil {
			t.Fatalf("sleep tick: %v", err)
		}
		mu.Lock()
		gotScale0 := scaleToZeroCalls
		mu.Unlock()
		if gotScale0 != 0 || store.claimCleanupCalls != 1 || store.abortWakeCalls != 0 {
			t.Fatalf("concurrent BeginWake race: scale0=%d claimCleanup=%d abortWake=%d, want 0/1/0",
				gotScale0, store.claimCleanupCalls, store.abortWakeCalls)
		}
	})

	t.Run("reconcileStaleFreezeReplicas rechecks desiredRunning before CommitAwake and scales down stopped gateway", func(t *testing.T) {
		const now = int64(5_630_000)
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		desiredStatus := "running"
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop-rec":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-stop-rec", "uid": "dep-uid-sr", "resourceVersion": "rv-sr-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop-rec":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-stop-rec": {
				GatewayID:  "gw-stop-rec",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 40,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-stop-rec", "u-1", now-1_000_000)},
			liveStates: live,
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				st := desiredStatus
				mu.Unlock()
				return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: st}, nil
			},
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-stop-rec"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Gateway gets stopped while Restore is in flight.
				mu.Lock()
				replicas = 1
				desiredStatus = "stopped"
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.91:3001", PodName: "restored-gw-stop-rec", PodUID: "uid-sr-restored"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   &mockSupervisor{},
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(now) },
		})

		if _, err := reaper.RunIdleSleepTick(context.Background()); err != nil {
			t.Fatalf("sleep tick: %v", err)
		}
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if store.commitAwakeCalls != 0 || gotScale0 != 1 || gotReplicas != 0 || store.abortWakeCalls != 1 ||
			live["gw-stop-rec"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("stopped during recovery: commitAwake=%d scale0=%d replicas=%d abortWake=%d live=%+v",
				store.commitAwakeCalls, gotScale0, gotReplicas, store.abortWakeCalls, live["gw-stop-rec"])
		}
	})

	t.Run("stale Freeze Restore timeout after ownership loss to sleeping scales back to 0 on fresh context", func(t *testing.T) {
		const now = int64(5_650_000)
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-loss-to":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-loss-to", "uid": "dep-uid-lto", "resourceVersion": "rv-lto-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-loss-to":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-loss-to": {
				GatewayID:  "gw-loss-to",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 30,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-loss-to", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-loss-to"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(ctx context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				<-ctx.Done()
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-loss-to"].SleepState = platformstate.SleepStateSleeping
				live["gw-loss-to"].SleepEpoch = 32
				store.mu.Unlock()
				return sleepdriver.WakeResult{}, ctx.Err()
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PrepLeaseMs:  40,
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 {
			t.Fatalf("sleep tick = (%+v, %v), want Failed=1", res, err)
		}
		mu.Lock()
		gotReplicas, gotScale0 := replicas, scaleToZeroCalls
		mu.Unlock()
		if gotReplicas != 0 || gotScale0 != 1 || live["gw-loss-to"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("timeout ownership loss cleanup: replicas=%d scale0=%d live=%+v",
				gotReplicas, gotScale0, live["gw-loss-to"])
		}
	})

	t.Run("reconcileStaleFreezeReplicas retries GetSleepState + ClaimRecoveryWake across concurrent waking->awake commit", func(t *testing.T) {
		const now = int64(5_700_000)
		live := map[string]*platformstate.GatewaySleepState{
			"gw-retry": {
				GatewayID:  "gw-retry",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 12,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		var claimAttempts atomic.Int32
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-retry", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-retry"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateWaking,
			},
		}
		store.claimRecoveryFn = func(gatewayID, expectedState string, expectedEpoch int64) (int64, error) {
			store.mu.Lock()
			defer store.mu.Unlock()
			st := live[gatewayID]
			if claimAttempts.Add(1) == 1 {
				// Simulate concurrent waking -> awake commit between GetSleepState and ClaimRecoveryWake.
				st.SleepState = platformstate.SleepStateAwake
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: expectedState,
					Actual:   platformstate.SleepStateAwake,
				}
			}
			if st.SleepState != expectedState || st.SleepEpoch != expectedEpoch {
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: expectedState,
					Actual:   st.SleepState,
				}
			}
			st.SleepState = platformstate.SleepStateWaking
			st.SleepEpoch++
			return st.SleepEpoch, nil
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{Origin: "http://10.4.2.95:3001", PodName: "restored-gw-retry"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &mockSupervisor{},
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 {
			t.Fatalf("sleep tick = (%+v, %v), want Failed=1", res, err)
		}
		if claimAttempts.Load() != 2 || drv.restoreCalls != 1 || store.commitAwakeCalls != 1 ||
			live["gw-retry"].SleepState != platformstate.SleepStateAwake || live["gw-retry"].SleepEpoch != 13 ||
			live["gw-retry"].ActiveEndpointOrigin == nil || *live["gw-retry"].ActiveEndpointOrigin != "http://10.4.2.95:3001" {
			t.Fatalf("retry recovery failed: attempts=%d restore=%d commitAwake=%d live=%+v",
				claimAttempts.Load(), drv.restoreCalls, store.commitAwakeCalls, live["gw-retry"])
		}
	})
}

type pausingFreezeDriver struct {
	*mockDriver
	onFreeze func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error)
}

func (d *pausingFreezeDriver) Freeze(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	return d.onFreeze(ctx, target)
}

type reaperHandlerRT struct {
	handler http.Handler
}

func (h reaperHandlerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func newFakeReaperKubeClient(t *testing.T, handler http.Handler, ns string) *kube.Client {
	t.Helper()
	tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", reaperHandlerRT{handler: handler}, nil)
	if err != nil {
		t.Fatalf("NewRoundTripperTransport: %v", err)
	}
	return kube.NewClient(ns, tr)
}

func TestExpiredWakingReaperKubeReconciliation(t *testing.T) {
	t.Run("tick 1 PostWake failure then tick 2 waking expiry retries PostWake on running pod and commits awake", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-k1", "uid": "dep-uid-k1", "resourceVersion": "rv-k1-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k1":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-k1-pod", "uid": "uid-k1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.61",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		store := &fakeReaperStore{
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-k1", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 30},
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{Origin: "http://10.4.2.61:3001", PodName: "octogee-gateway-gw-k1-pod", PodUID: "uid-k1"}, nil
			},
		}
		var postCalls atomic.Int32
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, origin string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if postCalls.Add(1) == 1 {
					return sleepdriver.PostWakeResponse{Ready: false, Epoch: req.Epoch}, nil
				}
				if origin != "http://10.4.2.61:3001" {
					return sleepdriver.PostWakeResponse{}, errors.New("unexpected origin: " + origin)
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(6_000_000) },
		})

		// Tick 1: expired sleeping_prep -> Restore starts pod, PostWake returns ready=false -> stays waking.
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res1.ReapedPrep != 0 || sup.postWakeCalls != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 {
			t.Fatalf("tick 1 = (%+v, %v) postWake=%d abortWake=%d commitAwake=%d", res1, err, sup.postWakeCalls, store.abortWakeCalls, store.commitAwakeCalls)
		}

		// Tick 2: expired waking -> K8s shows Ready pod -> retries PostWake without calling driver.Restore -> commits awake.
		store.expired = []platformstate.GatewaySleepState{
			{GatewayID: "gw-k1", SleepState: platformstate.SleepStateWaking, SleepEpoch: 31, WakeMode: platformstate.WakeModeColdBoot},
		}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 1 || sup.postWakeCalls != 2 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 1 ||
			store.lastCommitAwakeOrigin != "http://10.4.2.61:3001" || scaleToZeroCalls != 0 || drv.restoreCalls != 1 {
			t.Fatalf("tick 2 = (%+v, %v) postWake=%d abortWake=%d commitAwake=%d origin=%q scale0=%d restore=%d",
				res2, err, sup.postWakeCalls, store.abortWakeCalls, store.commitAwakeCalls, store.lastCommitAwakeOrigin, scaleToZeroCalls, drv.restoreCalls)
		}
	})

	t.Run("persistent PostWake failure scales Deployment to 0 and confirms zero pods before calling AbortWake", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		postPatchPolls := 0
		scaleToZeroCalls := 0
		scaleStatus := http.StatusInternalServerError
		var patchValidationErr error
		var zeroPodsObserved atomic.Bool

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-k2", "uid": "dep-uid-k2", "resourceVersion": "rv-k2-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k2":
				scaleToZeroCalls++
				var body struct {
					Metadata struct {
						UID             string `json:"uid"`
						ResourceVersion string `json:"resourceVersion"`
					} `json:"metadata"`
					Spec struct {
						Replicas *int `json:"replicas"`
					} `json:"spec"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					patchValidationErr = err
				} else if body.Spec.Replicas == nil || *body.Spec.Replicas != 0 {
					patchValidationErr = errors.New("expected explicit spec.replicas == 0 in PATCH body")
				} else if body.Metadata.UID != "dep-uid-k2" || body.Metadata.ResourceVersion != "rv-k2-1" {
					patchValidationErr = errors.New("expected bound metadata.uid and metadata.resourceVersion in PATCH body")
				}
				if scaleStatus != http.StatusOK {
					w.WriteHeader(scaleStatus)
					return
				}
				replicas = 0
				postPatchPolls = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					postPatchPolls++
					if postPatchPolls >= 2 {
						zeroPodsObserved.Store(true)
						_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-k2-pod", "uid": "uid-k2"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.62",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-k2": {
				GatewayID:  "gw-k2",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 41,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-k2"]},
		}
		var zeroPodsBeforeAbort atomic.Bool
		store.abortWakeFn = func(_ context.Context, gatewayID string, expectedEpoch int64, wakeMode string) error {
			zeroPodsBeforeAbort.Store(zeroPodsObserved.Load())
			store.mu.Lock()
			defer store.mu.Unlock()
			st := live[gatewayID]
			st.SleepState = platformstate.SleepStateSleeping
			st.TransitionOwner = nil
			st.WakeMode = wakeMode
			store.abortWakeCalls++
			store.lastAbortWakeEpoch = expectedEpoch
			store.lastAbortWakeMode = wakeMode
			return nil
		}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{}, errors.New("wedged supervisor")
			},
		}
		nowMs := int64(7_000_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(nowMs) },
		})

		// First waking-expiry tick: PostWake fails AND scale-to-0 fails (500) -> MUST NOT call AbortWake;
		// row advances to cleanup owner at epoch 43 (41 -> 42 -> 43).
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res1.ReapedWake != 0 || store.abortWakeCalls != 0 || scaleToZeroCalls != 1 ||
			live["gw-k2"].SleepState != platformstate.SleepStateWaking || live["gw-k2"].SleepEpoch != 43 ||
			!isCleanupScaleDownOwner(live["gw-k2"].TransitionOwner) {
			t.Fatalf("failed scale-to-0 tick = (%+v, %v) abortWake=%d scale0=%d live=%+v",
				res1, err, store.abortWakeCalls, scaleToZeroCalls, live["gw-k2"])
		}

		// Second waking-expiry tick (advanced clock, reloaded from persisted cleanup row):
		// scale-to-0 succeeds and confirms 0 pods -> NOW AbortWake is safe at epoch 44.
		nowMs += 120_000
		store.expired = []platformstate.GatewaySleepState{*live["gw-k2"]}
		mu.Lock()
		scaleStatus = http.StatusOK
		mu.Unlock()
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		valErr := patchValidationErr
		mu.Unlock()
		if valErr != nil {
			t.Fatalf("PATCH body validation failed: %v", valErr)
		}
		if err != nil || res2.ReapedWake != 1 || store.abortWakeCalls != 1 || !zeroPodsBeforeAbort.Load() || store.lastAbortWakeEpoch != 44 ||
			replicas != 0 || scaleToZeroCalls != 2 || live["gw-k2"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("confirmed scale-to-0 tick = (%+v, %v) abortWake=%d zeroPodsBeforeAbort=%v epoch=%d replicas=%d scale0=%d live=%+v",
				res2, err, store.abortWakeCalls, zeroPodsBeforeAbort.Load(), store.lastAbortWakeEpoch, replicas, scaleToZeroCalls, live["gw-k2"])
		}
	})

	t.Run("expired waking with Deployment replicas=0 and terminating Ready pod scales/waits for 0 pods before AbortWake instead of CommitAwake", func(t *testing.T) {
		var mu sync.Mutex
		podPolls := 0
		var zeroPodsObserved atomic.Bool
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k3":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-k3", "uid": "dep-uid-k3", "resourceVersion": "rv-k3-1"},
					"spec":     map[string]any{"replicas": 0},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k3":
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				podPolls++
				if podPolls == 1 {
					// First list (InspectGatewayWorkload): pod still looks Ready before termination propagates.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-k3-pod", "uid": "uid-k3"},
								"status": map[string]any{
									"phase":      "Running",
									"podIP":      "10.4.2.63",
									"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
								},
							},
						},
					})
					return
				}
				// Subsequent list (ScaleGatewayToZero wait): pod finished terminating.
				zeroPodsObserved.Store(true)
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		store := &fakeReaperStore{
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-k3", SleepState: platformstate.SleepStateWaking, SleepEpoch: 51, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		var zeroPodsBeforeAbort atomic.Bool
		store.abortWakeFn = func(_ context.Context, _ string, expectedEpoch int64, wakeMode string) error {
			zeroPodsBeforeAbort.Store(zeroPodsObserved.Load())
			store.mu.Lock()
			store.abortWakeCalls++
			store.lastAbortWakeEpoch = expectedEpoch
			store.lastAbortWakeMode = wakeMode
			store.mu.Unlock()
			return nil
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(7_500_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res.ReapedWake != 1 || store.abortWakeCalls != 1 || !zeroPodsBeforeAbort.Load() ||
			store.commitAwakeCalls != 0 || sup.postWakeCalls != 0 {
			t.Fatalf("replicas=0 terminating pod reap = (%+v, %v) abortWake=%d zeroPodsBeforeAbort=%v commitAwake=%d postWake=%d",
				res, err, store.abortWakeCalls, zeroPodsBeforeAbort.Load(), store.commitAwakeCalls, sup.postWakeCalls)
		}
	})

	t.Run("paused expired-wake reaper does not scale Deployment to 0 when another leader commits awake before PostWake fails", func(t *testing.T) {
		var mu sync.Mutex
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-race", "uid": "dep-uid-race", "resourceVersion": "rv-race-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-race":
				scaleToZeroCalls++
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-race-pod", "uid": "uid-race"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.64",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		sharedLive := map[string]*platformstate.GatewaySleepState{
			"gw-race": {
				GatewayID:  "gw-race",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 40,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		storeA := &fakeReaperStore{
			liveStates: sharedLive,
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-race", SleepState: platformstate.SleepStateWaking, SleepEpoch: 40, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		postWakeStarted := make(chan struct{})
		resumePostWake := make(chan struct{})
		supA := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				close(postWakeStarted)
				<-resumePostWake
				return sleepdriver.PostWakeResponse{}, errors.New("leader A post-wake failed")
			},
		}
		kubeClient := newFakeReaperKubeClient(t, k8sHandler, "prod")
		reaperA := NewSleepReaper(SleepReaperDeps{
			Store:        storeA,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   kubeClient,
			Supervisor:   supA,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(8_100_000) },
		})

		var releasePostWakeOnce sync.Once
		releasePostWake := func() { releasePostWakeOnce.Do(func() { close(resumePostWake) }) }
		defer releasePostWake()

		type tickOut struct {
			res ExpiredTransitionResult
			err error
		}
		doneA := make(chan tickOut, 1)
		go func() {
			r, err := reaperA.RunExpiredTransitionReaperTick(context.Background())
			doneA <- tickOut{r, err}
		}()

		// Wait until reaper A has completed ClaimExpiredWaking (40 -> 41) and
		// InspectGatewayWorkload and is paused inside PostWake.
		select {
		case <-postWakeStarted:
		case out := <-doneA:
			t.Fatalf("leader A exited before PostWake: res=%+v err=%v", out.res, out.err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for leader A to enter PostWake")
		}

		// Leader B now reaps epoch 41 -> 42 and commits the gateway awake!
		storeB := &fakeReaperStore{
			liveStates: sharedLive,
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-race", SleepState: platformstate.SleepStateWaking, SleepEpoch: 41, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		reaperB := NewSleepReaper(SleepReaperDeps{
			Store:        storeB,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   kubeClient,
			Supervisor:   &mockSupervisor{},
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(8_200_000) },
		})
		resB, errB := reaperB.RunExpiredTransitionReaperTick(context.Background())
		if errB != nil || resB.ReapedWake != 1 || sharedLive["gw-race"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("leader B reap = (%+v, %v) live=%+v, want ReapedWake=1 awake", resB, errB, sharedLive["gw-race"])
		}

		// Resume leader A so its PostWake fails. The pre-scale fence MUST reject
		// with FenceMismatchError and NEVER call ScaleGatewayToZero.
		releasePostWake()
		outA := <-doneA
		mu.Lock()
		gotScale0 := scaleToZeroCalls
		mu.Unlock()
		if outA.err != nil || outA.res.FenceRaces != 1 || outA.res.ReapedWake != 0 || gotScale0 != 0 || storeA.abortWakeCalls != 0 {
			t.Fatalf("leader A reap = (%+v, %v) scale0=%d abortWake=%d, want FenceRaces=1 ReapedWake=0 scale0=0 abortWake=0",
				outA.res, outA.err, gotScale0, storeA.abortWakeCalls)
		}
	})

	t.Run("expired waking defers reconciliation when two competing Ready pods exist in either list order", func(t *testing.T) {
		oldReady := map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-ambig-old", "uid": "uid-old"},
			"status": map[string]any{
				"phase":      "Running",
				"podIP":      "10.4.2.70",
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		}
		newReady := map[string]any{
			"metadata": map[string]any{"name": "octogee-gateway-gw-ambig-new", "uid": "uid-new"},
			"status": map[string]any{
				"phase":      "Running",
				"podIP":      "10.4.2.71",
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		}
		for _, tc := range []struct {
			name  string
			items []any
		}{
			{"old-then-new", []any{oldReady, newReady}},
			{"new-then-old", []any{newReady, oldReady}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var scaleToZeroCalls atomic.Int32
				var podListCalls atomic.Int32
				k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-ambig":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-ambig", "uid": "dep-uid-ambig", "resourceVersion": "rv-ambig-1"},
							"spec":     map[string]any{"replicas": 1},
						})
					case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-ambig":
						scaleToZeroCalls.Add(1)
						_ = json.NewEncoder(w).Encode(map[string]any{})
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						podListCalls.Add(1)
						_ = json.NewEncoder(w).Encode(map[string]any{"items": tc.items})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				})
				store := &fakeReaperStore{
					expired: []platformstate.GatewaySleepState{
						{GatewayID: "gw-ambig", SleepState: platformstate.SleepStateWaking, SleepEpoch: 70, WakeMode: platformstate.WakeModeColdBoot},
					},
				}
				sup := &mockSupervisor{}
				reaper := NewSleepReaper(SleepReaperDeps{
					Store:        store,
					Driver:       &mockDriver{name: "gke-pod-snapshot"},
					KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
					Supervisor:   sup,
					Namespace:    "prod",
					PollInterval: 2 * time.Millisecond,
					Now:          func() time.Time { return time.UnixMilli(8_300_000) },
				})

				res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
				if err != nil || res.ReapedWake != 0 || podListCalls.Load() < 1 || sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 ||
					store.abortWakeCalls != 0 || scaleToZeroCalls.Load() != 0 {
					t.Fatalf("ambiguous rollout reap = (%+v, %v) podLists=%d postWake=%d commitAwake=%d abortWake=%d scale0=%d",
						res, err, podListCalls.Load(), sup.postWakeCalls, store.commitAwakeCalls, store.abortWakeCalls, scaleToZeroCalls.Load())
				}
			})
		}
	})

	t.Run("same-leader paused Freeze holding TryLockGateway blocks concurrent reaper until Freeze finishes", func(t *testing.T) {
		const now = int64(8_000_000)
		var lockMu sync.Mutex
		locked := map[string]bool{}
		tryLock := func(gwID string) func() {
			lockMu.Lock()
			defer lockMu.Unlock()
			if locked[gwID] {
				return nil
			}
			locked[gwID] = true
			return func() {
				lockMu.Lock()
				delete(locked, gwID)
				lockMu.Unlock()
			}
		}

		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-same", "u-1", now-1_000_000)},
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-same", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 11},
			},
		}
		freezeStarted := make(chan struct{})
		resumeFreeze := make(chan struct{})
		baseDrv := &mockDriver{name: "gke-pod-snapshot"}
		drv := &pausingFreezeDriver{
			mockDriver: baseDrv,
			onFreeze: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				close(freezeStarted)
				<-resumeFreeze
				return sleepdriver.SnapshotRef{Driver: "gke-pod-snapshot", ID: "snap-same", Release: target.Release}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:          store,
			Driver:         drv,
			Supervisor:     &mockSupervisor{},
			TryLockGateway: tryLock,
			Now:            func() time.Time { return time.UnixMilli(now) },
		})

		var releaseSameFreezeOnce sync.Once
		releaseSameFreeze := func() { releaseSameFreezeOnce.Do(func() { close(resumeFreeze) }) }
		defer releaseSameFreeze()

		done := make(chan IdleSleepResult, 1)
		go func() {
			r, _ := reaper.RunIdleSleepTick(context.Background())
			done <- r
		}()
		select {
		case <-freezeStarted:
		case r := <-done:
			t.Fatalf("same-leader sleep tick exited before Freeze: %+v", r)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for same-leader Freeze")
		}

		// Reaper tick on the same leader must skip gw-same while Freeze holds TryLockGateway.
		reapRes, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || reapRes.ReapedPrep != 0 || store.claimPrepCalls != 0 || baseDrv.restoreCalls != 0 {
			t.Fatalf("locked reap = (%+v, %v) claims=%d restore=%d, want 0/0/0",
				reapRes, err, store.claimPrepCalls, baseDrv.restoreCalls)
		}

		releaseSameFreeze()
		sleepRes := <-done
		if sleepRes.Slept != 1 || store.commitSleepingCalls != 1 {
			t.Fatalf("sleep result = %+v commits=%d, want Slept=1 commits=1", sleepRes, store.commitSleepingCalls)
		}
	})

	t.Run("hanging PostWake hitting bounded sub-context still completes rollback ClaimExpiredWaking, ScaleGatewayToZero, and AbortWake", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-hang":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-hang", "uid": "dep-uid-hang", "resourceVersion": "rv-hang-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-hang":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-hang-pod", "uid": "uid-hang"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.72",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-hang": {
				GatewayID:  "gw-hang",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 80,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-hang", SleepState: platformstate.SleepStateWaking, SleepEpoch: 80, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		var sawPostWakeDeadline atomic.Bool
		sup := &mockSupervisor{
			postWakeFn: func(ctx context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					sawPostWakeDeadline.Store(true)
				}
				return sleepdriver.PostWakeResponse{}, ctx.Err()
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PrepLeaseMs:  120, // budget=60ms, postBudget=30ms
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(8_400_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotReplicas, gotScale0 := replicas, scaleToZeroCalls
		mu.Unlock()
		if err != nil || res.ReapedWake != 1 || sup.postWakeCalls != 1 || !sawPostWakeDeadline.Load() ||
			store.claimWakingCalls != 1 || store.claimOwnedCleanupCalls != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			store.abortWakeCalls != 1 || store.lastAbortWakeEpoch != 82 || live["gw-hang"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("hanging PostWake rollback = (%+v, %v) postWake=%d deadline=%v claims=%d ownedCleanup=%d scale0=%d replicas=%d abortWake=%d abortEpoch=%d live=%+v",
				res, err, sup.postWakeCalls, sawPostWakeDeadline.Load(), store.claimWakingCalls, store.claimOwnedCleanupCalls, gotScale0, gotReplicas, store.abortWakeCalls, store.lastAbortWakeEpoch, live["gw-hang"])
		}
	})

	t.Run("ambiguous ScaleGatewayToZero timeout reconciles replicas when another leader advanced row to awake at newer epoch", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		podIP := "10.4.2.73"
		live := map[string]*platformstate.GatewaySleepState{
			"gw-s0to": {
				GatewayID:  "gw-s0to",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 90,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-s0to", SleepState: platformstate.SleepStateWaking, SleepEpoch: 90, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		var supersededOnPatch atomic.Bool
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-s0to":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-s0to", "uid": "dep-uid-s0to", "resourceVersion": "rv-s0to-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-s0to":
				// Patch commits replicas=0 while another leader deterministically
				// supersedes abortEpoch (92) and commits awake (93); pod stays Running
				// so waitForZeroRunningPods times out!
				replicas = 0
				store.mu.Lock()
				live["gw-s0to"].SleepState = platformstate.SleepStateAwake
				live["gw-s0to"].SleepEpoch = 93
				live["gw-s0to"].TransitionOwner = nil
				store.mu.Unlock()
				supersededOnPatch.Store(true)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-s0to-pod", "uid": "uid-s0to"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      podIP,
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				replicas = 1
				podIP = "10.4.2.96"
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.96:3001", PodName: "restored-gw-s0to", PodUID: "uid-s0to"}, nil
			},
		}
		var postCalls atomic.Int32
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if postCalls.Add(1) == 1 {
					return sleepdriver.PostWakeResponse{}, errors.New("initial post-wake failed")
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PrepLeaseMs:  60, // cleanup budget = 30ms
			PollInterval: 5 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(8_500_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotReplicas := replicas
		mu.Unlock()
		if err != nil || res.ReapedWake != 0 || res.FenceRaces != 1 || !supersededOnPatch.Load() || gotReplicas != 1 || drv.restoreCalls != 1 ||
			live["gw-s0to"].SleepState != platformstate.SleepStateAwake || live["gw-s0to"].SleepEpoch != 94 ||
			live["gw-s0to"].ActiveEndpointOrigin == nil || *live["gw-s0to"].ActiveEndpointOrigin != "http://10.4.2.96:3001" {
			t.Fatalf("ambiguous scale0 recovery = (%+v, %v) replicas=%d restore=%d live=%+v",
				res, err, gotReplicas, drv.restoreCalls, live["gw-s0to"])
		}
	})

	t.Run("revalidates gateway desiredRunning intent after claim and inspection", func(t *testing.T) {
		t.Run("flips to stopped during inspection skips PostWake and CommitAwake and scales to 0", func(t *testing.T) {
			var mu sync.Mutex
			replicas := 1
			scaleToZeroCalls := 0
			desiredStatus := "running"
			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop":
					// Flip desiredStatus to stopped while inspection is in flight.
					desiredStatus = "stopped"
					_ = json.NewEncoder(w).Encode(map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-stop", "uid": "dep-uid-stop", "resourceVersion": "rv-stop-1"},
						"spec":     map[string]any{"replicas": replicas},
					})
				case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop":
					scaleToZeroCalls++
					replicas = 0
					_ = json.NewEncoder(w).Encode(map[string]any{})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
					if replicas == 0 {
						_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-stop-pod", "uid": "uid-stop"},
								"status": map[string]any{
									"phase":      "Running",
									"podIP":      "10.4.2.74",
									"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
								},
							},
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			store := &fakeReaperStore{
				expired: []platformstate.GatewaySleepState{
					{GatewayID: "gw-stop", SleepState: platformstate.SleepStateWaking, SleepEpoch: 100, WakeMode: platformstate.WakeModeColdBoot},
				},
				getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
					mu.Lock()
					st := desiredStatus
					mu.Unlock()
					return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: st}, nil
				},
			}
			sup := &mockSupervisor{}
			reaper := NewSleepReaper(SleepReaperDeps{
				Store:        store,
				Driver:       &mockDriver{name: "gke-pod-snapshot"},
				KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
				Supervisor:   sup,
				Namespace:    "prod",
				PollInterval: 2 * time.Millisecond,
				Now:          func() time.Time { return time.UnixMilli(8_600_000) },
			})

			res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
			mu.Lock()
			gotScale0, gotReplicas := scaleToZeroCalls, replicas
			mu.Unlock()
			if err != nil || res.ReapedWake != 1 || sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 ||
				gotScale0 != 1 || gotReplicas != 0 || store.abortWakeCalls != 1 {
				t.Fatalf("stopped-during-inspection = (%+v, %v) postWake=%d commitAwake=%d scale0=%d replicas=%d abortWake=%d",
					res, err, sup.postWakeCalls, store.commitAwakeCalls, gotScale0, gotReplicas, store.abortWakeCalls)
			}
		})

		t.Run("flips back to running before scale-down skips ScaleGatewayToZero and AbortWake", func(t *testing.T) {
			var mu sync.Mutex
			scaleToZeroCalls := 0
			var rootChecks atomic.Int32
			k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-resume":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"metadata": map[string]any{"name": "octogee-gateway-gw-resume", "uid": "dep-uid-resume", "resourceVersion": "rv-resume-1"},
						"spec":     map[string]any{"replicas": 1},
					})
				case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-resume":
					scaleToZeroCalls++
					_ = json.NewEncoder(w).Encode(map[string]any{})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []any{
							map[string]any{
								"metadata": map[string]any{"name": "octogee-gateway-gw-resume-pod", "uid": "uid-resume"},
								"status": map[string]any{
									"phase":      "Running",
									"podIP":      "10.4.2.75",
									"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
								},
							},
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			live := map[string]*platformstate.GatewaySleepState{
				"gw-resume": {
					GatewayID:  "gw-resume",
					SleepState: platformstate.SleepStateWaking,
					SleepEpoch: 110,
					WakeMode:   platformstate.WakeModeColdBoot,
				},
			}
			store := &fakeReaperStore{
				liveStates: live,
				expired:    []platformstate.GatewaySleepState{*live["gw-resume"]},
				getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
					// First post-inspection check sees stopped; pre-scale recheck sees running again!
					if rootChecks.Add(1) == 1 {
						return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "stopped"}, nil
					}
					return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}, nil
				},
			}
			nowMs := int64(8_700_000)
			reaper := NewSleepReaper(SleepReaperDeps{
				Store:        store,
				Driver:       &mockDriver{name: "gke-pod-snapshot"},
				KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
				Supervisor:   &mockSupervisor{},
				Namespace:    "prod",
				PollInterval: 2 * time.Millisecond,
				Now:          func() time.Time { return time.UnixMilli(nowMs) },
			})

			res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
			mu.Lock()
			gotScale0 := scaleToZeroCalls
			mu.Unlock()
			if err != nil || res.ReapedWake != 0 || gotScale0 != 0 || store.abortWakeCalls != 0 ||
				rootChecks.Load() < 2 || live["gw-resume"].SleepState != platformstate.SleepStateWaking ||
				isCleanupScaleDownOwner(live["gw-resume"].TransitionOwner) {
				t.Fatalf("flipped-back-to-running = (%+v, %v) rootChecks=%d scale0=%d abortWake=%d live=%+v",
					res, err, rootChecks.Load(), gotScale0, store.abortWakeCalls, live["gw-resume"])
			}

			// Next expiry tick (after lease expires) confirms the row remains recoverable and commits awake.
			nowMs += 120_000
			store.expired = []platformstate.GatewaySleepState{*live["gw-resume"]}
			res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
			if err != nil || res2.ReapedWake != 1 || store.commitAwakeCalls != 1 || live["gw-resume"].SleepState != platformstate.SleepStateAwake {
				t.Fatalf("follow-up recovery after intent reversal = (%+v, %v) commitAwake=%d live=%+v",
					res2, err, store.commitAwakeCalls, live["gw-resume"])
			}
		})
	})

	t.Run("SleptAtMs is preserved across multiple waking expiries", func(t *testing.T) {
		const origSleptAtMs = int64(7_123_456)
		var mu sync.Mutex
		inspectFails := true
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-sleptat":
				if inspectFails {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-sleptat", "uid": "dep-uid-sleptat", "resourceVersion": "rv-sleptat-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-sleptat-pod", "uid": "uid-sleptat"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.76",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-sleptat": {
				GatewayID:         "gw-sleptat",
				SleepState:        platformstate.SleepStateWaking,
				SleepEpoch:        10,
				WakeMode:          platformstate.WakeModeColdBoot,
				LastStateChangeAt: origSleptAtMs,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-sleptat"]},
		}
		var seenSleptAt []int64
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				mu.Lock()
				seenSleptAt = append(seenSleptAt, req.SleptAtMs)
				mu.Unlock()
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		nowMs := int64(9_000_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(nowMs) },
		})

		// Expiry tick 1: ClaimExpiredWaking (10 -> 11), transient Kube inspect error ->
		// row stays waking with LastStateChangeAt preserved.
		if _, err := reaper.RunExpiredTransitionReaperTick(context.Background()); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if live["gw-sleptat"].LastStateChangeAt != origSleptAtMs || live["gw-sleptat"].SleepEpoch != 11 {
			t.Fatalf("after tick 1: live=%+v, want LastStateChangeAt=%d SleepEpoch=11", live["gw-sleptat"], origSleptAtMs)
		}

		// Expiry tick 2 (later clock): ClaimExpiredWaking (11 -> 12), inspect still fails ->
		// LastStateChangeAt still preserved across a second expiry.
		nowMs += 120_000
		store.expired = []platformstate.GatewaySleepState{*live["gw-sleptat"]}
		if _, err := reaper.RunExpiredTransitionReaperTick(context.Background()); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if live["gw-sleptat"].LastStateChangeAt != origSleptAtMs || live["gw-sleptat"].SleepEpoch != 12 {
			t.Fatalf("after tick 2: live=%+v, want LastStateChangeAt=%d SleepEpoch=12", live["gw-sleptat"], origSleptAtMs)
		}

		// Expiry tick 3: Kube inspect recovers -> ClaimExpiredWaking (12 -> 13), PostWake
		// receives the original origSleptAtMs and commits awake.
		nowMs += 120_000
		mu.Lock()
		inspectFails = false
		mu.Unlock()
		store.expired = []platformstate.GatewaySleepState{*live["gw-sleptat"]}
		res3, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res3.ReapedWake != 1 || store.commitAwakeCalls != 1 {
			t.Fatalf("tick 3 = (%+v, %v) commitAwake=%d", res3, err, store.commitAwakeCalls)
		}
		mu.Lock()
		gotSlept := append([]int64(nil), seenSleptAt...)
		mu.Unlock()
		if len(gotSlept) != 1 || gotSlept[0] != origSleptAtMs {
			t.Fatalf("PostWake SleptAtMs after multiple waking expiries = %v, want [%d]", gotSlept, origSleptAtMs)
		}
	})

	t.Run("expired cleanup-scale-down waking row resumes ScaleGatewayToZero and AbortWake even with Ready pod without calling PostWake or CommitAwake", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-clean-resume":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-clean-resume", "uid": "dep-uid-cr", "resourceVersion": "rv-cr-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-clean-resume":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-clean-resume-pod", "uid": "uid-cr"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.81",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		cleanupOwner := platformstate.TransitionOwnerCleanupScaleDown
		live := map[string]*platformstate.GatewaySleepState{
			"gw-clean-resume": {
				GatewayID:       "gw-clean-resume",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      120,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &cleanupOwner,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-clean-resume"]},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_100_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err != nil || res.ReapedWake != 1 || sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 ||
			gotScale0 != 1 || gotReplicas != 0 || store.abortWakeCalls != 1 || store.lastAbortWakeEpoch != 121 ||
			live["gw-clean-resume"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("cleanup resume = (%+v, %v) postWake=%d commitAwake=%d scale0=%d replicas=%d abortWake=%d epoch=%d live=%+v",
				res, err, sup.postWakeCalls, store.commitAwakeCalls, gotScale0, gotReplicas, store.abortWakeCalls, store.lastAbortWakeEpoch, live["gw-clean-resume"])
		}
	})

	t.Run("no-KubeClient waking retry rechecks desiredRunning before CommitAwake and retains waking if stopped", func(t *testing.T) {
		var mu sync.Mutex
		desiredStatus := "running"
		live := map[string]*platformstate.GatewaySleepState{
			"gw-nk-stop": {
				GatewayID:  "gw-nk-stop",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 130,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-nk-stop"]},
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				st := desiredStatus
				mu.Unlock()
				return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: st}, nil
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				desiredStatus = "stopped"
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.82:3001", PodName: "restored-gw-nk-stop"}, nil
			},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(9_200_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotStatus := desiredStatus
		mu.Unlock()
		if err != nil || res.ReapedWake != 0 || drv.restoreCalls != 1 || gotStatus != "stopped" ||
			sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 || store.abortWakeCalls != 0 ||
			live["gw-nk-stop"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("no-KubeClient stopped before commit = (%+v, %v) restore=%d status=%q postWake=%d commitAwake=%d abortWake=%d live=%+v",
				res, err, drv.restoreCalls, gotStatus, sup.postWakeCalls, store.commitAwakeCalls, store.abortWakeCalls, live["gw-nk-stop"])
		}
	})

	t.Run("ambiguous AbortWake timeout after another leader committed awake reconciles Deployment replicas back up", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		podName := "octogee-gateway-gw-abort-to-pod"
		podUID := "uid-ato"
		podIP := "10.4.2.83"
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-abort-to":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-abort-to", "uid": "dep-uid-ato", "resourceVersion": "rv-ato-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-abort-to":
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": podName, "uid": podUID},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      podIP,
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-abort-to": {
				GatewayID:  "gw-abort-to",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 140,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-abort-to"]},
		}
		store.abortWakeFn = func(_ context.Context, gatewayID string, expectedEpoch int64, _ string) error {
			// Simulate AbortWake returning a transient timeout AFTER another leader
			// already superseded expectedEpoch (142) and committed awake (143).
			store.mu.Lock()
			live[gatewayID].SleepState = platformstate.SleepStateAwake
			live[gatewayID].SleepEpoch = expectedEpoch + 1
			live[gatewayID].TransitionOwner = nil
			store.mu.Unlock()
			return context.DeadlineExceeded
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				replicas = 1
				podName = "restored-gw-abort-to"
				podUID = "uid-ato-restored"
				podIP = "10.4.2.97"
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.97:3001", PodName: "restored-gw-abort-to", PodUID: "uid-ato-restored"}, nil
			},
		}
		var postCalls atomic.Int32
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if postCalls.Add(1) == 1 {
					return sleepdriver.PostWakeResponse{}, errors.New("initial post-wake failed")
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_300_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotReplicas := replicas
		mu.Unlock()
		if err != nil || res.ReapedWake != 0 || res.FenceRaces != 1 || gotReplicas != 1 || drv.restoreCalls != 1 ||
			live["gw-abort-to"].SleepState != platformstate.SleepStateAwake || live["gw-abort-to"].SleepEpoch != 144 ||
			live["gw-abort-to"].ActiveEndpointOrigin == nil || *live["gw-abort-to"].ActiveEndpointOrigin != "http://10.4.2.97:3001" {
			t.Fatalf("ambiguous AbortWake timeout recovery = (%+v, %v) replicas=%d restore=%d live=%+v",
				res, err, gotReplicas, drv.restoreCalls, live["gw-abort-to"])
		}
	})

	t.Run("retirement arriving during Restore skips PostWake and scales workload back down", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		retired := false
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-retire":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-retire", "uid": "dep-uid-retire", "resourceVersion": "rv-retire-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-retire":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-retire": {
				GatewayID:  "gw-retire",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 150,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-retire"]},
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				isRetired := retired
				mu.Unlock()
				root := &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}
				if isRetired {
					root.RetirementClaim = map[string]any{"operationId": "op-retire-1"}
				}
				return root, nil
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Retirement arrives while Restore is running.
				mu.Lock()
				retired = true
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.84:3001", PodName: "restored-gw-retire"}, nil
			},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_400_000) },
		})

		if _, err := reaper.RunExpiredTransitionReaperTick(context.Background()); err != nil {
			t.Fatalf("reap tick: %v", err)
		}
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 || gotScale0 != 1 || gotReplicas != 0 ||
			store.abortWakeCalls != 1 || live["gw-retire"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("retirement during Restore: postWake=%d commitAwake=%d scale0=%d replicas=%d abortWake=%d live=%+v",
				sup.postWakeCalls, store.commitAwakeCalls, gotScale0, gotReplicas, store.abortWakeCalls, live["gw-retire"])
		}
	})

	t.Run("expired cleanup row under noop driver scales down with KubeClient preserving cold_upgrade and retains row without KubeClient", func(t *testing.T) {
		cleanupOwner := platformstate.TransitionOwnerCleanupScaleDown

		// Subtest 1: noop driver + KubeClient -> scales to 0 and aborts preserving cold_upgrade.
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-k":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-noop-k", "uid": "dep-uid-nk", "resourceVersion": "rv-nk-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-k":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveWithKube := map[string]*platformstate.GatewaySleepState{
			"gw-noop-k": {
				GatewayID:       "gw-noop-k",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      160,
				WakeMode:        platformstate.WakeModeColdUpgrade,
				TransitionOwner: &cleanupOwner,
			},
		}
		storeWithKube := &fakeReaperStore{
			liveStates: liveWithKube,
			expired:    []platformstate.GatewaySleepState{*liveWithKube["gw-noop-k"]},
		}
		reaperWithKube := NewSleepReaper(SleepReaperDeps{
			Store:        storeWithKube,
			Driver:       sleepdriver.NewNoopDriver(),
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_500_000) },
		})
		res1, err := reaperWithKube.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err != nil || res1.ReapedWake != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			storeWithKube.abortWakeCalls != 1 || storeWithKube.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			liveWithKube["gw-noop-k"].SleepState != platformstate.SleepStateSleeping ||
			liveWithKube["gw-noop-k"].WakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("noop+KubeClient cleanup = (%+v, %v) scale0=%d replicas=%d abortWake=%d mode=%q live=%+v",
				res1, err, gotScale0, gotReplicas, storeWithKube.abortWakeCalls, storeWithKube.lastAbortWakeMode, liveWithKube["gw-noop-k"])
		}

		// Subtest 2: noop driver without KubeClient -> retains waking row, NEVER calls AbortWake.
		liveNoKube := map[string]*platformstate.GatewaySleepState{
			"gw-noop-nk": {
				GatewayID:       "gw-noop-nk",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      165,
				WakeMode:        platformstate.WakeModeColdUpgrade,
				TransitionOwner: &cleanupOwner,
			},
		}
		storeNoKube := &fakeReaperStore{
			liveStates: liveNoKube,
			expired:    []platformstate.GatewaySleepState{*liveNoKube["gw-noop-nk"]},
		}
		reaperNoKube := NewSleepReaper(SleepReaperDeps{
			Store:  storeNoKube,
			Driver: sleepdriver.NewNoopDriver(),
			Now:    func() time.Time { return time.UnixMilli(9_550_000) },
		})
		res2, err := reaperNoKube.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 0 || storeNoKube.abortWakeCalls != 0 ||
			liveNoKube["gw-noop-nk"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("noop without KubeClient cleanup = (%+v, %v) abortWake=%d live=%+v, want retained waking",
				res2, err, storeNoKube.abortWakeCalls, liveNoKube["gw-noop-nk"])
		}
	})

	t.Run("destructive rollback acquires cleanup owner before ScaleGatewayToZero blocking concurrent recovery claims", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		patchStarted := make(chan struct{})
		resumePatch := make(chan struct{})
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rb-own":
				mu.Lock()
				rep := replicas
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-rb-own", "uid": "dep-uid-rb", "resourceVersion": "rv-rb-1"},
					"spec":     map[string]any{"replicas": rep},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rb-own":
				close(patchStarted)
				<-resumePatch
				mu.Lock()
				replicas = 0
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				mu.Lock()
				rep := replicas
				mu.Unlock()
				if rep == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-rb-own-pod", "uid": "uid-rb"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.85",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-rb-own": {
				GatewayID:  "gw-rb-own",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 170,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-rb-own"]},
		}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed")
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_600_000) },
		})

		var releasePatchOnce sync.Once
		releasePatch := func() { releasePatchOnce.Do(func() { close(resumePatch) }) }
		defer releasePatch()

		done := make(chan error, 1)
		go func() {
			_, err := reaper.RunExpiredTransitionReaperTick(context.Background())
			done <- err
		}()

		// Wait until destructive ScaleGatewayToZero PATCH is in flight.
		select {
		case <-patchStarted:
		case err := <-done:
			t.Fatalf("reaper exited before ScaleGatewayToZero PATCH: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ScaleGatewayToZero PATCH")
		}

		// While rollback scale-down is pending, row MUST carry structured cleanup owner
		// and a concurrent ClaimRecoveryWake / reconcileStaleFreezeReplicas MUST be blocked!
		store.mu.Lock()
		inFlightOwner := live["gw-rb-own"].TransitionOwner
		inFlightEpoch := live["gw-rb-own"].SleepEpoch
		store.mu.Unlock()
		if !isCleanupScaleDownOwner(inFlightOwner) {
			releasePatch()
			<-done
			t.Fatalf("expected cleanup owner while rollback scale-down is pending, got %v", inFlightOwner)
		}
		var fenceErr *platformstate.FenceMismatchError
		if _, err := store.ClaimRecoveryWake(context.Background(), "gw-rb-own", platformstate.SleepStateWaking, inFlightEpoch, "other-leader", 9_600_001, 9_690_001); !errors.As(err, &fenceErr) {
			releasePatch()
			<-done
			t.Fatalf("concurrent ClaimRecoveryWake during pending rollback scale-down expected FenceMismatchError, got %v", err)
		}

		releasePatch()
		if err := <-done; err != nil {
			t.Fatalf("reaper tick err: %v", err)
		}
		if live["gw-rb-own"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("expected sleeping after rollback completed, got %+v", live["gw-rb-own"])
		}
	})

	t.Run("two successive takeovers (cleanup superseded by wake then compensating restore superseded by sleeping cold_upgrade) still clean up", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2take":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-2take", "uid": "dep-uid-2t", "resourceVersion": "rv-2t-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-2take":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		cleanupOwner := platformstate.TransitionOwnerCleanupScaleDown
		live := map[string]*platformstate.GatewaySleepState{
			"gw-2take": {
				GatewayID:       "gw-2take",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      180,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &cleanupOwner,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-2take"]},
		}
		var abortAttempts atomic.Int32
		store.abortWakeFn = func(_ context.Context, gatewayID string, expectedEpoch int64, wakeMode string) error {
			store.mu.Lock()
			defer store.mu.Unlock()
			if abortAttempts.Add(1) == 1 {
				// Takeover 1: cleanup AbortWake loses to a concurrent wake that committed awake (epoch 182).
				live[gatewayID].SleepState = platformstate.SleepStateAwake
				live[gatewayID].SleepEpoch = expectedEpoch + 1
				live[gatewayID].TransitionOwner = nil
				return &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: platformstate.SleepStateWaking,
					Actual:   platformstate.SleepStateAwake,
				}
			}
			// Second AbortWake (after Takeover 2 cleanup) validates live waking state and epoch
			// before committing back to sleeping preserving cold_upgrade.
			st := live[gatewayID]
			if st == nil || st.SleepState != platformstate.SleepStateWaking || st.SleepEpoch != expectedEpoch {
				actual := ""
				if st != nil {
					actual = st.SleepState
				}
				return &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: platformstate.SleepStateWaking,
					Actual:   actual,
				}
			}
			st.SleepState = platformstate.SleepStateSleeping
			st.TransitionOwner = nil
			st.WakeMode = wakeMode
			store.abortWakeCalls++
			store.lastAbortWakeEpoch = expectedEpoch
			store.lastAbortWakeMode = wakeMode
			return nil
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Takeover 2: while compensating Restore runs (epoch 183), another leader
				// transitions the row to sleeping with wake_mode=cold_upgrade (epoch 184).
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-2take"].SleepState = platformstate.SleepStateSleeping
				live["gw-2take"].SleepEpoch = 184
				live["gw-2take"].WakeMode = platformstate.WakeModeColdUpgrade
				live["gw-2take"].TransitionOwner = nil
				store.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.86:3001", PodName: "restored-gw-2take"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_700_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err != nil || res.FenceRaces != 1 || gotScale0 != 2 || gotReplicas != 0 || drv.restoreCalls != 1 || store.claimCleanupCalls != 1 ||
			store.abortWakeCalls != 1 || store.lastAbortWakeEpoch != 185 || store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			live["gw-2take"].SleepState != platformstate.SleepStateSleeping ||
			live["gw-2take"].WakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("two successive takeovers: res=(%+v, %v) scale0=%d replicas=%d restore=%d claimCleanup=%d abortWake=%d abortEpoch=%d mode=%q live=%+v",
				res, err, gotScale0, gotReplicas, drv.restoreCalls, store.claimCleanupCalls, store.abortWakeCalls, store.lastAbortWakeEpoch, store.lastAbortWakeMode, live["gw-2take"])
		}
	})

	t.Run("parent context cancellation during PostWake leaves waking lease untouched without rollback or scale-down", func(t *testing.T) {
		var scaleToZeroCalls atomic.Int32
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-ctx-cancel":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-ctx-cancel", "uid": "dep-uid-cc", "resourceVersion": "rv-cc-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-ctx-cancel":
				scaleToZeroCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-ctx-cancel-pod", "uid": "uid-cc"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.90",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-ctx-cancel": {
				GatewayID:  "gw-ctx-cancel",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 190,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-ctx-cancel"]},
		}
		parentCtx, cancelParent := context.WithCancel(context.Background())
		sup := &mockSupervisor{
			postWakeFn: func(ctx context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				cancelParent()
				<-ctx.Done()
				return sleepdriver.PostWakeResponse{}, ctx.Err()
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_800_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(parentCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got (%+v, %v)", res, err)
		}
		if store.claimWakingCalls != 1 || scaleToZeroCalls.Load() != 0 || store.abortWakeCalls != 0 ||
			live["gw-ctx-cancel"].SleepState != platformstate.SleepStateWaking ||
			isCleanupScaleDownOwner(live["gw-ctx-cancel"].TransitionOwner) {
			t.Fatalf("parent cancel rollback leak: claims=%d scale0=%d abortWake=%d live=%+v",
				store.claimWakingCalls, scaleToZeroCalls.Load(), store.abortWakeCalls, live["gw-ctx-cancel"])
		}
	})

	t.Run("noop driver handles ordinary waking rows by desired-running intent, scales down only stopped gateways, retains waking on 409 or missing KubeClient", func(t *testing.T) {
		// Subcase A (P1): desired-running root + ready pod under noop -> finishes PostWake + CommitAwake, NEVER sends scale PATCH.
		var runScalePatches atomic.Int32
		k8sRunning := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-run":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-noop-run", "uid": "dep-uid-nr", "resourceVersion": "rv-nr-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-run":
				runScalePatches.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-noop-run-pod", "uid": "uid-nr"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.90",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveRun := map[string]*platformstate.GatewaySleepState{
			"gw-noop-run": {
				GatewayID:  "gw-noop-run",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 198,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		storeRun := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-noop-run": {GatewayID: "gw-noop-run", DesiredStatus: "running"},
			},
			liveStates: liveRun,
			expired:    []platformstate.GatewaySleepState{*liveRun["gw-noop-run"]},
		}
		supRun := &mockSupervisor{}
		reaperRun := NewSleepReaper(SleepReaperDeps{
			Store:        storeRun,
			Driver:       sleepdriver.NewNoopDriver(),
			KubeClient:   newFakeReaperKubeClient(t, k8sRunning, "prod"),
			Supervisor:   supRun,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_840_000) },
		})
		resRun, err := reaperRun.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || resRun.ReapedWake != 1 || runScalePatches.Load() != 0 || supRun.postWakeCalls != 1 ||
			storeRun.commitAwakeCalls != 1 || storeRun.abortWakeCalls != 0 ||
			liveRun["gw-noop-run"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("noop desired-running ready pod = (%+v, %v) scalePatches=%d postWake=%d commitAwake=%d abortWake=%d live=%+v",
				resRun, err, runScalePatches.Load(), supRun.postWakeCalls, storeRun.commitAwakeCalls, storeRun.abortWakeCalls, liveRun["gw-noop-run"])
		}

		// Subcase B: stopped root + live pod under noop -> acquires cleanup owner, scales down bound to UID/RV, aborts.
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		var patchErr error
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-live":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-noop-live", "uid": "dep-uid-nl", "resourceVersion": "rv-nl-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-live":
				scaleToZeroCalls++
				var body struct {
					Metadata struct {
						UID             string `json:"uid"`
						ResourceVersion string `json:"resourceVersion"`
					} `json:"metadata"`
					Spec struct {
						Replicas *int `json:"replicas"`
					} `json:"spec"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					patchErr = err
				} else if body.Spec.Replicas == nil || *body.Spec.Replicas != 0 || body.Metadata.UID != "dep-uid-nl" || body.Metadata.ResourceVersion != "rv-nl-1" {
					patchErr = errors.New("unexpected noop cleanup PATCH body")
				}
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-noop-live-pod", "uid": "uid-nl"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.91",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		live := map[string]*platformstate.GatewaySleepState{
			"gw-noop-live": {
				GatewayID:  "gw-noop-live",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 200,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-noop-live": {GatewayID: "gw-noop-live", DesiredStatus: "stopped"},
			},
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-noop-live"]},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       sleepdriver.NewNoopDriver(),
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_850_000) },
		})
		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas, gotPatchErr := scaleToZeroCalls, replicas, patchErr
		mu.Unlock()
		if gotPatchErr != nil {
			t.Fatalf("noop cleanup PATCH validation failed: %v", gotPatchErr)
		}
		if err != nil || res.ReapedWake != 1 || gotScale0 != 1 || gotReplicas != 0 || store.abortWakeCalls != 1 ||
			live["gw-noop-live"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("noop live-pod cleanup = (%+v, %v) scale0=%d replicas=%d abortWake=%d live=%+v",
				res, err, gotScale0, gotReplicas, store.abortWakeCalls, live["gw-noop-live"])
		}

		// Subcase C: stopped root + live pod under noop where Deployment PATCH returns 409 Conflict -> retains waking, never aborts.
		var conflictPatches atomic.Int32
		k8sConflict := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-409":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-noop-409", "uid": "dep-uid-n409", "resourceVersion": "rv-n409-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-noop-409":
				conflictPatches.Add(1)
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-noop-409-pod", "uid": "uid-n409"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.92",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		live409 := map[string]*platformstate.GatewaySleepState{
			"gw-noop-409": {
				GatewayID:  "gw-noop-409",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 203,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store409 := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-noop-409": {GatewayID: "gw-noop-409", DesiredStatus: "stopped"},
			},
			liveStates: live409,
			expired:    []platformstate.GatewaySleepState{*live409["gw-noop-409"]},
		}
		reaper409 := NewSleepReaper(SleepReaperDeps{
			Store:        store409,
			Driver:       sleepdriver.NewNoopDriver(),
			KubeClient:   newFakeReaperKubeClient(t, k8sConflict, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_855_000) },
		})
		res409, err := reaper409.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res409.ReapedWake != 0 || conflictPatches.Load() != 1 || store409.abortWakeCalls != 0 ||
			live409["gw-noop-409"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("noop 409 replacement conflict = (%+v, %v) patches=%d abortWake=%d live=%+v",
				res409, err, conflictPatches.Load(), store409.abortWakeCalls, live409["gw-noop-409"])
		}

		// Subcase D: noop driver without KubeClient on ordinary waking row -> retains waking, never aborts.
		liveNoKube := map[string]*platformstate.GatewaySleepState{
			"gw-noop-ord-nk": {
				GatewayID:  "gw-noop-ord-nk",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 205,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		storeNoKube := &fakeReaperStore{
			liveStates: liveNoKube,
			expired:    []platformstate.GatewaySleepState{*liveNoKube["gw-noop-ord-nk"]},
		}
		reaperNoKube := NewSleepReaper(SleepReaperDeps{
			Store:  storeNoKube,
			Driver: sleepdriver.NewNoopDriver(),
			Now:    func() time.Time { return time.UnixMilli(9_860_000) },
		})
		res2, err := reaperNoKube.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 0 || storeNoKube.abortWakeCalls != 0 ||
			liveNoKube["gw-noop-ord-nk"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("noop ordinary without KubeClient = (%+v, %v) abortWake=%d live=%+v",
				res2, err, storeNoKube.abortWakeCalls, liveNoKube["gw-noop-ord-nk"])
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping preserves cold_upgrade invalidated during workload inspection", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		live := map[string]*platformstate.GatewaySleepState{
			"gw-inv-insp": {
				GatewayID:  "gw-inv-insp",
				SleepState: platformstate.SleepStateSleeping,
				SleepEpoch: 260,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
		}
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-inv-insp":
				// Simulate InvalidateSnapshot setting cold_upgrade WITHOUT advancing sleep_epoch
				// while observeDeploymentPrecondition is running before ClaimSleepingCleanup.
				store.mu.Lock()
				live["gw-inv-insp"].WakeMode = platformstate.WakeModeColdUpgrade
				store.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-inv-insp", "uid": "dep-uid-ii", "resourceVersion": "rv-ii-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-inv-insp":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_960_000) },
		})

		// Caller observed stale wake_mode=snapshot before inspection; ClaimSleepingCleanup
		// returns cold_upgrade and AbortWake must preserve cold_upgrade instead of snapshot.
		reaper.reconcileStaleRestoreOnSleeping("gw-inv-insp", 260, platformstate.WakeModeSnapshot, sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-inv-insp",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)

		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if gotScale0 != 1 || gotReplicas != 0 || store.claimCleanupCalls != 1 || store.abortWakeCalls != 1 ||
			store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			live["gw-inv-insp"].SleepState != platformstate.SleepStateSleeping ||
			live["gw-inv-insp"].WakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("invalidate during inspection: scale0=%d replicas=%d claimCleanup=%d abortWake=%d mode=%q live=%+v",
				gotScale0, gotReplicas, store.claimCleanupCalls, store.abortWakeCalls, store.lastAbortWakeMode, live["gw-inv-insp"])
		}
	})

	t.Run("stopped recovery hitting sleeping fence mismatch cleans up live pod via fenced sleeping cleanup", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		retired := false
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop-slp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-stop-slp", "uid": "dep-uid-ss", "resourceVersion": "rv-ss-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop-slp":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-stop-slp": {
				GatewayID:  "gw-stop-slp",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 210,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-stop-slp"]},
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				isRetired := retired
				mu.Unlock()
				root := &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}
				if isRetired {
					root.RetirementClaim = map[string]any{"operationId": "op-retire-ss"}
				}
				return root, nil
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// While Restore is pending, gateway retires AND another recovery
				// returns the row to sleeping (cold_upgrade, epoch 212).
				mu.Lock()
				retired = true
				mu.Unlock()
				store.mu.Lock()
				live["gw-stop-slp"].SleepState = platformstate.SleepStateSleeping
				live["gw-stop-slp"].SleepEpoch = 212
				live["gw-stop-slp"].WakeMode = platformstate.WakeModeColdUpgrade
				live["gw-stop-slp"].TransitionOwner = nil
				store.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.92:3001", PodName: "restored-gw-stop-slp"}, nil
			},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_900_000) },
		})

		if _, err := reaper.RunExpiredTransitionReaperTick(context.Background()); err != nil {
			t.Fatalf("reap tick: %v", err)
		}
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if sup.postWakeCalls != 0 || store.claimCleanupCalls != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			store.abortWakeCalls != 1 || store.lastAbortWakeEpoch != 213 || store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			live["gw-stop-slp"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("stopped recovery sleeping fence cleanup: postWake=%d claimCleanup=%d scale0=%d replicas=%d abortWake=%d epoch=%d mode=%q live=%+v",
				sup.postWakeCalls, store.claimCleanupCalls, gotScale0, gotReplicas, store.abortWakeCalls, store.lastAbortWakeEpoch, store.lastAbortWakeMode, live["gw-stop-slp"])
		}
	})

	t.Run("cleanup PATCH bound to observed Deployment UID/RV rejects replacement Deployment with 409 Conflict", func(t *testing.T) {
		var mu sync.Mutex
		currentUID := "dep-uid-orig"
		currentRV := "rv-orig-1"
		replacementReplicas := 1
		patchCalls := 0
		var patchBodyErr error
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-repl":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-repl", "uid": currentUID, "resourceVersion": currentRV},
					"spec":     map[string]any{"replicas": replacementReplicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-repl":
				patchCalls++
				var body struct {
					Metadata struct {
						UID             string `json:"uid"`
						ResourceVersion string `json:"resourceVersion"`
					} `json:"metadata"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					patchBodyErr = err
				} else if body.Metadata.UID != "dep-uid-orig" || body.Metadata.ResourceVersion != "rv-orig-1" {
					patchBodyErr = errors.New("expected original metadata.uid and metadata.resourceVersion in PATCH body")
				}
				if body.Metadata.UID != currentUID || body.Metadata.ResourceVersion != currentRV {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
					return
				}
				replacementReplicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-repl-pod", "uid": "uid-repl"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.93",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-repl": {
				GatewayID:  "gw-repl",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 220,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-repl"]},
		}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				// Deployment is replaced with a new UID/RV while PostWake is in flight.
				mu.Lock()
				currentUID = "dep-uid-replacement"
				currentRV = "rv-repl-2"
				mu.Unlock()
				return sleepdriver.PostWakeResponse{}, errors.New("post-wake failed")
			},
		}
		nowMs := int64(9_910_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(nowMs) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotPatches, gotReplicas, gotBodyErr := patchCalls, replacementReplicas, patchBodyErr
		mu.Unlock()
		if gotBodyErr != nil {
			t.Fatalf("PATCH body validation failed: %v", gotBodyErr)
		}
		if err != nil || res.ReapedWake != 0 || gotPatches != 1 || gotReplicas != 1 || store.abortWakeCalls != 0 {
			t.Fatalf("replacement Deployment conflict = (%+v, %v) patches=%d replicas=%d abortWake=%d, want 0/1/1/0",
				res, err, gotPatches, gotReplicas, store.abortWakeCalls)
		}

		// Reap the retained row a second time after lease expiry: cleanup owner is
		// bound to dep-uid-orig while replacement Deployment has dep-uid-replacement,
		// so replacement replicas MUST stay 1 with 0 additional PATCHes and 0 aborts!
		nowMs += 120_000
		sup.postWakeFn = func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
			return sleepdriver.PostWakeResponse{}, errors.New("still failing")
		}
		store.expired = []platformstate.GatewaySleepState{*live["gw-repl"]}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotPatches2, gotReplicas2 := patchCalls, replacementReplicas
		mu.Unlock()
		if err != nil || res2.ReapedWake != 0 || gotPatches2 != 1 || gotReplicas2 != 1 || store.abortWakeCalls != 0 {
			t.Fatalf("second reap after 409 conflict = (%+v, %v) patches=%d replicas=%d abortWake=%d, want 0/1/1/0",
				res2, err, gotPatches2, gotReplicas2, store.abortWakeCalls)
		}
	})

	t.Run("expired sleeping_prep 403 Restore rejection does not AbortWake when KubeClient shows live replica and cleans up on concurrent sleeping commit", func(t *testing.T) {
		// Subcase A: 403 Restore rejection with existing live replica -> MUST NOT AbortWake.
		k8sLive := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-prep-403":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-prep-403", "uid": "dep-uid-403", "resourceVersion": "rv-403-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-prep-403-pod", "uid": "uid-403"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.94",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveA := map[string]*platformstate.GatewaySleepState{
			"gw-prep-403": {
				GatewayID:  "gw-prep-403",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 230,
			},
		}
		storeA := &fakeReaperStore{
			liveStates: liveA,
			expired:    []platformstate.GatewaySleepState{*liveA["gw-prep-403"]},
		}
		drvA := &mockDriver{
			name:       "gke-pod-snapshot",
			restoreErr: &kube.APIError{StatusCode: http.StatusForbidden, Path: "/deployments", Body: "forbidden"},
		}
		reaperA := NewSleepReaper(SleepReaperDeps{
			Store:      storeA,
			Driver:     drvA,
			KubeClient: newFakeReaperKubeClient(t, k8sLive, "prod"),
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_920_000) },
		})
		resA, err := reaperA.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || resA.ReapedPrep != 0 || drvA.restoreCalls != 1 || storeA.abortWakeCalls != 0 || liveA["gw-prep-403"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("prep 403 with live replica = (%+v, %v) restore=%d abortWake=%d live=%+v, want waking with restore=1 abortWake=0",
				resA, err, drvA.restoreCalls, storeA.abortWakeCalls, liveA["gw-prep-403"])
		}

		// Subcase B: another leader commits sleeping while sleeping_prep Restore is blocked -> scales back to 0.
		var mu sync.Mutex
		replicas := 1
		scaleToZeroCalls := 0
		k8sSleep := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-prep-slp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-prep-slp", "uid": "dep-uid-ps", "resourceVersion": "rv-ps-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-prep-slp":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-prep-slp", "uid": "uid-ps"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.95",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveB := map[string]*platformstate.GatewaySleepState{
			"gw-prep-slp": {
				GatewayID:  "gw-prep-slp",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 235,
			},
		}
		storeB := &fakeReaperStore{
			liveStates: liveB,
			expired:    []platformstate.GatewaySleepState{*liveB["gw-prep-slp"]},
		}
		drvB := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				storeB.mu.Lock()
				liveB["gw-prep-slp"].SleepState = platformstate.SleepStateSleeping
				liveB["gw-prep-slp"].SleepEpoch = 237
				liveB["gw-prep-slp"].WakeMode = platformstate.WakeModeColdUpgrade
				storeB.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.95:3001", PodName: "restored-gw-prep-slp"}, nil
			},
		}
		reaperB := NewSleepReaper(SleepReaperDeps{
			Store:        storeB,
			Driver:       drvB,
			KubeClient:   newFakeReaperKubeClient(t, k8sSleep, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_930_000) },
		})
		resB, err := reaperB.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err != nil || resB.FenceRaces != 1 || storeB.claimCleanupCalls != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			storeB.abortWakeCalls != 1 || storeB.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			liveB["gw-prep-slp"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("prep concurrent sleeping commit = (%+v, %v) claimCleanup=%d scale0=%d replicas=%d abortWake=%d mode=%q live=%+v",
				resB, err, storeB.claimCleanupCalls, gotScale0, gotReplicas, storeB.abortWakeCalls, storeB.lastAbortWakeMode, liveB["gw-prep-slp"])
		}
	})

	t.Run("expired waking defers CommitAwake when pod UID changes before commit even with same pod IP", func(t *testing.T) {
		var mu sync.Mutex
		podUID := "uid-before-postwake"
		const podIP = "10.4.2.98"
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			uid := podUID
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-uid-swap":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-uid-swap", "uid": "dep-uid-us", "resourceVersion": "rv-us-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-uid-swap-pod", "uid": uid},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      podIP,
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-uid-swap": {
				GatewayID:  "gw-uid-swap",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 240,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-uid-swap"]},
		}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				// Pod is replaced with a new UID (same IP!) while PostWake is completing.
				mu.Lock()
				podUID = "uid-after-postwake"
				mu.Unlock()
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_940_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res.ReapedWake != 0 || sup.postWakeCalls != 1 || store.commitAwakeCalls != 0 || store.abortWakeCalls != 0 ||
			live["gw-uid-swap"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("pod UID swap before CommitAwake = (%+v, %v) postWake=%d commitAwake=%d abortWake=%d live=%+v",
				res, err, sup.postWakeCalls, store.commitAwakeCalls, store.abortWakeCalls, live["gw-uid-swap"])
		}
	})

	t.Run("reconcileStaleFreezeReplicas retries transient non-fence DB errors on GetSleepState and ClaimRecoveryWake", func(t *testing.T) {
		const now = int64(9_950_000)
		live := map[string]*platformstate.GatewaySleepState{
			"gw-db-retry": {
				GatewayID:  "gw-db-retry",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 250,
				WakeMode:   platformstate.WakeModeColdUpgrade,
			},
		}
		var getCalls atomic.Int32
		var claimCalls atomic.Int32
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-db-retry", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-db-retry"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		store.getSleepStateFn = func(gatewayID string) (*platformstate.GatewaySleepState, error) {
			if getCalls.Add(1) == 1 {
				return nil, errors.New("transient pg connection reset")
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			cp := *live[gatewayID]
			return &cp, nil
		}
		store.claimRecoveryFn = func(gatewayID, expectedState string, expectedEpoch int64) (int64, error) {
			store.mu.Lock()
			defer store.mu.Unlock()
			st := live[gatewayID]
			if st.SleepState != expectedState || st.SleepEpoch != expectedEpoch {
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: expectedState,
					Actual:   st.SleepState,
				}
			}
			if claimCalls.Add(1) == 1 {
				// Simulate live epoch advancing concurrently while transient error occurs,
				// proving the retry re-reads GetSleepState before re-claiming.
				st.SleepEpoch++
				return 0, errors.New("transient pg serialization error")
			}
			st.SleepState = platformstate.SleepStateWaking
			st.SleepEpoch++
			o := platformstate.TransitionOwnerRecoveryRestore
			st.TransitionOwner = &o
			return st.SleepEpoch, nil
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{Origin: "http://10.4.2.100:3001", PodName: "restored-gw-db-retry"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &mockSupervisor{},
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 {
			t.Fatalf("sleep tick = (%+v, %v), want Failed=1", res, err)
		}
		// Attempt 1: GetSleepState fails; Attempt 2: GetSleepState (250) + ClaimRecoveryWake fails (bumps to 251);
		// Attempt 3: GetSleepState (251) + ClaimRecoveryWake succeeds (252) -> Restore + CommitAwake.
		if getCalls.Load() != 3 || claimCalls.Load() != 2 || drv.restoreCalls != 1 || store.commitAwakeCalls != 1 ||
			live["gw-db-retry"].SleepState != platformstate.SleepStateAwake || live["gw-db-retry"].SleepEpoch != 252 ||
			live["gw-db-retry"].WakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("transient DB retry recovery: getCalls=%d claimCalls=%d restore=%d commitAwake=%d live=%+v",
				getCalls.Load(), claimCalls.Load(), drv.restoreCalls, store.commitAwakeCalls, live["gw-db-retry"])
		}
	})

	t.Run("pod replacement during PostWake defers CommitAwake in both reconcileStaleFreezeReplicas and expired sleeping_prep recovery", func(t *testing.T) {
		// Subcase A: expired sleeping_prep recovery with same IP, new pod UID during PostWake.
		var muA sync.Mutex
		podUIDA := "uid-prep-orig"
		const podIPA = "10.4.2.101"
		k8sA := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			muA.Lock()
			uid := podUIDA
			muA.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-prep-uid":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-prep-uid", "uid": "dep-uid-pu", "resourceVersion": "rv-pu-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-prep-uid", "uid": uid},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      podIPA,
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveA := map[string]*platformstate.GatewaySleepState{
			"gw-prep-uid": {
				GatewayID:  "gw-prep-uid",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 270,
			},
		}
		storeA := &fakeReaperStore{
			liveStates: liveA,
			expired:    []platformstate.GatewaySleepState{*liveA["gw-prep-uid"]},
		}
		drvA := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				return sleepdriver.WakeResult{Origin: "http://" + podIPA + ":3001", PodName: "restored-gw-prep-uid", PodUID: "uid-prep-orig"}, nil
			},
		}
		supA := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				muA.Lock()
				podUIDA = "uid-prep-replaced"
				muA.Unlock()
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaperA := NewSleepReaper(SleepReaperDeps{
			Store:      storeA,
			Driver:     drvA,
			KubeClient: newFakeReaperKubeClient(t, k8sA, "prod"),
			Supervisor: supA,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_970_000) },
		})
		resA, err := reaperA.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || resA.ReapedPrep != 0 || supA.postWakeCalls != 1 || storeA.commitAwakeCalls != 0 ||
			liveA["gw-prep-uid"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("sleeping_prep pod UID replacement = (%+v, %v) postWake=%d commitAwake=%d live=%+v",
				resA, err, supA.postWakeCalls, storeA.commitAwakeCalls, liveA["gw-prep-uid"])
		}

		// Subcase B: reconcileStaleFreezeReplicas with same IP, new pod UID during PostWake.
		var muB sync.Mutex
		replicasB := 0
		podUIDB := "uid-rec-orig"
		const podIPB = "10.4.2.102"
		k8sB := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			muB.Lock()
			rep, uid := replicasB, podUIDB
			muB.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rec-uid":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-rec-uid", "uid": "dep-uid-ru", "resourceVersion": "rv-ru-1"},
					"spec":     map[string]any{"replicas": rep},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if rep == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-rec-uid", "uid": uid},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      podIPB,
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveB := map[string]*platformstate.GatewaySleepState{
			"gw-rec-uid": {
				GatewayID:  "gw-rec-uid",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 275,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		storeB := &fakeReaperStore{liveStates: liveB}
		drvB := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				muB.Lock()
				replicasB = 1
				muB.Unlock()
				return sleepdriver.WakeResult{Origin: "http://" + podIPB + ":3001", PodName: "restored-gw-rec-uid", PodUID: "uid-rec-orig"}, nil
			},
		}
		supB := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				muB.Lock()
				podUIDB = "uid-rec-replaced"
				muB.Unlock()
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaperB := NewSleepReaper(SleepReaperDeps{
			Store:      storeB,
			Driver:     drvB,
			KubeClient: newFakeReaperKubeClient(t, k8sB, "prod"),
			Supervisor: supB,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_975_000) },
		})
		reaperB.reconcileStaleFreezeReplicas("gw-rec-uid", sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-rec-uid",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)
		if supB.postWakeCalls != 1 || storeB.commitAwakeCalls != 0 || liveB["gw-rec-uid"].SleepState != platformstate.SleepStateWaking {
			t.Fatalf("reconcileStaleFreezeReplicas pod UID replacement: postWake=%d commitAwake=%d live=%+v",
				supB.postWakeCalls, storeB.commitAwakeCalls, liveB["gw-rec-uid"])
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping records durable cleanup claim even on transient K8s inspection failure and retries on next waking tick", func(t *testing.T) {
		var mu sync.Mutex
		inspectFails := true
		replicas := 1
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-insp-fail":
				if inspectFails {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-insp-fail", "uid": "dep-uid-if", "resourceVersion": "rv-if-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-insp-fail":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-insp-fail-pod", "uid": "uid-if"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.103",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-insp-fail": {
				GatewayID:  "gw-insp-fail",
				SleepState: platformstate.SleepStateSleeping,
				SleepEpoch: 280,
				WakeMode:   platformstate.WakeModeColdUpgrade,
			},
		}
		store := &fakeReaperStore{liveStates: live}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_980_000) },
		})

		// First attempt: K8s inspection returns 503, but ClaimSleepingCleanup MUST ALREADY
		// have recorded a durable cleanup waking row with CleanupReasonSleepingCleanup!
		reaper.reconcileStaleRestoreOnSleeping("gw-insp-fail", 280, platformstate.WakeModeColdUpgrade, sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-insp-fail",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)
		if store.claimCleanupCalls != 1 || live["gw-insp-fail"].SleepState != platformstate.SleepStateWaking ||
			live["gw-insp-fail"].SleepEpoch != 281 || !isCleanupScaleDownOwner(live["gw-insp-fail"].TransitionOwner) {
			t.Fatalf("after transient inspect failure: claimCleanup=%d live=%+v", store.claimCleanupCalls, live["gw-insp-fail"])
		}

		// Subsequent expired-waking tick after K8s recovers completes scale-down and AbortWake!
		mu.Lock()
		inspectFails = false
		mu.Unlock()
		store.expired = []platformstate.GatewaySleepState{*live["gw-insp-fail"]}
		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err != nil || res.ReapedWake != 1 || gotScale0 != 1 || gotReplicas != 0 || store.abortWakeCalls != 1 ||
			live["gw-insp-fail"].SleepState != platformstate.SleepStateSleeping ||
			live["gw-insp-fail"].WakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("retry cleanup tick = (%+v, %v) scale0=%d replicas=%d abortWake=%d live=%+v",
				res, err, gotScale0, gotReplicas, store.abortWakeCalls, live["gw-insp-fail"])
		}
	})

	t.Run("ambiguous AbortWake followed by independent wake leaving healthy live pod does not take over newer awake epoch", func(t *testing.T) {
		k8sHealthy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-indep-wake":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-indep-wake", "uid": "dep-uid-iw", "resourceVersion": "rv-iw-2"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-indep-wake-pod", "uid": "uid-iw-new"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.104",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-indep-wake": {
				GatewayID:  "gw-indep-wake",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 292,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{liveStates: live}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			KubeClient: newFakeReaperKubeClient(t, k8sHealthy, "prod"),
			Supervisor: sup,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_985_000) },
		})

		reconciled := reaper.reconcileIfSupersededAfterScaleDown(context.Background(), "gw-indep-wake", 290, sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-indep-wake",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)
		if reconciled || store.claimRecoveryCalls != 0 || drv.restoreCalls != 0 || sup.postWakeCalls != 0 ||
			live["gw-indep-wake"].SleepEpoch != 292 {
			t.Fatalf("healthy independent wake must not be disrupted: reconciled=%v claimRecovery=%d restore=%d postWake=%d live=%+v",
				reconciled, store.claimRecoveryCalls, drv.restoreCalls, sup.postWakeCalls, live["gw-indep-wake"])
		}
	})

	t.Run("expired cleanup row revalidates stop intent and authorized Deployment UID before scaling down", func(t *testing.T) {
		// Subcase A: stopped cleanup claimed for dep-uid-old, then gateway becomes desired-running
		// again with replacement dep-uid-new and a Ready pod -> ZERO scale PATCHes, completes wake.
		var patchesA atomic.Int32
		k8sA := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-rev":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-cln-rev", "uid": "dep-uid-new", "resourceVersion": "rv-new-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-rev":
				patchesA.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-cln-rev-pod", "uid": "uid-cr-new"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.105",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		stoppedOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-old")
		liveA := map[string]*platformstate.GatewaySleepState{
			"gw-cln-rev": {
				GatewayID:       "gw-cln-rev",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      300,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &stoppedOwner,
			},
		}
		storeA := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-cln-rev": {GatewayID: "gw-cln-rev", DesiredStatus: "running"},
			},
			liveStates: liveA,
			expired:    []platformstate.GatewaySleepState{*liveA["gw-cln-rev"]},
		}
		supA := &mockSupervisor{}
		reaperA := NewSleepReaper(SleepReaperDeps{
			Store:      storeA,
			Driver:     &mockDriver{name: "gke-pod-snapshot"},
			KubeClient: newFakeReaperKubeClient(t, k8sA, "prod"),
			Supervisor: supA,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_990_000) },
		})
		resA, err := reaperA.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || resA.ReapedWake != 1 || patchesA.Load() != 0 || supA.postWakeCalls != 1 ||
			storeA.commitAwakeCalls != 1 || storeA.abortWakeCalls != 0 ||
			liveA["gw-cln-rev"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("stopped cleanup reversed to running = (%+v, %v) patches=%d postWake=%d commitAwake=%d abortWake=%d live=%+v",
				resA, err, patchesA.Load(), supA.postWakeCalls, storeA.commitAwakeCalls, storeA.abortWakeCalls, liveA["gw-cln-rev"])
		}

		// Subcase A2: stopped cleanup reversed to running while retaining the ORIGINAL Deployment UID ->
		// ZERO scale PATCHes and commits awake.
		var patchesA2 atomic.Int32
		k8sA2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-same":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-cln-same", "uid": "dep-uid-old", "resourceVersion": "rv-old-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-same":
				patchesA2.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-cln-same-pod", "uid": "uid-cs-orig"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.108",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		liveA2 := map[string]*platformstate.GatewaySleepState{
			"gw-cln-same": {
				GatewayID:       "gw-cln-same",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      302,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &stoppedOwner,
			},
		}
		storeA2 := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-cln-same": {GatewayID: "gw-cln-same", DesiredStatus: "running"},
			},
			liveStates: liveA2,
			expired:    []platformstate.GatewaySleepState{*liveA2["gw-cln-same"]},
		}
		supA2 := &mockSupervisor{}
		reaperA2 := NewSleepReaper(SleepReaperDeps{
			Store:      storeA2,
			Driver:     &mockDriver{name: "gke-pod-snapshot"},
			KubeClient: newFakeReaperKubeClient(t, k8sA2, "prod"),
			Supervisor: supA2,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_991_000) },
		})
		resA2, err := reaperA2.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || resA2.ReapedWake != 1 || patchesA2.Load() != 0 || supA2.postWakeCalls != 1 ||
			storeA2.commitAwakeCalls != 1 || storeA2.abortWakeCalls != 0 ||
			liveA2["gw-cln-same"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("stopped cleanup reversed to running (same UID) = (%+v, %v) patches=%d postWake=%d commitAwake=%d abortWake=%d live=%+v",
				resA2, err, patchesA2.Load(), supA2.postWakeCalls, storeA2.commitAwakeCalls, storeA2.abortWakeCalls, liveA2["gw-cln-same"])
		}

		// Subcase B (P2 #8): rollback cleanup bound to dep-uid-old encounters replacement dep-uid-new
		// while gateway is explicitly stopped -> re-authorizes stopped cleanup for dep-uid-new,
		// scales it down, and aborts to sleeping instead of looping forever.
		var muB sync.Mutex
		replicasB := 1
		patchesB := 0
		k8sB := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			muB.Lock()
			defer muB.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-uid":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-cln-uid", "uid": "dep-uid-new", "resourceVersion": "rv-new-2"},
					"spec":     map[string]any{"replicas": replicasB},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cln-uid":
				patchesB++
				replicasB = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicasB == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-cln-uid-pod", "uid": "uid-cu-new"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.106",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		rollbackOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonRollback, "dep-uid-old")
		liveB := map[string]*platformstate.GatewaySleepState{
			"gw-cln-uid": {
				GatewayID:       "gw-cln-uid",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      305,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &rollbackOwner,
			},
		}
		storeB := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-cln-uid": {GatewayID: "gw-cln-uid", DesiredStatus: "stopped"},
			},
			liveStates: liveB,
			expired:    []platformstate.GatewaySleepState{*liveB["gw-cln-uid"]},
		}
		reaperB := NewSleepReaper(SleepReaperDeps{
			Store:        storeB,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sB, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(9_992_000) },
		})
		resB, err := reaperB.RunExpiredTransitionReaperTick(context.Background())
		muB.Lock()
		gotPatchesB, gotReplicasB := patchesB, replicasB
		muB.Unlock()
		if err != nil || resB.ReapedWake != 1 || gotPatchesB != 1 || gotReplicasB != 0 || storeB.abortWakeCalls != 1 ||
			liveB["gw-cln-uid"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("stopped gateway with replaced Deployment UID = (%+v, %v) patches=%d replicas=%d abortWake=%d live=%+v",
				resB, err, gotPatchesB, gotReplicasB, storeB.abortWakeCalls, liveB["gw-cln-uid"])
		}
	})

	t.Run("expired recovery-restore waking row at 0 replicas resumes Restore instead of aborting to sleeping while desired running", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			rep := replicas
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rec-crash":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-rec-crash", "uid": "dep-uid-rc", "resourceVersion": "rv-rc-1"},
					"spec":     map[string]any{"replicas": rep},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if rep == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-rec-crash", "uid": "uid-rc-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.107",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		recOwner := platformstate.TransitionOwnerRecoveryRestore
		live := map[string]*platformstate.GatewaySleepState{
			"gw-rec-crash": {
				GatewayID:       "gw-rec-crash",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      310,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &recOwner,
			},
		}
		store := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-rec-crash": {GatewayID: "gw-rec-crash", DesiredStatus: "running"},
			},
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-rec-crash"]},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				replicas = 1
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.107:3001", PodName: "restored-gw-rec-crash", PodUID: "uid-rc-1"}, nil
			},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			KubeClient: newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor: sup,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(9_995_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res.ReapedWake != 1 || drv.restoreCalls != 1 || sup.postWakeCalls != 1 ||
			store.commitAwakeCalls != 1 || store.abortWakeCalls != 0 ||
			live["gw-rec-crash"].SleepState != platformstate.SleepStateAwake ||
			live["gw-rec-crash"].ActiveEndpointOrigin == nil || *live["gw-rec-crash"].ActiveEndpointOrigin != "http://10.4.2.107:3001" {
			t.Fatalf("recovery-restore crash resume = (%+v, %v) restore=%d postWake=%d commitAwake=%d abortWake=%d live=%+v",
				res, err, drv.restoreCalls, sup.postWakeCalls, store.commitAwakeCalls, store.abortWakeCalls, live["gw-rec-crash"])
		}
	})

	t.Run("Restore omitting PodUID defers PostWake and CommitAwake when initial inspection fails or sees ambiguous rollout", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			handler http.HandlerFunc
		}{
			{
				name: "inspection fails 503",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
				},
			},
			{
				name: "ambiguous competing ready pods",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-omit-uid":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-omit-uid", "uid": "dep-uid-ou", "resourceVersion": "rv-ou-1"},
							"spec":     map[string]any{"replicas": 1},
						})
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"items": []any{
								map[string]any{
									"metadata": map[string]any{"name": "pod-a", "uid": "uid-a"},
									"status": map[string]any{
										"phase":      "Running",
										"podIP":      "10.4.2.110",
										"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
									},
								},
								map[string]any{
									"metadata": map[string]any{"name": "pod-b", "uid": "uid-b"},
									"status": map[string]any{
										"phase":      "Running",
										"podIP":      "10.4.2.111",
										"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
									},
								},
							},
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				live := map[string]*platformstate.GatewaySleepState{
					"gw-omit-uid": {
						GatewayID:  "gw-omit-uid",
						SleepState: platformstate.SleepStateSleepingPrep,
						SleepEpoch: 320,
					},
				}
				store := &fakeReaperStore{
					liveStates: live,
					expired:    []platformstate.GatewaySleepState{*live["gw-omit-uid"]},
				}
				drv := &mockDriver{
					name: "gke-pod-snapshot",
					restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
						// Driver omits PodUID!
						return sleepdriver.WakeResult{Origin: "http://10.4.2.110:3001", PodName: "pod-a"}, nil
					},
				}
				sup := &mockSupervisor{}
				reaper := NewSleepReaper(SleepReaperDeps{
					Store:      store,
					Driver:     drv,
					KubeClient: newFakeReaperKubeClient(t, tc.handler, "prod"),
					Supervisor: sup,
					Namespace:  "prod",
					Now:        func() time.Time { return time.UnixMilli(10_000_000) },
				})

				res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
				if err != nil || res.ReapedPrep != 0 || sup.postWakeCalls != 0 || store.commitAwakeCalls != 0 ||
					live["gw-omit-uid"].SleepState != platformstate.SleepStateWaking {
					t.Fatalf("omitted PodUID (%s) = (%+v, %v) postWake=%d commitAwake=%d live=%+v",
						tc.name, res, err, sup.postWakeCalls, store.commitAwakeCalls, live["gw-omit-uid"])
				}
			})
		}
	})

	t.Run("abortStoppedRecoveryWake skips cleanup claim and scale-down when gateway restarts during Deployment inspection", func(t *testing.T) {
		var mu sync.Mutex
		desiredStatus := "stopped"
		var patchCalls atomic.Int32
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-restart-insp":
				// Gateway flips back to running while Deployment is being inspected!
				mu.Lock()
				desiredStatus = "running"
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-restart-insp", "uid": "dep-uid-ri", "resourceVersion": "rv-ri-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-restart-insp":
				patchCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-restart-insp-pod", "uid": "uid-ri"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.112",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-restart-insp": {
				GatewayID:  "gw-restart-insp",
				SleepState: platformstate.SleepStateWaking,
				SleepEpoch: 330,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				st := desiredStatus
				mu.Unlock()
				return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: st}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(10_010_000) },
		})

		reaper.abortStoppedRecoveryWake("gw-restart-insp", 330, platformstate.TransitionOwnerRecoveryRestore, sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-restart-insp",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)

		if store.claimOwnedCleanupCalls != 0 || store.claimWakingCalls != 0 || patchCalls.Load() != 0 || store.abortWakeCalls != 0 ||
			live["gw-restart-insp"].SleepEpoch != 330 {
			t.Fatalf("restart during inspection must skip cleanup: claimOwned=%d claimWaking=%d patches=%d abortWake=%d live=%+v",
				store.claimOwnedCleanupCalls, store.claimWakingCalls, patchCalls.Load(), store.abortWakeCalls, live["gw-restart-insp"])
		}
	})

	t.Run("reconcileStaleRestoreOnSleeping persists Deployment A UID before first scale attempt so replacement Deployment B is never scaled down on retry", func(t *testing.T) {
		var mu sync.Mutex
		currentUID := "dep-uid-A"
		currentRV := "rv-A-1"
		scaleStatus := http.StatusInternalServerError
		patchesA := 0
		patchesB := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-bind-uid":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-bind-uid", "uid": currentUID, "resourceVersion": currentRV},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-bind-uid":
				if currentUID == "dep-uid-A" {
					patchesA++
				} else {
					patchesB++
				}
				w.WriteHeader(scaleStatus)
				_, _ = w.Write([]byte(`{"reason":"InternalError"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-bind-uid-pod", "uid": "uid-pod-" + currentUID},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.113",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-bind-uid": {
				GatewayID:  "gw-bind-uid",
				SleepState: platformstate.SleepStateSleeping,
				SleepEpoch: 340,
				WakeMode:   platformstate.WakeModeColdBoot,
			},
		}
		store := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-bind-uid": {GatewayID: "gw-bind-uid", DesiredStatus: "running"},
			},
			liveStates: live,
		}
		nowMs := int64(10_020_000)
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(nowMs) },
		})

		// First attempt: inspect Deployment A -> ClaimSleepingCleanup atomically persists dep-uid-A -> scale PATCH fails 500.
		reaper.reconcileStaleRestoreOnSleeping("gw-bind-uid", 340, platformstate.WakeModeColdBoot, sleepdriver.GatewaySleepTarget{
			GatewayID: "gw-bind-uid",
			Namespace: "prod",
		}, defaultMaxTakeoverReconciles)
		if store.claimCleanupCalls != 1 || live["gw-bind-uid"].TransitionOwner == nil {
			t.Fatalf("expected ClaimSleepingCleanup to persist dep-uid-A before scale attempt: claimCleanup=%d live=%+v", store.claimCleanupCalls, live["gw-bind-uid"])
		}
		if ok, reason, uid := platformstate.ParseCleanupOwner(*live["gw-bind-uid"].TransitionOwner); !ok || reason != platformstate.CleanupReasonSleepingCleanup || uid != "dep-uid-A" {
			t.Fatalf("persisted cleanup owner = %q, want sleeping-cleanup:dep-uid-A", *live["gw-bind-uid"].TransitionOwner)
		}

		// Deployment B replaces Deployment A before the expired cleanup retry tick!
		nowMs += 120_000
		mu.Lock()
		currentUID = "dep-uid-B"
		currentRV = "rv-B-1"
		scaleStatus = http.StatusOK
		mu.Unlock()
		store.expired = []platformstate.GatewaySleepState{*live["gw-bind-uid"]}
		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotA, gotB := patchesA, patchesB
		mu.Unlock()
		if err != nil || gotA != 1 || gotB != 0 || store.abortWakeCalls != 0 {
			t.Fatalf("replacement Deployment B must NOT be scaled down: res=(%+v, %v) patchesA=%d patchesB=%d abortWake=%d live=%+v",
				res, err, gotA, gotB, store.abortWakeCalls, live["gw-bind-uid"])
		}
	})

	t.Run("post-Restore gateway root read error still checks sleeping ownership loss and cleans up live pod", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		var rootCalls atomic.Int32
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-root-err":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-root-err", "uid": "dep-uid-re", "resourceVersion": "rv-re-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-root-err":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-root-err", "uid": "uid-re"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.114",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-root-err": {
				GatewayID:  "gw-root-err",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 350,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-root-err"]},
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				if rootCalls.Add(1) == 1 {
					return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}, nil
				}
				// Post-Restore gateway root read fails transiently!
				return nil, errors.New("transient pg root read error")
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Another leader commits sleeping while Restore is running.
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-root-err"].SleepState = platformstate.SleepStateSleeping
				live["gw-root-err"].SleepEpoch = 352
				live["gw-root-err"].WakeMode = platformstate.WakeModeColdUpgrade
				store.mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.114:3001", PodName: "restored-gw-root-err", PodUID: "uid-re"}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(10_030_000) },
		})

		_, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if err == nil || store.claimCleanupCalls != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			store.abortWakeCalls != 1 || store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade ||
			live["gw-root-err"].SleepState != platformstate.SleepStateSleeping {
			t.Fatalf("post-Restore root read error sleeping cleanup: err=%v claimCleanup=%d scale0=%d replicas=%d abortWake=%d mode=%q live=%+v",
				err, store.claimCleanupCalls, gotScale0, gotReplicas, store.abortWakeCalls, store.lastAbortWakeMode, live["gw-root-err"])
		}
	})

	t.Run("reconcileStaleFreezeReplicas skips compensation when Deployment is already running for awake gateway", func(t *testing.T) {
		k8sAlreadyUp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-already-up":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-already-up", "uid": "dep-uid-au", "resourceVersion": "rv-au-2"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-already-up-pod", "uid": "uid-au"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.115",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		const now = int64(10_040_000)
		live := map[string]*platformstate.GatewaySleepState{
			"gw-already-up": {
				GatewayID:  "gw-already-up",
				SleepState: platformstate.SleepStateAwake,
				SleepEpoch: 360,
				WakeMode:   platformstate.WakeModeSnapshot,
			},
		}
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-already-up", "u-1", now-1_000_000)},
			liveStates: live,
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-already-up"},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleepingPrep,
				Actual:   platformstate.SleepStateAwake,
			},
		}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			KubeClient: newFakeReaperKubeClient(t, k8sAlreadyUp, "prod"),
			Supervisor: sup,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		res, err := reaper.RunIdleSleepTick(context.Background())
		if err != nil || res.Failed != 1 || store.claimRecoveryCalls != 0 || drv.restoreCalls != 0 ||
			sup.postWakeCalls != 0 || live["gw-already-up"].SleepEpoch != 360 {
			t.Fatalf("already-up awake gateway must skip compensation: res=(%+v, %v) claimRecovery=%d restore=%d postWake=%d live=%+v",
				res, err, store.claimRecoveryCalls, drv.restoreCalls, sup.postWakeCalls, live["gw-already-up"])
		}
	})

	t.Run("stopped cleanup that crashed at 0 replicas resumes recovery when gateway is requested running again", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			rep := replicas
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-stop-0-run":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-stop-0-run", "uid": "dep-uid-s0r", "resourceVersion": "rv-s0r-1"},
					"spec":     map[string]any{"replicas": rep},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if rep == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-stop-0-run", "uid": "uid-s0r-1"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.120",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		stoppedOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-s0r")
		live := map[string]*platformstate.GatewaySleepState{
			"gw-stop-0-run": {
				GatewayID:       "gw-stop-0-run",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      370,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &stoppedOwner,
			},
		}
		store := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-stop-0-run": {GatewayID: "gw-stop-0-run", DesiredStatus: "running"},
			},
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-stop-0-run"]},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				mu.Lock()
				replicas = 1
				mu.Unlock()
				return sleepdriver.WakeResult{Origin: "http://10.4.2.120:3001", PodName: "restored-gw-stop-0-run", PodUID: "uid-s0r-1"}, nil
			},
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			KubeClient: newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor: sup,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(10_050_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res.ReapedWake != 1 || drv.restoreCalls != 1 || sup.postWakeCalls != 1 ||
			store.commitAwakeCalls != 1 || store.abortWakeCalls != 0 ||
			live["gw-stop-0-run"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("stopped cleanup crashed at 0 then desired running = (%+v, %v) restore=%d postWake=%d commitAwake=%d abortWake=%d live=%+v",
				res, err, drv.restoreCalls, sup.postWakeCalls, store.commitAwakeCalls, store.abortWakeCalls, live["gw-stop-0-run"])
		}
	})

	t.Run("stopped cleanup retry revalidates desiredRunning AFTER ClaimExpiredWaking and skips scale-down when flipped back to running without changing Deployment", func(t *testing.T) {
		var mu sync.Mutex
		desiredStatus := "stopped"
		var scalePatches atomic.Int32
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-post-claim":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-post-claim", "uid": "dep-uid-pc", "resourceVersion": "rv-pc-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-post-claim":
				scalePatches.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "octogee-gateway-gw-post-claim-pod", "uid": "uid-pc"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.121",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		stoppedOwner := platformstate.FormatCleanupOwner(platformstate.CleanupReasonStopped, "dep-uid-pc")
		live := map[string]*platformstate.GatewaySleepState{
			"gw-post-claim": {
				GatewayID:       "gw-post-claim",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      380,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &stoppedOwner,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-post-claim"]},
			getRootFn: func(gatewayID string) (*platformstate.GatewayRoot, error) {
				mu.Lock()
				st := desiredStatus
				mu.Unlock()
				return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: st}, nil
			},
		}
		store.claimWakingFn = func(gatewayID string, expectedEpoch int64) (int64, error) {
			store.mu.Lock()
			st := live[gatewayID]
			st.SleepEpoch = expectedEpoch + 1
			ep := st.SleepEpoch
			store.mu.Unlock()
			// Gateway flips back to running AFTER DB claim without touching the Deployment!
			mu.Lock()
			desiredStatus = "running"
			mu.Unlock()
			return ep, nil
		}
		sup := &mockSupervisor{}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     &mockDriver{name: "gke-pod-snapshot"},
			KubeClient: newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor: sup,
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(10_060_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || scalePatches.Load() != 0 || store.abortWakeCalls != 0 ||
			res.ReapedWake != 1 || store.commitAwakeCalls != 1 ||
			live["gw-post-claim"].SleepState != platformstate.SleepStateAwake {
			t.Fatalf("post-claim intent reversal = (%+v, %v) scalePatches=%d abortWake=%d commitAwake=%d live=%+v",
				res, err, scalePatches.Load(), store.abortWakeCalls, store.commitAwakeCalls, live["gw-post-claim"])
		}
	})

	t.Run("delayed Restore scale-up followed by parent context cancellation still runs bounded sleeping-ownership cleanup", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 0
		scaleToZeroCalls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cancel-slp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-cancel-slp", "uid": "dep-uid-cs", "resourceVersion": "rv-cs-1"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-cancel-slp":
				scaleToZeroCalls++
				replicas = 0
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if replicas == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-cancel-slp", "uid": "uid-cs"},
							"status": map[string]any{
								"phase":      "Running",
								"podIP":      "10.4.2.122",
								"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		live := map[string]*platformstate.GatewaySleepState{
			"gw-cancel-slp": {
				GatewayID:  "gw-cancel-slp",
				SleepState: platformstate.SleepStateSleepingPrep,
				SleepEpoch: 390,
			},
		}
		store := &fakeReaperStore{
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-cancel-slp"]},
		}
		parentCtx, cancelParent := context.WithCancel(context.Background())
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(ctx context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				// Restore applies scale-up while another leader commits sleeping,
				// then parent leadership context cancels Restore!
				mu.Lock()
				replicas = 1
				mu.Unlock()
				store.mu.Lock()
				live["gw-cancel-slp"].SleepState = platformstate.SleepStateSleeping
				live["gw-cancel-slp"].SleepEpoch = 392
				live["gw-cancel-slp"].WakeMode = platformstate.WakeModeColdUpgrade
				store.mu.Unlock()
				cancelParent()
				<-ctx.Done()
				return sleepdriver.WakeResult{}, ctx.Err()
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       drv,
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(10_070_000) },
		})

		_, err := reaper.RunExpiredTransitionReaperTick(parentCtx)
		mu.Lock()
		gotScale0, gotReplicas := scaleToZeroCalls, replicas
		mu.Unlock()
		if !errors.Is(err, context.Canceled) || store.claimCleanupCalls != 1 || gotScale0 != 1 || gotReplicas != 0 ||
			store.abortWakeCalls != 1 || store.lastAbortWakeMode != platformstate.WakeModeColdUpgrade {
			t.Fatalf("cancelled Restore sleeping cleanup: err=%v claimCleanup=%d scale0=%d replicas=%d abortWake=%d mode=%q live=%+v",
				err, store.claimCleanupCalls, gotScale0, gotReplicas, store.abortWakeCalls, store.lastAbortWakeMode, live["gw-cancel-slp"])
		}
	})

	t.Run("expired recovery-restore waking row with replicas=1 and unready pod retains recovery ownership instead of rolling back", func(t *testing.T) {
		var scalePatches atomic.Int32
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rec-pending":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-rec-pending", "uid": "dep-uid-rp", "resourceVersion": "rv-rp-1"},
					"spec":     map[string]any{"replicas": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-rec-pending":
				scalePatches.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				// Pod is still Pending / not Ready yet.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						map[string]any{
							"metadata": map[string]any{"name": "restored-gw-rec-pending", "uid": "uid-rp"},
							"status": map[string]any{
								"phase":      "Pending",
								"conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		recOwner := platformstate.TransitionOwnerRecoveryRestore
		live := map[string]*platformstate.GatewaySleepState{
			"gw-rec-pending": {
				GatewayID:       "gw-rec-pending",
				SleepState:      platformstate.SleepStateWaking,
				SleepEpoch:      400,
				WakeMode:        platformstate.WakeModeColdBoot,
				TransitionOwner: &recOwner,
			},
		}
		store := &fakeReaperStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw-rec-pending": {GatewayID: "gw-rec-pending", DesiredStatus: "running"},
			},
			liveStates: live,
			expired:    []platformstate.GatewaySleepState{*live["gw-rec-pending"]},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     &mockDriver{name: "gke-pod-snapshot"},
			KubeClient: newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor: &mockSupervisor{},
			Namespace:  "prod",
			Now:        func() time.Time { return time.UnixMilli(10_080_000) },
		})

		res, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res.ReapedWake != 0 || scalePatches.Load() != 0 || store.abortWakeCalls != 0 ||
			live["gw-rec-pending"].SleepState != platformstate.SleepStateWaking ||
			live["gw-rec-pending"].SleepEpoch != 401 ||
			live["gw-rec-pending"].TransitionOwner == nil || !platformstate.IsRecoveryRestoreOwner(*live["gw-rec-pending"].TransitionOwner) {
			t.Fatalf("recovery-restore unready startup = (%+v, %v) scalePatches=%d abortWake=%d live=%+v",
				res, err, scalePatches.Load(), store.abortWakeCalls, live["gw-rec-pending"])
		}
	})
}
