package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
