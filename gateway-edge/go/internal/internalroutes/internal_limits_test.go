package internalroutes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInternalRoutesLimitEachCallerSocketSeparately(t *testing.T) {
	getenv := func(string) string { return "" }
	refuse := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		})
	}
	cases := []struct {
		name    string
		limit   int
		path    string
		handler http.Handler
	}{
		{"project persistence", 600, "/idle", NewProjectPersistenceHandler(NewPersistenceService(ProjectPersistenceDeps{Getenv: getenv, AuthMW: refuse}))},
		{"owner automations", 1200, "/", NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{Getenv: getenv})},
		{"model credential sync", 1200, "/byot-sync", NewByotSyncHandler(ByotSyncDeps{Getenv: getenv})},
		{"connector approvals", 1200, "/", NewInternalConnectorApprovalsHandler(ConnectorApprovalsDeps{Getenv: getenv}, func(*http.Request) string { return "gw-1" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := func(remoteAddr string) int {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`))
				req.RemoteAddr = remoteAddr
				req.Header.Set("X-Forwarded-For", "203.0.113.9")
				rec := httptest.NewRecorder()
				tc.handler.ServeHTTP(rec, req)
				return rec.Code
			}
			for i := range tc.limit {
				if code := call("10.0.0.1:40000"); code == http.StatusTooManyRequests {
					t.Fatalf("request %d from the first caller was limited", i+1)
				}
			}
			if code := call("10.0.0.1:40001"); code != http.StatusTooManyRequests {
				t.Fatalf("request %d from the first caller = %d, want 429", tc.limit+1, code)
			}
			if code := call("10.0.0.2:40000"); code == http.StatusTooManyRequests {
				t.Fatal("first request from a second caller was limited")
			}
		})
	}
}
