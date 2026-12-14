package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type workspaceFixture struct{ *mockBrokerAllStore }

func (*workspaceFixture) ListProjectMembers(_ context.Context, slug, project, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	if slug == "alice" && uid == "member" {
		return []platformstate.WorkspaceProjectMember{{WorkspaceSlug: slug, ProjectSlug: project, UID: uid}}, nil
	}
	return nil, nil
}

func workspaceBrokerFixture() (*workspaceFixture, http.Handler) {
	id, bad := int64(71), int64(1<<53)
	gh := func(ready bool) map[string]any {
		return map[string]any{"provider": "github", "owner": "org", "repo": "demo", "workingCopy": map[string]any{"id": strings.Repeat("a", 32), "repositoryId": float64(100), "ready": ready, "baseCommit": strings.Repeat("f", 40), "baseBranch": "main"}}
	}
	store := &workspaceFixture{&mockBrokerAllStore{
		users:   map[string]*platformstate.PlatformUserRecord{"owner": {UID: "owner", Slug: strPtr("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}, "member": {UID: "member"}, "other": {UID: "other"}},
		ws:      map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "owner"}},
		secrets: map[string]*platformstate.UserSecret{"owner:coachMattermost": {PersonalToken: "fixture-coach"}, "owner:projectAgentMattermost-demo": {PersonalToken: "fixture-agent"}, "owner:projectAgentMattermost-blank": {PersonalToken: "fixture-agent"}},
		projs: map[string]*platformstate.WorkspaceProject{
			"alice/demo":       {OwnerUID: "owner", GiteaRepoID: &id, Agent: map[string]any{}},
			"alice/checkpoint": {OwnerUID: "owner", RepoSource: gh(true)},
			"alice/github":     {OwnerUID: "owner", RepoSource: gh(false)},
			"alice/blank":      {OwnerUID: "owner"},
			"alice/invalid":    {OwnerUID: "owner", GiteaRepoID: &bad},
			"alice/archive":    {OwnerUID: "owner", CommercialLifecycleStatus: strPtr("archived")},
		},
	}}
	for _, project := range store.projs {
		active := true
		project.OwnerActive = &active
		project.ProvisioningState = strPtr("active")
	}
	deps := AuthBrokersDeps{Store: store, ResolveFileTarget: NewWorkspaceFileResolver(store), Now: func() time.Time { return time.UnixMilli(1700000000000) }}
	mux := http.NewServeMux()
	mux.Handle("/internal/workspace-commit/", http.StripPrefix("/internal/workspace-commit", NewWorkspaceCommitProofBrokerHandler(deps)))
	mux.Handle("/internal/workspace-git/", http.StripPrefix("/internal/workspace-git", NewWorkspaceGitAuthorizationBrokerHandler(deps)))
	return store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := middleware.WithBoundTenant(r.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1"})
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if uid != "" {
			slug := "other"
			if uid == "owner" {
				slug = "alice"
			}
			ctx = middleware.WithAuthUser(ctx, middleware.AuthUser{UID: uid, WorkspaceSlug: slug})
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func TestWorkspaceGitLanes(t *testing.T) {
	store, h := workspaceBrokerFixture()
	for _, tc := range []struct {
		uid, project, access string
		resolve              bool
		status               int
		kind, reason         string
	}{
		{"owner", "", "read", false, 200, "workspace", ""},
		{"member", "", "read", false, 403, "", ""},
		{"member", "demo", "write", true, 200, "repository", ""},
		{"other", "demo", "read", false, 403, "", ""},
		{"owner", "blank", "write", true, 200, "unrecorded-project", ""},
		{"owner", "checkpoint", "write", true, 200, "project-checkpoint", ""},
		{"member", "checkpoint", "read", false, 403, "", ""},
		{"member", "github", "read", false, 200, "github-checkout", ""},
		{"owner", "github", "write", true, 409, "", "github_pull_request_required"},
		{"owner", "archive", "write", false, 409, "", "project_archived"},
		{"owner", "archive", "read", false, 200, "unrecorded-project", ""},
		{"owner", "missing", "read", false, 404, "", ""},
		{"owner", "invalid", "read", false, 503, "", ""},
	} {
		var project any
		if tc.project != "" {
			project = tc.project
		}
		data, _ := json.Marshal(map[string]any{"gatewayId": "gw1", "slug": "alice", "projectSlug": project, "access": tc.access, "resolveGithubToken": tc.resolve})
		req := httptest.NewRequest("POST", "/internal/workspace-git/authorize", strings.NewReader(string(data)))
		req.Header.Set("Authorization", "Bearer "+tc.uid)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var reply struct {
			Reason     string
			Repository struct {
				Kind string
				ID   int64
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != tc.status || reply.Reason != tc.reason || reply.Repository.Kind != tc.kind || (tc.kind == "repository" && reply.Repository.ID != 71) {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body.String())
		}
	}
	project := store.projs["alice/checkpoint"]
	for _, field := range []string{"repositoryId", "id", "baseBranch", "baseCommit", "ready"} {
		wc := project.RepoSource["workingCopy"].(map[string]any)
		old := wc[field]
		delete(wc, field)
		if checkoutRepository(project)["kind"] != "github-checkout" {
			t.Errorf("incomplete checkpoint without %s", field)
		}
		wc[field] = old
	}
}

func TestWorkspaceCommitProjects(t *testing.T) {
	store, h := workspaceBrokerFixture()
	for _, tc := range []struct {
		agent, project, fixture string
		status                  int
		kind                    string
	}{
		{"octogee-alice-coach", "demo", "fixture-coach", 200, "repository"},
		{"octogee-alice-coach", "checkpoint", "fixture-coach", 200, "project-checkpoint"},
		{"octogee-alice-coach", "github", "fixture-coach", 200, "github-checkout"},
		{"octogee-alice-coach", "blank", "fixture-coach", 200, "unrecorded-project"},
		{"octogee-alice-proj-demo-coach", "demo", "fixture-agent", 200, "repository"},
		{"octogee-alice-proj-demo-coach", "blank", "fixture-agent", 403, ""},
		{"octogee-alice-proj-blank-coach", "blank", "fixture-agent", 403, ""},
		{"octogee-alice-coach", "missing", "fixture-coach", 404, ""},
		{"octogee-alice-coach", "invalid", "fixture-coach", 503, ""},
	} {
		target := map[string]any{"agentId": tc.agent, "slug": "alice", "project": tc.project}
		raw, _ := json.Marshal(target)
		const ts = "1700000000000"
		sig := ComputeProofSignature("octogee-workspace-commit-v1", tc.fixture, ts, WorkspaceCommitProofPath, string(raw))
		data, _ := json.Marshal(map[string]any{"target": target, "gatewayId": "gw1", "proof": map[string]string{"timestamp": ts, "signature": sig, "body": string(raw)}})
		req := httptest.NewRequest("POST", "/internal/workspace-commit/verify-proof", strings.NewReader(string(data)))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var reply struct {
			Repository struct {
				Kind string
				ID   int64
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != tc.status || reply.Repository.Kind != tc.kind || (tc.kind == "repository" && reply.Repository.ID != 71) {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body.String())
		}
		if tc.kind == "repository" && tc.agent == "octogee-alice-coach" {
			secret := store.secrets["owner:coachMattermost"]
			secret.Kind = "connector"
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", req.URL.Path, strings.NewReader(string(data))))
			if w.Code != 403 {
				t.Errorf("connector proof got %d", w.Code)
			}
			secret.Kind = ""
		}
	}
}
