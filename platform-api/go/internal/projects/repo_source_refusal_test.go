package projects

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func TestRepoSourceRefusalNamesItsCause(t *testing.T) {
	store := newFakeProjectsStore()
	alice, bob, teamID, mmUID, owner := "alice", "bob", "team1234567890123456789012", "mmuser12345678901234567890", "u1"
	store.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &alice, MattermostUserID: &mmUID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-alice"}}
	store.users["u2"] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &bob, MattermostUserID: &mmUID}
	dedicated := &platformstate.GatewayRoot{GatewayID: "gw-alice", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &alice}
	store.gateways["gw-alice"] = dedicated
	store.workspaces[alice] = &platformstate.WorkspaceRecord{Slug: alice, OwnerUID: "u1", MattermostTeamID: &teamID}
	store.tokens["u1:github"] = "ghp_test"

	handler := func(flags ...publicroutes.FeatureFlagKey) http.Handler {
		return NewProjectsHandler(ProjectsDeps{
			Store:           store,
			DeliveryIntents: NewMemoryDeliveryIntentsStore(),
			FeaturePolicy:   publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider(flags), time.Second, nil),
			VerifyToken: testVerifier(map[string]middleware.AuthUser{
				"owner": {UID: "u1", WorkspaceSlug: "alice"}, "other": {UID: "u2", WorkspaceSlug: "bob"},
			}),
		})
	}
	on, off := handler("release-project-repo-source"), handler()
	call := func(h http.Handler, token, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if status, body := call(on, "owner", http.MethodPost, "/", `{"name":"Demo App","slug":"demo"}`); status != http.StatusOK {
		t.Fatalf("project create: %d %v", status, body)
	}

	const connect = `{"repoSource":"https://github.com/octo/app"}`
	const create = `{"name":"From GitHub","slug":"fromgithub","repoSource":{"provider":"github","owner":"octo","repo":"app"}}`
	const refused = "GitHub-backed projects are not enabled for this account"
	expect := func(name string, status int, body map[string]any, reason, message string) {
		t.Helper()
		if status != http.StatusForbidden || body["reason"] != reason || body["error"] != message {
			t.Fatalf("%s: got %d %v, expected 403 with reason %s", name, status, body, reason)
		}
	}

	status, body := call(on, "other", http.MethodPatch, "/alice/demo/repo-source", connect)
	expect("someone who does not own the project", status, body, "project_owner_required", "Only the project owner can change the connected repo")

	status, body = call(off, "owner", http.MethodPatch, "/alice/demo/repo-source", connect)
	expect("the owner while the feature is off, connecting", status, body, "repo_source_not_enabled", refused)
	status, body = call(off, "owner", http.MethodPost, "/", create)
	expect("the owner while the feature is off, creating", status, body, "repo_source_not_enabled", refused)

	for name, change := range map[string]func(){
		"no gateway assigned":             func() { store.users["u1"].Gateway = nil },
		"a gateway shared with others":    func() { dedicated.GatewayClass = "shared" },
		"a gateway for another workspace": func() { dedicated.BuilderSlug = &bob },
	} {
		store.users["u1"].Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "gw-alice"}
		dedicated.GatewayClass, dedicated.BuilderSlug = "isolated", &alice
		change()
		status, body = call(on, "owner", http.MethodPatch, "/alice/demo/repo-source", connect)
		expect("the owner with "+name+", connecting", status, body, "dedicated_gateway_required", refused)
		status, body = call(off, "owner", http.MethodPost, "/", create)
		expect("the owner with "+name+" and the feature off, creating", status, body, "dedicated_gateway_required", refused)
	}
	if store.projects["alice:fromgithub"] != nil || store.projects["alice:demo"].RepoSource != nil {
		t.Fatal("a refused request changed a project")
	}
}
