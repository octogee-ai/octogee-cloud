package projects

import (
	"bytes"
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type teamHost struct {
	mu                  sync.Mutex
	team, chat, git     bool
	roles, teamChannels string
	teamDelete          string
	teamDeletes         int
	writes              []string
	during              func(request string)
}

type teamMembershipFixture struct {
	db     *platformstate.Store
	schema string
	host   *teamHost
	mux    *http.ServeMux
	log    *bytes.Buffer
}

const maxParallelFixtures = 8

func TestMain(m *testing.M) {
	flag.Parse()
	parallel := flag.Lookup("test.parallel").Value
	if n, err := strconv.Atoi(parallel.String()); err == nil && n > maxParallelFixtures {
		if err := parallel.Set(strconv.Itoa(maxParallelFixtures)); err != nil {
			panic(err)
		}
	}
	// Parallel tests cannot set the environment themselves.
	if err := os.Setenv("PROJECT_HOME_ENABLED", "true"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// newTeamMembershipFixture gives the test a schema of its own and marks the test parallel.
func newTeamMembershipFixture(t *testing.T) *teamMembershipFixture {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	t.Parallel()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	// The server allows 100 connections for every package that uses it.
	settings.PoolMax = 5
	pool, err := platformstate.NewPool(ctx, settings, "team-membership-test")
	must(err)
	t.Cleanup(pool.Close)
	schema := "team_membership_test_" + strings.ToLower(rand.Text())
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Admit(ctx, "guest", platformstate.AdmitUserInput{Slug: "bob", Persona: map[string]any{"name": "Bob"}, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	must(db.Users.Patch(ctx, "guest", map[string]any{"mattermostUserId": "mm-bob"}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "owner", "ownerActive": true, "mattermostTeamId": "team", "giteaOrgName": "alice"}))
	_, err = pool.Exec(ctx, "UPDATE "+schema+".workspaces SET channel_host_team_id='team' WHERE slug='alice'")
	must(err)
	pid := "demo"
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": pid, "ownerUid": "owner", "ownerActive": true, "giteaRepoName": pid, "visibility": "private", "provisioningState": "active"}))
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "room"}))

	h := &teamHost{roles: "team_user", teamChannels: `[]`}
	response := func(status int, data string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{}}
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		request := r.Method + " " + r.URL.Path
		h.mu.Lock()
		during := h.during
		h.mu.Unlock()
		if during != nil {
			during(request)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.Method != "GET" {
			h.writes = append(h.writes, request)
		}
		switch request {
		case "GET /api/v4/users/mm-bob":
			return response(200, `{"id":"mm-bob","delete_at":0}`), nil
		case "GET /api/v4/channels/room":
			return response(200, `{"id":"room","name":"alice-proj-demo-general","team_id":"team","type":"P","delete_at":0}`), nil
		case "GET /api/v4/teams/team/members/mm-bob":
			if !h.team {
				return response(404, "{}"), nil
			}
			return response(200, fmt.Sprintf(`{"team_id":"team","user_id":"mm-bob","roles":%q,"delete_at":0}`, h.roles)), nil
		case "GET /api/v4/channels/room/members/mm-bob":
			if !h.chat {
				return response(404, "{}"), nil
			}
		case "GET /api/v4/users/mm-bob/teams/team/channels":
			return response(200, h.teamChannels), nil
		case "POST /api/v4/teams/team/members":
			h.team = true
		case "POST /api/v4/channels/room/members":
			h.chat = true
		case "DELETE /api/v4/channels/room/members/mm-bob":
			h.chat = false
		case "DELETE /api/v4/teams/team/members/mm-bob":
			h.teamDeletes++
			switch h.teamDelete {
			case "rejected":
				h.teamDelete = ""
				return response(503, "{}"), nil
			case "applied":
				h.teamDelete = ""
				h.team = false
				return response(503, "{}"), nil
			}
			h.team = false
		case "GET /api/v1/repos/alice/demo":
			return response(200, `{"id":8,"full_name":"alice/demo"}`), nil
		case "GET /api/v1/repos/alice/demo/collaborators/ws-bob":
			if !h.git {
				return response(404, "{}"), nil
			}
			return response(204, ""), nil
		case "GET /api/v1/repos/alice/demo/collaborators/ws-bob/permission":
			if !h.git {
				return response(404, "{}"), nil
			}
			return response(200, `{"permission":"write"}`), nil
		case "PUT /api/v1/repos/alice/demo/collaborators/ws-bob":
			h.git = true
		case "DELETE /api/v1/repos/alice/demo/collaborators/ws-bob":
			h.git = false
		default:
			t.Errorf("unexpected host request %s %s", r.Method, r.URL.Path)
			return response(502, "{}"), nil
		}
		return response(200, "{}"), nil
	})}
	gitHost, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://git.test/api/v1", HTTPClient: client, Token: func() string { return "fixture" }})
	must(err)
	store := &PlatformStateProjectsStore{Store: db, GitHost: gitHost, ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "fixture", HTTPClient: client})}
	mux, log := http.NewServeMux(), &bytes.Buffer{}
	verify := testVerifier(map[string]middleware.AuthUser{"owner": {UID: "owner"}, "guest": {UID: "guest"}})
	publicroutes.MountClusterRoutes(mux, publicroutes.ClusterMountConfig{ProjectsHandler: NewProjectsHandler(ProjectsDeps{Store: store, VerifyToken: verify, Logger: servicelogger.New("test", servicelogger.WithWriter(log))})})
	return &teamMembershipFixture{db: db, schema: schema, host: h, mux: mux, log: log}
}

func (f *teamMembershipFixture) call(t *testing.T, user, method, path string) int {
	t.Helper()
	return f.callWith(t, user, method, path, `{"slug":"bob"}`)
}

func (f *teamMembershipFixture) callWith(t *testing.T, user, method, path, body string) int {
	t.Helper()
	return f.send(user, method, path, body).Code
}

func (f *teamMembershipFixture) send(user, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/projects/alice/demo/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+user)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f *teamMembershipFixture) rows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.db.Pool().QueryRow(context.Background(), "SELECT count(*) FROM "+f.schema+"."+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPostgresProjectTeamMembershipFollowsIndependentAccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		before   func(*testing.T, *teamMembershipFixture)
		keepTeam bool
	}{
		{"a public channel reached through the team", func(_ *testing.T, f *teamMembershipFixture) {
			f.host.teamChannels = `[{"id":"public","type":"O","delete_at":0,"team_id":"team"}]`
		}, false},
		{"a private channel the teammate created", func(_ *testing.T, f *teamMembershipFixture) {
			f.host.teamChannels = `[{"id":"own","type":"P","delete_at":0,"team_id":"team","creator_id":"mm-bob"}]`
		}, false},
		{"an invited private channel", func(_ *testing.T, f *teamMembershipFixture) {
			f.host.teamChannels = `[{"id":"invited","type":"P","delete_at":0,"team_id":"team","creator_id":"someone-else"}]`
		}, true},
		{"a team admin role", func(_ *testing.T, f *teamMembershipFixture) { f.host.roles = "team_admin team_user" }, true},
		{"a workspace membership", func(t *testing.T, f *teamMembershipFixture) {
			if err := f.db.Workspaces.PutMember(context.Background(), map[string]any{"workspaceSlug": "alice", "uid": "guest", "role": "member", "canonicalState": "active"}); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"an untracked membership in another project", func(t *testing.T, f *teamMembershipFixture) {
			ctx := context.Background()
			if err := f.db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "tide", "ownerUid": "owner", "ownerActive": true, "giteaRepoName": "tide", "visibility": "private", "provisioningState": "active"}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "tide", "uid": "guest", "role": "member", "joinedAt": 500}); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamMembershipFixture(t)
			if got := f.call(t, "owner", "POST", "members"); got != 200 || f.rows(t, "project_membership_teams") != 1 {
				t.Fatalf("add returned %d", got)
			}
			tc.before(t, f)
			if got := f.call(t, "owner", "DELETE", "members/guest"); got != 200 {
				t.Fatalf("remove returned %d", got)
			}
			if f.host.team != tc.keepTeam || f.host.chat || f.host.git || f.rows(t, "project_membership_grants") != 0 || f.rows(t, "project_membership_teams") != 0 {
				t.Fatalf("team=%t chat=%t git=%t grants=%d teams=%d", f.host.team, f.host.chat, f.host.git, f.rows(t, "project_membership_grants"), f.rows(t, "project_membership_teams"))
			}
			if tc.keepTeam && f.host.teamDeletes != 0 {
				t.Fatalf("deleted an independently held team membership")
			}
		})
	}
	for _, outcome := range []string{"rejected", "applied"} {
		t.Run("retains the grant for retry when the final team deletion was "+outcome+" without confirmation", func(t *testing.T) {
			f := newTeamMembershipFixture(t)
			if got := f.call(t, "owner", "POST", "members"); got != 200 {
				t.Fatalf("add returned %d", got)
			}
			f.host.teamDelete = outcome
			if got := f.call(t, "owner", "DELETE", "members/guest"); got != 500 {
				t.Fatalf("unconfirmed team deletion returned %d", got)
			}
			if f.host.team != (outcome == "rejected") || f.host.chat || f.host.git || f.rows(t, "workspace_project_members") != 1 || f.rows(t, "project_membership_grants") != 1 || f.rows(t, "project_membership_teams") != 1 {
				t.Fatalf("team=%t chat=%t git=%t members=%d grants=%d teams=%d", f.host.team, f.host.chat, f.host.git, f.rows(t, "workspace_project_members"), f.rows(t, "project_membership_grants"), f.rows(t, "project_membership_teams"))
			}
			if got := f.call(t, "owner", "DELETE", "members/guest"); got != 200 || f.host.team || f.rows(t, "project_membership_grants") != 0 || f.rows(t, "workspace_project_members") != 0 {
				t.Fatalf("retry returned %d team=%t", got, f.host.team)
			}
		})
	}
	t.Run("refuses additions while the project is pending deletion", func(t *testing.T) {
		f := newTeamMembershipFixture(t)
		ctx := context.Background()
		p, err := f.db.Workspaces.GetProject(ctx, "alice", "demo")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.Workspaces.PatchProject(ctx, "alice", "demo", map[string]any{"pendingDeletion": true}, p.Revision); err != nil {
			t.Fatal(err)
		}
		if got := f.call(t, "owner", "POST", "members"); got != 409 {
			t.Fatalf("addition to a deleting project returned %d", got)
		}
		if f.host.team || f.host.chat || f.host.git || f.rows(t, "project_membership_grants") != 0 || f.rows(t, "workspace_project_members") != 0 {
			t.Fatalf("addition changed access: team=%t chat=%t git=%t", f.host.team, f.host.chat, f.host.git)
		}
	})
	t.Run("refuses invalid and unavailable teammates before changing access", func(t *testing.T) {
		f := newTeamMembershipFixture(t)
		ctx := context.Background()
		if err := f.db.Users.Admit(ctx, "nochat", platformstate.AdmitUserInput{Slug: "carol", Persona: map[string]any{"name": "Carol"}, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}); err != nil {
			t.Fatal(err)
		}
		for body, want := range map[string]int{`{"slug":"../bob"}`: 400, `{"slug":"nobody"}`: 404, `{"slug":"carol"}`: 422} {
			if got := f.callWith(t, "owner", "POST", "members", body); got != want {
				t.Errorf("%s returned %d, want %d", body, got, want)
			}
		}
		if f.host.team || f.host.chat || f.host.git || f.rows(t, "project_membership_grants") != 0 || f.rows(t, "workspace_project_members") != 0 {
			t.Fatalf("refused addition changed access: team=%t chat=%t git=%t", f.host.team, f.host.chat, f.host.git)
		}
	})
}
