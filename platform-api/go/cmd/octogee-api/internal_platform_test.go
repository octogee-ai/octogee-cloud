package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

func TestPostgresInternalPlatformCreatesAndRetriesProjects(t *testing.T) {
	db := newTransferStore(t)
	h := newInternalPlatformHandler(
		internalroutes.PlatformStateAPIDeps{Store: &internalroutes.FullPlatformStateAdapter{Store: db}},
		projects.ProjectsDeps{Store: &projects.PlatformStateProjectsStore{Store: db}})
	for _, tc := range []struct {
		path, body string
		status     int
		contains   string
	}{
		{"/demo/retry-provisioning", `{"actorUid":"` + transferUID + `"}`, 502, "workspace chat is not ready"},
		{"/demo/retry-provisioning", `{"actorUid":"someone-else"}`, 403, "Only the project owner"},
		{"/provision", `{"actorUid":"` + transferUID + `"}`, 400, ""},
	} {
		req := httptest.NewRequest("POST", "/workspaces/"+transferSlug+"/projects"+tc.path, strings.NewReader(tc.body))
		req = req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "platform", Actor: "product-api"}))
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != tc.status || !strings.Contains(out.Body.String(), tc.contains) {
			t.Errorf("%s returned %d %s; want %d %s", tc.path, out.Code, out.Body, tc.status, tc.contains)
		}
	}
}
