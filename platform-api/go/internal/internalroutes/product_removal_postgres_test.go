package internalroutes

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func removalStore(t *testing.T) *platformstate.Store {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-project-removal-move-test")
	must(err)
	t.Cleanup(pool.Close)
	schema := randomPlatformID("removal_move_test_")
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: 1}))
	must(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true, "giteaOrgName": "alice"}))
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}))
	return db
}

func TestPostgresProjectRemovalWaitsForTheOwnersMove(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	agent := "octogee-alice-proj-app-coach"
	gateway, epoch := "shared-a", 0
	must(db.AgentStores.Put(ctx, "u1", platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gateway, AssignmentEpoch: &epoch, StoreID: "fedcba98-1234-1234-1234-123456789012", Schema: "agent_alice_app", RecordedAt: 100}))
	move, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "running", "createdAt": 100, "startedAt": 101, "createdBy": "fixture", "inputUid": "u1", "gatewayId": "shared-b", "input": map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}, "steps": []any{}})
	must(err)

	var calls []string
	removed := false
	var startMove func()
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		call := r.Method + " " + r.URL.Path
		calls = append(calls, call)
		switch call {
		case "GET /api/v1/repos/alice/app":
			if removed {
				return projectResponse(404, ""), nil
			}
			return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
		case "DELETE /api/v1/repos/alice/app":
			removed = true
			if startMove != nil {
				startMove()
			}
			return projectResponse(204, ""), nil
		}
		t.Errorf("unexpected host request %s", call)
		return projectResponse(502, "{}"), nil
	})
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: transport}, Token: func() string { return "fixture" }})
	must(err)
	adapter := &FullPlatformStateAdapter{Store: db}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: adapter, GitHost: git})
	stored := func() bool {
		t.Helper()
		rows, err := db.AgentStores.List(ctx, "u1")
		must(err)
		return len(rows) == 1 && rows[0].AgentID == agent
	}
	untouched := func(stage string) {
		t.Helper()
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		if p == nil || p.PendingDeletion != nil && *p.PendingDeletion || !stored() || len(calls) != 0 {
			t.Fatalf("%s: removal ran during the move: project %+v calls %v", stage, p, calls)
		}
	}

	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "owner_moving") {
		t.Fatalf("removal before the cutover returned %d %s", r.Code, r.Body)
	}
	untouched("before the cutover")

	op, err := db.Journal.GetOperation(ctx, move)
	must(err)
	must(db.Journal.PatchOperation(ctx, move, map[string]any{"cutoverCommittedAt": 104, "stallPark": map[string]any{"reason": "fixture", "parkedAt": 104}}, &platformstate.OperationFence{Revision: op.Revision}))
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "owner_moving") {
		t.Fatalf("removal during a parked move after the cutover returned %d %s", r.Code, r.Body)
	}
	untouched("parked after the cutover")

	op, err = db.Journal.GetOperation(ctx, move)
	must(err)
	must(db.Journal.PatchOperation(ctx, move, map[string]any{"status": "succeeded", "completedAt": 105}, &platformstate.OperationFence{Revision: op.Revision}))
	queued := map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 106, "createdBy": "fixture", "inputUid": "u1", "gatewayId": "shared-a", "input": map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-b", "toGatewayId": "shared-a"}, "steps": []any{}}
	next, err := db.Journal.EnqueueOperation(ctx, queued)
	must(err)
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "owner_moving") {
		t.Fatalf("removal with a queued move returned %d %s", r.Code, r.Body)
	}
	untouched("with a queued move")
	op, err = db.Journal.GetOperation(ctx, next)
	must(err)
	must(db.Journal.PatchOperation(ctx, next, map[string]any{"status": "failed", "completedAt": 106}, &platformstate.OperationFence{Revision: op.Revision}))

	startMove = func() {
		startMove = nil
		queued["status"], queued["startedAt"] = "running", 107
		next, err = db.Journal.EnqueueOperation(ctx, queued)
		must(err)
	}
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "owner_moving") {
		t.Fatalf("removal whose owner began moving mid-removal returned %d %s", r.Code, r.Body)
	}
	p, err := db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if p == nil || p.PendingDeletion == nil || !*p.PendingDeletion || !stored() || !removed {
		t.Fatalf("removal refused mid-move left project %+v store %t repo removed %t", p, stored(), removed)
	}

	op, err = db.Journal.GetOperation(ctx, next)
	must(err)
	must(db.Journal.PatchOperation(ctx, next, map[string]any{"status": "succeeded", "completedAt": 108}, &platformstate.OperationFence{Revision: op.Revision}))
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 204 {
		t.Fatalf("removal retried after the move returned %d %s", r.Code, r.Body)
	}
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if p != nil || stored() || !removed {
		t.Fatalf("removal after the move left project %+v store %t repo removed %t", p, stored(), removed)
	}
}

func TestPostgresProjectChangesRefusedWhileAMoveHoldsTheOwner(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hold := func() {
		must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "parked-move", "state": "preparing", "startedAt": 100}, "absent"))
	}
	release := func() { must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, nil)) }
	var calls []string
	removed := false
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == "DELETE" {
			removed = true
			hold()
			return projectResponse(204, ""), nil
		}
		if removed {
			return projectResponse(404, ""), nil
		}
		return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
	})
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: transport}, Token: func() string { return "fixture" }})
	must(err)
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	call := func(method, path, body string, status int, code string) {
		t.Helper()
		if r := productCall(h, method, "/workspaces/alice/projects"+path, body); r.Code != status || !strings.Contains(r.Body.String(), code) {
			t.Fatalf("%s %s returned %d %s; want %d %s", method, path, r.Code, r.Body, status, code)
		}
	}
	const agent = "octogee-alice-proj-app-coach"
	const added = `{"projectSlug":"new","ownerUid":"u1"}`

	hold()
	call("DELETE", "/app", "", 409, "owner_moving")
	call("POST", "/app/restore", "", 409, "owner_moving")
	call("POST", "/app/agent/sync", `{"actorUid":"u1","provision":true}`, 409, "owner_moving")
	call("POST", "", added, 409, "owner_moving")
	rows, err := db.Workspaces.ListProjects(ctx, "alice")
	must(err)
	u, err := db.Users.Get(ctx, "u1")
	must(err)
	if len(rows) != 1 || rows[0].PendingDeletion != nil && *rows[0].PendingDeletion || slices.Contains(u.Agents.AgentIDs, agent) || len(calls) != 0 {
		t.Fatalf("refused changes left projects %+v agents %v calls %v", rows, u.Agents.AgentIDs, calls)
	}

	must(db.Users.AddAgents(ctx, "u1", []string{agent}))
	call("POST", "/app/agent/sync", `{"actorUid":"u1","provision":true}`, 502, "project_agent_failed")

	release()
	call("POST", "", added, 201, `"new"`)
	call("DELETE", "/app", "", 409, "owner_moving")
	if p, err := db.Workspaces.GetProject(ctx, "alice", "app"); err != nil || p == nil {
		t.Fatalf("move that began mid-removal lost the project: %v", err)
	}
	release()
	call("DELETE", "/app", "", 204, "")
}

func TestPostgresMoveWaitsForARemovalThatStarted(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	project := func() *platformstate.WorkspaceProject {
		t.Helper()
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		return p
	}
	waitFor := func(waiting int, done chan error) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			var n int
			must(db.Pool().QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'", db.Schema()).Scan(&n))
			if n >= waiting || len(done) > 0 {
				return
			}
		}
		t.Fatal("transaction neither finished nor waited")
	}
	blocker, err := db.Pool().Begin(ctx)
	must(err)
	defer func() { _ = blocker.Rollback(ctx) }()
	_, err = blocker.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".workspace_projects FOR UPDATE")
	must(err)

	p, removal, move := project(), make(chan error, 1), make(chan error, 1)
	go func() { removal <- (&FullPlatformStateAdapter{Store: db}).PrepareRemoval(ctx, p, nil) }()
	waitFor(1, removal)
	go func() {
		move <- db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "move", "state": "preparing", "startedAt": 100}, "absent")
	}()
	waitFor(2, move)
	if len(move) > 0 {
		t.Fatal("move held the owner while a removal was changing the project")
	}
	must(blocker.Rollback(ctx))
	must(<-removal)
	must(<-move)
	if pending := project().PendingDeletion; pending == nil || !*pending {
		t.Fatal("removal that started before the move was lost")
	}
}
