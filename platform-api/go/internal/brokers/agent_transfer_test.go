package brokers

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestAgentTransferRoutes(t *testing.T) {
	store := &mockBrokerAllStore{
		users:      map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", Slug: strPtr("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}}},
		ws:         map[string]*platformstate.WorkspaceRecord{"alice": {OwnerUID: "u1"}},
		imports:    map[string]*platformstate.AgentImportRecord{},
		importPtrs: map[string]*platformstate.AgentImportPointer{},
	}
	h := NewAgentImportBrokerHandler(AgentImportDeps{Store: store, Blobs: &mockBlobMem{data: map[string][]byte{}}})
	ctx := middleware.WithAuthUser(middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"}), middleware.AuthUser{UID: "u1", WorkspaceSlug: "alice"})
	for _, tc := range []struct {
		method, path, body string
		code               int
		contains           string
	}{
		{"GET", "/exports/agents", "", 404, "feature_unavailable"},
		{"POST", "/exports/authorize", "{}", 404, "feature_unavailable"},
		{"GET", "/exports/records/latest", "", 404, "feature_unavailable"},
		{"POST", "/records/imp/abandon", "{}", 400, "invalid_import_record"},
		{"PUT", "/records/imp", `{"uid":"u1","slug":"alice","id":"imp"}`, 400, "invalid_import_record"},
		{"GET", "/records/export-abc", "", 404, "not_found"},
		{"DELETE", "/staging/export-abc", "", 404, "not_found"},
		{"PUT", "/identity", `{"name":"partial"}`, 400, "invalid_identity"},
		{"PATCH", "/identity", `{"notAnIdentityField":1}`, 400, "invalid_identity"},
		{"GET", "/identity", "", 503, "identity"},
		{"PATCH", "/identity", `{"name":"new"}`, 503, "identity"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.contains) {
			t.Errorf("%s %s: got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}
