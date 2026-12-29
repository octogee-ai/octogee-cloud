package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newLimitTestServer(t *testing.T) http.Handler {
	t.Helper()
	env := map[string]string{
		"GATEWAY_ID":           "gw-limits",
		"GATEWAY_CLASS":        "isolated",
		"INTERNAL_SERVICE_KEY": "internal-secret-value-1234",
		"PUBLIC_APP_ORIGINS":   "https://app.example.com",
	}
	srv, err := New(Config{
		Getenv:                func(k string) string { return env[k] },
		IdentityProvider:      stubIDProvider{},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv.Handler()
}

func limitRequest(h http.Handler, method, path, token, ip string) int {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = ip + ":4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestAuthenticatedRoutesLimitEachUser(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		limit        int
	}{
		{http.MethodGet, "/api/g/gw-limits/chat-model?channelId=" + strings.Repeat("c", 26), 60},
		{http.MethodPost, "/api/g/gw-limits/chat-model?channelId=" + strings.Repeat("c", 26), 30},
		{http.MethodPost, "/api/g/gw-limits/byosub/connect", 12},
		{http.MethodGet, "/api/g/gw-limits/byosub/health", 120},
		{http.MethodPost, "/api/g/gw-limits/automations/rpc", 120},
		{http.MethodPost, "/api/g/gw-limits/agent-imports/preview/github", 12},
		{http.MethodPost, "/api/g/gw-limits/agent-exports/preview", 30},
		{http.MethodPost, "/api/g/gw-limits/terminal/ticket", 30},
		{http.MethodPost, "/api/g/gw-limits/tools/ticket", 60},
		{http.MethodGet, "/api/g/gw-limits/computer/egress", 180},
		{http.MethodPost, "/api/g/gw-limits/computer/sessions/import", 60},
		{http.MethodGet, "/api/g/gw-limits/computer/sudo", 180},
		{http.MethodPost, "/api/g/gw-limits/computer/sudo/authorize", 60},
	} {
		t.Run(tc.method+" "+strings.SplitN(tc.path, "?", 2)[0], func(t *testing.T) {
			h := newLimitTestServer(t)
			for i := 0; i < tc.limit; i++ {
				if code := limitRequest(h, tc.method, tc.path, "good-tok", "10.0.0.1"); code == http.StatusTooManyRequests {
					t.Fatalf("request %d of %d refused", i+1, tc.limit)
				}
			}
			if code := limitRequest(h, tc.method, tc.path, "good-tok", "10.0.0.1"); code != http.StatusTooManyRequests {
				t.Fatalf("request %d: %d, want 429", tc.limit+1, code)
			}
		})
	}
}

func TestRepeatedAuthenticationFailuresAreThrottledPerClient(t *testing.T) {
	h := newLimitTestServer(t)
	path := "/api/g/gw-limits/chat-model?channelId=" + strings.Repeat("c", 26)
	for i := 0; i < 1200; i++ {
		if code := limitRequest(h, http.MethodGet, path, "bad-tok", "10.0.0.2"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d, want 401", i+1, code)
		}
	}
	if code := limitRequest(h, http.MethodGet, path, "good-tok", "10.0.0.2"); code != http.StatusTooManyRequests {
		t.Fatalf("after 1200 failures: %d, want 429", code)
	}
	if code := limitRequest(h, http.MethodGet, path, "good-tok", "10.0.0.3"); code == http.StatusTooManyRequests {
		t.Fatal("another client was throttled")
	}
}

func TestIdentityLookupOutagesDoNotThrottleTheClient(t *testing.T) {
	h := newLimitTestServer(t)
	path := "/api/g/gw-limits/chat-model?channelId=" + strings.Repeat("c", 26)
	for i := 0; i < 1201; i++ {
		if code := limitRequest(h, http.MethodGet, path, "lookup-unavailable-tok", "10.0.0.6"); code != http.StatusServiceUnavailable {
			t.Fatalf("lookup %d during outage: %d, want 503", i+1, code)
		}
	}
	if code := limitRequest(h, http.MethodGet, path, "good-tok", "10.0.0.6"); code == http.StatusTooManyRequests {
		t.Fatal("valid credential throttled after an identity lookup outage")
	}
}

func TestChannelReadinessIsLimitedPerClient(t *testing.T) {
	h := newLimitTestServer(t)
	path := "/api/g/gw-limits/channel-agent-readiness/" + strings.Repeat("c", 26)
	for i := 0; i < 600; i++ {
		if code := limitRequest(h, http.MethodGet, path, "", "10.0.0.4"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d refused", i+1)
		}
	}
	if code := limitRequest(h, http.MethodGet, path, "", "10.0.0.4"); code != http.StatusTooManyRequests {
		t.Fatalf("request 601: %d, want 429", code)
	}
	if code := limitRequest(h, http.MethodGet, path, "", "10.0.0.5"); code == http.StatusTooManyRequests {
		t.Fatal("another client was throttled")
	}
}
