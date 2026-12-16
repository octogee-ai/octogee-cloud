package connections

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestModelCredentialRoutesLimitAuthenticationFailures(t *testing.T) {
	h := NewHandler(Deps{VerifyToken: failureLimitVerifier})
	assertAuthenticationFailuresLimited(t, h, http.MethodPost, "/api/model-credentials", "198.51.100.1")
	assertAuthenticationFailuresLimited(t, h, http.MethodDelete, "/api/model-credentials", "198.51.100.2")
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
