package internalroutes

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

const productRoutes = `
/agents/:agentId GET
/channels/by-mattermost/:mattermostChannelId GET
/config/:key GET PUT
/connect-flows/:flowId GET PATCH
/control-sessions POST
/control-sessions/:sessionHash DELETE
/control-sessions/by-attachment/:attachmentId DELETE
/conversations/authorize POST
/gateways/:gatewayId GET
/gitea/:org/:repo/collaborators/:username PUT DELETE
/gitea/:org/:repo/webhook PUT DELETE
/mattermost/channels/:channelId/members GET POST
/mattermost/channels/:channelId/members/:mmUserId DELETE
/mattermost/channels/:channelId/posts GET
/mattermost/channels/ensure POST
/mattermost/lookup POST
/mattermost/posts POST
/mattermost/teams/:teamId PATCH
/mattermost/teams/:teamId/members POST
/mattermost/teams/ensure POST
/mattermost/users/:mmUserId/avatar POST
/projects GET
/schedules/:gatewayId/:agentId/:jobId DELETE
/schedules/register POST
/schedules/verify POST
/sizing-profiles/:sizingKey GET
/users/:uid GET
/users/:uid/account PUT PATCH
/users/:uid/activation-lease POST
/users/:uid/agent-identity GET PUT
/users/:uid/byot-sync POST
/users/:uid/connect-flows POST
/users/:uid/connectors GET
/users/:uid/connectors/:connectorId GET PUT DELETE
/users/:uid/connectors/:connectorId/fresh-token POST
/users/:uid/github-repos GET
/users/:uid/model-credentials GET
/users/:uid/runtime-activity POST
/users/:uid/secrets/:secretId GET PUT DELETE
/users/:uid/self-deletion POST
/users/by-agent/:agentId GET
/users/by-agent/:gatewayId/:agentId GET
/users/by-mattermost/:mattermostUserId GET
/users:batchGet POST
/workspaces POST
/workspaces/:slug DELETE GET
/workspaces/:slug/channels GET
/workspaces/:slug/channels/:channelId GET PATCH
/workspaces/:slug/members GET
/workspaces/:slug/members/:uid GET PUT DELETE
/workspaces/:slug/projects GET POST
/workspaces/:slug/projects/:projectSlug GET PATCH DELETE
/workspaces/:slug/projects/:projectSlug/agent/handoff POST
/workspaces/:slug/projects/:projectSlug/agent/sync POST
/workspaces/:slug/projects/:projectSlug/archive POST
/workspaces/:slug/projects/:projectSlug/commits GET
/workspaces/:slug/projects/:projectSlug/files GET PUT
/workspaces/:slug/projects/:projectSlug/git-credential POST
/workspaces/:slug/projects/:projectSlug/github-export POST
/workspaces/:slug/projects/:projectSlug/github-sync POST
/workspaces/:slug/projects/:projectSlug/issues GET POST
/workspaces/:slug/projects/:projectSlug/issues/:issueNumber GET PATCH
/workspaces/:slug/projects/:projectSlug/issues/:issueNumber/comments POST
/workspaces/:slug/projects/:projectSlug/members GET
/workspaces/:slug/projects/:projectSlug/members/:uid GET PUT DELETE
/workspaces/:slug/projects/:projectSlug/repository-access GET
/workspaces/:slug/projects/:projectSlug/restore POST
/workspaces/:slug/projects/:projectSlug/retry-provisioning POST
/workspaces/:slug/projects/provision POST
`

func TestEveryProductRouteIsServed(t *testing.T) {
	mux := newPlatformRoutes(PlatformStateAPIDeps{})
	param := regexp.MustCompile(`/:\w+`)
	for _, line := range strings.Split(strings.TrimSpace(productRoutes), "\n") {
		route := strings.Fields(line)
		for _, method := range route[1:] {
			if _, pattern := mux.Handler(httptest.NewRequest(method, param.ReplaceAllString(route[0], "/sample"), nil)); pattern == "" {
				t.Errorf("%s %s is not served", method, route[0])
			}
		}
	}
}

func productCall(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	ctx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "platform", Actor: "product-api"})
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}
func TestProductWireResponses(t *testing.T) {
	mm := "abc"
	store := &mockPlatformStore{
		users: map[string]*platformstate.PlatformUserRecord{"u1": {UID: "u1", MattermostUserID: &mm}},
		ws:    map[string]*platformstate.WorkspaceRecord{"team": {Slug: "team", OwnerUID: "u1"}},
		projs: map[string]*platformstate.WorkspaceProject{},
	}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
	for _, tc := range []struct {
		method, path, body, contains string
		status                       int
	}{
		{"GET", "/users/u1", "", "{\"uid\":\"u1\"", 200},
		{"GET", "/users/by-mattermost/abc", "", "{\"uid\":\"u1\"", 200},
		{"POST", "/users:batchGet", `{"uids":["u1"]}`, `"users":{"u1":{"uid":"u1"`, 200},
		{"GET", "/users/u1/model-credentials", "", `"connected":false`, 200},
		{"GET", "/users/u1/agent-identity", "", `"mattermostUserId":"agent1"`, 200},
		{"GET", "/workspaces/team?include=members,projects,channels,agentIdentity", "", `"channels":[],"members":[],"projects":[],"agentIdentity":{`, 200},
		{"GET", "/workspaces/team?include=unknown", "", "invalid_include", 400},
		{"GET", "/workspaces/team/projects", "", `"items":[]`, 200},
		{"GET", "/workspaces/team/channels", "", `"items":[]`, 200},
		{"GET", "/workspaces/team/members", "", `"items":[]`, 200},
		{"GET", "/projects?ownerUid=u1", "", `"items":[]`, 200},
		{"POST", "/workspaces/team/projects", `{"projectSlug":"app"}`, `"projectSlug":"app"`, 201},
		{"GET", "/workspaces/team/projects/app/members", "", `"items":[{"workspaceSlug":"team","projectSlug":"app","uid":"u1"`, 200},
		{"GET", "/workspaces/team/projects/app/members/u1", "", `"uid":"u1"`, 200},
		{"GET", "/workspaces/team/projects/app/members/unknown", "", `not_found`, 404},
		{"PUT", "/workspaces/team/projects/app/members/u1", `{"role":"owner"}`, `"uid":"u1"`, 200},
		{"GET", "/channels/by-mattermost/abc", "", `"mattermostChannelId":"abc"`, 200},
	} {
		rec := productCall(h, tc.method, tc.path, tc.body)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.contains) {
			t.Errorf("%s %s returned %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

func TestProductProjectReadsAndChatBridge(t *testing.T) {
	const id = "abcdefghijklmnopqrstuvwxyz"
	const copyID = "0123456789abcdef0123456789abcdef"
	alias := "custom"
	copySource := func(ready bool) map[string]any {
		return map[string]any{"provider": "github", "workingCopy": map[string]any{"id": copyID, "ready": ready}}
	}
	store := &mockPlatformStore{
		projs: map[string]*platformstate.WorkspaceProject{
			"team/app":     {WorkspaceSlug: "team", ProjectSlug: "app", GiteaRepoName: &alias},
			"team/native":  {WorkspaceSlug: "team", ProjectSlug: "native"},
			"team/gh":      {WorkspaceSlug: "team", ProjectSlug: "gh", RepoSource: copySource(true)},
			"team/pending": {WorkspaceSlug: "team", ProjectSlug: "pending", RepoSource: copySource(false)},
		},
		secrets: map[string]*platformstate.UserSecret{"u1:coachMattermost": {Kind: "coach-mattermost", PersonalToken: "test-coach"}},
	}
	var gotPath, gotAuth, gotBody string
	client := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.Method + " " + r.URL.RequestURI()
		gotAuth = r.Header.Get("Authorization")
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
		}
		code, raw := 200, `{"id":"created"}`
		switch {
		case strings.HasSuffix(r.URL.Path, "/commits"):
			raw = `[{"sha":"a","commit":{"tree":{"sha":"tree1"},"author":{"date":"t","name":"name"},"message":"description"}}]`
		case strings.Contains(r.URL.Path, "/archive/"):
			raw = "PKzip"
		case strings.Contains(r.URL.Path, "/collaborators/"):
			code, raw = 204, ""
		case strings.HasSuffix(r.URL.Path, "/members") && r.Method == "POST":
			code, raw = 409, ""
		case strings.HasSuffix(r.URL.Path, "/members"):
			raw = `[{"user_id":"u"}]`
		case strings.HasSuffix(r.URL.Path, "/users/ids"):
			raw = `[{"id":"u"}]`
		case strings.HasSuffix(r.URL.Path, "/posts") && r.Method == "GET":
			raw = `{"order":["p"],"posts":{"p":{"user_id":"u","create_at":1,"delete_at":0,"type":"","message":"private"}}}`
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://git.test/api/v1", HTTPClient: client, Token: func() string { return "test-git" }})
	if err != nil {
		t.Fatal(err)
	}
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "test-admin", HTTPClient: client})
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store, GitHost: git, ChatHost: chat})
	const base = "/workspaces/team/projects/"
	const channel = "/mattermost/channels/" + id
	for _, tc := range []struct {
		method, path, body, upstream, contains string
		code                                   int
	}{
		{"GET", base + "app/commits?sha=feature%2Fx&limit=1", "", "GET /api/v1/repos/team/custom/commits?limit=1&sha=feature%2Fx", `"treeSha":"tree1"`, 200},
		{"GET", base + "native/commits", "", "GET /api/v1/repos/team/native/commits?limit=30", `"authorName":"name"`, 200},
		{"GET", base + "gh/commits?sha=abcd&limit=1", "", "GET /api/v1/repos/team/github_checkpoint_" + copyID + "/commits?limit=1&sha=abcd", `"treeSha":"tree1"`, 200},
		{"GET", base + "gh/archive?ref=abcd&format=zip", "", "GET /api/v1/repos/team/github_checkpoint_" + copyID + "/archive/abcd.zip", "PKzip", 200},
		{"GET", base + "app/archive?ref=feature/x", "", "GET /api/v1/repos/team/custom/archive/feature/x.tar.gz", "PKzip", 200},
		{"GET", base + "pending/archive", "", "", "external_repo_not_supported", 409},
		{"GET", base + "gh/commits?limit=201", "", "", "invalid_limit", 400},
		{"GET", base + "app/archive?ref=../invalid", "", "", "invalid_ref", 400},
		{"PUT", "/gitea/team/custom/collaborators/member", `{"permission":"read"}`, "PUT /api/v1/repos/team/custom/collaborators/member", `"permission":"read"`, 200},
		{"POST", channel + "/members", `{"mmUserId":"` + id + `"}`, "POST /api/v4/channels/" + id + "/members", `"alreadyMember":true`, 200},
		{"GET", channel + "/members?page=3&perPage=20", "", "GET /api/v4/channels/" + id + "/members?page=3&per_page=20", `"items":[{"user_id":"u"}]`, 200},
		{"POST", "/mattermost/lookup", `{"kind":"users-by-ids","userIds":["` + id + `"]}`, "POST /api/v4/users/ids", `"users":[{"id":"u"}]`, 200},
		{"POST", "/mattermost/lookup", `{"kind":"users-by-ids","userIds":["bad"]}`, "", "invalid_lookup", 400},
		{"GET", channel + "/posts", "", "GET /api/v4/channels/" + id + "/posts?per_page=100", `"id":"p"`, 200},
		{"POST", "/mattermost/posts", `{"channelId":"` + id + `","message":"hi","as":"coach","uid":"u1"}`, "POST /api/v4/posts", `"id":"created"`, 201},
	} {
		gotPath, gotBody, gotAuth = "", "", ""
		rec := productCall(h, tc.method, tc.path, tc.body)
		if rec.Code != tc.code || gotPath != tc.upstream || !strings.Contains(rec.Body.String(), tc.contains) || strings.Contains(rec.Body.String(), "private") {
			t.Errorf("%s %s via %q returned %d %s", tc.method, tc.path, gotPath, rec.Code, rec.Body)
		}
		if gotPath == "POST /api/v4/posts" && gotAuth != "Bearer test-coach" {
			t.Error("wrong sender")
		}
		if gotPath == "POST /api/v4/channels/"+id+"/members" {
			var member map[string]string
			if json.Unmarshal([]byte(gotBody), &member) != nil || member["user_id"] != id {
				t.Errorf("member body %s", gotBody)
			}
		}
	}
}
