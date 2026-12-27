package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestPublicVoiceRoutesLimitAuthenticationFailures(t *testing.T) {
	h := NewPublicVoiceHandler(VoiceRoutesDeps{VerifyToken: failureLimitVerifier})
	assertAuthenticationFailuresLimited(t, h, http.MethodGet, "/context/chan1234567890123456789012", "198.51.100.1")
	assertAuthenticationFailuresLimited(t, h, http.MethodPost, "/ticket", "198.51.100.2")
	assertAuthenticationFailuresLimited(t, h, http.MethodGet, "/voices", "198.51.100.3")
	assertAuthenticationFailuresLimited(t, h, http.MethodPost, "/preview", "198.51.100.4")
}

func failureLimitCall(h http.Handler, method, path, client, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = client + ":4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertAuthenticationFailuresLimited(t *testing.T, h http.Handler, method, path, client string) {
	t.Helper()
	for attempt := 1; attempt <= 1200; attempt++ {
		if got := failureLimitCall(h, method, path, client, "not-a-token").Code; got != http.StatusUnauthorized {
			t.Fatalf("%s %s attempt %d: status = %d, want %d", method, path, attempt, got, http.StatusUnauthorized)
		}
	}
	if got := failureLimitCall(h, method, path, client, "valid"); got.Code != http.StatusTooManyRequests || strings.TrimSpace(got.Body.String()) != `{"error":"Too many authentication attempts, please try again later."}` {
		t.Errorf("%s %s after 1200 failed authentications: status = %d body = %s, want the failure limit", method, path, got.Code, got.Body.String())
	}
}

func failureLimitVerifier(_ context.Context, token string) (middleware.AuthUser, error) {
	if token == "valid" {
		return middleware.AuthUser{UID: "u1"}, nil
	}
	return middleware.AuthUser{}, errors.New("invalid token")
}
