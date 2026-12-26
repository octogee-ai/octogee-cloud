package loops

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type fakeReaperStore struct {
	mu                     sync.Mutex
	candidates             []SleepCandidate
	roots                  map[string]*platformstate.GatewayRoot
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
	commitAwakeCalls       int
	lastCommitAwakeEpoch   int64
	lastCommitAwakeOrigin  string
	abortWakeCalls         int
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
	defer s.mu.Unlock()
	if s.roots != nil {
		return s.roots[gatewayID], nil
	}
	return &platformstate.GatewayRoot{GatewayID: gatewayID, DesiredStatus: "running"}, nil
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

func (s *fakeReaperStore) ClaimExpiredSleepPrep(_ context.Context, gatewayID string, expectedEpoch int64, _ string, nowMs, _ int64) (int64, error) {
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
	return expectedEpoch + 1, nil
}

func (s *fakeReaperStore) CommitAwake(_ context.Context, _ string, expectedEpoch int64, origin string, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitAwakeCalls++
	s.lastCommitAwakeEpoch = expectedEpoch
	s.lastCommitAwakeOrigin = origin
	return nil
}

func (s *fakeReaperStore) AbortWake(_ context.Context, _ string, _, _ int64, wakeMode, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abortWakeCalls++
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
	store := &fakeReaperStore{
		expired: []platformstate.GatewaySleepState{
			{GatewayID: "gw-prep", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 5},
			{GatewayID: "gw-wake-snap", SleepState: platformstate.SleepStateWaking, SleepEpoch: 9, WakeMode: platformstate.WakeModeSnapshot},
			{GatewayID: "gw-wake-upgrade", SleepState: platformstate.SleepStateWaking, SleepEpoch: 11, WakeMode: platformstate.WakeModeColdUpgrade},
		},
	}
	reaper := NewSleepReaper(SleepReaperDeps{
		Store: store,
		Now:   func() time.Time { return time.UnixMilli(5_000_000) },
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

	// 5. When ClaimExpiredSleepPrep wins and Restore fails, reaper reverts waking -> sleeping (cold_boot)
	// via AbortWake and never calls CommitAwake.
	store.claimPrepFenceMismatch = false
	drv.restoreErr = errors.New("kube api unavailable")
	reapRes, err = reaper.RunExpiredTransitionReaperTick(context.Background())
	if err != nil || reapRes.ReapedPrep != 0 || store.commitAwakeCalls != 0 || store.abortWakeCalls != 1 || drv.restoreCalls != 1 {
		t.Fatalf("failed-restore reap = (%+v, %v) commitAwake=%d abortWake=%d restore=%d, want ReapedPrep=0 commitAwake=0 abortWake=1 restore=1",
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
		sup.postWakeCalls != 1 || store.lastCommitAwakeEpoch != 12 || store.lastCommitAwakeOrigin != "http://10.4.2.88:3001" || drv.restoreCalls != 2 {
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
	if boundedRes.ReapedPrep != 1 || lockedStore.claimPrepCalls != 2 || lockedStore.abortWakeCalls != 1 || lockedStore.commitAwakeCalls != 1 {
		t.Fatalf("bounded reap = %+v claims=%d abortWake=%d commitAwake=%d, want ReapedPrep=1 claims=2 abortWake=1 commitAwake=1",
			boundedRes, lockedStore.claimPrepCalls, lockedStore.abortWakeCalls, lockedStore.commitAwakeCalls)
	}
	if len(lockedStore.claimPrepNowMs) != 2 || lockedStore.claimPrepNowMs[1] <= lockedStore.claimPrepNowMs[0] {
		t.Fatalf("expected fresh per-row timestamps on claims, got %v", lockedStore.claimPrepNowMs)
	}
}
