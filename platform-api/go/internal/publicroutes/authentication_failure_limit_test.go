package publicroutes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func authenticatedCall(h http.Handler, method, path, client, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = client + ":4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func failAuthentication(t *testing.T, h http.Handler, method, path, client string) {
	t.Helper()
	for attempt := 1; attempt <= 1200; attempt++ {
		if got := authenticatedCall(h, method, path, client, "not-a-token").Code; got != http.StatusUnauthorized {
			t.Fatalf("%s %s attempt %d: status = %d, want %d", method, path, attempt, got, http.StatusUnauthorized)
		}
	}
}

func TestPublicRoutesLimitAuthenticationFailuresPerClient(t *testing.T) {
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	verify := testVerifier(map[string]middleware.AuthUser{"valid": {UID: "u1"}})
	store := newFakePublicStore()
	proxy := MattermostProxyDeps{Store: store, VerifyToken: verify}
	sessions := WorkspaceSessions{VerifyToken: verify}.Handler()
	for i, tc := range []struct {
		name         string
		h            http.Handler
		method, path string
	}{
		{"builder gateways", NewUserGatewaysHandler(UserGatewaysDeps{Store: store, VerifyToken: verify}), http.MethodGet, "/gateways/me"},
		{"builder ticket", NewUserGatewaysHandler(UserGatewaysDeps{Store: store, VerifyToken: verify}), http.MethodPost, "/gateways/gw-a/openclaw-ticket"},
		{"project home", sessions, http.MethodGet, "/api/project-home"},
		{"features", NewFeaturesHandler(FeaturesDeps{Policy: NewFeaturePolicy(NewStaticFeatureFlagProvider(nil), time.Second, nil), VerifyToken: verify, RequireUser: store.GetUser}), http.MethodGet, "/"},
		{"admin", NewAdminHandler(AdminDeps{VerifyToken: verify}), http.MethodGet, "/identity"},
		{"chat sign-in", NewMattermostMintHandler(proxy), http.MethodPost, "/"},
		{"chat token", NewMattermostTokenHandler(proxy), http.MethodGet, "/token"},
		{"openclaw ticket", NewOpenClawTicketHandler(proxy), http.MethodPost, "/ticket"},
		{"workspace access", NewWorkspaceNativeAccessHandler(WorkspaceNativeAccessDeps{Store: store, VerifyToken: verify}), http.MethodPost, "/workspace-access"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fmt.Sprintf("198.51.100.%d", i+1)
			failAuthentication(t, tc.h, tc.method, tc.path, client)
			got := authenticatedCall(tc.h, tc.method, tc.path, client, "valid")
			if got.Code != http.StatusTooManyRequests || strings.TrimSpace(got.Body.String()) != `{"error":"Too many authentication attempts, please try again later."}` {
				t.Errorf("after 1200 failed authentications: status = %d body = %s, want the failure limit", got.Code, got.Body.String())
			}
			if got := authenticatedCall(tc.h, tc.method, tc.path, fmt.Sprintf("203.0.113.%d", i+1), "not-a-token").Code; got != http.StatusUnauthorized {
				t.Errorf("another client: status = %d, want %d", got, http.StatusUnauthorized)
			}
		})
	}
}

func TestChannelRoutesDoNotCountAuthenticationFailures(t *testing.T) {
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	h := WorkspaceSessions{VerifyToken: testVerifier(map[string]middleware.AuthUser{"valid": {UID: "u1"}})}.Handler()
	failAuthentication(t, h, http.MethodGet, "/api/channels/archived", "198.51.100.200")
	if got := authenticatedCall(h, http.MethodGet, "/api/project-home", "198.51.100.200", "not-a-token").Code; got != http.StatusUnauthorized {
		t.Errorf("after failures on the channel routes: status = %d, want %d", got, http.StatusUnauthorized)
	}
}

func TestProjectHomeIsNotFoundBeforeAuthenticationWhenDisabled(t *testing.T) {
	t.Setenv("PROJECT_HOME_ENABLED", "false")
	h := WorkspaceSessions{VerifyToken: testVerifier(nil)}.Handler()
	failAuthentication(t, h, http.MethodGet, "/api/channels/archived", "198.51.100.220")
	if got := authenticatedCall(h, http.MethodGet, "/api/project-home", "198.51.100.220", "not-a-token").Code; got != http.StatusNotFound {
		t.Errorf("status = %d, want %d", got, http.StatusNotFound)
	}
}

func TestOpenClawTicketLimitsEachUserPerMinute(t *testing.T) {
	store := newFakePublicStore()
	h := NewOpenClawTicketHandler(MattermostProxyDeps{Store: store, VerifyToken: testVerifier(map[string]middleware.AuthUser{"u1": {UID: "u1"}, "u2": {UID: "u2"}})})
	for attempt := 1; attempt <= 60; attempt++ {
		if got := authenticatedCall(h, http.MethodPost, "/ticket", "198.51.100.210", "u1"); got.Code != http.StatusOK {
			t.Fatalf("attempt %d: status = %d body = %s", attempt, got.Code, got.Body.String())
		}
	}
	got := authenticatedCall(h, http.MethodPost, "/ticket", "198.51.100.210", "u1")
	if got.Code != http.StatusTooManyRequests || strings.TrimSpace(got.Body.String()) != `{"error":"Too many requests, please try again later."}` {
		t.Errorf("attempt 61: status = %d body = %s, want the per-user limit", got.Code, got.Body.String())
	}
	if got := authenticatedCall(h, http.MethodPost, "/ticket", "198.51.100.210", "u2").Code; got != http.StatusOK {
		t.Errorf("another user: status = %d, want %d", got, http.StatusOK)
	}
}
