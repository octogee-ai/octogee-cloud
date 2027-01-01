package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type sleepStateMockStore struct {
	*mockTenantStore
	sleepStates   map[string]*platformstate.GatewaySleepState
	sleepStateErr error
	sleepReads    atomic.Int32
}

func (s *sleepStateMockStore) GetGatewaySleepState(_ context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	s.sleepReads.Add(1)
	if s.sleepStateErr != nil {
		return nil, s.sleepStateErr
	}
	return s.sleepStates[gatewayID], nil
}

func TestTenantBindingSleepStateGate(t *testing.T) {
	owner := "u1"
	slug := "alice"
	now := time.UnixMilli(1_700_000_100_000)

	store := &sleepStateMockStore{
		mockTenantStore: &mockTenantStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &slug},
			},
			users: map[string]*platformstate.PlatformUserRecord{
				"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
			},
			gwUsers: map[string][]platformstate.PlatformUserRecord{
				"gw1": {{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}},
			},
		},
		sleepStates: make(map[string]*platformstate.GatewaySleepState),
	}

	var freshCalls atomic.Int32
	var freshFail atomic.Bool
	reviewer := func(_ context.Context, jwt string, opts ...ReviewOptions) (ExtendedReviewResult, error) {
		if len(opts) > 0 && opts[0].Fresh {
			freshCalls.Add(1)
			if freshFail.Load() {
				return ExtendedReviewResult{rejection: "kubernetes-unverified"}, nil
			}
		}
		if JWTIssuer(jwt) == "platform" {
			return ExtendedReviewResult{
				ReviewResult: k8sauth.ReviewResult{
					Authenticated: true,
					SAName:        "octogee-glm-controller",
					Namespace:     "octogee",
					Audiences:     []string{k8sauth.TenantBindingAudience},
				},
			}, nil
		}
		return ExtendedReviewResult{
			ReviewResult: k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        "octogee-gw-gw1",
				Namespace:     "octogee",
				Audiences:     []string{k8sauth.TenantBindingAudience},
				PodName:       "octogee-gateway-gw1-0",
				PodUID:        "pod-uid-1",
			},
		}, nil
	}

	var innerCalls atomic.Int32
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		innerCalls.Add(1)
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	enforced := NewTenantEnforcementMiddleware(TenantEnforcementOptions{
		Store: store,
	}, okHandler)
	mw := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Reviewer:  reviewer,
		Store:     store,
		Namespace: "octogee",
		Metrics:   server.NewMetrics(),
		Now:       func() time.Time { return now },
	}, enforced)

	gwJWT := makeWellFormedJWT("kubernetes/serviceaccount")
	callGateway := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/fleet/user-snapshot", strings.NewReader(`{"gatewayId":"gw1","uid":"u1"}`))
		req.Header.Set(k8sauth.K8sSATokenHeader, gwJWT)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec
	}

	// 1. No gateway_sleep_state row -> defaults safely to awake, no Fresh review needed, single sleep-state read.
	rec := callGateway()
	if rec.Code != http.StatusOK {
		t.Fatalf("missing row: status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if freshCalls.Load() != 0 {
		t.Fatalf("missing row: freshCalls = %d, want 0", freshCalls.Load())
	}
	if store.sleepReads.Load() != 1 {
		t.Fatalf("expected 1 sleep-state read (no duplicate read in enforcement), got %d", store.sleepReads.Load())
	}

	// 2. sleeping -> rejected with 403 gateway_sleeping; inner handler NOT called.
	store.sleepStates["gw1"] = &platformstate.GatewaySleepState{
		GatewayID:  "gw1",
		SleepState: platformstate.SleepStateSleeping,
	}
	beforeInner := innerCalls.Load()
	rec = callGateway()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("sleeping: status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != GatewaySleepingDenialCode {
		t.Fatalf("sleeping: code = %v, want %q", body["code"], GatewaySleepingDenialCode)
	}
	if innerCalls.Load() != beforeInner {
		t.Fatal("sleeping gateway must never reach inner handler")
	}

	// 3. sleeping_prep -> rejected with 403 gateway_sleeping; inner handler NOT called.
	store.sleepStates["gw1"] = &platformstate.GatewaySleepState{
		GatewayID:  "gw1",
		SleepState: platformstate.SleepStateSleepingPrep,
	}
	rec = callGateway()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("sleeping_prep: status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	body = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != GatewaySleepingDenialCode {
		t.Fatalf("sleeping_prep: code = %v, want %q", body["code"], GatewaySleepingDenialCode)
	}
	if innerCalls.Load() != beforeInner {
		t.Fatal("sleeping_prep gateway must never reach inner handler")
	}

	// 4. Platform actors are NOT blocked when a gateway is sleeping.
	platReq := httptest.NewRequest(http.MethodPost, "/internal/model-keys/issue", nil)
	platReq.Header.Set(k8sauth.K8sSATokenHeader, makeWellFormedJWT("platform"))
	platRec := httptest.NewRecorder()
	mw.ServeHTTP(platRec, platReq)
	if platRec.Code != http.StatusOK {
		t.Fatalf("platform actor: status = %d, want 200 (%s)", platRec.Code, platRec.Body.String())
	}

	// 5. waking transition -> forces Fresh: true TokenReview.
	store.sleepStates["gw1"] = &platformstate.GatewaySleepState{
		GatewayID:  "gw1",
		SleepState: platformstate.SleepStateWaking,
	}
	rec = callGateway()
	if rec.Code != http.StatusOK {
		t.Fatalf("waking (fresh valid): status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if freshCalls.Load() != 1 {
		t.Fatalf("waking: expected Fresh:true TokenReview, got %d calls", freshCalls.Load())
	}

	// If fresh TokenReview rejects stale pre-freeze token during waking -> denied.
	freshFail.Store(true)
	rec = callGateway()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("waking (fresh rejected): status = %d, want 403", rec.Code)
	}
	freshFail.Store(false)

	// 6. For a minute after it woke, an awake gateway's token is reviewed afresh.
	for _, woke := range []struct {
		agoMs int64
		fresh int32
	}{{5_000, 1}, {60_000, 1}, {60_001, 0}} {
		at := now.UnixMilli() - woke.agoMs
		store.sleepStates["gw1"] = &platformstate.GatewaySleepState{GatewayID: "gw1", SleepState: platformstate.SleepStateAwake, LastWokeAt: &at}
		before := freshCalls.Load()
		if rec := callGateway(); rec.Code != http.StatusOK || freshCalls.Load()-before != woke.fresh {
			t.Fatalf("woke %d ms ago: status %d with %d fresh reviews, want 200 with %d", woke.agoMs, rec.Code, freshCalls.Load()-before, woke.fresh)
		}
	}

	// 7. Sleep state store error -> fails closed with 503 gateway_sleeping.
	store.sleepStateErr = errors.New("db unavailable")
	rec = callGateway()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store error: status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	body = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != GatewaySleepingDenialCode {
		t.Fatalf("store error: code = %v, want %q", body["code"], GatewaySleepingDenialCode)
	}
}

func TestTenantEnforcementStandaloneSleepStateGate(t *testing.T) {
	owner := "u1"
	slug := "alice"
	store := &sleepStateMockStore{
		mockTenantStore: &mockTenantStore{
			roots: map[string]*platformstate.GatewayRoot{
				"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &slug},
			},
			users: map[string]*platformstate.PlatformUserRecord{
				"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
			},
		},
		sleepStates: map[string]*platformstate.GatewaySleepState{
			"gw1": {GatewayID: "gw1", SleepState: platformstate.SleepStateSleeping},
		},
	}

	var deniedReason string
	enforced := NewTenantEnforcementMiddleware(TenantEnforcementOptions{
		Store: store,
		OnDenied: func(_ context.Context, d TenantDenial) {
			deniedReason = d.Reason
		},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("sleeping gateway must not reach handler")
	}))

	req := httptest.NewRequest(http.MethodPost, "/internal/fleet/workspace-access", strings.NewReader(`{}`))
	req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"}))
	rec := httptest.NewRecorder()
	enforced.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if deniedReason != GatewaySleepingDenialCode {
		t.Fatalf("deniedReason = %q, want %q", deniedReason, GatewaySleepingDenialCode)
	}
}
