package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuthenticationFailureLimitCountsOnlyFailedAuthentications(t *testing.T) {
	verify := func(_ context.Context, token string) (AuthUser, error) {
		if token == "valid" {
			return AuthUser{UID: "u1"}, nil
		}
		return AuthUser{}, errors.New("invalid token")
	}
	h := LimitAuthenticationFailures(RequireAuthenticatedUser(verify, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	call := func(client, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.9:4000"
		req.Header.Set("X-Forwarded-For", client+", 198.51.100.1")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for attempt := 1; attempt <= 1500; attempt++ {
		if got := call("203.0.113.50", "valid").Code; got != http.StatusNoContent {
			t.Fatalf("authenticated attempt %d: status = %d", attempt, got)
		}
	}
	for attempt := 1; attempt <= 1200; attempt++ {
		token := "invalid"
		if attempt%2 == 0 {
			token = ""
		}
		if got := call("203.0.113.50", token).Code; got != http.StatusUnauthorized {
			t.Fatalf("failed attempt %d: status = %d", attempt, got)
		}
	}
	got := call("203.0.113.50", "valid")
	if got.Code != http.StatusTooManyRequests || strings.TrimSpace(got.Body.String()) != `{"error":"Too many authentication attempts, please try again later."}` {
		t.Errorf("after 1200 failures: status = %d body = %s, want the failure limit", got.Code, got.Body.String())
	}
	if got := call("203.0.113.51", "valid").Code; got != http.StatusNoContent {
		t.Errorf("another client: status = %d, want %d", got, http.StatusNoContent)
	}
}
