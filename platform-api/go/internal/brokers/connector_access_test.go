package brokers

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"testing"
)

func TestConnectorAccess(t *testing.T) {
	b := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-aa", PodUID: "p1"}
	p := &platformstate.WorkspaceProject{OwnerUID: "u1", Visibility: strPtr("public"), RepoSource: map[string]any{"provider": "github", "owner": "alice", "repo": "demo"}}
	store := &mockBrokerAllStore{
		roots: map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: strPtr("u1"), BuilderSlug: strPtr("alice")}},
		users: map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", Slug: strPtr("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}},
		projs: map[string]*platformstate.WorkspaceProject{"alice/demo": p},
	}
	access := map[string]any{"workspaceSlug": "alice", "projectSlug": "demo", "builderSlug": "alice", "requestingUid": "u1", "canvasPath": "README.md"}
	check := func(kind string, want bool) {
		t.Helper()
		result, allowed := connectorAuthorized(t.Context(), store, b, "u1", "github", kind, access)
		if allowed != want || kind == "project-clone" && want && result.Repo != "demo" {
			t.Fatalf("%s returned %v", kind, allowed)
		}
	}
	for _, kind := range []string{"project-clone", "public-canvas", "project"} {
		check(kind, true)
	}
	access["requestingUid"] = "u2"
	check("project", false)
	p.Visibility = strPtr("private")
	check("public-canvas", false)
	p.RepoSource["workingCopy"] = map[string]any{"ready": true}
	check("project-clone", false)
	check("", false)
	delete(p.RepoSource, "workingCopy")
	b.PodUID = ""
	check("", false)
}
