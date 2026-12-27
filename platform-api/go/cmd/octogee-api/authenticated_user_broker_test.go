package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestAuthenticatedUserBrokerLimitsAuthenticationFailures(t *testing.T) {
	verify := func(_ context.Context, token string) (middleware.AuthUser, error) {
		if token == "valid" {
			return middleware.AuthUser{UID: "u1"}, nil
		}
		return middleware.AuthUser{}, errors.New("invalid token")
	}
	var served string
	h := authenticatedUserBroker("/internal/workspace-git", verify, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/workspace-git/authorize", nil)
		req.RemoteAddr = "198.51.100.1:4000"
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if got := call("valid").Code; got != http.StatusNoContent || served != "/authorize" {
		t.Fatalf("authenticated call: status = %d path = %q", got, served)
	}
	for attempt := 1; attempt <= 1200; attempt++ {
		if got := call("not-a-token").Code; got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d", attempt, got)
		}
	}
	if got := call("valid"); got.Code != http.StatusTooManyRequests || !strings.Contains(got.Body.String(), "Too many authentication attempts") {
		t.Errorf("after 1200 failures: status = %d body = %s", got.Code, got.Body.String())
	}
}
