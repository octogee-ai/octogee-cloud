package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// adminCall sends one request under /api/admin to a server built from deps. The caller is the internal
// service when deps has its key, and otherwise a platform operator. Headers are name and value pairs.
func adminCall(t *testing.T, deps ServerDeps, method, path, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if deps.InternalServiceKey != "" {
		req.Header.Set("X-Internal-Service-Key", deps.InternalServiceKey)
	} else {
		deps.Identity = IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}}
		req.Header.Set("Authorization", "Bearer operator")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	server := NewServer(deps)
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	return w.Code, out
}
