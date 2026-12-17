package projects

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func TestPostgresProjectMembership(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "members-test")
	must(err)
	defer pool.Close()
	schema := fmt.Sprintf("members_test_%d", time.Now().UnixNano())
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); must(err) }()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Admit(ctx, "guest", platformstate.AdmitUserInput{Slug: "bob", Persona: map[string]any{"name": "Bob"}, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	must(db.Users.Patch(ctx, "guest", map[string]any{"mattermostUserId": "mm-bob"}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "owner", "ownerActive": true, "mattermostTeamId": "team", "giteaOrgName": "alice"}))
	pid := "demo"
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": pid, "ownerUid": "owner", "ownerActive": true, "giteaRepoName": pid, "visibility": "private", "provisioningState": "active"}))
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "room"}))
	team, chat, git, fail := false, false, false, true
	archived, deleted := 0, 0
	grant := "write"
	response := func(status int, data string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{}}
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v4/users/mm-bob":
			return response(200, fmt.Sprintf(`{"id":"mm-bob","delete_at":%d}`, deleted)), nil
		case "GET /api/v4/channels/room":
			return response(200, fmt.Sprintf(`{"id":"room","name":"alice-proj-demo-general","team_id":"team","type":"P","delete_at":%d}`, archived)), nil
		case "GET /api/v4/teams/team/members/mm-bob":
			if !team {
				return response(404, "{}"), nil
			}
			return response(200, `{"team_id":"team","user_id":"mm-bob","roles":"team_user","delete_at":0}`), nil
		case "GET /api/v4/channels/room/members/mm-bob":
			if !chat {
				return response(404, "{}"), nil
			}
		case "GET /api/v4/users/mm-bob/teams/team/channels":
			if r.URL.Query().Get("include_deleted") != "true" {
				t.Fatal("incomplete team read")
			}
			return response(200, `[{"id":"public","type":"O","delete_at":0,"team_id":"team"}]`), nil
		case "POST /api/v4/teams/team/members":
			team = true
		case "POST /api/v4/channels/room/members":
			if !team {
				t.Fatal("missing team grant")
			}
			chat = true
		case "DELETE /api/v4/channels/room/members/mm-bob":
			chat = false
		case "DELETE /api/v4/teams/team/members/mm-bob":
			if chat {
				t.Fatal("channel not removed first")
			}
			team = false
		case "GET /api/v1/repos/alice/demo":
			return response(200, `{"id":8,"full_name":"alice/demo"}`), nil
		case "GET /api/v1/repos/alice/demo/collaborators/ws-bob":
			if !git {
				return response(404, "{}"), nil
			}
			return response(204, ""), nil
		case "GET /api/v1/repos/alice/demo/collaborators/ws-bob/permission":
			if !git || grant == "" {
				return response(404, "{}"), nil
			}
			return response(200, fmt.Sprintf(`{"permission":%q}`, grant)), nil
		case "PUT /api/v1/repos/alice/demo/collaborators/ws-bob":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"permission":"write"`) {
				t.Fatal("expected write grant")
			}
			if fail {
				return response(502, "{}"), nil
			}
			git = true
		case "DELETE /api/v1/repos/alice/demo/collaborators/ws-bob":
			git = false
		default:
			t.Fatalf("unexpected host request %s %s", r.Method, r.URL.Path)
		}
		return response(200, "{}"), nil
	})}
	gitHost, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://git.test/api/v1", HTTPClient: client, Token: func() string { return "fixture" }})
	must(err)
	store := &PlatformStateProjectsStore{Store: db, GitHost: gitHost, ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "fixture", HTTPClient: client})}
	mux := http.NewServeMux()
	verify := testVerifier(map[string]middleware.AuthUser{"owner": {UID: "owner"}, "guest": {UID: "guest"}})
	publicroutes.MountClusterRoutes(mux, publicroutes.ClusterMountConfig{ProjectsHandler: NewProjectsHandler(ProjectsDeps{Store: store, VerifyToken: verify})})
	mux.Handle("/api/project-home", publicroutes.WorkspaceSessions{DB: db, VerifyToken: verify}.Handler())
	call := func(user, method, path string, status int, match string) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/projects/alice/demo/"+path, strings.NewReader(`{"slug":"bob"}`))
		r.Header.Set("Authorization", "Bearer "+user)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || !strings.Contains(w.Body.String(), match) {
			t.Fatalf("%s %s as %s got %d %s", method, path, user, w.Code, w.Body.String())
		}
	}
	check := func(member, grants int, wantTeam, wantChat, wantGit bool) {
		t.Helper()
		var m, g int
		must(pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM "+schema+".workspace_project_members),(SELECT count(*) FROM "+schema+".project_membership_grants)").Scan(&m, &g))
		if m != member || g != grants || team != wantTeam || chat != wantChat || git != wantGit {
			t.Fatalf("members=%d grants=%d team=%t chat=%t git=%t", m, g, team, chat, git)
		}
		r := httptest.NewRequest("GET", "/api/project-home", nil)
		r.Header.Set("Authorization", "Bearer guest")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if os.Getenv("PROJECT_HOME_ENABLED") == "true" {
			if w.Code != 200 || strings.Contains(w.Body.String(), `"projectSlug":"demo"`) != (member == 1) {
				t.Fatalf("unexpected home %d %s", w.Code, w.Body)
			}
			if member == 1 {
				for _, want := range []string{`"role":"member"`, `"readiness":"ready"`, `"canAddMember":false`, `"gateway":null`} {
					if !strings.Contains(w.Body.String(), want) {
						t.Fatalf("missing %s from %s", want, w.Body)
					}
				}
			}
		}
		p, err := db.Workspaces.GetProject(ctx, "alice", pid)
		must(err)
		if member > 0 && p.MemberCount == nil {
			t.Fatal("missing member count")
		}
		if p.MemberCount != nil && *p.MemberCount != member+1 {
			t.Fatalf("wrong count %d", *p.MemberCount)
		}
	}
	call("unknown", "POST", "members", 401, "")
	call("guest", "POST", "members", 403, "owner")
	call("guest", "POST", "join", 403, "private")
	call("owner", "POST", "leave", 400, "own")
	call("owner", "DELETE", "members/owner", 400, "owner")
	deleted = 1
	call("owner", "POST", "members", 422, "active chat")
	deleted = 0
	archived = 1
	call("owner", "POST", "members", 409, "not ready")
	archived = 0
	check(0, 0, false, false, false)
	call("owner", "POST", "members", 500, "Retry")
	check(0, 1, true, true, false)
	call("owner", "DELETE", "members/guest", 200, "success")
	check(0, 0, false, false, false)
	call("owner", "POST", "members", 500, "Retry")
	fail = false
	call("owner", "POST", "members", 200, "success")
	call("owner", "POST", "members", 200, "alreadyMember")
	check(1, 1, true, true, true)
	call("guest", "DELETE", "members/guest", 403, "owner")
	grant = ""
	call("owner", "DELETE", "members/guest", 500, "remove guest")
	check(1, 1, true, true, true)
	grant = "write"
	call("owner", "DELETE", "members/guest", 200, "success")
	call("owner", "DELETE", "members/guest", 200, "notAMember")
	check(0, 0, false, false, false)
	team, chat, git = true, true, true
	call("owner", "POST", "members", 200, "success")
	call("owner", "DELETE", "members/guest", 200, "success")
	check(0, 0, true, true, true)
	chat, git = false, false
	p, err := db.Workspaces.GetProject(ctx, "alice", pid)
	must(err)
	must(db.Workspaces.PatchProject(ctx, "alice", pid, map[string]any{"visibility": "public"}, p.Revision))
	team = true
	call("guest", "POST", "join", 200, "success")
	check(1, 1, true, true, true)
	grant = "admin"
	call("guest", "POST", "leave", 200, "success")
	check(0, 0, true, false, true)
	t.Setenv("PROJECT_HOME_ENABLED", "false")
	call("owner", "POST", "members", 404, "")
	call("guest", "POST", "join", 200, "success")
	check(1, 0, true, true, true)
	call("guest", "POST", "leave", 200, "success")
	check(0, 0, true, false, false)
}
