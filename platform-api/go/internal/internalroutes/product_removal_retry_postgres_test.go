package internalroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

// accessHosts is a chat and Git host that knows who has access to what.
type accessHosts struct {
	mu     sync.Mutex
	access map[string]bool
	refuse string
	during func(request string)
}

func (h *accessHosts) once(request string, act func()) {
	h.during = func(got string) {
		if got == request {
			h.mu.Lock()
			h.during = nil
			h.mu.Unlock()
			act()
		}
	}
}

func (h *accessHosts) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Method + " " + r.URL.Path
	h.mu.Lock()
	during := h.during
	h.mu.Unlock()
	if during != nil {
		during(request)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if request == h.refuse {
		return projectResponse(500, `{"message":"database is locked, access_token=fixture-secret-value"}`), nil
	}
	path := strings.TrimSuffix(r.URL.Path, "/permission")
	if held, known := h.access[path]; known && r.Method != "PUT" {
		if !held {
			return projectResponse(404, "{}"), nil
		}
		if r.Method == "DELETE" {
			h.access[path] = false
			return projectResponse(204, ""), nil
		}
	}
	last := path[strings.LastIndex(path, "/")+1:]
	switch {
	case r.Method == "PUT":
		h.access[path] = true
		return projectResponse(204, ""), nil
	case r.Method == "POST" && last == "members":
		var member struct {
			User string `json:"user_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&member); err != nil {
			return nil, err
		}
		h.access[path+"/"+member.User] = true
		return projectResponse(201, "{}"), nil
	case request == "DELETE /api/v4/channels/room-app":
		return projectResponse(200, "{}"), nil
	case r.Method != "GET":
		return projectResponse(400, "{}"), nil
	case path != r.URL.Path:
		return projectResponse(200, `{"permission":"write"}`), nil
	case strings.Contains(path, "/collaborators/"):
		return projectResponse(204, ""), nil
	case strings.HasPrefix(path, "/api/v1/repos/"):
		return projectResponse(200, fmt.Sprintf(`{"id":8,"name":%q,"full_name":"alice/%s","owner":{"login":"alice"}}`, last, last)), nil
	case strings.HasPrefix(path, "/api/v4/teams/"):
		return projectResponse(200, fmt.Sprintf(`{"team_id":"team","user_id":%q,"roles":"team_user","delete_at":0}`, last)), nil
	case strings.HasSuffix(path, "/teams/team/channels"):
		return projectResponse(200, "[]"), nil
	}
	return projectResponse(200, fmt.Sprintf(`{"id":%q,"name":"alice-proj-%s-general","team_id":"team","type":"P","delete_at":0}`, last, strings.TrimPrefix(last, "room-"))), nil
}

func accessPaths(user string) []string {
	return []string{
		"/api/v1/repos/alice/app/collaborators/ws-" + user,
		"/api/v4/channels/room-app/members/mm-" + user,
		"/api/v4/teams/team/members/mm-" + user,
	}
}

type sharedProjects struct {
	db   *platformstate.Store
	host *accessHosts
	h    http.Handler
	app  http.Handler
}

func newSharedProjects(t *testing.T) sharedProjects {
	t.Helper()
	ctx, db := t.Context(), withProject(t, serialPostgresStore(t))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	host := &accessHosts{access: map[string]bool{"/api/v1/repos/alice/app": true}}
	pid, managed := "app", true
	must(db.Users.Admit(ctx, "erin", platformstate.AdmitUserInput{Slug: "erin", Persona: map[string]any{"name": "Erin"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	must(db.Users.Patch(ctx, "erin", map[string]any{"mattermostUserId": "mm-erin"}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true, "giteaOrgName": "alice", "mattermostTeamId": "team"}))
	_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspaces SET channel_host_team_id='team' WHERE slug='alice'")
	must(err)
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "room-app"}))
	must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Workspaces.CreateProjectGrant(ctx, &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "app"},
			platformstate.ProjectGrant{ID: "grant-bob", UID: "bob", TeamID: "team", ChannelID: "room-app", ChatUserID: "mm-bob", Repo: "app", RepoID: "8", GitUsername: "ws-bob", ManageChat: true, ManageGit: true}, &managed); err != nil {
			return err
		}
		return tx.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "uid": "bob", "role": "member", "joinedAt": 1})
	}))
	for _, path := range accessPaths("bob") {
		host.access[path] = true
	}
	for _, path := range accessPaths("erin") {
		host.access[path] = false
	}
	client := &http.Client{Transport: host}
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://git.test/api/v1", HTTPClient: client, Token: func() string { return "fixture" }})
	must(err)
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "fixture", HTTPClient: client})
	verify := func(_ context.Context, token string) (middleware.AuthUser, error) {
		return middleware.AuthUser{UID: token}, nil
	}
	store := &projects.PlatformStateProjectsStore{Store: db, GitHost: git, ChatHost: chat}
	app := projects.NewProjectsHandler(projects.ProjectsDeps{Store: store, VerifyToken: verify})
	return sharedProjects{db, host, NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git, ChatHost: chat}), app}
}

func (s sharedProjects) callApp(t *testing.T, uid, method, path, body string) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+uid)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.app.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("%s %s returned %d %s", method, path, w.Code, w.Body)
	}
}

func (s sharedProjects) requireAccess(t *testing.T, user string, want bool) {
	t.Helper()
	var members, grants, teams int
	schema := s.db.Schema()
	if err := s.db.Pool().QueryRow(t.Context(), `SELECT (SELECT count(*) FROM `+schema+`.workspace_project_members WHERE uid=$1),
 (SELECT count(*) FROM `+schema+`.project_membership_grants WHERE uid=$1),
 (SELECT count(*) FROM `+schema+`.project_membership_teams WHERE chat_user_id='mm-'||$1::text)`, user).Scan(&members, &grants, &teams); err != nil {
		t.Fatal(err)
	}
	rows := 0
	if want {
		rows = 1
	}
	if members != rows || grants != rows || teams != rows {
		t.Errorf("%s has members=%d grants=%d teams=%d, want %d", user, members, grants, teams, rows)
	}
	for _, path := range accessPaths(user) {
		if s.host.access[path] != want {
			t.Errorf("%s %s = %t", user, path, !want)
		}
	}
}

func TestPostgresTeammateRemovalSurvivesAnotherTeammateJoining(t *testing.T) {
	s := newSharedProjects(t)
	s.host.once("DELETE /api/v4/teams/team/members/mm-bob", func() { s.callApp(t, "u1", "POST", "/alice/app/members", `{"slug":"erin"}`) })
	if r := productCall(s.h, "DELETE", "/workspaces/alice/projects/app/members/bob", ""); r.Code != 204 {
		t.Fatalf("removal returned %d %s", r.Code, r.Body)
	}
	s.requireAccess(t, "bob", false)
	s.requireAccess(t, "erin", true)
}

func TestPostgresProjectRemovalSurvivesATeammateLeaving(t *testing.T) {
	s := newSharedProjects(t)
	if err := s.db.Workspaces.PutProjectMember(t.Context(), map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "uid": "erin", "role": "member", "joinedAt": 1}); err != nil {
		t.Fatal(err)
	}
	for _, path := range accessPaths("erin")[:2] {
		s.host.access[path] = true
	}
	s.host.once("DELETE /api/v4/teams/team/members/mm-bob", func() { s.callApp(t, "erin", "POST", "/alice/app/leave", "") })
	if r := productCall(s.h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 204 {
		t.Fatalf("project removal returned %d %s", r.Code, r.Body)
	}
	s.requireAccess(t, "bob", false)
	s.requireAccess(t, "erin", false)
	if p, err := s.db.Workspaces.GetProject(t.Context(), "alice", "app"); err != nil || p != nil {
		t.Fatalf("project %v, error %v", p, err)
	}
}

func TestPostgresFailedAccessRemovalIsLogged(t *testing.T) {
	for _, tc := range []struct {
		action, path string
		status       int
	}{
		{"remove", "/app/members/bob", 502},
		{"delete", "/app", 409},
	} {
		t.Run(tc.action, func(t *testing.T) {
			s := newSharedProjects(t)
			var out bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
			defer slog.SetDefault(before)
			s.host.refuse = "DELETE /api/v1/repos/alice/app/collaborators/ws-bob"
			if r := productCall(s.h, "DELETE", "/workspaces/alice/projects"+tc.path, ""); r.Code != tc.status {
				t.Fatalf("removal returned %d %s", r.Code, r.Body)
			}
			var line map[string]any
			if err := json.Unmarshal(out.Bytes(), &line); err != nil {
				t.Fatalf("log %q: %v", out.String(), err)
			}
			if line["level"] != "ERROR" || line["action"] != tc.action || line["workspaceSlug"] != "alice" || line["projectSlug"] != "app" || !strings.Contains(fmt.Sprint(line["error"]), "500 database is locked") {
				t.Fatalf("log %v", line)
			}
			if strings.Contains(out.String(), "fixture-secret-value") {
				t.Fatalf("log contains a secret: %s", out.String())
			}
		})
	}
}
