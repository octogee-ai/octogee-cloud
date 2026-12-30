package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func TestTenantRouterPolicyAndAccess(t *testing.T) {
	const route = "/internal/sample"
	rules := []InternalUpstreamRoute{{Prefix: route, Policy: "self-scoped-gateway", Upstream: "http://example.invalid"}}
	for _, tt := range []struct {
		name, body string
		status     int
		forwarded  bool
	}{
		{"success", `{"gatewayId":"g1"}`, 202, true},
		{"wrong assignment", `{"gatewayId":"g2"}`, 403, false},
		{"incomplete JSON", `{"gatewayId":`, 400, false},
		{"wrong shape", `[]`, 400, false},
		{"trailing input", `{} {}`, 400, false},
		{"over limit", strings.Repeat(" ", 65), 413, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			var records []TenantAccessRecord
			policy := TenantEnforcementOptions{ProductRoutes: MergeInternalUpstreamTenantRoutes(ProductTenantRoutes{}, rules), OnAccess: func(a TenantAccessRecord) { records = append(records, a) }}
			proxy := InternalUpstreamProxyOptions{Routes: rules, SigningKey: "unit-test", Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				b, err := io.ReadAll(req.Body)
				if err != nil || string(b) != tt.body {
					t.Fatal("changed upstream request")
				}
				return &http.Response{StatusCode: 202, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			h, err := NewTenantRouter(policy, proxy, http.NotFoundHandler())
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", route, strings.NewReader(tt.body))
			req.ContentLength = -1
			req.Header.Set("Content-Type", "text/plain")
			req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "g1"}))
			w := httptest.NewRecorder()
			server.BodyLimitMiddleware(func(*http.Request) int64 { return 64 }, h).ServeHTTP(w, req)
			if w.Code != tt.status || calls > 1 || (calls == 1) != tt.forwarded || len(records) != 1 || records[0].Status != tt.status || !records[0].ResponseCompleted || (records[0].Decision == "admitted") != tt.forwarded {
				t.Fatalf("status %d forwarded %d records %+v", w.Code, calls, records)
			}
		})
	}
}

func TestTenantAccessLogScope(t *testing.T) {
	var buf bytes.Buffer
	onAccess := TenantAccessLogger(servicelogger.New("test", servicelogger.WithWriter(&buf)))
	h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{OnAccess: onAccess}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, path := range []string{"/health", "/internal/fleet/assignment-roster", "/internal/sample?gatewayId=g1"} {
		req := httptest.NewRequest("GET", path, nil)
		req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "g1", SAName: "omitted"}))
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil || rec["category"] != "data-access" || rec["status"] != float64(204) || rec["path"] != "/internal/sample" || strings.Contains(buf.String(), "omitted") {
		t.Fatalf("unexpected access event %s", buf.String())
	}
}

func TestTenantAccessLogExemptsRoutineNoContentPollsOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tenant        *BoundTenant
		method, path  string
		body          string
		handlerStatus int
		wantLogged    bool
		wantDecision  string
		wantStatus    int
	}{
		{"artifact claim 204 exempted", platformTenant("artifact-worker"), http.MethodPost, "/internal/chat-artifacts/claim", `{"workerId":"w1"}`, http.StatusNoContent, false, "", http.StatusNoContent},
		{"schedule checkpoint 204 exempted", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/schedule-checkpoint", `{"gatewayId":"g1"}`, http.StatusNoContent, false, "", http.StatusNoContent},
		{"system config status 204 exempted", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/system-config-status", `{"gatewayId":"g1"}`, http.StatusNoContent, false, "", http.StatusNoContent},
		{"vm runtime 204 exempted", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/vm-runtime", `{"gatewayId":"g1"}`, http.StatusNoContent, false, "", http.StatusNoContent},
		// Negative controls: 200 responses, >=400 errors, denied decisions, credential routes, and arbitrary 204 routes stay audited.
		{"artifact claim 200 stays audited", platformTenant("artifact-worker"), http.MethodPost, "/internal/chat-artifacts/claim", `{"workerId":"w1"}`, http.StatusOK, true, "admitted", http.StatusOK},
		{"vm runtime 200 stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/vm-runtime", `{"gatewayId":"g1"}`, http.StatusOK, true, "admitted", http.StatusOK},
		{"schedule checkpoint 409 stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/schedule-checkpoint", `{"gatewayId":"g1"}`, http.StatusConflict, true, "admitted", http.StatusConflict},
		{"artifact claim denied stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/chat-artifacts/claim", `{"gatewayId":"g1"}`, http.StatusNoContent, true, "denied", http.StatusForbidden},
		{"system config status denied stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/fleet/system-config-status", `{"gatewayId":"g2"}`, http.StatusNoContent, true, "denied", http.StatusForbidden},
		{"agent model token 200 stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodPost, "/internal/byok/agent-model-token", `{"agentId":"octogee-alice-coach"}`, http.StatusOK, true, "admitted", http.StatusOK},
		{"arbitrary internal 204 stays audited", &BoundTenant{Kind: "gateway", GatewayID: "g1"}, http.MethodGet, "/internal/sample?gatewayId=g1", "", http.StatusNoContent, true, "admitted", http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			onAccess := TenantAccessLogger(servicelogger.New("test", servicelogger.WithWriter(&buf)))
			h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{OnAccess: onAccess}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.handlerStatus)
			}))
			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.path, bodyReader)
			if tc.tenant != nil {
				req = req.WithContext(WithBoundTenant(req.Context(), *tc.tenant))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("http status = %d, want %d", rec.Code, tc.wantStatus)
			}
			logged := strings.TrimSpace(buf.String())
			if !tc.wantLogged {
				if logged != "" {
					t.Fatalf("expected no data-access log, got %s", logged)
				}
				return
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(logged), &entry); err != nil {
				t.Fatalf("expected JSON data-access log, got %q: %v", logged, err)
			}
			if entry["category"] != "data-access" || entry["decision"] != tc.wantDecision || entry["status"] != float64(tc.wantStatus) {
				t.Fatalf("unexpected data-access entry: %v", entry)
			}
		})
	}

	t.Run("artifact claim 204 with cancelled context stays audited", func(t *testing.T) {
		var buf bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		onAccess := TenantAccessLogger(servicelogger.New("test", servicelogger.WithWriter(&buf)))
		h := NewTenantEnforcementMiddleware(TenantEnforcementOptions{OnAccess: onAccess}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
			cancel()
		}))
		req := httptest.NewRequest(http.MethodPost, "/internal/chat-artifacts/claim", strings.NewReader(`{"workerId":"w1"}`))
		req = req.WithContext(WithBoundTenant(ctx, *platformTenant("artifact-worker")))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("http status = %d, want 204", rec.Code)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &entry); err != nil {
			t.Fatalf("expected JSON data-access log for incomplete 204, got %q: %v", buf.String(), err)
		}
		if entry["category"] != "data-access" || entry["decision"] != "admitted" || entry["status"] != float64(http.StatusNoContent) || entry["responseCompleted"] != false {
			t.Fatalf("unexpected incomplete data-access entry: %v", entry)
		}
	})
}

func TestTenantBindingPreservesMatchedPatternForRequestLogSeverity(t *testing.T) {
	store := tenantFixtureStore()
	store.roots["walter"] = configuredWalterRoot(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/model-credentials/subscription/auth-state", func(w http.ResponseWriter, _ *http.Request) {
		server.WriteError(w, http.StatusNotFound, "not_found")
	})
	bound := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{
		Reviewer: func(_ context.Context, _ string, _ ...ReviewOptions) (ExtendedReviewResult, error) {
			return saReview("octogee-gw-walter", true), nil
		},
		Store:     store,
		Namespace: "octogee",
	}, mux)

	var logBuf bytes.Buffer
	log := servicelogger.New("api",
		servicelogger.WithWriter(&logBuf),
		servicelogger.WithEnvLookup(func(k string) string {
			if k == "LOG_LEVEL" {
				return "debug"
			}
			return ""
		}),
	)
	h := server.Wrap(bound, server.Options{Logger: log, Metrics: server.NewMetrics()})

	req := httptest.NewRequest(http.MethodGet, "/api/model-credentials/subscription/auth-state", nil)
	req.Header.Set(k8sauth.K8sSATokenHeader, makeWellFormedJWT("kubernetes/serviceaccount"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
		t.Fatalf("invalid log line %q: %v", logBuf.String(), err)
	}
	if entry["severity"] != "WARN" {
		t.Fatalf("matched external 404 with attached tenant logged at %v, want WARN (%s)", entry["severity"], logBuf.String())
	}
}

func TestInternalUpstreamProxyForwardsTurnTokenHeader(t *testing.T) {
	const route = "/internal/sample"
	const turnTok = "v1.payload.sig"
	rules := []InternalUpstreamRoute{{Prefix: route, Policy: "self-scoped-gateway", Upstream: "http://product-api.internal:8080"}}

	var gotTurnHeader string
	var gotVerifiedHeader string
	policy := TenantEnforcementOptions{ProductRoutes: MergeInternalUpstreamTenantRoutes(ProductTenantRoutes{}, rules)}
	proxy := InternalUpstreamProxyOptions{
		Routes:     rules,
		SigningKey: "unit-test",
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotTurnHeader = req.Header.Get("X-Octogee-Turn-Token")
			gotVerifiedHeader = req.Header.Get("X-Octogee-Verified-Tenant")
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		}),
	}
	h, err := NewTenantRouter(policy, proxy, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(`{"gatewayId":"g1"}`))
	req.Header.Set("X-Octogee-Turn-Token", turnTok)
	req = req.WithContext(WithBoundTenant(req.Context(), BoundTenant{Kind: "gateway", GatewayID: "g1"}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	if gotTurnHeader != turnTok {
		t.Fatalf("X-Octogee-Turn-Token = %q, want %q", gotTurnHeader, turnTok)
	}
	if gotVerifiedHeader == "" {
		t.Fatal("expected X-Octogee-Verified-Tenant to be set")
	}
}
