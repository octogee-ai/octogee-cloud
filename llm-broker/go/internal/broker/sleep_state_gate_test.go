package broker

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func TestOwnerResolverRejectsSleepingAndBypassesCache(t *testing.T) {
	owner := "u1"
	gw := "gw-sleep-1"
	state := pgstore.NewInMemoryStateStore()
	state.Gateways[gw] = &model.GatewayAuthorization{GatewayID: gw, OwnerUID: &owner, GatewayClass: "isolated"}
	state.Users[owner] = &model.PlatformUserRecord{UID: owner, GatewayID: &gw}

	resolver := NewOwnerResolver(state, 30_000, 100, func() int64 { return 1_000 })
	in := OwnerAccessInput{GatewayID: gw, OwnerUID: &owner}

	// No gateway_sleep_state row -> defaults safely to awake.
	uid, allowed, err := resolver.Resolve(t.Context(), in)
	if err != nil || !allowed || uid != owner {
		t.Fatalf("no row: got (%q, %v, %v), want (%q, true, nil)", uid, allowed, err, owner)
	}

	// Explicit awake row -> allowed and cached.
	state.SleepStates[gw] = "awake"
	uid, allowed, err = resolver.Resolve(t.Context(), in)
	if err != nil || !allowed || uid != owner {
		t.Fatalf("awake: got (%q, %v, %v), want (%q, true, nil)", uid, allowed, err, owner)
	}

	// Transition to sleeping_prep -> MUST immediately reject despite 30s owner cache!
	state.SleepStates[gw] = "sleeping_prep"
	_, allowed, err = resolver.Resolve(t.Context(), in)
	if allowed || !errors.Is(err, ErrGatewaySleeping) {
		t.Fatalf("sleeping_prep: got (allowed=%v, err=%v), want (false, ErrGatewaySleeping)", allowed, err)
	}

	// Transition to sleeping -> rejected.
	state.SleepStates[gw] = "sleeping"
	_, allowed, err = resolver.Resolve(t.Context(), in)
	if allowed || !errors.Is(err, ErrGatewaySleeping) {
		t.Fatalf("sleeping: got (allowed=%v, err=%v), want (false, ErrGatewaySleeping)", allowed, err)
	}

	// Transition to waking -> allowed.
	state.SleepStates[gw] = "waking"
	uid, allowed, err = resolver.Resolve(t.Context(), in)
	if err != nil || !allowed || uid != owner {
		t.Fatalf("waking: got (%q, %v, %v), want (%q, true, nil)", uid, allowed, err, owner)
	}

	// Store lookup error -> fail closed.
	state.SleepStateErr = errors.New("pg timeout")
	_, allowed, err = resolver.Resolve(t.Context(), in)
	if allowed || err == nil || errors.Is(err, ErrGatewaySleeping) {
		t.Fatalf("store error: got (allowed=%v, err=%v), want (false, non-sleeping error)", allowed, err)
	}
}

func TestBrokerHandlerRejectsSleepingGatewayInference(t *testing.T) {
	owner := "u1"
	gw := "gw-sleep-2"
	rawToken := "ogk_" + gw + "_secret123456"

	var upstreamCalls atomic.Int32
	httpClient, closeUpstream := newPipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","usage":{"input_tokens":5,"output_tokens":3}}`))
	}))
	defer closeUpstream()

	rawTokStore := pgstore.NewInMemoryTokenStore()
	rawTokStore.PutToken(rawToken, model.ModelBrokerTokenRecord{
		GatewayID:  gw,
		OwnerUID:   &owner,
		Provider:   model.ProviderAnthropic,
		Purpose:    model.PurposeModel,
		SecretName: "gateway-model-key",
		Capped:     true,
		Limits:     model.NormalizeTokenLimits(nil),
		Policy:     model.NormalizeTokenPolicy(false, nil),
	})
	tokStore := pgstore.NewCachedTokenStore(rawTokStore, 30_000, 100, func() int64 { return 1_000 })

	state := pgstore.NewInMemoryStateStore()
	state.Gateways[gw] = &model.GatewayAuthorization{GatewayID: gw, OwnerUID: &owner, GatewayClass: "isolated"}
	state.Users[owner] = &model.PlatformUserRecord{UID: owner, GatewayID: &gw}

	h, err := NewBrokerHandler(AppDeps{
		Store:            tokStore,
		OwnerResolver:    NewOwnerResolver(state, 30_000, 100, func() int64 { return 1_000 }),
		SleepStateReader: state,
		ProviderKeys:     map[model.ModelBrokerProvider]string{model.ProviderAnthropic: "sk-ant-test"},
		UpstreamBaseURL:  "http://anthropic.upstream.test",
		HTTPClient:       httpClient,
		Rails:            PlatformRailRegistry(),
		Now:              func() int64 { return 1_000 },
	})
	if err != nil {
		t.Fatal(err)
	}

	doInference := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messageFixture))
		req.Header.Set("x-api-key", rawToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Missing sleep-state row -> defaults safely to awake and forwards.
	rec := doInference()
	if rec.Code != http.StatusOK {
		t.Fatalf("missing row: status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", upstreamCalls.Load())
	}

	// 2. Flip to sleeping -> immediately rejected with 403 gateway_sleeping (even with warm token/owner caches!).
	for _, blockedState := range []string{"sleeping_prep", "sleeping"} {
		state.SleepStates[gw] = blockedState
		rec = doInference()
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403 (%s)", blockedState, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		if payload["code"] != "gateway_sleeping" {
			t.Fatalf("%s: code = %v, want gateway_sleeping", blockedState, payload["code"])
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("%s: upstream must NOT be called, got %d calls", blockedState, upstreamCalls.Load())
		}
	}

	// 3. Also reject /v1/catalog while sleeping.
	catReq := httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	catReq.Header.Set("x-api-key", rawToken)
	catRec := httptest.NewRecorder()
	h.ServeHTTP(catRec, catReq)
	if catRec.Code != http.StatusForbidden {
		t.Fatalf("catalog while sleeping: status = %d, want 403 (%s)", catRec.Code, catRec.Body.String())
	}

	// 4. Handler without OwnerResolver still enforces SleepStateReader directly.
	hNoOwner, err := NewBrokerHandler(AppDeps{
		Store:            tokStore,
		SleepStateReader: state,
		ProviderKeys:     map[model.ModelBrokerProvider]string{model.ProviderAnthropic: "sk-ant-test"},
		UpstreamBaseURL:  "http://anthropic.upstream.test",
		HTTPClient:       httpClient,
		Rails:            PlatformRailRegistry(),
		Now:              func() int64 { return 1_000 },
	})
	if err != nil {
		t.Fatal(err)
	}
	reqNoOwner := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messageFixture))
	reqNoOwner.Header.Set("x-api-key", rawToken)
	reqNoOwner.Header.Set("Content-Type", "application/json")
	recNoOwner := httptest.NewRecorder()
	hNoOwner.ServeHTTP(recNoOwner, reqNoOwner)
	if recNoOwner.Code != http.StatusForbidden {
		t.Fatalf("no-owner-resolver sleeping: status = %d, want 403 (%s)", recNoOwner.Code, recNoOwner.Body.String())
	}

	// Store error without OwnerResolver -> fail closed with 503.
	state.SleepStateErr = errors.New("db down")
	reqErr := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messageFixture))
	reqErr.Header.Set("x-api-key", rawToken)
	reqErr.Header.Set("Content-Type", "application/json")
	recErr := httptest.NewRecorder()
	hNoOwner.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no-owner-resolver error: status = %d, want 503 (%s)", recErr.Code, recErr.Body.String())
	}

	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream must never be called for sleeping/errored gateway, got %d", upstreamCalls.Load())
	}
}
