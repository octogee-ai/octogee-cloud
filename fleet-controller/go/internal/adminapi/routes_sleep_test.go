package adminapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const testValidSleepJWT = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6ZGVmYXVsdDpnYXRld2F5LXJvdXRlciJ9.c2lnbmF0dXJlMTIzNDU2Nzg5MDEyMzQ1Njc4OTA"

type fakeSleepWakeStore struct {
	mu                   sync.Mutex
	precondition         *WakePreconditionState
	preconditionErr      error
	sleepPreconditionErr error
	sleepState           *platformstate.GatewaySleepState
	nextScheduledWakeAt  *int64
	commitSleepingErr    error
	ensureAwakeCalls     int
	beginSleepPrepCalls  int
	commitSleepingCalls  int
	abortSleepPrepCalls  int
	lastCommitNextWake   *int64
	lastCommitSnapRef    string
	lastAbortPrepReason  string
	eventTimes           []int64
	beginWakeCalls       int
	beginWakeFn          func(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error)
	abortWakeCalls       int
	lastAbortWakeMode    string
	commitAwakeCalls     int
	lastCommitOrigin     string
	rebindCalls          int
	lastRebindPodName    string
	lastRebindPodUID     string
	activityBatches      []map[string]int64
}

func (s *fakeSleepWakeStore) CheckWakePreconditions(_ context.Context, gatewayID string, _ string) (*WakePreconditionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preconditionErr != nil {
		return nil, s.preconditionErr
	}
	if s.precondition == nil || (s.precondition.Root.GatewayID != "" && s.precondition.Root.GatewayID != gatewayID) {
		return nil, &WakeHTTPError{Status: http.StatusNotFound, Code: "gateway_not_found", Message: "gateway not found"}
	}
	cp := *s.precondition
	if s.sleepState != nil {
		ss := *s.sleepState
		cp.SleepState = &ss
	}
	return &cp, nil
}

func (s *fakeSleepWakeStore) CheckSleepPreconditions(_ context.Context, gatewayID string) (*WakePreconditionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sleepPreconditionErr != nil {
		return nil, s.sleepPreconditionErr
	}
	if s.precondition == nil || (s.precondition.Root.GatewayID != "" && s.precondition.Root.GatewayID != gatewayID) {
		return nil, &SleepHTTPError{Status: http.StatusNotFound, Code: "gateway_not_found", Message: "gateway not found"}
	}
	cp := *s.precondition
	if s.sleepState != nil {
		ss := *s.sleepState
		cp.SleepState = &ss
	}
	return &cp, nil
}

func (s *fakeSleepWakeStore) DatabaseTime(context.Context) (int64, error) { return 1798220000000, nil }

func (s *fakeSleepWakeStore) ResumePreparation(ctx context.Context, gatewayID string, epoch int64, reason string, resume func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error) error {
	live, err := s.CheckSleepPreconditions(ctx, gatewayID)
	if err != nil {
		return err
	}
	through, _ := s.DatabaseTime(ctx)
	if err := resume(&live.Root, live.SleepState, through); err != nil {
		return err
	}
	return s.AbortSleepPrep(ctx, gatewayID, epoch, time.Now().UnixMilli(), reason)
}

func (s *fakeSleepWakeStore) GetSleepState(_ context.Context, _ string) (*platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sleepState == nil {
		return nil, nil
	}
	cp := *s.sleepState
	return &cp, nil
}

func (s *fakeSleepWakeStore) EnsureAwake(_ context.Context, gatewayID, driver, origin string, nowMs int64) (*platformstate.GatewaySleepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureAwakeCalls++
	if s.sleepState == nil {
		s.sleepState = &platformstate.GatewaySleepState{
			GatewayID:         gatewayID,
			SleepState:        platformstate.SleepStateAwake,
			SleepDriver:       driver,
			SleepEpoch:        0,
			WakeMode:          platformstate.WakeModeSnapshot,
			LastActivityAt:    nowMs,
			LastStateChangeAt: nowMs,
		}
		if origin != "" {
			s.sleepState.ActiveEndpointOrigin = &origin
		}
	}
	cp := *s.sleepState
	return &cp, nil
}

func (s *fakeSleepWakeStore) BeginSleepPrep(_ context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sleepState == nil || s.sleepState.SleepState != platformstate.SleepStateAwake {
		actual := ""
		if s.sleepState != nil {
			actual = s.sleepState.SleepState
		}
		return 0, &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
			Fence:    "sleepState",
			Expected: platformstate.SleepStateAwake,
			Actual:   actual,
		}
	}
	s.beginSleepPrepCalls++
	s.sleepState.SleepState = platformstate.SleepStateSleepingPrep
	s.sleepState.SleepEpoch++
	s.sleepState.TransitionOwner = &owner
	s.sleepState.TransitionStartedAt = &nowMs
	s.sleepState.TransitionDeadlineAt = &deadlineMs
	return s.sleepState.SleepEpoch, nil
}

func (s *fakeSleepWakeStore) CommitSleeping(_ context.Context, _ string, expectedEpoch int64, snapRef, payloadHash string, release int64, nextWakeAt *int64, lastSeenPosts map[string]string, nowMs int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitSleepingCalls++
	if s.commitSleepingErr != nil {
		return s.commitSleepingErr
	}
	s.lastCommitSnapRef = snapRef
	if nextWakeAt != nil {
		v := *nextWakeAt
		s.lastCommitNextWake = &v
	} else {
		s.lastCommitNextWake = nil
	}
	if s.sleepState != nil && s.sleepState.SleepEpoch == expectedEpoch {
		s.sleepState.SleepState = platformstate.SleepStateSleeping
		if snapRef != "" {
			s.sleepState.SnapshotRef = &snapRef
			s.sleepState.WakeMode = platformstate.WakeModeSnapshot
		} else {
			s.sleepState.SnapshotRef = nil
			s.sleepState.WakeMode = platformstate.WakeModeColdBoot
		}
		if payloadHash != "" {
			s.sleepState.SnapshotPayloadHash = &payloadHash
		}
		s.sleepState.SnapshotRelease = &release
		s.sleepState.NextScheduledWakeAt = nextWakeAt
		s.sleepState.LastSeenPosts = lastSeenPosts
		s.sleepState.ActiveEndpointOrigin = nil
		s.sleepState.LastStateChangeAt = nowMs
	}
	return nil
}

func (s *fakeSleepWakeStore) AbortSleepPrep(_ context.Context, _ string, expectedEpoch, nowMs int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abortSleepPrepCalls++
	s.lastAbortPrepReason = reason
	if s.sleepState != nil && s.sleepState.SleepEpoch == expectedEpoch {
		s.sleepState.SleepState = platformstate.SleepStateAwake
		s.sleepState.LastStateChangeAt = nowMs
		s.sleepState.LastSleepError = &reason
	}
	return nil
}

func (s *fakeSleepWakeStore) ResolveNextScheduledWakeAt(_ context.Context, _, _ string, _ int64) (*int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextScheduledWakeAt == nil {
		return nil, nil
	}
	v := *s.nextScheduledWakeAt
	return &v, nil
}

func (s *fakeSleepWakeStore) RelinkWarmHome(context.Context, platformstate.GatewaySleepState, string) error {
	return errors.New("unexpected legacy warm home")
}

func (s *fakeSleepWakeStore) GuardWarmFreeze(ctx context.Context, gatewayID string, epoch int64, podName, podUID, desired string, stop func(context.Context) error) error {
	return errors.New("unexpected warm freeze")
}

func (s *fakeSleepWakeStore) MarkWarmPostWake(_ context.Context, _ string, epoch int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sleepState.SleepEpoch != epoch || s.sleepState.SleepState != platformstate.SleepStateWaking {
		return errors.New("stale warm epoch")
	}
	s.sleepState.TransitionOwner = new(platformstate.WarmResuming)
	return nil
}

func (s *fakeSleepWakeStore) BeginWakeForEvent(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs, eventMs, expectedEpoch int64) (int64, error) {
	s.mu.Lock()
	s.eventTimes = append(s.eventTimes, eventMs)
	if state := s.sleepState; state != nil && state.SleepEpoch != expectedEpoch {
		actual := state.SleepEpoch
		s.mu.Unlock()
		return 0, &platformstate.FenceMismatchError{Fence: "sleepEpoch", Expected: expectedEpoch, Actual: actual}
	}
	s.mu.Unlock()
	return s.BeginWake(ctx, gatewayID, owner, nowMs, deadlineMs)
}

func (s *fakeSleepWakeStore) BeginWake(ctx context.Context, gatewayID, owner string, nowMs, deadlineMs int64) (int64, error) {
	if s.beginWakeFn != nil {
		return s.beginWakeFn(ctx, gatewayID, owner, nowMs, deadlineMs)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sleepState == nil || s.sleepState.SleepState != platformstate.SleepStateSleeping {
		actual := ""
		if s.sleepState != nil {
			actual = s.sleepState.SleepState
		}
		return 0, &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
			Fence:    "sleepState",
			Expected: platformstate.SleepStateSleeping,
			Actual:   actual,
		}
	}
	s.beginWakeCalls++
	s.sleepState.SleepState = platformstate.SleepStateWaking
	s.sleepState.SleepEpoch++
	s.sleepState.TransitionOwner = &owner
	s.sleepState.TransitionStartedAt = &nowMs
	s.sleepState.TransitionDeadlineAt = &deadlineMs
	return s.sleepState.SleepEpoch, nil
}

func (s *fakeSleepWakeStore) AbortWake(_ context.Context, _ string, expectedEpoch, nowMs int64, wakeMode, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abortWakeCalls++
	s.lastAbortWakeMode = wakeMode
	if s.sleepState != nil && s.sleepState.SleepEpoch == expectedEpoch {
		s.sleepState.SleepState = platformstate.SleepStateSleeping
		s.sleepState.WakeMode = wakeMode
		s.sleepState.LastStateChangeAt = nowMs
		s.sleepState.LastSleepError = &reason
	}
	return nil
}

func (s *fakeSleepWakeStore) CommitWarmAwake(ctx context.Context, id string, epoch int64, name, uid, origin string) error {
	return s.CommitAwake(ctx, id, epoch, origin, time.Now().UnixMilli())
}

func (s *fakeSleepWakeStore) CommitAwake(_ context.Context, _ string, expectedEpoch int64, origin string, nowMs int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitAwakeCalls++
	s.lastCommitOrigin = origin
	if s.sleepState != nil && s.sleepState.SleepEpoch == expectedEpoch {
		s.sleepState.SleepState = platformstate.SleepStateAwake
		s.sleepState.SnapshotRef = nil
		s.sleepState.SnapshotPayloadHash = nil
		s.sleepState.SnapshotRelease = nil
		s.sleepState.ActiveEndpointOrigin = &origin
		s.sleepState.LastStateChangeAt = nowMs
		s.sleepState.LastWokeAt = &nowMs
		if nowMs > s.sleepState.LastActivityAt {
			s.sleepState.LastActivityAt = nowMs
		}
	}
	return nil
}

func (s *fakeSleepWakeStore) RebindEphemeralWriter(_ context.Context, _ string, podName, podUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rebindCalls++
	s.lastRebindPodName = podName
	s.lastRebindPodUID = podUID
	return nil
}

func (s *fakeSleepWakeStore) TouchActivityBatch(_ context.Context, timestamps map[string]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]int64, len(timestamps))
	for k, v := range timestamps {
		cp[k] = v
	}
	s.activityBatches = append(s.activityBatches, cp)
	return nil
}

type fakeSleepDriver struct {
	name                 string
	freezeCalls          atomic.Int32
	freezeFn             func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error)
	restoreCalls         atomic.Int32
	restoreFn            func(ctx context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error)
	deleteSnapshotCalls  atomic.Int32
	clearAnnotationCalls atomic.Int32
	clearAnnotationFn    func(ctx context.Context, target sleepdriver.GatewaySleepTarget, expectedSnapshotID string) (bool, error)
	clearMu              sync.Mutex
	clearedSnapshotIDs   []string
}

func (d *fakeSleepDriver) Name() string {
	if d.name == "" {
		return "gke-pod-snapshot"
	}
	return d.name
}

func (d *fakeSleepDriver) Freeze(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	d.freezeCalls.Add(1)
	if d.freezeFn != nil {
		return d.freezeFn(ctx, target)
	}
	return sleepdriver.SnapshotRef{
		Driver:      d.Name(),
		ID:          "snap-" + target.GatewayID,
		PayloadHash: target.PayloadHash,
		Release:     target.Release,
	}, nil
}

func (d *fakeSleepDriver) Restore(ctx context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
	d.restoreCalls.Add(1)
	if d.restoreFn != nil {
		return d.restoreFn(ctx, target, ref)
	}
	return sleepdriver.WakeResult{
		Origin:        "http://10.4.2.19:3001",
		PodName:       "octogee-gateway-" + target.GatewayID + "-new",
		PodUID:        "new-pod-uid-99",
		WakeLatencyMs: 1200,
		CacheTier:     "warm",
	}, nil
}

func (d *fakeSleepDriver) DeleteSnapshot(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) error {
	d.deleteSnapshotCalls.Add(1)
	return nil
}

func (d *fakeSleepDriver) ClearRestoreAnnotation(ctx context.Context, target sleepdriver.GatewaySleepTarget, expectedSnapshotID string) (bool, error) {
	d.clearAnnotationCalls.Add(1)
	d.clearMu.Lock()
	d.clearedSnapshotIDs = append(d.clearedSnapshotIDs, expectedSnapshotID)
	d.clearMu.Unlock()
	if d.clearAnnotationFn != nil {
		return d.clearAnnotationFn(ctx, target, expectedSnapshotID)
	}
	return true, nil
}

type fakeSupervisorClient struct {
	prepareSleepCalls atomic.Int32
	prepareSleepFn    func(ctx context.Context, target sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error)
	postWakeCalls     atomic.Int32
	postWakeFn        func(ctx context.Context, origin string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error)
}

func (c *fakeSupervisorClient) PrepareSleep(ctx context.Context, target sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
	c.prepareSleepCalls.Add(1)
	if c.prepareSleepFn != nil {
		return c.prepareSleepFn(ctx, target, req)
	}
	return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: req.Epoch}, nil
}

func (c *fakeSupervisorClient) PostWake(ctx context.Context, origin string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
	c.postWakeCalls.Add(1)
	if c.postWakeFn != nil {
		return c.postWakeFn(ctx, origin, target, req)
	}
	return sleepdriver.PostWakeResponse{
		Ready:  true,
		Epoch:  req.Epoch,
		PodUID: "supervisor-confirmed-pod-uid-42",
	}, nil
}

type fakeSleepWatchClient struct {
	mu       sync.Mutex
	lastReq  platformstate.WatchRequest
	eventsCh chan platformstate.WatchEvent
	errsCh   chan error
}

func (w *fakeSleepWatchClient) Watch(_ context.Context, req platformstate.WatchRequest, _ platformstate.WatchOptions) (*WatchSubscriptionHandle, error) {
	w.mu.Lock()
	w.lastReq = req
	w.mu.Unlock()
	return &WatchSubscriptionHandle{
		Events: w.eventsCh,
		Errors: w.errsCh,
		Close:  func() {},
	}, nil
}

func TestSleepAuthRejectsInternalServiceKeyAndEnforcesAudienceAndSAAllowlist(t *testing.T) {
	store := &fakeSleepWakeStore{}
	now := time.UnixMilli(1798216900000)
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:  store,
		Driver: &fakeSleepDriver{},
		Now:    func() time.Time { return now },
	})

	reviewResult := k8sauth.ReviewResult{
		Authenticated: true,
		SAName:        "gateway-router",
		Namespace:     "octogee",
		Audiences:     []string{SleepControlAudience},
	}
	isLeader := true

	srv := NewServer(ServerDeps{
		InternalServiceKey: "super-secret-internal-key",
		Namespace:          "octogee",
		SleepOrchestrator:  orch,
		LeaderStatus:       func() leader.Status { return leader.Status{IsLeader: isLeader} },
		ReviewSleepCaller: func(_ context.Context, _ string) (k8sauth.ReviewResult, error) {
			return reviewResult, nil
		},
		Now: func() time.Time { return now },
	})

	// 1. X-Internal-Service-Key MUST NEVER be accepted on /internal/sleep/*.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/internal/sleep/activity", `{"gateways":{"gw-1":1000}}`},
		{http.MethodPost, "/internal/sleep/gw-1/wake", `{"reason":"http"}`},
		{http.MethodGet, "/internal/sleep/events", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("X-Internal-Service-Key", "super-secret-internal-key")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s with InternalServiceKey got %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Wrong audience -> 403.
	reviewResult = k8sauth.ReviewResult{
		Authenticated: true,
		SAName:        "gateway-router",
		Namespace:     "octogee",
		Audiences:     []string{"octogee-api"},
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(`{"gateways":{"gw-1":1000}}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong audience got %d, want 403", rec.Code)
	}

	// 3. Disallowed SA -> 403.
	reviewResult = k8sauth.ReviewResult{
		Authenticated: true,
		SAName:        "octogee-gateway-evil",
		Namespace:     "octogee",
		Audiences:     []string{SleepControlAudience},
	}
	req = httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(`{"gateways":{"gw-1":1000}}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed SA got %d, want 403", rec.Code)
	}

	// 4. Standby replica -> 503 with Retry-After: 1 and X-Octogee-Leader-Required: true.
	reviewResult = k8sauth.ReviewResult{
		Authenticated: true,
		SAName:        "gateway-router",
		Namespace:     "octogee",
		Audiences:     []string{SleepControlAudience},
	}
	isLeader = false
	req = httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(`{"gateways":{"gw-1":1000}}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby got %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-Octogee-Leader-Required") != "true" {
		t.Fatalf("standby headers = %v, want Retry-After:1 and X-Octogee-Leader-Required:true", rec.Header())
	}

	// 5. All 4 allowlisted SAs succeed on leader.
	isLeader = true
	for _, sa := range DefaultSleepAllowedServiceAccounts {
		reviewResult.SAName = sa
		req = httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(`{"gateways":{"gw-1":1000}}`))
		req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("allowed SA %s got %d (%s), want 200", sa, rec.Code, rec.Body.String())
		}
	}
}

func TestSleepSSEStreamSnapshotCoalescingRemoveResyncAndKeepalive(t *testing.T) {
	watch := &fakeSleepWatchClient{
		eventsCh: make(chan platformstate.WatchEvent, 16),
		errsCh:   make(chan error, 4),
	}
	srv := NewServer(ServerDeps{
		Namespace:                 "default",
		WatchClient:               watch,
		SleepSSEKeepaliveInterval: 30 * time.Millisecond,
		LeaderStatus:              func() leader.Status { return leader.Status{IsLeader: true} },
		ReviewSleepCaller: func(_ context.Context, _ string) (k8sauth.ReviewResult, error) {
			return k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "gateway-router",
				Namespace:     "default",
				Audiences:     []string{SleepControlAudience},
			}, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/internal/sleep/events", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	req.Header.Set("Last-Event-ID", "1048500")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(rec, req)
	}()

	// 1. Initial snapshot.
	watch.eventsCh <- platformstate.WatchEvent{
		Kind:   platformstate.WatchEventSnapshot,
		Cursor: "1048576",
		Records: []map[string]any{
			{
				"gateway_id":           "gw-starter-1",
				"sleep_state":          "sleeping",
				"sleep_driver":         "gke-pod-snapshot",
				"sleep_epoch":          int64(42),
				"wake_mode":            "snapshot",
				"last_activity_at":     int64(1798215000000),
				"last_state_change_at": int64(1798216000000),
			},
		},
	}
	// 2. Activity-only change -> MUST be coalesced (suppressed)!
	watch.eventsCh <- platformstate.WatchEvent{
		Kind:   platformstate.WatchEventChanges,
		Cursor: "1048580",
		Changes: []platformstate.WatchChange{
			{
				Type: platformstate.WatchChangeModified,
				Key:  "gw-starter-1",
				Record: map[string]any{
					"gateway_id":           "gw-starter-1",
					"sleep_state":          "sleeping",
					"sleep_driver":         "gke-pod-snapshot",
					"sleep_epoch":          int64(42),
					"wake_mode":            "snapshot",
					"last_activity_at":     int64(1798216500000),
					"last_state_change_at": int64(1798216000000),
				},
			},
		},
	}
	// 3. Real transition to awake -> MUST emit update with origin.
	watch.eventsCh <- platformstate.WatchEvent{
		Kind:   platformstate.WatchEventChanges,
		Cursor: "1048591",
		Changes: []platformstate.WatchChange{
			{
				Type: platformstate.WatchChangeModified,
				Key:  "gw-starter-1",
				Record: map[string]any{
					"gateway_id":             "gw-starter-1",
					"sleep_state":            "awake",
					"sleep_driver":           "gke-pod-snapshot",
					"sleep_epoch":            int64(43),
					"wake_mode":              "snapshot",
					"active_endpoint_origin": "http://10.4.2.19:3001",
					"last_activity_at":       int64(1798216900123),
					"last_state_change_at":   int64(1798216900123),
				},
			},
		},
	}
	// 4. Remove event.
	watch.eventsCh <- platformstate.WatchEvent{
		Kind:   platformstate.WatchEventChanges,
		Cursor: "1048600",
		Changes: []platformstate.WatchChange{
			{Type: platformstate.WatchChangeRemoved, Key: "gw-starter-1"},
		},
	}
	// 5. Resync event.
	watch.eventsCh <- platformstate.WatchEvent{
		Kind:   platformstate.WatchEventResync,
		Reason: "cursor-expired",
	}

	// Wait long enough for keepalive tick to fire at least once.
	time.Sleep(80 * time.Millisecond)
	cancel()
	<-done

	watch.mu.Lock()
	resumeFrom := watch.lastReq.ResumeFrom
	aggregate := watch.lastReq.Aggregate
	watch.mu.Unlock()
	if aggregate != "sleepState" || resumeFrom != "1048500" {
		t.Fatalf("watch req = (%q, %q), want (sleepState, 1048500)", aggregate, resumeFrom)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": keepalive\n\n") {
		t.Fatalf("expected keepalive comment in SSE stream:\n%s", body)
	}
	if strings.Contains(body, "id: 1048580") {
		t.Fatalf("activity-only update was NOT coalesced:\n%s", body)
	}

	// Parse events and verify exact sequence: snapshot, update, remove, resync.
	var events []string
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			events = append(events, strings.TrimPrefix(line, "event: "))
		}
	}
	want := []string{"snapshot", "update", "remove", "resync"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("SSE events = %v, want %v\nfull stream:\n%s", events, want, body)
	}
	if !strings.Contains(body, `"origin":"http://10.4.2.19:3001"`) {
		t.Fatalf("awake update missing origin:\n%s", body)
	}
}

func TestSleepWakeSingleFlightRebindsWriterAsyncAndThrashRateLimit(t *testing.T) {
	snapRef := "snap-1"
	snapRel := int64(3)
	nowMs := int64(1798216900000)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return time.UnixMilli(nowMs)
	}

	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{
			Root: platformstate.GatewayRoot{
				GatewayID:      "gw-starter-1",
				GatewayClass:   "isolated",
				DesiredStatus:  "running",
				DesiredRelease: 3,
				EphemeralWriter: map[string]any{
					"podName": "octogee-gateway-gw-starter-1-old",
					"podUid":  "old-pod-uid-1",
				},
			},
		},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:         "gw-starter-1",
			SleepState:        platformstate.SleepStateSleeping,
			SleepDriver:       "gke-pod-snapshot",
			SleepEpoch:        42,
			SnapshotRef:       &snapRef,
			SnapshotRelease:   &snapRel,
			WakeMode:          platformstate.WakeModeSnapshot,
			LastActivityAt:    nowMs - 60000,
			LastStateChangeAt: nowMs - 30000,
			LastSeenPosts:     map[string]string{"ch_1": "post_9"},
		},
	}

	releaseRestore := make(chan struct{})
	restoreStarted := make(chan struct{}, 1)
	drv := &fakeSleepDriver{
		restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
			if ref.ID != "snap-1" || target.SleepEpoch != 43 {
				return sleepdriver.WakeResult{}, errors.New("unexpected restore target/ref")
			}
			select {
			case restoreStarted <- struct{}{}:
			default:
			}
			<-releaseRestore
			return sleepdriver.WakeResult{
				Origin:        "http://10.4.2.19:3001",
				PodName:       "octogee-gateway-gw-starter-1-new",
				PodUID:        "driver-pod-uid-2",
				WakeLatencyMs: 850,
				CacheTier:     "warm",
			}, nil
		},
	}
	boundary := int64(1798219999500)
	store.sleepState.ReplayFromMs = &boundary
	sup := &fakeSupervisorClient{postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		if req.SleptAtMs != boundary || req.WokeAtMs != 1798220000000 {
			t.Errorf("slow controller replay: %+v", req)
		}
		return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: "supervisor-confirmed-pod-uid-42"}, nil
	}}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:        store,
		Driver:       drv,
		Supervisor:   sup,
		Namespace:    "default",
		Now:          nowFn,
		ThrashLimit:  2,
		ThrashWindow: time.Minute,
	})

	srv := NewServer(ServerDeps{
		Namespace:         "default",
		SleepOrchestrator: orch,
		LeaderStatus:      func() leader.Status { return leader.Status{IsLeader: true} },
		ReviewSleepCaller: func(_ context.Context, _ string) (k8sauth.ReviewResult, error) {
			return k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "gateway-router",
				Namespace:     "default",
				Audiences:     []string{SleepControlAudience},
			}, nil
		},
	})

	// Fire 4 concurrent sync wake requests + 1 async wake request while Restore is blocked.
	const syncCallers = 4
	results := make([]*httptest.ResponseRecorder, syncCallers)
	var wg sync.WaitGroup
	for i := 0; i < syncCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/internal/sleep/gw-starter-1/wake", strings.NewReader(`{"reason":"http","timeoutMs":5000}`))
			req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			results[idx] = rec
		}(i)
	}

	<-restoreStarted

	// Async caller joining in-flight wake must get 202 Accepted immediately.
	asyncReq := httptest.NewRequest(http.MethodPost, "/internal/sleep/gw-starter-1/wake", strings.NewReader(`{"reason":"mattermost_post","async":true}`))
	asyncReq.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	asyncRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(asyncRec, asyncReq)
	if asyncRec.Code != http.StatusAccepted {
		t.Fatalf("async wake got %d (%s), want 202", asyncRec.Code, asyncRec.Body.String())
	}
	var asyncBody WakeResponse
	if err := json.Unmarshal(asyncRec.Body.Bytes(), &asyncBody); err != nil {
		t.Fatal(err)
	}
	if asyncBody.SleepState != "waking" || asyncBody.SleepEpoch != 43 {
		t.Fatalf("async wake body = %+v, want waking epoch 43", asyncBody)
	}

	// Unblock Restore and verify all sync callers get 200 OK with single-flight execution.
	close(releaseRestore)
	wg.Wait()

	warmCount := 0
	for i, rec := range results {
		if rec.Code != http.StatusOK {
			t.Fatalf("caller %d got %d (%s), want 200", i, rec.Code, rec.Body.String())
		}
		var body WakeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Origin != "http://10.4.2.19:3001" || body.SleepEpoch != 43 || (body.CacheTier != "warm" && body.CacheTier != "already_awake") {
			t.Fatalf("caller %d body = %+v", i, body)
		}
		if body.CacheTier == "warm" {
			warmCount++
		}
	}
	if warmCount == 0 {
		t.Fatal("expected at least one concurrent caller to receive cacheTier=warm")
	}

	if drv.restoreCalls.Load() != 1 || sup.postWakeCalls.Load() != 1 {
		t.Fatalf("single-flight violated: restore=%d postWake=%d", drv.restoreCalls.Load(), sup.postWakeCalls.Load())
	}
	store.mu.Lock()
	if store.beginWakeCalls != 1 || store.commitAwakeCalls != 1 || store.rebindCalls != 1 || store.lastRebindPodUID != "supervisor-confirmed-pod-uid-42" {
		t.Fatalf("store calls = begin:%d commit:%d rebind:%d podUID:%q", store.beginWakeCalls, store.commitAwakeCalls, store.rebindCalls, store.lastRebindPodUID)
	}
	store.mu.Unlock()

	// Next wake while already awake returns 200 already_awake without consuming thrash budget.
	req := httptest.NewRequest(http.MethodPost, "/internal/sleep/gw-starter-1/wake", strings.NewReader(`{"reason":"http"}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("already awake got %d", rec.Code)
	}
	var awakeBody WakeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &awakeBody)
	if awakeBody.CacheTier != "already_awake" {
		t.Fatalf("cacheTier = %q, want already_awake", awakeBody.CacheTier)
	}

	// Put back to sleeping twice: 2nd wake succeeds (limit=2), 3rd wake hits 429 Retry-After!
	drv.restoreFn = nil
	store.mu.Lock()
	store.sleepState.SleepState = platformstate.SleepStateSleeping
	store.mu.Unlock()
	req = httptest.NewRequest(http.MethodPost, "/internal/sleep/gw-starter-1/wake", strings.NewReader(`{"reason":"http"}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("2nd wake got %d (%s), want 200", rec.Code, rec.Body.String())
	}

	store.mu.Lock()
	store.sleepState.SleepState = platformstate.SleepStateSleeping
	store.mu.Unlock()
	req = httptest.NewRequest(http.MethodPost, "/internal/sleep/gw-starter-1/wake", strings.NewReader(`{"reason":"http"}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd wake (thrash) got %d (%s), want 429", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response missing Retry-After header")
	}
}

func TestSleepActivityBatchLimitAndValidation(t *testing.T) {
	store := &fakeSleepWakeStore{}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:  store,
		Driver: &fakeSleepDriver{},
	})
	srv := NewServer(ServerDeps{
		Namespace:         "default",
		SleepOrchestrator: orch,
		LeaderStatus:      func() leader.Status { return leader.Status{IsLeader: true} },
		ReviewSleepCaller: func(_ context.Context, _ string) (k8sauth.ReviewResult, error) {
			return k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "gateway-router",
				Namespace:     "default",
				Audiences:     []string{SleepControlAudience},
			}, nil
		},
	})

	// 501 entries must be rejected with 400.
	oversized := make(map[string]int64, MaxSleepActivityBatchSize+1)
	for i := 0; i <= MaxSleepActivityBatchSize; i++ {
		oversized["gw-"+strings.ReplaceAll(time.Duration(i).String(), ".", "")] = 1798216000000
	}
	// Build exact 501 valid gateway IDs.
	oversized = make(map[string]int64, MaxSleepActivityBatchSize+1)
	for i := 0; i <= MaxSleepActivityBatchSize; i++ {
		oversized[jsonGatewayID(i)] = 1798216000000
	}
	payload, _ := json.Marshal(map[string]any{"gateways": oversized})
	req := httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("501 entries got %d, want 400", rec.Code)
	}

	// Valid 2-entry batch succeeds and calls TouchActivityBatch.
	req = httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(`{"gateways":{"gw-starter-1":1798216000000,"gw-starter-2":1798216001500}}`))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid activity batch got %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["accepted"] != float64(2) {
		t.Fatalf("accepted = %v, want 2", out["accepted"])
	}
	if len(store.activityBatches) != 1 || store.activityBatches[0]["gw-starter-1"] != 1798216000000 {
		t.Fatalf("activity batches = %+v", store.activityBatches)
	}
}

func jsonGatewayID(i int) string {
	return "gw-" + strings.Repeat("a", 0) + string(rune('a'+(i/100)%26)) + string(rune('a'+(i/10)%26)) + string(rune('a'+i%26))
}

func newTestAdminSleepServer(store *fakeSleepWakeStore, drv sleepdriver.SandboxSleepDriver, sup sleepdriver.SupervisorLifecycleClient, isLeader *bool, nowFn func() time.Time) *Server {
	if nowFn == nil {
		now := time.UnixMilli(1798216900000)
		nowFn = func() time.Time { return now }
	}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store:      store,
		Driver:     drv,
		Supervisor: sup,
		Namespace:  "default",
		Now:        nowFn,
	})
	return NewServer(ServerDeps{
		Namespace:         "default",
		SleepOrchestrator: orch,
		Identity: IdentityProviderFunc{
			IssuerList: []string{"test-operator"},
			Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
				if token == "valid-operator-token" {
					return VerifiedIdentity{
						OwnerID:      "operator:ops@example.com",
						Email:        "ops@example.com",
						Operator:     true,
						OperatorOnly: true,
					}, nil
				}
				return VerifiedIdentity{}, errors.New("invalid token")
			},
		},
		LeaderStatus: func() leader.Status {
			leaderVal := true
			if isLeader != nil {
				leaderVal = *isLeader
			}
			holder := "ctrl-0"
			if !leaderVal {
				holder = "ctrl-1"
			}
			return leader.Status{IsLeader: leaderVal, Identity: "ctrl-0", HolderIdentity: holder}
		},
		Now: nowFn,
	})
}

func doAdminSleepReq(srv *Server, method, path, body string, authed bool) *httptest.ResponseRecorder {
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if authed {
		req.Header.Set("Authorization", "Bearer valid-operator-token")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func isolatedRootFixture(id, desiredStatus string) platformstate.GatewayRoot {
	liveRel := 3
	owner := "u-grace"
	return platformstate.GatewayRoot{
		GatewayID:      id,
		GatewayClass:   "isolated",
		DesiredStatus:  desiredStatus,
		DesiredRelease: 3,
		LatestRelease:  3,
		LiveRelease:    &liveRel,
		OwnerUID:       &owner,
		EphemeralWriter: map[string]any{
			"podName": "octogee-gateway-" + id + "-0",
			"podUid":  "pod-uid-1",
		},
	}
}

func TestAdminWakeAndSleepDryRunAndLiveApply(t *testing.T) {
	nowMs := int64(1798216900000)
	snapRef := "snap-initial"
	snapRel := int64(3)
	ledgerWake := nowMs + 3600_000
	untrustedContainerWake := nowMs + 5_000

	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{
			Root:    isolatedRootFixture("iso-grace", "running"),
			Release: &platformstate.GatewayRelease{GatewayID: "iso-grace", Release: 3, PayloadHash: "hash-v3"},
		},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:         "iso-grace",
			SleepState:        platformstate.SleepStateSleeping,
			SleepDriver:       platformstate.SleepDriverGKEPodSnapshot,
			SleepEpoch:        42,
			SnapshotRef:       &snapRef,
			SnapshotRelease:   &snapRel,
			WakeMode:          platformstate.WakeModeSnapshot,
			LastActivityAt:    nowMs - 120_000,
			LastStateChangeAt: nowMs - 60_000,
		},
		nextScheduledWakeAt: &ledgerWake,
	}
	drv := &fakeSleepDriver{}
	sup := &fakeSupervisorClient{
		prepareSleepFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
			return sleepdriver.PrepareSleepResponse{
				Ready:                 true,
				Epoch:                 req.Epoch,
				LastSeenPostByChannel: map[string]string{"ch-1": "post-77"},
				NextScheduledWakeAt:   &untrustedContainerWake,
			}, nil
		},
	}
	isLeader := true
	srv := newTestAdminSleepServer(store, drv, sup, &isLeader, func() time.Time { return time.UnixMilli(nowMs) })

	// 1. Unauthenticated requests fail with 401.
	for _, p := range []string{"/api/admin/gateways/iso-grace/wake", "/api/admin/gateways/iso-grace/sleep"} {
		rec := doAdminSleepReq(srv, http.MethodPost, p, `{}`, false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST %s got %d, want 401", p, rec.Code)
		}
	}

	// 2. Dry-run wake validates state and performs ZERO mutations.
	dryWake := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/wake?dryRun=true", `{"reason":"operator investigation"}`, true)
	if dryWake.Code != http.StatusOK {
		t.Fatalf("dry-run wake got %d (%s), want 200", dryWake.Code, dryWake.Body.String())
	}
	if dryWake.Header().Get(AdminAPICapabilitiesHeader) != AdminAPIDryRunCapability {
		t.Fatalf("missing dry-run capability header: %v", dryWake.Header())
	}
	var dryWakeDoc struct {
		DryRun bool         `json:"dryRun"`
		Plans  []DryRunPlan `json:"plans"`
	}
	if err := json.Unmarshal(dryWake.Body.Bytes(), &dryWakeDoc); err != nil {
		t.Fatalf("decode dry-run wake: %v", err)
	}
	if !dryWakeDoc.DryRun || len(dryWakeDoc.Plans) != 1 {
		t.Fatalf("unexpected dry-run wake payload: %+v", dryWakeDoc)
	}
	plan := dryWakeDoc.Plans[0]
	if plan.What != "wake gateway" || plan.Why != "operator investigation" || plan.Forced ||
		plan.Target["gatewayId"] != "iso-grace" || plan.PreActionStatus["sleepState"] != "sleeping" ||
		plan.Mutation["kind"] != "wake-gateway" || plan.Mutation["reason"] != "operator investigation" {
		t.Fatalf("unexpected wake plan: %+v", plan)
	}
	if store.beginWakeCalls != 0 || drv.restoreCalls.Load() != 0 || sup.postWakeCalls.Load() != 0 || store.commitAwakeCalls != 0 {
		t.Fatalf("dry-run wake mutated state: begin=%d restore=%d postWake=%d commit=%d",
			store.beginWakeCalls, drv.restoreCalls.Load(), sup.postWakeCalls.Load(), store.commitAwakeCalls)
	}

	// 3. Live apply wake transitions sleeping -> awake and returns operationId + wake metadata.
	applyWake := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/wake", `{"reason":"support"}`, true)
	if applyWake.Code != http.StatusOK {
		t.Fatalf("apply wake got %d (%s), want 200", applyWake.Code, applyWake.Body.String())
	}
	var wakeBody map[string]any
	if err := json.Unmarshal(applyWake.Body.Bytes(), &wakeBody); err != nil {
		t.Fatal(err)
	}
	if wakeBody["gatewayId"] != "iso-grace" || wakeBody["sleepState"] != "awake" ||
		wakeBody["sleepEpoch"] != float64(43) || wakeBody["origin"] != "http://10.4.2.19:3001" ||
		wakeBody["cacheTier"] != "warm" || !strings.HasPrefix(asString(wakeBody["operationId"]), "audit-") {
		t.Fatalf("unexpected apply wake body: %+v", wakeBody)
	}
	if store.beginWakeCalls != 1 || drv.restoreCalls.Load() != 1 || sup.postWakeCalls.Load() != 1 || store.commitAwakeCalls != 1 || store.rebindCalls != 1 {
		t.Fatalf("wake execution calls mismatch: begin=%d restore=%d postWake=%d commit=%d rebind=%d",
			store.beginWakeCalls, drv.restoreCalls.Load(), sup.postWakeCalls.Load(), store.commitAwakeCalls, store.rebindCalls)
	}

	// 4. Live apply wake while already awake returns 200 already_awake cleanly without another restore.
	alreadyAwake := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/wake", `{}`, true)
	if alreadyAwake.Code != http.StatusOK {
		t.Fatalf("already-awake wake got %d (%s), want 200", alreadyAwake.Code, alreadyAwake.Body.String())
	}
	var awakeBody map[string]any
	_ = json.Unmarshal(alreadyAwake.Body.Bytes(), &awakeBody)
	if awakeBody["sleepState"] != "awake" || awakeBody["cacheTier"] != "already_awake" || !strings.HasPrefix(asString(awakeBody["operationId"]), "audit-") {
		t.Fatalf("unexpected already-awake response: %+v", awakeBody)
	}
	if drv.restoreCalls.Load() != 1 {
		t.Fatalf("already-awake should not call Restore again, got %d", drv.restoreCalls.Load())
	}

	// 5. Dry-run sleep (with --force) returns forced=true plan and performs ZERO mutations.
	drySleep := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep?dryRun=true", `{"reason":"maintenance","force":true}`, true)
	if drySleep.Code != http.StatusOK {
		t.Fatalf("dry-run sleep got %d (%s), want 200", drySleep.Code, drySleep.Body.String())
	}
	var drySleepDoc struct {
		DryRun bool         `json:"dryRun"`
		Plans  []DryRunPlan `json:"plans"`
	}
	if err := json.Unmarshal(drySleep.Body.Bytes(), &drySleepDoc); err != nil {
		t.Fatal(err)
	}
	if !drySleepDoc.DryRun || len(drySleepDoc.Plans) != 1 {
		t.Fatalf("unexpected dry-run sleep doc: %+v", drySleepDoc)
	}
	sp := drySleepDoc.Plans[0]
	if sp.What != "put gateway to sleep" || sp.Why != "maintenance" || !sp.Forced ||
		sp.Target["gatewayId"] != "iso-grace" || sp.PreActionStatus["sleepState"] != "awake" ||
		sp.Mutation["kind"] != "sleep-gateway" || sp.Mutation["force"] != true {
		t.Fatalf("unexpected sleep plan: %+v", sp)
	}
	if store.beginSleepPrepCalls != 0 || sup.prepareSleepCalls.Load() != 0 || drv.freezeCalls.Load() != 0 || store.commitSleepingCalls != 0 {
		t.Fatalf("dry-run sleep mutated state: prep=%d prepare=%d freeze=%d commit=%d",
			store.beginSleepPrepCalls, sup.prepareSleepCalls.Load(), drv.freezeCalls.Load(), store.commitSleepingCalls)
	}

	// 6. Live apply sleep executes BeginSleepPrep -> PrepareSleep -> Freeze -> CommitSleeping.
	// The owner moves the ticket forward while the snapshot is taken.
	drv.freezeFn = func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
		ledgerWake = nowMs + 60_000
		return (&fakeSleepDriver{}).Freeze(ctx, target)
	}
	applySleep := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{"reason":"maintenance"}`, true)
	if applySleep.Code != http.StatusOK {
		t.Fatalf("apply sleep got %d (%s), want 200", applySleep.Code, applySleep.Body.String())
	}
	var sleepBody map[string]any
	_ = json.Unmarshal(applySleep.Body.Bytes(), &sleepBody)
	if sleepBody["gatewayId"] != "iso-grace" || sleepBody["sleepState"] != "sleeping" ||
		sleepBody["sleepEpoch"] != float64(44) || sleepBody["snapshotRef"] != "snap-iso-grace" ||
		!strings.HasPrefix(asString(sleepBody["operationId"]), "audit-") {
		t.Fatalf("unexpected apply sleep body: %+v", sleepBody)
	}
	if store.beginSleepPrepCalls != 1 || sup.prepareSleepCalls.Load() != 1 || drv.freezeCalls.Load() != 1 || store.commitSleepingCalls != 1 {
		t.Fatalf("sleep execution calls mismatch: prep=%d prepare=%d freeze=%d commit=%d",
			store.beginSleepPrepCalls, sup.prepareSleepCalls.Load(), drv.freezeCalls.Load(), store.commitSleepingCalls)
	}
	// Security invariant: untrusted container NextScheduledWakeAt must be ignored in favor of ledger value.
	if store.lastCommitNextWake == nil || *store.lastCommitNextWake != ledgerWake {
		t.Fatalf("committed nextScheduledWakeAt = %v, want authoritative ledger %d", store.lastCommitNextWake, ledgerWake)
	}

	// 7. Live apply sleep while already sleeping is idempotent (no second Freeze).
	alreadySleeping := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{}`, true)
	if alreadySleeping.Code != http.StatusOK {
		t.Fatalf("already-sleeping sleep got %d (%s), want 200", alreadySleeping.Code, alreadySleeping.Body.String())
	}
	var sleepingBody map[string]any
	_ = json.Unmarshal(alreadySleeping.Body.Bytes(), &sleepingBody)
	if sleepingBody["sleepState"] != "sleeping" || sleepingBody["alreadySleeping"] != true || drv.freezeCalls.Load() != 1 {
		t.Fatalf("unexpected already-sleeping response: %+v freezeCalls=%d", sleepingBody, drv.freezeCalls.Load())
	}
}

func TestAdminSleepBusyVsForceAndCommitCleanup(t *testing.T) {
	nowMs := int64(1798216900000)
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{
			Root:    isolatedRootFixture("iso-grace", "running"),
			Release: &platformstate.GatewayRelease{GatewayID: "iso-grace", Release: 3, PayloadHash: "hash-v3"},
		},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:         "iso-grace",
			SleepState:        platformstate.SleepStateAwake,
			SleepDriver:       platformstate.SleepDriverGKEPodSnapshot,
			SleepEpoch:        10,
			WakeMode:          platformstate.WakeModeSnapshot,
			LastActivityAt:    nowMs - 60_000,
			LastStateChangeAt: nowMs - 60_000,
		},
	}
	drv := &fakeSleepDriver{}
	var seenForce bool
	sup := &fakeSupervisorClient{
		prepareSleepFn: func(_ context.Context, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
			seenForce = req.Force
			if !req.Force {
				return sleepdriver.PrepareSleepResponse{}, &sleepdriver.PrepareSleepBusyError{
					Reason: "busy",
					Active: []string{"terminal_pty"},
					Detail: "1 active terminal session",
				}
			}
			return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: req.Epoch}, nil
		},
	}
	isLeader := true
	srv := newTestAdminSleepServer(store, drv, sup, &isLeader, func() time.Time { return time.UnixMilli(nowMs) })

	// 1. Without --force: returns 409 busy, aborts sleep prep back to awake, never calls Freeze.
	busyRec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{}`, true)
	if busyRec.Code != http.StatusConflict {
		t.Fatalf("busy sleep got %d (%s), want 409", busyRec.Code, busyRec.Body.String())
	}
	var busyBody map[string]any
	_ = json.Unmarshal(busyRec.Body.Bytes(), &busyBody)
	if busyBody["code"] != "busy" || busyBody["error"] != "1 active terminal session" {
		t.Fatalf("unexpected busy response: %+v", busyBody)
	}
	if seenForce || drv.freezeCalls.Load() != 0 || store.abortSleepPrepCalls != 1 || store.sleepState.SleepState != platformstate.SleepStateAwake {
		t.Fatalf("busy sleep state mismatch: seenForce=%v freeze=%d aborts=%d state=%s",
			seenForce, drv.freezeCalls.Load(), store.abortSleepPrepCalls, store.sleepState.SleepState)
	}

	// 2. With force: true -> bypasses busy check, freezes, and commits sleeping.
	forceRec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{"force":true,"reason":"urgent maintenance"}`, true)
	if forceRec.Code != http.StatusOK {
		t.Fatalf("forced sleep got %d (%s), want 200", forceRec.Code, forceRec.Body.String())
	}
	var forceBody map[string]any
	_ = json.Unmarshal(forceRec.Body.Bytes(), &forceBody)
	if !seenForce || forceBody["sleepState"] != "sleeping" || forceBody["forced"] != true || drv.freezeCalls.Load() != 1 {
		t.Fatalf("forced sleep mismatch: seenForce=%v body=%+v freeze=%d", seenForce, forceBody, drv.freezeCalls.Load())
	}

	// 3. Non-fence CommitSleeping failure preserves the snapshot and leaves the
	// row in sleeping_prep so recovery restores the Deployment before reverting state.
	store.sleepState.SleepState = platformstate.SleepStateAwake
	store.commitSleepingErr = errors.New("db write failed")
	failRec := doAdminSleepReq(srv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{"force":true}`, true)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("commit failure got %d (%s), want 500", failRec.Code, failRec.Body.String())
	}
	if drv.deleteSnapshotCalls.Load() != 0 || store.sleepState.SleepState != platformstate.SleepStateSleepingPrep {
		t.Fatalf("expected snapshot preserved and state=sleeping_prep on non-fence CommitSleeping failure, got deletes=%d state=%s",
			drv.deleteSnapshotCalls.Load(), store.sleepState.SleepState)
	}
}

func TestAdminWakeAndSleepRefusalsAndStandby(t *testing.T) {
	nowMs := int64(1798216900000)

	// 1. 404 unknown gateway on both dry-run and apply for wake & sleep.
	missingStore := &fakeSleepWakeStore{}
	isLeader := true
	missingSrv := newTestAdminSleepServer(missingStore, &fakeSleepDriver{}, &fakeSupervisorClient{}, &isLeader, nil)
	for _, path := range []string{
		"/api/admin/gateways/nowhere/wake?dryRun=true",
		"/api/admin/gateways/nowhere/wake",
		"/api/admin/gateways/nowhere/sleep?dryRun=true",
		"/api/admin/gateways/nowhere/sleep",
	} {
		rec := doAdminSleepReq(missingSrv, http.MethodPost, path, `{}`, true)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("POST %s got %d (%s), want 404", path, rec.Code, rec.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body["code"] != "gateway_not_found" {
			t.Fatalf("POST %s code = %v, want gateway_not_found", path, body["code"])
		}
	}

	// 2. 409 for shared, retired, paused gateways, wrong sleep states, and noop driver.
	sharedLive := 1
	refusalCases := []struct {
		name     string
		root     platformstate.GatewayRoot
		ss       *platformstate.GatewaySleepState
		drv      sleepdriver.SandboxSleepDriver
		endpoint string
		wantCode string
	}{
		{
			name:     "shared wake",
			root:     platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running", DesiredRelease: 1, LiveRelease: &sharedLive},
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/shared-a/wake",
			wantCode: "gateway_not_wakeable",
		},
		{
			name:     "shared sleep",
			root:     platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running", DesiredRelease: 1, LiveRelease: &sharedLive},
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/shared-a/sleep",
			wantCode: "gateway_not_sleepable",
		},
		{
			name:     "retired wake",
			root:     isolatedRootFixture("iso-ret", "retired"),
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/iso-ret/wake",
			wantCode: "gateway_not_wakeable",
		},
		{
			name:     "retired sleep",
			root:     isolatedRootFixture("iso-ret", "retired"),
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/iso-ret/sleep",
			wantCode: "gateway_not_sleepable",
		},
		{
			name:     "paused sleep",
			root:     isolatedRootFixture("iso-paused", "paused"),
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/iso-paused/sleep",
			wantCode: "gateway_not_sleepable",
		},
		{
			name:     "sleeping_prep wake",
			root:     isolatedRootFixture("iso-prep", "running"),
			ss:       &platformstate.GatewaySleepState{GatewayID: "iso-prep", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 5},
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/iso-prep/wake",
			wantCode: "gateway_not_wakeable",
		},
		{
			name:     "waking sleep",
			root:     isolatedRootFixture("iso-waking", "running"),
			ss:       &platformstate.GatewaySleepState{GatewayID: "iso-waking", SleepState: platformstate.SleepStateWaking, SleepEpoch: 5},
			drv:      &fakeSleepDriver{},
			endpoint: "/api/admin/gateways/iso-waking/sleep",
			wantCode: "gateway_not_sleepable",
		},
		{
			name:     "noop driver wake",
			root:     isolatedRootFixture("iso-noop", "running"),
			ss:       &platformstate.GatewaySleepState{GatewayID: "iso-noop", SleepState: platformstate.SleepStateSleeping, SleepEpoch: 1},
			drv:      sleepdriver.NewNoopDriver(),
			endpoint: "/api/admin/gateways/iso-noop/wake",
			wantCode: "sleep_unsupported",
		},
		{
			name:     "noop driver sleep",
			root:     isolatedRootFixture("iso-noop", "running"),
			ss:       &platformstate.GatewaySleepState{GatewayID: "iso-noop", SleepState: platformstate.SleepStateAwake, SleepEpoch: 1},
			drv:      sleepdriver.NewNoopDriver(),
			endpoint: "/api/admin/gateways/iso-noop/sleep",
			wantCode: "sleep_unsupported",
		},
	}

	for _, tc := range refusalCases {
		for _, suffix := range []string{"?dryRun=true", ""} {
			t.Run(tc.name+suffix, func(t *testing.T) {
				st := &fakeSleepWakeStore{
					precondition: &WakePreconditionState{Root: tc.root},
					sleepState:   tc.ss,
				}
				leaderFlag := true
				srv := newTestAdminSleepServer(st, tc.drv, &fakeSupervisorClient{}, &leaderFlag, nil)
				rec := doAdminSleepReq(srv, http.MethodPost, tc.endpoint+suffix, `{}`, true)
				if rec.Code != http.StatusConflict {
					t.Fatalf("got %d (%s), want 409", rec.Code, rec.Body.String())
				}
				var body map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				if body["code"] != tc.wantCode {
					t.Fatalf("code = %v, want %s (body=%+v)", body["code"], tc.wantCode, body)
				}
				if st.beginWakeCalls != 0 || st.beginSleepPrepCalls != 0 {
					t.Fatalf("refusal mutated store: beginWake=%d beginSleepPrep=%d", st.beginWakeCalls, st.beginSleepPrepCalls)
				}
			})
		}
	}

	// 3. Driver returning ErrSleepUnsupported from Freeze aborts sleep prep and returns 409 sleep_unsupported.
	unsupportedStore := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-unsup", "running")},
		sleepState:   &platformstate.GatewaySleepState{GatewayID: "iso-unsup", SleepState: platformstate.SleepStateAwake, SleepEpoch: 2},
	}
	unsupportedDrv := &fakeSleepDriver{
		name: "custom-driver",
		freezeFn: func(context.Context, sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
			return sleepdriver.SnapshotRef{}, sleepdriver.ErrSleepUnsupported
		},
	}
	leaderFlag := true
	unsupportedSrv := newTestAdminSleepServer(unsupportedStore, unsupportedDrv, &fakeSupervisorClient{}, &leaderFlag, nil)
	unsupRec := doAdminSleepReq(unsupportedSrv, http.MethodPost, "/api/admin/gateways/iso-unsup/sleep", `{}`, true)
	if unsupRec.Code != http.StatusConflict {
		t.Fatalf("ErrSleepUnsupported got %d (%s), want 409", unsupRec.Code, unsupRec.Body.String())
	}
	var unsupBody map[string]any
	_ = json.Unmarshal(unsupRec.Body.Bytes(), &unsupBody)
	if unsupBody["code"] != "sleep_unsupported" || unsupportedStore.abortSleepPrepCalls != 1 || unsupportedStore.sleepState.SleepState != platformstate.SleepStateAwake {
		t.Fatalf("unexpected ErrSleepUnsupported handling: body=%+v aborts=%d state=%s",
			unsupBody, unsupportedStore.abortSleepPrepCalls, unsupportedStore.sleepState.SleepState)
	}

	// 4. Standby replica returns 503 with X-Octogee-Leader-Required: true on apply, with zero mutations.
	standbyStore := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: isolatedRootFixture("iso-grace", "running")},
		sleepState: &platformstate.GatewaySleepState{
			GatewayID:         "iso-grace",
			SleepState:        platformstate.SleepStateSleeping,
			SleepDriver:       platformstate.SleepDriverGKEPodSnapshot,
			SleepEpoch:        12,
			WakeMode:          platformstate.WakeModeSnapshot,
			LastActivityAt:    nowMs - 60_000,
			LastStateChangeAt: nowMs - 60_000,
		},
	}
	standbyDrv := &fakeSleepDriver{}
	standbyLeader := false
	standbySrv := newTestAdminSleepServer(standbyStore, standbyDrv, &fakeSupervisorClient{}, &standbyLeader, nil)

	// Standby dry-run still succeeds with zero mutations.
	standbyDry := doAdminSleepReq(standbySrv, http.MethodPost, "/api/admin/gateways/iso-grace/wake?dryRun=true", `{}`, true)
	if standbyDry.Code != http.StatusOK {
		t.Fatalf("standby dry-run wake got %d (%s), want 200", standbyDry.Code, standbyDry.Body.String())
	}

	// Standby live apply wake -> 503 + X-Octogee-Leader-Required: true.
	standbyWake := doAdminSleepReq(standbySrv, http.MethodPost, "/api/admin/gateways/iso-grace/wake", `{}`, true)
	if standbyWake.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby wake got %d (%s), want 503", standbyWake.Code, standbyWake.Body.String())
	}
	if standbyWake.Header().Get("X-Octogee-Leader-Required") != "true" || standbyWake.Header().Get("Retry-After") != "1" {
		t.Fatalf("standby wake headers = %v, want X-Octogee-Leader-Required:true and Retry-After:1", standbyWake.Header())
	}

	// Standby live apply sleep -> 503 + X-Octogee-Leader-Required: true.
	standbyStore.sleepState.SleepState = platformstate.SleepStateAwake
	standbySleep := doAdminSleepReq(standbySrv, http.MethodPost, "/api/admin/gateways/iso-grace/sleep", `{}`, true)
	if standbySleep.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby sleep got %d (%s), want 503", standbySleep.Code, standbySleep.Body.String())
	}
	if standbySleep.Header().Get("X-Octogee-Leader-Required") != "true" || standbySleep.Header().Get("Retry-After") != "1" {
		t.Fatalf("standby sleep headers = %v, want X-Octogee-Leader-Required:true and Retry-After:1", standbySleep.Header())
	}
	if standbyStore.beginWakeCalls != 0 || standbyStore.beginSleepPrepCalls != 0 || standbyDrv.restoreCalls.Load() != 0 || standbyDrv.freezeCalls.Load() != 0 {
		t.Fatalf("standby executed mutations: beginWake=%d beginSleep=%d restore=%d freeze=%d",
			standbyStore.beginWakeCalls, standbyStore.beginSleepPrepCalls, standbyDrv.restoreCalls.Load(), standbyDrv.freezeCalls.Load())
	}

	// 5. Malformed request bodies & invalid dryRun values return 400.
	standbyLeader = true
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/admin/gateways/iso-grace/wake", `{"force":true}`},
		{"/api/admin/gateways/iso-grace/wake", `{"reason":"   "}`},
		{"/api/admin/gateways/iso-grace/sleep", `{"force":"yes"}`},
		{"/api/admin/gateways/iso-grace/sleep", `{"unknown":1}`},
		{"/api/admin/gateways/iso-grace/sleep?dryRun=maybe", `{}`},
	} {
		rec := doAdminSleepReq(standbySrv, http.MethodPost, tc.path, tc.body, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s body=%s got %d (%s), want 400", tc.path, tc.body, rec.Code, rec.Body.String())
		}
	}
}

func waitForFlightWaiters(t *testing.T, orch *SleepWakeOrchestrator, gatewayID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		orch.mu.Lock()
		got := 0
		if f := orch.inFlight[gatewayID]; f != nil {
			got = f.waiters
		}
		orch.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for flight %q waiters = %d (got %d)", gatewayID, want, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSleepWakeSingleFlightBeginWakeCancellationAndAlreadyAwakePropagation(t *testing.T) {
	t.Run("caller 1 cancel during BeginWake does not poison caller 2 and async waiter gets real epoch", func(t *testing.T) {
		nowMs := int64(1_798_220_000_000)
		inBegin := make(chan struct{})
		releaseBegin := make(chan struct{})
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root: platformstate.GatewayRoot{GatewayID: "gw-sf-1", GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 1},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID: "gw-sf-1", SleepState: platformstate.SleepStateSleeping, SleepDriver: "gke-pod-snapshot", SleepEpoch: 10,
			},
		}
		store.beginWakeFn = func(ctx context.Context, _ string, _ string, _, _ int64) (int64, error) {
			close(inBegin)
			<-releaseBegin
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			store.beginWakeCalls++
			store.sleepState.SleepState = platformstate.SleepStateWaking
			store.sleepState.SleepEpoch = 11
			return 11, nil
		}
		drv := &fakeSleepDriver{}
		orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &fakeSupervisorClient{},
			Now:        func() time.Time { return time.UnixMilli(nowMs) },
		})

		ctx1, cancel1 := context.WithCancel(context.Background())
		res1Ch := make(chan int, 1)
		go func() {
			_, st, _ := orch.Wake(ctx1, "gw-sf-1", WakeRequest{Reason: "http"})
			res1Ch <- st
		}()

		<-inBegin
		type wakeOut struct {
			resp   WakeResponse
			status int
			err    error
		}
		res2Ch := make(chan wakeOut, 1)
		go func() {
			resp, st, err := orch.Wake(context.Background(), "gw-sf-1", WakeRequest{Reason: "http"})
			res2Ch <- wakeOut{resp, st, err}
		}()
		res3Ch := make(chan wakeOut, 1)
		go func() {
			resp, st, err := orch.Wake(context.Background(), "gw-sf-1", WakeRequest{Reason: "mattermost_post", Async: true})
			res3Ch <- wakeOut{resp, st, err}
		}()

		waitForFlightWaiters(t, orch, "gw-sf-1", 3)
		cancel1()
		close(releaseBegin)

		out2 := <-res2Ch
		if out2.err != nil || out2.status != http.StatusOK || out2.resp.SleepEpoch != 11 {
			t.Fatalf("caller 2 = (%+v, %d, %v), want 200 OK epoch 11", out2.resp, out2.status, out2.err)
		}
		out3 := <-res3Ch
		if out3.err != nil || (out3.status != http.StatusAccepted && out3.status != http.StatusOK) || out3.resp.SleepEpoch != 11 {
			t.Fatalf("async caller 3 = (%+v, %d, %v), want 202/200 with real epoch 11", out3.resp, out3.status, out3.err)
		}
		<-res1Ch
	})

	t.Run("BeginWake already-awake fence propagates 200 OK to joined waiters", func(t *testing.T) {
		inBegin := make(chan struct{})
		releaseBegin := make(chan struct{})
		origin := "http://10.4.2.99:3001"
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root: platformstate.GatewayRoot{GatewayID: "gw-sf-2", GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 1},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID: "gw-sf-2", SleepState: platformstate.SleepStateSleeping, SleepDriver: "gke-pod-snapshot", SleepEpoch: 20,
			},
		}
		store.beginWakeFn = func(_ context.Context, gatewayID, _ string, _, _ int64) (int64, error) {
			close(inBegin)
			<-releaseBegin
			store.mu.Lock()
			store.sleepState.SleepState = platformstate.SleepStateAwake
			store.sleepState.SleepEpoch = 21
			store.sleepState.ActiveEndpointOrigin = &origin
			store.mu.Unlock()
			return 0, &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
				Fence:    "sleepState",
				Expected: platformstate.SleepStateSleeping,
				Actual:   platformstate.SleepStateAwake,
			}
		}
		orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:  store,
			Driver: &fakeSleepDriver{},
		})

		type wakeOut struct {
			resp   WakeResponse
			status int
			err    error
		}
		ch1 := make(chan wakeOut, 1)
		go func() {
			r, st, err := orch.Wake(context.Background(), "gw-sf-2", WakeRequest{Reason: "http"})
			ch1 <- wakeOut{r, st, err}
		}()
		<-inBegin
		ch2 := make(chan wakeOut, 1)
		go func() {
			r, st, err := orch.Wake(context.Background(), "gw-sf-2", WakeRequest{Reason: "http"})
			ch2 <- wakeOut{r, st, err}
		}()
		waitForFlightWaiters(t, orch, "gw-sf-2", 2)
		close(releaseBegin)

		out1, out2 := <-ch1, <-ch2
		if out1.err != nil || out1.status != http.StatusOK || out1.resp.CacheTier != "already_awake" {
			t.Fatalf("caller 1 = (%+v, %d, %v), want 200 already_awake", out1.resp, out1.status, out1.err)
		}
		if out2.err != nil || out2.status != http.StatusOK || out2.resp.CacheTier != "already_awake" || out2.resp.Origin != origin {
			t.Fatalf("joined caller 2 = (%+v, %d, %v), want 200 already_awake with origin %q", out2.resp, out2.status, out2.err, origin)
		}
	})
}

func TestSleepActivityRejectsFarFutureTimestamp(t *testing.T) {
	nowMs := int64(1_798_220_000_000)
	store := &fakeSleepWakeStore{}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
		Store: store,
		Now:   func() time.Time { return time.UnixMilli(nowMs) },
	})
	srv := NewServer(ServerDeps{
		Namespace:         "octogee",
		SleepOrchestrator: orch,
		ReviewSleepCaller: func(_ context.Context, _ string) (k8sauth.ReviewResult, error) {
			return k8sauth.ReviewResult{
				Authenticated: true,
				Namespace:     "octogee",
				SAName:        "gateway-router",
				Audiences:     []string{SleepControlAudience},
			}, nil
		},
		LeaderStatus: func() leader.Status { return leader.Status{IsLeader: true} },
		Now:          func() time.Time { return time.UnixMilli(nowMs) },
	})

	farFuture := nowMs + maxFutureActivitySkewMs + 60_000
	req := httptest.NewRequest(http.MethodPost, "/internal/sleep/activity", strings.NewReader(
		fmt.Sprintf(`{"gateways":{"gw-1":%d}}`, farFuture),
	))
	req.Header.Set("Authorization", "Bearer "+testValidSleepJWT)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("far-future activity status = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	if len(store.activityBatches) != 0 {
		t.Fatalf("far-future timestamp must not reach store, got %v", store.activityBatches)
	}
}

func TestTriggerSleepCommitSleepingFailurePreservesSnapshotAndPrepState(t *testing.T) {
	nowMs := int64(1_798_220_000_000)
	liveRel := 1
	owner := "u1"

	t.Run("non-fence CommitSleeping error preserves snapshot and sleeping_prep", func(t *testing.T) {
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root: platformstate.GatewayRoot{
					GatewayID: "gw-commit-fail", GatewayClass: "isolated", DesiredStatus: "running",
					DesiredRelease: 1, LiveRelease: &liveRel, OwnerUID: &owner,
				},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID: "gw-commit-fail", SleepState: platformstate.SleepStateAwake, SleepDriver: "gke-pod-snapshot", SleepEpoch: 3,
			},
			commitSleepingErr: errors.New("db timeout"),
		}
		drv := &fakeSleepDriver{}
		orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &fakeSupervisorClient{},
			Now:        func() time.Time { return time.UnixMilli(nowMs) },
		})

		_, status, err := orch.TriggerSleep(context.Background(), "gw-commit-fail", "admin", false)
		if err == nil || status != http.StatusInternalServerError {
			t.Fatalf("TriggerSleep = (%d, %v), want 500 error", status, err)
		}
		if drv.deleteSnapshotCalls.Load() != 0 {
			t.Fatalf("deleteSnapshotCalls = %d, want 0 (must preserve snapshot after Freeze scaled deployment to 0)", drv.deleteSnapshotCalls.Load())
		}
		if store.abortSleepPrepCalls != 0 {
			t.Fatalf("abortSleepPrepCalls = %d, want 0 (must leave row in sleeping_prep, never awake at 0 replicas)", store.abortSleepPrepCalls)
		}
	})

	t.Run("fence mismatch CommitSleeping error cleans up unreferenced snapshot without aborting prep", func(t *testing.T) {
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root: platformstate.GatewayRoot{
					GatewayID: "gw-commit-fence", GatewayClass: "isolated", DesiredStatus: "running",
					DesiredRelease: 1, LiveRelease: &liveRel, OwnerUID: &owner,
				},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID: "gw-commit-fence", SleepState: platformstate.SleepStateAwake, SleepDriver: "gke-pod-snapshot", SleepEpoch: 3,
			},
			commitSleepingErr: &platformstate.FenceMismatchError{
				Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: "gw-commit-fence"},
				Fence:    "sleepEpoch",
				Expected: "4",
				Actual:   "5",
			},
		}
		drv := &fakeSleepDriver{}
		orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:      store,
			Driver:     drv,
			Supervisor: &fakeSupervisorClient{},
			Now:        func() time.Time { return time.UnixMilli(nowMs) },
		})

		_, status, err := orch.TriggerSleep(context.Background(), "gw-commit-fence", "admin", false)
		if err == nil || status != http.StatusConflict {
			t.Fatalf("TriggerSleep = (%d, %v), want 409 conflict", status, err)
		}
		if drv.deleteSnapshotCalls.Load() != 1 {
			t.Fatalf("deleteSnapshotCalls = %d, want 1", drv.deleteSnapshotCalls.Load())
		}
		if store.abortSleepPrepCalls != 0 {
			t.Fatalf("abortSleepPrepCalls = %d, want 0", store.abortSleepPrepCalls)
		}
	})
}

func TestSleepWakeAsyncJoinersObserveTerminalBeginWakeOutcomesAndRespectWaiterLimit(t *testing.T) {
	type wakeOut struct {
		resp   WakeResponse
		status int
		err    error
	}

	for _, tc := range []struct {
		name       string
		beginFn    func(store *fakeSleepWakeStore, gatewayID string) (int64, error)
		wantStatus int
		wantTier   string
	}{
		{
			name: "failed BeginWake returns error not 202 epoch 0",
			beginFn: func(_ *fakeSleepWakeStore, _ string) (int64, error) {
				return 0, errors.New("db write failure")
			},
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "409 conflict BeginWake propagates 409 to async joiner",
			beginFn: func(store *fakeSleepWakeStore, gatewayID string) (int64, error) {
				store.mu.Lock()
				store.sleepState.SleepState = platformstate.SleepStateSleepingPrep
				store.mu.Unlock()
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: platformstate.SleepStateSleeping,
					Actual:   platformstate.SleepStateSleepingPrep,
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "already_awake BeginWake propagates 200 OK to async joiner",
			beginFn: func(store *fakeSleepWakeStore, gatewayID string) (int64, error) {
				origin := "http://10.4.2.77:3001"
				store.mu.Lock()
				store.sleepState.SleepState = platformstate.SleepStateAwake
				store.sleepState.SleepEpoch = 33
				store.sleepState.ActiveEndpointOrigin = &origin
				store.mu.Unlock()
				return 0, &platformstate.FenceMismatchError{
					Record:   platformstate.RecordKey{Aggregate: "sleep-state", Key: gatewayID},
					Fence:    "sleepState",
					Expected: platformstate.SleepStateSleeping,
					Actual:   platformstate.SleepStateAwake,
				}
			},
			wantStatus: http.StatusOK,
			wantTier:   "already_awake",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inBegin := make(chan struct{})
			releaseBegin := make(chan struct{})
			store := &fakeSleepWakeStore{
				precondition: &WakePreconditionState{
					Root: platformstate.GatewayRoot{GatewayID: "gw-async-term", GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 1},
				},
				sleepState: &platformstate.GatewaySleepState{
					GatewayID: "gw-async-term", SleepState: platformstate.SleepStateSleeping, SleepDriver: "gke-pod-snapshot", SleepEpoch: 32,
				},
			}
			store.beginWakeFn = func(_ context.Context, gatewayID, _ string, _, _ int64) (int64, error) {
				close(inBegin)
				<-releaseBegin
				return tc.beginFn(store, gatewayID)
			}
			orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
				Store:  store,
				Driver: &fakeSleepDriver{},
			})

			initDone := make(chan struct{})
			go func() {
				defer close(initDone)
				_, _, _ = orch.Wake(context.Background(), "gw-async-term", WakeRequest{Reason: "http"})
			}()
			<-inBegin

			asyncCh := make(chan wakeOut, 1)
			go func() {
				r, st, err := orch.Wake(context.Background(), "gw-async-term", WakeRequest{Reason: "mattermost_post", Async: true})
				asyncCh <- wakeOut{r, st, err}
			}()
			waitForFlightWaiters(t, orch, "gw-async-term", 2)
			close(releaseBegin)

			out := <-asyncCh
			<-initDone
			if out.status != tc.wantStatus {
				t.Fatalf("async joiner = (%+v, %d, %v), want status %d", out.resp, out.status, out.err, tc.wantStatus)
			}
			if tc.wantTier != "" && (out.err != nil || out.resp.CacheTier != tc.wantTier || out.resp.SleepEpoch != 33) {
				t.Fatalf("async joiner resp = %+v err=%v, want tier=%q epoch=33", out.resp, out.err, tc.wantTier)
			}
			if tc.wantTier == "" && out.err == nil {
				t.Fatalf("expected non-nil error for status %d", tc.wantStatus)
			}
		})
	}

	t.Run("async joiners are bounded by MaxWaitersPerGw while awaiting ready", func(t *testing.T) {
		inBegin := make(chan struct{})
		releaseBegin := make(chan struct{})
		store := &fakeSleepWakeStore{
			precondition: &WakePreconditionState{
				Root: platformstate.GatewayRoot{GatewayID: "gw-async-cap", GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 1},
			},
			sleepState: &platformstate.GatewaySleepState{
				GatewayID: "gw-async-cap", SleepState: platformstate.SleepStateSleeping, SleepDriver: "gke-pod-snapshot", SleepEpoch: 5,
			},
		}
		store.beginWakeFn = func(_ context.Context, _ string, _ string, _, _ int64) (int64, error) {
			close(inBegin)
			<-releaseBegin
			store.mu.Lock()
			defer store.mu.Unlock()
			store.sleepState.SleepState = platformstate.SleepStateWaking
			store.sleepState.SleepEpoch = 6
			return 6, nil
		}
		orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{
			Store:           store,
			Driver:          &fakeSleepDriver{},
			Supervisor:      &fakeSupervisorClient{},
			MaxWaitersPerGw: 2,
		})

		initCh := make(chan wakeOut, 1)
		go func() {
			r, st, err := orch.Wake(context.Background(), "gw-async-cap", WakeRequest{Reason: "http"})
			initCh <- wakeOut{r, st, err}
		}()
		<-inBegin

		// First async joiner takes slot 2 of 2.
		async1Ch := make(chan wakeOut, 1)
		go func() {
			r, st, err := orch.Wake(context.Background(), "gw-async-cap", WakeRequest{Reason: "mattermost_post", Async: true})
			async1Ch <- wakeOut{r, st, err}
		}()

		waitForFlightWaiters(t, orch, "gw-async-cap", 2)

		// Second async joiner exceeds MaxWaitersPerGw=2 and is rejected with 429.
		_, st2, err2 := orch.Wake(context.Background(), "gw-async-cap", WakeRequest{Reason: "mattermost_post", Async: true})
		if st2 != http.StatusTooManyRequests || err2 == nil {
			t.Fatalf("over-cap async joiner = (%d, %v), want 429", st2, err2)
		}

		close(releaseBegin)
		out1 := <-async1Ch
		if out1.err != nil || (out1.status != http.StatusAccepted && out1.status != http.StatusOK) || out1.resp.SleepEpoch != 6 {
			t.Fatalf("async1 = (%+v, %d, %v), want 202/200 epoch 6", out1.resp, out1.status, out1.err)
		}
		initOut := <-initCh
		if initOut.err != nil || initOut.status != http.StatusOK {
			t.Fatalf("initiator = (%+v, %d, %v), want 200 OK", initOut.resp, initOut.status, initOut.err)
		}
	})
}

func TestSleepRecoveryAfterUncertainPreparation(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		prepareLost, resumeLost bool
		change                  string
	}{
		{name: "lost prepare response", prepareLost: true},
		{name: "freeze failed"},
		{name: "unconfirmed resume leaves fenced prep for recovery", resumeLost: true},
		{name: "shutdown during freeze", change: "stop"},
		{name: "replacement leader", change: "owner"},
		{name: "newer epoch", change: "epoch"},
		{name: "expired lease", change: "expired"},
		{name: "cancelled", change: "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, release := "owner", 1
			store := &fakeSleepWakeStore{
				precondition: &WakePreconditionState{Root: platformstate.GatewayRoot{
					GatewayID: "iso", GatewayClass: "isolated", DesiredStatus: "running",
					DesiredRelease: 1, LiveRelease: &release, OwnerUID: &owner,
				}},
				sleepState: &platformstate.GatewaySleepState{GatewayID: "iso", SleepState: platformstate.SleepStateAwake, SleepEpoch: 3},
			}
			sup := &fakeSupervisorClient{
				prepareSleepFn: func(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
					boundary := int64(2850)
					store.sleepState.ReplayFromMs = &boundary
					if tc.prepareLost {
						return sleepdriver.PrepareSleepResponse{}, context.DeadlineExceeded
					}
					return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: 4, LastSeenPostByChannel: map[string]string{"dm": "p1"}}, nil
				},
				postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
					if req.Epoch != 4 || req.SleptAtMs != 2850 || req.WokeAtMs != 1798220000000 || (!tc.prepareLost && req.LastSeenPostByChannel["dm"] != "p1") {
						t.Fatalf("recovery lost cursor: %+v", req)
					}
					if tc.resumeLost {
						return sleepdriver.PostWakeResponse{}, context.DeadlineExceeded
					}
					return sleepdriver.PostWakeResponse{Ready: true, Epoch: 4}, nil
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			drv := &fakeSleepDriver{freezeFn: func(context.Context, sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				switch tc.change {
				case "stop":
					store.precondition.Root.DesiredStatus = "stopped"
				case "owner":
					*store.sleepState.TransitionOwner = "replacement"
				case "epoch":
					store.sleepState.SleepEpoch++
				case "expired":
					*store.sleepState.TransitionDeadlineAt = 3000
				case "cancel":
					cancel()
				}
				return sleepdriver.SnapshotRef{}, errors.New("checkpoint failed")
			}}
			orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: drv, Supervisor: sup, Now: func() time.Time { return time.UnixMilli(3000) }})
			_, _, err := orch.TriggerSleep(ctx, "iso", "admin", false)
			if tc.change != "" {
				if err == nil || sup.postWakeCalls.Load() != 0 || store.sleepState.SleepState != platformstate.SleepStateSleepingPrep {
					t.Fatalf("superseded preparation: err=%v resumes=%d state=%s", err, sup.postWakeCalls.Load(), store.sleepState.SleepState)
				}
				return
			}
			if err == nil || sup.postWakeCalls.Load() != 1 || (store.sleepState.SleepState == platformstate.SleepStateAwake) == tc.resumeLost {
				t.Fatalf("failed preparation: err=%v resumes=%d state=%s", err, sup.postWakeCalls.Load(), store.sleepState.SleepState)
			}
		})
	}
}

type newPreparationStore struct{ *fakeSleepWakeStore }

func (s newPreparationStore) RequestMattermostWake(ctx context.Context, id string, at int64) error {
	// Cycle A finished between the precondition check and the write.
	s.sleepState.SleepEpoch++
	boundary := int64(9050)
	s.sleepState.ReplayFromMs = &boundary
	return s.fakeSleepWakeStore.RequestMattermostWake(ctx, id, at)
}

func TestMattermostPostDuringSleepPrep(t *testing.T) {
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: platformstate.GatewayRoot{GatewayID: "iso", GatewayClass: "isolated", DesiredStatus: "running"}},
		sleepState:   &platformstate.GatewaySleepState{GatewayID: "iso", SleepState: platformstate.SleepStateSleepingPrep, SleepEpoch: 5},
	}
	drv := &fakeSleepDriver{}
	orch := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: drv, Now: func() time.Time { return time.UnixMilli(5500) }})
	boundary := int64(9000)
	store.sleepState.ReplayFromMs = &boundary
	var stale WakeRequest
	if err := json.Unmarshal([]byte(`{"reason":"mattermost_post","async":true,"occurredAtMs":4000}`), &stale); err != nil {
		t.Fatal(err)
	}
	if _, _, err := orch.Wake(t.Context(), "iso", stale); err != nil || store.sleepState.NextScheduledWakeAt != nil {
		t.Errorf("delayed dispatch armed a new preparation: %+v %v", store.sleepState, err)
	}
	_, status, err := orch.Wake(t.Context(), "iso", WakeRequest{Reason: "mattermost_post", Async: true})
	if err != nil || status != http.StatusAccepted || store.sleepState.NextScheduledWakeAt == nil || *store.sleepState.NextScheduledWakeAt != boundary || drv.restoreCalls.Load() != 0 {
		t.Fatalf("expected deferred wake before snapshot completion, got %d %v state=%+v", status, err, store.sleepState)
	}
	store.sleepState.NextScheduledWakeAt = nil
	orch.store = newPreparationStore{store}
	if _, status, err := orch.Wake(t.Context(), "iso", WakeRequest{Reason: "mattermost_post", Async: true}); err != nil || status != http.StatusAccepted || store.sleepState.NextScheduledWakeAt != nil {
		t.Errorf("untimed request crossed into newer preparation: status=%d err=%v state=%+v", status, err, store.sleepState)
	}

}

func (s *fakeSleepWakeStore) RequestMattermostWake(_ context.Context, _ string, at int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at == 0 {
		at = 9100
	} // database clock is ahead of the controller
	if s.sleepState.ReplayFromMs == nil || at >= *s.sleepState.ReplayFromMs {
		s.sleepState.NextScheduledWakeAt = &at
	}
	return nil
}

func TestSleepWakeStaleEventDoesNotFailJoiner(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{true: "blocked", false: "ready"}[blocked], func(t *testing.T) { checkStaleWakeJoiner(t, blocked) })
	}
}

func checkStaleWakeJoiner(t *testing.T, blocked bool) {
	start := int64(1000)
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: platformstate.GatewayRoot{GatewayID: "iso", GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 1}},
		sleepState:   &platformstate.GatewaySleepState{GatewayID: "iso", SleepState: platformstate.SleepStateSleeping, SleepEpoch: 1, ReplayFromMs: &start, WakeMode: platformstate.WakeModeColdBoot},
	}
	entered, release := make(chan struct{}), make(chan struct{})
	store.beginWakeFn = func(ctx context.Context, id, owner string, at, deadline int64) (int64, error) {
		close(entered)
		<-release
		store.mu.Lock()
		defer store.mu.Unlock()
		next := int64(2000)
		store.sleepState.ReplayFromMs = &next
		store.sleepState.SleepEpoch = 3
		store.beginWakeFn = nil
		if blocked {
			store.beginWakeFn = func(ctx context.Context, _ string, _ string, _, _ int64) (int64, error) {
				until, ok := ctx.Deadline()
				if !ok || time.Until(until) > 500*time.Millisecond {
					t.Errorf("retry ignored joiner's deadline: %v", until)
					return 0, context.DeadlineExceeded
				}
				<-ctx.Done()
				return 0, ctx.Err()
			}
		}
		return 0, &platformstate.FenceMismatchError{Fence: "sleepState", Expected: "sleeping", Actual: "sleeping"}
	}
	driver := &fakeSleepDriver{}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver, ThrashLimit: 1})
	stale, joined := make(chan int, 1), make(chan int, 1)
	go func() {
		_, status, _ := o.Wake(t.Context(), "iso", WakeRequest{Async: true, Reason: "mattermost_post", OccurredAtMs: 1100})
		stale <- status
	}()
	<-entered
	budget := 500
	go func() {
		_, status, _ := o.Wake(t.Context(), "iso", WakeRequest{Reason: "http", TimeoutMs: &budget})
		joined <- status
	}()
	waitForFlightWaiters(t, o, "iso", 1)
	close(release)
	want, restores := http.StatusOK, int32(1)
	if blocked {
		want, restores = http.StatusGatewayTimeout, 0
	}
	if a, b := <-stale, <-joined; a != http.StatusAccepted || b != want || driver.restoreCalls.Load() != restores {
		t.Errorf("stale=%d joined=%d restores=%d", a, b, driver.restoreCalls.Load())
	}
	if got := store.eventTimes; len(got) != 2 || got[0] != 1100 || got[1] != 0 {
		t.Errorf("admission times=%v", got)
	}
}

func TestSleepWakeEpochChangeRechecksAuthorization(t *testing.T) {
	denied := &WakeHTTPError{Status: http.StatusConflict, Code: "gateway_not_wakeable", Message: "owner migration is in progress"}
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: platformstate.GatewayRoot{GatewayID: "iso", GatewayClass: "isolated", DesiredStatus: "running"}},
		sleepState:   &platformstate.GatewaySleepState{GatewayID: "iso", SleepState: platformstate.SleepStateSleeping, SleepEpoch: 1},
	}
	store.beginWakeFn = func(context.Context, string, string, int64, int64) (int64, error) {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.sleepState.SleepEpoch = 3
		store.preconditionErr = denied
		return 0, &platformstate.FenceMismatchError{Fence: "sleepEpoch", Expected: int64(1), Actual: int64(3)}
	}
	driver := &fakeSleepDriver{}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver})
	if _, status, err := o.Wake(t.Context(), "iso", WakeRequest{Reason: "admin"}); err != denied || status != http.StatusConflict || driver.restoreCalls.Load() != 0 {
		t.Fatalf("wake after changed authorization: status=%d restores=%d err=%v", status, driver.restoreCalls.Load(), err)
	}
}

type failingSleepLedger struct {
	*PlatformSleepWakeStore
	unavailable bool
}

func (s *failingSleepLedger) ResolveNextScheduledWakeAt(ctx context.Context, id, uid string, at int64) (*int64, error) {
	if s.unavailable {
		return nil, errors.New("schedule read unavailable")
	}
	return s.PlatformSleepWakeStore.ResolveNextScheduledWakeAt(ctx, id, uid, at)
}

func TestPostgresSleepScheduleAfterFreeze(t *testing.T) {
	for _, name := range []string{"new-untimed-job", "lookup-failure"} {
		t.Run(name, func(t *testing.T) {
			p := sleepAdmissionFixture(t)
			ctx := t.Context()
			now, err := p.db.SleepState.DatabaseTime(ctx)
			p.check(err)
			store := &failingSleepLedger{PlatformSleepWakeStore: &PlatformSleepWakeStore{Store: p.db}}
			driver := &fakeSleepDriver{freezeFn: func(ctx context.Context, target sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
				store.unavailable = name == "lookup-failure"
				if !store.unavailable {
					p.check(p.db.Access.PutScheduleTicket(ctx, platformstate.GatewayTicket{TicketID: "late-job", UID: "uid-sleeptest", GatewayID: target.GatewayID, ExpiresAt: now + 60_000, Grant: map[string]any{"purpose": "owner-automation-schedule"}}))
				}
				return sleepdriver.SnapshotRef{ID: "frozen", Release: 1}, nil
			}}
			o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver, Now: func() time.Time { return time.UnixMilli(now + 120_000) }})
			_, status, err := o.TriggerSleep(ctx, "builder-sleeptest", "admin", false)
			if err != nil || status != http.StatusOK {
				t.Fatalf("sleep status=%d err=%v", status, err)
			}
			at, err := p.db.SleepState.DatabaseTime(ctx)
			p.check(err)
			due, err := p.db.SleepState.ListDueScheduledWakes(ctx, at, 10)
			if err != nil || len(due) != 1 || due[0].GatewayID != "builder-sleeptest" {
				t.Fatalf("newly frozen gateway should already be due: %v %v", due, err)
			}
		})
	}
}

func TestWarmHomeSurvivesPoolExhaustion(t *testing.T) {
	const id = "gw-a"
	ref := "gs://test-homes/homes/gw-a/sleep-e2.tar.zst"
	store := &fakeSleepWakeStore{
		precondition: &WakePreconditionState{Root: platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", DesiredStatus: "running", DesiredRelease: 3}},
		sleepState:   &platformstate.GatewaySleepState{GatewayID: id, SleepState: platformstate.SleepStateSleeping, SleepDriver: platformstate.SleepDriverWarmPoolGCS, SleepEpoch: 2, SnapshotRef: &ref, WakeMode: platformstate.WakeModeSnapshot, LastStateChangeAt: 12345},
	}
	driver := &stubWarmPoolDriver{restoreErr: errors.New("no ready standby")}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver})
	if _, _, err := o.Wake(t.Context(), id, WakeRequest{Reason: "admin"}); err == nil || driver.lastRef.ID != ref {
		t.Fatalf("first restore ref=%q err=%v", driver.lastRef.ID, err)
	}
	driver.restoreErr = nil
	driver.restoreResult = sleepdriver.WakeResult{Origin: "http://10.0.0.55:3001", PodName: "octogee-warm-slot2", PodUID: "uid-2"}
	if _, _, err := o.Wake(t.Context(), id, WakeRequest{Reason: "admin"}); err != nil {
		t.Fatal(err)
	}
	if driver.lastRef.ID != ref {
		t.Errorf("retry mode=%s ref=%q, want %q", driver.lastTarget.WakeMode, driver.lastRef.ID, ref)
	}
}

func TestWarmHomeSurvivesReleaseChange(t *testing.T) {
	ref := "gs://test-homes/homes/gw-a/sleep-e2.tar.zst"
	release := int64(1)
	row := &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateSleeping, SleepDriver: platformstate.SleepDriverWarmPoolGCS, SnapshotRef: &ref, SnapshotRelease: &release}
	if shouldInvalidateSnapshotOnReleaseChange(row, 2) {
		t.Error("release change would clear the portable home archive")
	}
}

func TestWarmLostSleepFenceRetainsArchive(t *testing.T) {
	const id = "iso-grace"
	store := &fakeSleepWakeStore{precondition: &WakePreconditionState{Root: isolatedRootFixture(id, "running"), Release: &platformstate.GatewayRelease{Release: 3, PayloadHash: "hash-v3"}}, sleepState: &platformstate.GatewaySleepState{GatewayID: id, SleepState: platformstate.SleepStateAwake, SleepDriver: platformstate.SleepDriverWarmPoolGCS}, commitSleepingErr: &platformstate.FenceMismatchError{Actual: platformstate.SleepStateSleeping}}
	driver := &fakeSleepDriver{name: platformstate.SleepDriverWarmPoolGCS}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver})
	if _, status, err := o.TriggerSleep(t.Context(), id, "admin", false); err == nil || status != 409 || driver.freezeCalls.Load() != 1 || driver.deleteSnapshotCalls.Load() != 0 {
		t.Fatalf("lost commit status=%d err=%v freezes=%d deletes=%d", status, err, driver.freezeCalls.Load(), driver.deleteSnapshotCalls.Load())
	}
}

func TestWarmHomePostWakeFailureKeepsPromotedSlotFenced(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response sleepdriver.PostWakeResponse
		err      error
	}{
		{"unavailable", sleepdriver.PostWakeResponse{}, errors.New("503")},
		{"different UID", sleepdriver.PostWakeResponse{Ready: true, PodUID: "different"}, nil},
		{"duplicate writer", sleepdriver.PostWakeResponse{Ready: true, PodUID: "uid-2", Epoch: 2}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "gw-a"
			ref := "gs://homes/homes/gw-a/sleep-e1.tar.zst"
			store := &fakeSleepWakeStore{
				precondition: &WakePreconditionState{Root: isolatedRootFixture(id, "running")},
				sleepState:   &platformstate.GatewaySleepState{GatewayID: id, SleepState: platformstate.SleepStateSleeping, SleepDriver: platformstate.SleepDriverWarmPoolGCS, SleepEpoch: 1, SnapshotRef: &ref, WakeMode: platformstate.WakeModeColdBoot},
			}
			d := &stubWarmPoolDriver{restoreResult: sleepdriver.WakeResult{Origin: "http://10.0.0.55:3001", PodName: "octogee-warm-slot2", PodUID: "uid-2"}}
			sup := &fakeSupervisorClient{postWakeFn: func(context.Context, string, sleepdriver.GatewaySleepTarget, sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if tc.name == "duplicate writer" {
					d.verifyErr = errors.New("multiple active pods")
				}
				return tc.response, tc.err
			}}
			o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: d, Supervisor: sup})
			if _, _, err := o.Wake(t.Context(), id, WakeRequest{Reason: "admin"}); err == nil || sup.postWakeCalls.Load() != 1 || d.lastRef.ID != ref || store.sleepState.SleepState != platformstate.SleepStateWaking || store.abortWakeCalls != 0 || store.rebindCalls != 0 {
				t.Fatalf("error=%v state=%+v ref=%v rebinds=%d", err, store.sleepState, d.lastRef, store.rebindCalls)
			}
		})
	}
}
