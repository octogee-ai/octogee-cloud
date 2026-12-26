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
		store := &fakeReaperStore{
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-timeout", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 7},
			},
		}
		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(ctx context.Context, _ sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				<-ctx.Done()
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
		if res.ReapedPrep != 0 || store.claimPrepCalls != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 {
			t.Fatalf("timeout reap = %+v claims=%d abortWake=%d commitAwake=%d, want abortWake=0 (leave in waking)",
				res, store.claimPrepCalls, store.abortWakeCalls, store.commitAwakeCalls)
		}
	})

	t.Run("PostWake failure on tick 1 followed by waking-expiry tick 2 retries PostWake and commits awake instead of AbortWake", func(t *testing.T) {
		store := &fakeReaperStore{
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-pw", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 20},
			},
		}
		drv := &mockDriver{name: "gke-pod-snapshot"}
		var postAttempts atomic.Int32
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if postAttempts.Add(1) == 1 {
					return sleepdriver.PostWakeResponse{}, errors.New("transient supervisor error")
				}
				return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch}, nil
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(4_000_000) },
		})

		// Tick 1: expired sleeping_prep -> ClaimExpiredSleepPrep (epoch 21) -> Restore succeeds -> PostWake fails -> stays in waking.
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if res1.ReapedPrep != 0 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 {
			t.Fatalf("tick 1 = %+v abortWake=%d commitAwake=%d, want 0/0/0", res1, store.abortWakeCalls, store.commitAwakeCalls)
		}

		// Tick 2: the waking lease (epoch 21) expires -> must NOT call AbortWake while pod is live;
		// must retry PostWake and commit awake.
		store.expired = []platformstate.GatewaySleepState{
			{GatewayID: "gw-pw", SleepState: platformstate.SleepStateWaking, SleepEpoch: 21, WakeMode: platformstate.WakeModeColdBoot},
		}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if res2.ReapedWake != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 1 || store.lastCommitAwakeEpoch != 21 {
			t.Fatalf("tick 2 = %+v abortWake=%d commitAwake=%d epoch=%d, want ReapedWake=1 abortWake=0 commitAwake=1 epoch=21",
				res2, store.abortWakeCalls, store.commitAwakeCalls, store.lastCommitAwakeEpoch)
		}
	})

	t.Run("cross-leader stale Freeze hitting CommitSleeping fence mismatch reconciles Deployment replicas back up", func(t *testing.T) {
		const now = int64(5_000_000)
		store := &fakeReaperStore{
			candidates: []SleepCandidate{makeIdleCandidate("gw-stale", "u-1", now-1_000_000)},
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

		drv := &mockDriver{
			name: "gke-pod-snapshot",
			restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.WakeResult, error) {
				replicas.Store(1)
				return sleepdriver.WakeResult{Origin: "http://10.4.2.77:3001", PodName: "restored-" + target.GatewayID}, nil
			},
		}
		// Wrap Freeze so we can pause before scaling to 0, run a competing leader's reaper, then resume.
		pausedDrv := &pausingFreezeDriver{
			mockDriver: drv,
			onFreeze: func(_ context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				close(freezeStarted)
				<-resumeFreeze
				replicas.Store(0)
				return sleepdriver.SnapshotRef{Driver: "gke-pod-snapshot", ID: "snap-stale", Release: target.Release}, nil
			},
		}
		sup := &mockSupervisor{}
		leaderA := NewSleepReaper(SleepReaperDeps{
			Store:      store,
			Driver:     pausedDrv,
			Supervisor: sup,
			Now:        func() time.Time { return time.UnixMilli(now) },
		})

		doneA := make(chan IdleSleepResult, 1)
		go func() {
			r, _ := leaderA.RunIdleSleepTick(context.Background())
			doneA <- r
		}()
		<-freezeStarted

		// Leader B (different process/no shared lock) reaps expired sleeping_prep and commits awake.
		storeB := &fakeReaperStore{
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
		if storeB.commitAwakeCalls != 1 || replicas.Load() != 1 {
			t.Fatalf("leaderB commitAwake=%d replicas=%d, want 1/1", storeB.commitAwakeCalls, replicas.Load())
		}

		// Now Leader A's stale Freeze resumes, scales Deployment to 0, hits FenceMismatchError(Actual=awake),
		// deletes orphan snapshot, AND reconciles Deployment back to 1 replica!
		close(resumeFreeze)
		resA := <-doneA
		if resA.Failed != 1 {
			t.Fatalf("leaderA result = %+v, want Failed=1", resA)
		}
		if drv.deleteCalls != 1 {
			t.Fatalf("deleteCalls = %d, want 1", drv.deleteCalls)
		}
		if replicas.Load() != 1 {
			t.Fatalf("replicas after stale Freeze fence mismatch = %d, want 1 (must reconcile back up)", replicas.Load())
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
					"metadata": map[string]any{"name": "octogee-gateway-gw-k1"},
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
		drv := &mockDriver{name: "gke-pod-snapshot"}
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
		if err != nil || res1.ReapedPrep != 0 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 0 {
			t.Fatalf("tick 1 = (%+v, %v) abortWake=%d commitAwake=%d", res1, err, store.abortWakeCalls, store.commitAwakeCalls)
		}

		// Tick 2: expired waking -> K8s shows Ready pod -> retries PostWake without calling driver.Restore -> commits awake.
		store.expired = []platformstate.GatewaySleepState{
			{GatewayID: "gw-k1", SleepState: platformstate.SleepStateWaking, SleepEpoch: 31, WakeMode: platformstate.WakeModeColdBoot},
		}
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 1 || store.abortWakeCalls != 0 || store.commitAwakeCalls != 1 ||
			store.lastCommitAwakeOrigin != "http://10.4.2.61:3001" || scaleToZeroCalls != 0 || drv.restoreCalls != 1 {
			t.Fatalf("tick 2 = (%+v, %v) abortWake=%d commitAwake=%d origin=%q scale0=%d restore=%d",
				res2, err, store.abortWakeCalls, store.commitAwakeCalls, store.lastCommitAwakeOrigin, scaleToZeroCalls, drv.restoreCalls)
		}
	})

	t.Run("persistent PostWake failure scales Deployment to 0 and confirms zero pods before calling AbortWake", func(t *testing.T) {
		var mu sync.Mutex
		replicas := 1
		podAlive := true
		scaleToZeroCalls := 0
		scaleStatus := http.StatusInternalServerError

		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-k2"},
					"spec":     map[string]any{"replicas": replicas},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k2":
				scaleToZeroCalls++
				if scaleStatus != http.StatusOK {
					w.WriteHeader(scaleStatus)
					return
				}
				replicas = 0
				podAlive = false
				_ = json.NewEncoder(w).Encode(map[string]any{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods":
				if !podAlive {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
					return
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

		store := &fakeReaperStore{
			expired: []platformstate.GatewaySleepState{
				{GatewayID: "gw-k2", SleepState: platformstate.SleepStateWaking, SleepEpoch: 41, WakeMode: platformstate.WakeModeColdBoot},
			},
		}
		sup := &mockSupervisor{
			postWakeFn: func(_ context.Context, _ string, _ sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				return sleepdriver.PostWakeResponse{}, errors.New("wedged supervisor")
			},
		}
		reaper := NewSleepReaper(SleepReaperDeps{
			Store:        store,
			Driver:       &mockDriver{name: "gke-pod-snapshot"},
			KubeClient:   newFakeReaperKubeClient(t, k8sHandler, "prod"),
			Supervisor:   sup,
			Namespace:    "prod",
			PollInterval: 2 * time.Millisecond,
			Now:          func() time.Time { return time.UnixMilli(7_000_000) },
		})

		// First waking-expiry tick: PostWake fails AND scale-to-0 fails (500) -> MUST NOT call AbortWake.
		res1, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res1.ReapedWake != 0 || store.abortWakeCalls != 0 || scaleToZeroCalls != 1 {
			t.Fatalf("failed scale-to-0 tick = (%+v, %v) abortWake=%d scale0=%d, want 0/0/1",
				res1, err, store.abortWakeCalls, scaleToZeroCalls)
		}

		// Second waking-expiry tick: scale-to-0 succeeds and confirms 0 pods -> NOW AbortWake is safe.
		mu.Lock()
		scaleStatus = http.StatusOK
		mu.Unlock()
		res2, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || res2.ReapedWake != 1 || store.abortWakeCalls != 1 || replicas != 0 || scaleToZeroCalls != 2 {
			t.Fatalf("confirmed scale-to-0 tick = (%+v, %v) abortWake=%d replicas=%d scale0=%d, want 1/1/0/2",
				res2, err, store.abortWakeCalls, replicas, scaleToZeroCalls)
		}
	})

	t.Run("expired waking with Deployment replicas=0 and terminating Ready pod scales/waits for 0 pods before AbortWake instead of CommitAwake", func(t *testing.T) {
		var mu sync.Mutex
		podPolls := 0
		k8sHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/octogee-gateway-gw-k3":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]any{"name": "octogee-gateway-gw-k3"},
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
		if err != nil || res.ReapedWake != 1 || store.abortWakeCalls != 1 || store.commitAwakeCalls != 0 || sup.postWakeCalls != 0 {
			t.Fatalf("replicas=0 terminating pod reap = (%+v, %v) abortWake=%d commitAwake=%d postWake=%d, want 1/1/0/0",
				res, err, store.abortWakeCalls, store.commitAwakeCalls, sup.postWakeCalls)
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

		done := make(chan IdleSleepResult, 1)
		go func() {
			r, _ := reaper.RunIdleSleepTick(context.Background())
			done <- r
		}()
		<-freezeStarted

		// Reaper tick on the same leader must skip gw-same while Freeze holds TryLockGateway.
		reapRes, err := reaper.RunExpiredTransitionReaperTick(context.Background())
		if err != nil || reapRes.ReapedPrep != 0 || store.claimPrepCalls != 0 || baseDrv.restoreCalls != 0 {
			t.Fatalf("locked reap = (%+v, %v) claims=%d restore=%d, want 0/0/0",
				reapRes, err, store.claimPrepCalls, baseDrv.restoreCalls)
		}

		close(resumeFreeze)
		sleepRes := <-done
		if sleepRes.Slept != 1 || store.commitSleepingCalls != 1 {
			t.Fatalf("sleep result = %+v commits=%d, want Slept=1 commits=1", sleepRes, store.commitSleepingCalls)
		}
	})
}
