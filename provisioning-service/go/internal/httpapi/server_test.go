package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

func TestCallerRequestLimiter(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	log := logger.NewWithWriters("provisioning-service", logger.LevelWarn, &logBuf, &logBuf)
	limiter := NewCallerRequestLimiter(2, log, func() time.Time { return now })

	handler := limiter.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	makeReq := func(sa string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/provisionings", nil)
		req = req.WithContext(auth.WithCaller(req.Context(), auth.Caller{ServiceAccount: sa, Roles: []string{"reader"}}))
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := makeReq("fc"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec := makeReq("fc"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	limited := makeReq("fc")
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", limited.Code)
	}
	if limited.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429")
	}
	var errBody types.ProvisioningErrorBody
	if err := json.Unmarshal(limited.Body.Bytes(), &errBody); err != nil || errBody.Code != "rate-limited" {
		t.Fatalf("expected rate-limited error body, got %+v", errBody)
	}
	if rec := makeReq("api"); rec.Code != http.StatusOK {
		t.Fatalf("expected separate bucket for other caller, got %d", rec.Code)
	}

	now = now.Add(61 * time.Second)
	if rec := makeReq("fc"); rec.Code != http.StatusOK {
		t.Fatalf("expected window reset after 60s, got %d", rec.Code)
	}
}

func TestCallerWaitLimiter(t *testing.T) {
	limiter := NewCallerWaitLimiter(1, nil)
	req := httptest.NewRequest("GET", "/v1/provisionings?watch=true&resourceVersion=0", nil)
	req = req.WithContext(auth.WithCaller(req.Context(), auth.Caller{ServiceAccount: "fc", Roles: []string{"reader"}}))

	rel1, ok := limiter.Acquire(httptest.NewRecorder(), req)
	if !ok {
		t.Fatalf("expected first wait slot to succeed")
	}
	rec2 := httptest.NewRecorder()
	if _, ok := limiter.Acquire(rec2, req); ok {
		t.Fatalf("expected second wait slot to be rejected")
	}
	if rec2.Code != http.StatusTooManyRequests || rec2.Header().Get("Retry-After") != "1" {
		t.Fatalf("unexpected wait limit response: code=%d retry=%s", rec2.Code, rec2.Header().Get("Retry-After"))
	}
	rel1()
	rel2, ok := limiter.Acquire(httptest.NewRecorder(), req)
	if !ok {
		t.Fatalf("expected wait slot to be freed after release")
	}
	rel2()
}

func TestSplitV1SegmentsEncodedSlash(t *testing.T) {
	parts, ok := splitV1Segments("/v1/users/auth-1/git-keys/gw-1%2Fpod-a")
	if !ok || len(parts) != 4 || parts[0] != "users" || parts[1] != "auth-1" || parts[2] != "git-keys" || parts[3] != "gw-1/pod-a" {
		t.Fatalf("unexpected decoded segments: %#v ok=%v", parts, ok)
	}
	parts2, ok := splitV1Segments("/v1/git-key-holders/gateway-a%2Fpod-old")
	if !ok || len(parts2) != 2 || parts2[0] != "git-key-holders" || parts2[1] != "gateway-a/pod-old" {
		t.Fatalf("unexpected decoded holder segments: %#v ok=%v", parts2, ok)
	}
}

func TestServerUnauthenticatedAndBadRequests(t *testing.T) {
	probes := &ProbeState{ready: true}
	snap := &metrics.WorkSnapshot{
		States: map[string]int64{"queued": 0, "running": 0, "retrying": 0, "parked": 0, "idle": 0},
	}
	probes.snapshot = snap

	handler := NewHandler(Dependencies{
		Reviewer: func(_ context.Context, token string) (auth.ReviewResult, error) {
			if token == "writer-token" {
				return auth.ReviewResult{Authenticated: true, Namespace: "platform", ServiceAccount: "fc"}, nil
			}
			return auth.ReviewResult{Authenticated: false}, nil
		},
		CallerNamespace: "platform",
		RoleTable:       map[string][]string{"fc": {"writer", "reader"}},
		Metrics:         metrics.New(),
		Limits:          config.CallerLimits{RequestsPerMinute: 100, ConcurrentWaits: 10},
		Probes:          probes,
	})

	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, rec.Code)
		}
	}

	oversized := strings.Repeat("a", 70*1024)
	recBig := httptest.NewRecorder()
	reqBig := httptest.NewRequest("PUT", "/v1/users/u1/provisioning", strings.NewReader(`{"spec":"`+oversized+`"}`))
	reqBig.Header.Set("Authorization", "Bearer writer-token")
	handler.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized JSON, got %d (%s)", recBig.Code, recBig.Body.String())
	}

	recBadJSON := httptest.NewRecorder()
	reqBadJSON := httptest.NewRequest("PUT", "/v1/users/u1/provisioning", strings.NewReader(`{not json`))
	reqBadJSON.Header.Set("Authorization", "Bearer writer-token")
	handler.ServeHTTP(recBadJSON, reqBadJSON)
	if recBadJSON.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON, got %d", recBadJSON.Code)
	}

	recNotFound := httptest.NewRecorder()
	reqNotFound := httptest.NewRequest("GET", "/unknown", nil)
	handler.ServeHTTP(recNotFound, reqNotFound)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown path, got %d", recNotFound.Code)
	}
}
