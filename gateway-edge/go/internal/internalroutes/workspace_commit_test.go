package internalroutes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
