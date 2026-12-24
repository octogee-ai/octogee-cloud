package internalroutes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestWorkspaceCommitLimitsEachCallerSocketSeparately(t *testing.T) {
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{Getenv: func(string) string { return "" }})
	commit := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{}`))
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := range 1200 {
		if code := commit("10.0.0.1:40000"); code != http.StatusBadRequest {
			t.Fatalf("request %d from the first caller = %d, want 400", i+1, code)
		}
	}
	if code := commit("10.0.0.1:40001"); code != http.StatusTooManyRequests {
		t.Fatalf("request 1201 from the first caller = %d, want 429", code)
	}
	if code := commit("10.0.0.2:40000"); code != http.StatusBadRequest {
		t.Fatalf("first request from a second caller = %d, want 400", code)
	}
}

func TestWorkspaceCommitGroupsIPv6CallersByFiftySixBitPrefix(t *testing.T) {
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{Getenv: func(string) string { return "" }})
	commit := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{}`))
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := range 1200 {
		if code := commit("[2001:db8:1:200::1]:40000"); code != http.StatusBadRequest {
			t.Fatalf("request %d = %d, want 400", i+1, code)
		}
	}
	if code := commit("[2001:db8:1:2ff:ffff::9]:40000"); code != http.StatusTooManyRequests {
		t.Fatalf("request from the same /56 = %d, want 429", code)
	}
	if code := commit("[2001:db8:1:300::1]:40000"); code != http.StatusBadRequest {
		t.Fatalf("request from another /56 = %d, want 400", code)
	}
}

func TestOnboardingRequiresTheWorkspaceCoachAndSignedIntent(t *testing.T) {
	verifiedToken := ""
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{VerifyProof: func(_ context.Context, _ CommitProofTarget, turnToken string) (workspace.CheckoutRepository, bool, error) {
		verifiedToken = turnToken
		return workspace.CheckoutRepository{}, false, nil
	}})
	for _, body := range []string{
		`{"slug":"alice","agentId":"octogee-alice-proj-app-coach","project":"app","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-alice-coach","project":"app","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-bob-coach","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-alice-coach","completeOnboarding":"true"}`,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(body)))
		if w.Code != 400 || verifiedToken != "" {
			t.Fatal("unexpected completion scope", w.Code)
		}
	}
	body := `{"slug":"alice","agentId":"octogee-alice-coach","completeOnboarding":true}`
	req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(body))
	req.Header.Set("X-Octogee-Turn-Token", "v1.signed.token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 || verifiedToken != "v1.signed.token" {
		t.Fatal("completion bypassed turn token verification", w.Code, verifiedToken)
	}

	// Conflicting header and body turnToken MUST be rejected before broker lookup.
	verifiedToken = ""
	conflictReq := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{"slug":"alice","agentId":"octogee-alice-coach","turnToken":"v1.body.tok"}`))
	conflictReq.Header.Set("X-Octogee-Turn-Token", "v1.header.tok")
	cw := httptest.NewRecorder()
	h.ServeHTTP(cw, conflictReq)
	if cw.Code != http.StatusForbidden || verifiedToken != "" {
		t.Fatalf("expected 403 on conflicting header/body turnToken, got %d verified=%q", cw.Code, verifiedToken)
	}
}
