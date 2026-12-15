package internalroutes

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresProjectRemovalWaitsForTheOwnersMove(t *testing.T) {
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
	defer pool.Close()
	schema := randomPlatformID("removal_move_test_")
	defer func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: 1}))
	must(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true, "giteaOrgName": "alice"}))
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}))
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
