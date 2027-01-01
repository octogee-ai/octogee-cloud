package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// adminCall sends one request to a server of its own. See adminServer.
func adminCall(t *testing.T, deps ServerDeps, method, path, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	return adminServer(t, deps)(method, path, body, headers...)
}

// adminServer is adminRecorder for the routes that exist, which answer every request with JSON.
func adminServer(t *testing.T, deps ServerDeps) func(method, path, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	send := adminRecorder(t, deps)
	return func(method, path, body string, headers ...string) (int, map[string]any) {
		t.Helper()
		w := send(method, path, body, headers...)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %d %q is not JSON", method, path, w.Code, w.Body.String())
		}
		return w.Code, out
	}
}

// adminRecorder builds one server from deps and returns a function that sends it requests under /api/admin.
// The caller is the internal service when deps has its key, and otherwise a platform operator. Headers are
// name and value pairs.
func adminRecorder(t *testing.T, deps ServerDeps) func(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	caller := [2]string{"X-Internal-Service-Key", deps.InternalServiceKey}
	if deps.InternalServiceKey == "" {
		deps.Identity = IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}}
		caller = [2]string{"Authorization", "Bearer operator"}
	}
	server := NewServer(deps)
	t.Cleanup(func() { server.Shutdown(context.Background()) })
	return func(method, path, body string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(caller[0], caller[1])
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}
}
