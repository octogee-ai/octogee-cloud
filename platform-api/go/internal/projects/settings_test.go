package projects

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func settingsRequest(t *testing.T, h http.Handler, user, method, path, body string, want int, fragment string) {
	t.Helper()
	req := httptest.NewRequest(method, "/alice/app/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.Header.Set("Authorization", "Bearer "+user)
	}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != want || !strings.Contains(res.Body.String(), fragment) {
		t.Fatalf("%s %s: want %d %s, got %d %s", method, path, want, fragment, res.Code, res.Body.String())
	}
}
func settingsUsers() middleware.TokenVerifier {
	return testVerifier(map[string]middleware.AuthUser{"a": {UID: "u1", WorkspaceSlug: "alice"}, "b": {UID: "u2", WorkspaceSlug: "bob"}})
}
func TestProjectSettingsValidation(t *testing.T) {
	f := newFakeProjectsStore()
	p := &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "app", OwnerUID: "u1", Revision: "2"}
	f.projects["alice:app"] = p
	h := NewProjectsHandler(ProjectsDeps{VerifyToken: settingsUsers(), Store: f})
	for _, tc := range []struct{ method, path, body, err string }{
		{"PATCH", "settings", `{"status":"archived"}`, "status must be"},
		{"PATCH", "settings", `{"visibility":"everyone"}`, "visibility must be"},
		{"PATCH", "settings", `{"checkoutEnabled":0}`, "checkoutEnabled must be"},
		{"PATCH", "settings", `{"ownerUid":"u2"}`, "No settings"},
		{"PUT", "agent/voice", `{"voice":"not@allowed"}`, "Invalid project agent voice"},
		{"PUT", "agent/voice", `{"voice":"Sol","identity":{}}`, "Invalid project agent voice"},
		{"PUT", "agent/voice", `{"voice":null}`, "Invalid project agent voice"},
	} {
		settingsRequest(t, h, "a", tc.method, tc.path, tc.body, 400, tc.err)
	}
	for _, route := range []struct{ method, path, body string }{{"GET", "settings", ""}, {"PATCH", "settings", "{}"}, {"POST", "agent", ""}, {"PUT", "agent/voice", `{"voice":"Sol"}`}, {"POST", "retry-provisioning", ""}} {
		settingsRequest(t, h, "", route.method, route.path, route.body, 401, "")
		settingsRequest(t, h, "b", route.method, route.path, route.body, 403, "")
	}
	settingsRequest(t, h, "a", "GET", "settings", "", 200, `"checkoutEnabled":true`)
	settingsRequest(t, h, "a", "PUT", "agent/voice", `{"voice":"Sol"}`, 409, "not configured")
	settingsRequest(t, h, "a", "POST", "agent", "", 502, "provisioning failed")
	p.RepoSource = map[string]any{"provider": "github", "owner": "octo", "repo": "app", "extra": "private", "workingCopy": map[string]any{"ready": true}}
	settingsRequest(t, h, "a", "GET", "settings", "", 200, `"repoSource":{"owner":"octo","provider":"github","repo":"app"}`)
	settingsRequest(t, h, "a", "PATCH", "settings", `{"checkoutEnabled":true}`, 422, "GitHub access is unavailable")
	archived := "archived"
	p.CommercialLifecycleStatus = &archived
	p.RepoSource = map[string]any{"provider": "github", "owner": "octo", "repo": "sample", "extra": "private"}
	for _, route := range []struct{ method, path, body string }{{"PATCH", "settings", `{"checkoutEnabled":true}`}, {"POST", "agent", ""}, {"PUT", "agent/voice", `{"voice":"Sol"}`}, {"POST", "retry-provisioning", ""}} {
		settingsRequest(t, h, "a", route.method, route.path, route.body, 409, "archived")
	}
}

func TestProductProjectRetryChecks(t *testing.T) {
	archived, deleting := "archived", true
	f := newFakeProjectsStore()
	f.projects["alice:app"] = &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "app", OwnerUID: "u1"}
	f.projects["alice:old"] = &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "old", OwnerUID: "u1", CommercialLifecycleStatus: &archived}
	f.projects["alice:gone"] = &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "gone", OwnerUID: "u1", PendingDeletion: &deleting}
	inactive := false
	f.projects["alice:closed"] = &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "closed", OwnerUID: "u1", OwnerActive: &inactive}
	h := NewProductProjectRetryHandler(ProjectsDeps{Store: f})
	for _, tc := range []struct {
		pid, body string
		code      int
		contains  string
	}{
		{"app", ``, 400, "invalid_retry_input"},
		{"app", `{}`, 400, "invalid_retry_input"},
		{"app", `{"actorUid":"u2"}`, 403, "owner"},
		{"none", `{"actorUid":"u1"}`, 404, "not found"},
		{"old", `{"actorUid":"u1"}`, 409, `"code":"PROJECT_ARCHIVED"`},
		{"closed", `{"actorUid":"u1"}`, 403, `"code":"account_inactive"`},
		{"gone", `{"actorUid":"u1"}`, 409, `"code":"project_pending_deletion"`},
	} {
		if res := productRetry(h, tc.pid, tc.body); res.Code != tc.code || !strings.Contains(res.Body.String(), tc.contains) {
			t.Errorf("%s %s: want %d %s, got %d %s", tc.pid, tc.body, tc.code, tc.contains, res.Code, res.Body)
		}
	}
}

func productRetry(h http.Handler, pid, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.SetPathValue("slug", "alice")
	req.SetPathValue("pid", pid)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res
}

func TestPostgresProjectSettings(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-project-settings")
	must(err)
	defer pool.Close()
	schema := fmt.Sprintf("settings_fixture_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "settings"})
	must(err)
	defer func() { _, e := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); must(e) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: 1}))
	must(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 1}))
	must(db.Users.Patch(ctx, "u1", map[string]any{"mattermostUserId": "abcdefghijklmnopqrstuvwxyz"}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws", "ownerUid": "u1", "ownerActive": true, "mattermostTeamId": "team"}))
	must(db.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "agent": map[string]any{"status": "ready", "identity": map[string]any{"name": "Bot"}}, "pendingVisibility": "unlisted", "provisioningState": "failed"}))
	var calls []string
	var mismatched atomic.Bool
	var restoreCount atomic.Int32
	var duplicate atomic.Int32
	var h http.Handler
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		calls = append(calls, key)
		w.Header().Set("Content-Type", "application/json")
		switch key {
		case "GET /api/v4/channels/ch":
			team := "team"
			if mismatched.Load() {
				team = "wrong"
			}
			fmt.Fprintf(w, `{"id":"ch","type":"P","name":"alice-proj-app-general","team_id":%q,"delete_at":42}`, team)
		case "POST /api/v4/channels/ch/restore":
			restoreCount.Add(1)
			fmt.Fprint(w, `{}`)
		case "GET /api/v4/teams/team/channels/name/alice-proj-app-general":
			// The first retry is still in flight. A duplicate must lose the claim
			// before any second call to Mattermost, Gitea or agent provisioning.
			if duplicate.CompareAndSwap(0, 1) {
				req := httptest.NewRequest("POST", "/alice/app/retry-provisioning", nil)
				req.Header.Set("Authorization", "Bearer a")
				out := httptest.NewRecorder()
				h.ServeHTTP(out, req)
				if out.Code != 409 {
					t.Errorf("duplicate claim: %d", out.Code)
				}
			}
			fmt.Fprint(w, `{"id":"ch","type":"P","name":"alice-proj-app-general","team_id":"team","delete_at":0}`)
		case "POST /api/v4/channels/ch/members":
			fmt.Fprint(w, `{"user_id":"abcdefghijklmnopqrstuvwxyz"}`)
		case "GET /api/v1/repos/alice/app":
			fmt.Fprint(w, `{"id":81,"full_name":"alice/app","private":true,"default_branch":"main","name":"app","owner":{"login":"alice"}}`)
		default:
			if strings.HasPrefix(key, "GET /api/v1/repos/alice/app/contents/") {
				fmt.Fprint(w, `{"sha":"fixture"}`)
				return
			}
			t.Errorf("unexpected request %s", key)
			w.WriteHeader(500)
		}
	}))
	defer mock.Close()
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: mock.URL + "/api/v1", Token: func() string { return "fixture" }})
	must(err)
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: mock.URL, AdminToken: "fixture"})
	adapter := &PlatformStateProjectsStore{Store: db, ChatHost: chat, GitHost: git, GiteaURL: mock.URL}
	var n int
	var provisionErr error
	deps := ProjectsDeps{VerifyToken: settingsUsers(), Store: adapter, ProvisionAgent: func(_ context.Context, uid, wid, pid string) error {
		if uid != "u1" || wid != "alice" || pid != "app" {
			t.Fatal(uid, wid, pid)
		}
		if provisionErr != nil {
			return provisionErr
		}
		n++
		return nil
	}}
	h = NewProjectsHandler(deps)
	call := func(method, path, body string, want int, s string) {
		t.Helper()
		settingsRequest(t, h, "a", method, path, body, want, s)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "parked-move", "state": "preparing", "startedAt": 1}, "absent"))
	call("POST", "retry-provisioning", "", 409, "Try setting up this project again in a few minutes.")
	retry := func(want int, contains string) *httptest.ResponseRecorder {
		t.Helper()
		res := productRetry(NewProductProjectRetryHandler(deps), "app", `{"actorUid":"u1"}`)
		if res.Code != want || !strings.Contains(res.Body.String(), contains) {
			t.Fatalf("product retry: want %d %s, got %d %s", want, contains, res.Code, res.Body)
		}
		return res
	}
	if res := retry(409, `"code":"owner_moving"`); res.Header().Get("Retry-After") != "120" {
		t.Fatalf("product retry during a move had headers %v", res.Header())
	}
	provisionErr = platformstate.ErrUserMoving
	call("POST", "agent", "", 409, "Try setting up this agent again in a few minutes.")
	provisionErr = &pgconn.PgError{Code: "55P03"}
	call("POST", "agent", "", 503, `"code":"store_busy"`)
	provisionErr = nil
	create := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"Tide","slug":"tide"}`))
		req.Header.Set("Authorization", "Bearer a")
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	if res := create(); res.Code != 409 || !strings.Contains(res.Body.String(), "Try creating this project again in a few minutes.") || !strings.Contains(res.Body.String(), `"code":"owner_moving"`) || res.Header().Get("Retry-After") != "120" {
		t.Fatalf("create during a move returned %d %s", res.Code, res.Body)
	}
	if created, err := db.Workspaces.GetProject(ctx, "alice", "tide"); err != nil || created != nil || len(calls) != 0 || n != 0 {
		t.Fatalf("refused create left project %+v calls %v err %v", created, calls, err)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, nil))
	call("PATCH", "settings", `{"visibility":"private","checkoutEnabled":false,"status":"building","ownerUid":"u2"}`, 200, `"success":true`)
	call("GET", "settings", "", 200, `"checkoutEnabled":false`)
	call("PUT", "agent/voice", `{"voice":"Cora 3"}`, 200, "Cora 3")
	p, err := db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if p.Agent["voice"] != "Cora 3" || p.Agent["identity"] == nil || p.OwnerUID != "u1" || *p.Status != "building" {
		t.Fatal(p)
	}
	call("POST", "agent", "", 200, `"provisioned":true`)
	call("POST", "retry-provisioning", "", 200, `"channelId":"ch"`)
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if *p.ProvisioningState != "active" || *p.Visibility != "unlisted" || p.PendingVisibility != nil || p.GiteaRepoID == nil || *p.GiteaRepoID != 81 || n != 2 {
		t.Fatal(p, n)
	}
	call("POST", "retry-provisioning", "", 409, "already running")
	if n != 2 {
		t.Fatal("double mint", calls)
	}

	must(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"provisioningState": "failed"}, p.Revision))
	mismatched.Store(true)
	call("POST", "retry-provisioning", "", 502, "could not create chat channel")
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if retryState(p) != "failed" || restoreCount.Load() != 0 || n != 2 {
		t.Fatal("wrong team was restored", calls)
	}
	mismatched.Store(false)
	provisionErr = platformstate.ErrUserMoving
	call("POST", "retry-provisioning", "", 502, `"code":"project_agent_pending"`)
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if retryState(p) != "active" {
		t.Fatalf("setup refused only for its agent left the project %s", retryState(p))
	}
	must(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"provisioningState": "failed"}, p.Revision))
	provisionErr = errors.New("chat is down")
	retry(502, `"code":"project_agent_failed"`)
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if retryState(p) != "active" || n != 2 {
		t.Fatalf("a failed agent left the project %s after %d agent setups", retryState(p), n)
	}
	must(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"provisioningState": "failed"}, p.Revision))
	restoreCount.Store(0)
	provisionErr = nil
	call("POST", "retry-provisioning", "", 200, `"success":true`)
	if restoreCount.Load() != 1 || n != 3 || duplicate.Load() != 1 {
		t.Fatal("missing restore or unexpected agent provisioning", calls)
	}

	retry(409, `"code":"project_not_retryable"`)
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	must(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"provisioningState": "failed"}, p.Revision))
	calls = nil
	for _, status := range []string{"suspended", "deletion_scheduled", "erasing"} {
		must(db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": status}}, nil))
		if res := retry(403, `"code":"account_inactive"`); res.Header().Get("Retry-After") != "" {
			t.Fatalf("a closed account must not be retried: %v", res.Header())
		}
		req := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"Tide","slug":"tide","actorUid":"u1"}`))
		req.SetPathValue("slug", "alice")
		res := httptest.NewRecorder()
		NewProductProjectHandler(deps).ServeHTTP(res, req)
		if res.Code != 403 || !strings.Contains(res.Body.String(), `"code":"account_inactive"`) {
			t.Fatalf("create for a %s account returned %d %s", status, res.Code, res.Body)
		}
	}
	must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "left-behind", "state": "preparing", "startedAt": 1}, "absent"))
	retry(403, `"code":"account_inactive"`)
	must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, nil))
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "orphan", "ownerUid": "erased", "provisioningState": "failed"}))
	if res := productRetry(NewProductProjectRetryHandler(deps), "orphan", `{"actorUid":"erased"}`); res.Code != 403 || !strings.Contains(res.Body.String(), `"code":"account_inactive"`) {
		t.Fatalf("retry for an erased owner returned %d %s", res.Code, res.Body)
	}
	if created, err := db.Workspaces.GetProject(ctx, "alice", "tide"); err != nil || created != nil || len(calls) != 0 || n != 3 {
		t.Fatalf("refused changes left project %+v calls %v agent setups %d err %v", created, calls, n, err)
	}
	must(db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": "active"}}, nil))
	retry(200, `"channelId":"ch"`)
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if retryState(p) != "active" || n != 4 {
		t.Fatalf("product retry left the project %s after %d agent setups", retryState(p), n)
	}
}
