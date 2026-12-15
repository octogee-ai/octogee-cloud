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

func TestPostgresProjectRemovalWaitsForTheOwnersSourceRepair(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "go-project-removal-repair-test")
	must(err)
	defer pool.Close()
	schema := randomPlatformID("removal_repair_test_")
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
	repair := func(uid, status string) string {
		t.Helper()
		pinned := []any{map[string]any{"uid": uid, "slug": "pinned", "assignmentEpoch": 0}}
		id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "restart-gateway", "status": status, "createdAt": 100, "createdBy": "operator", "gatewayId": gateway, "input": map[string]any{"gatewayId": gateway, "sourceRecovery": map[string]any{"schedulerStateRecovery": true, "assignments": pinned}}, "steps": []any{}})
		must(err)
		return id
	}
	finish := func(id string) {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		must(err)
		must(db.Journal.PatchOperation(ctx, id, map[string]any{"status": "succeeded", "completedAt": 200}, &platformstate.OperationFence{Revision: op.Revision}))
	}

	var calls []string
	removed := false
	var startRepair func()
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
			if startRepair != nil {
				startRepair()
			}
			return projectResponse(204, ""), nil
		}
		t.Errorf("unexpected host request %s", call)
		return projectResponse(502, "{}"), nil
	})
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: transport}, Token: func() string { return "fixture" }})
	must(err)
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	stored := func() bool {
		t.Helper()
		rows, err := db.AgentStores.List(ctx, "u1")
		must(err)
		return len(rows) == 1 && rows[0].AgentID == agent
	}

	other := repair("u2", "running")
	for _, status := range []string{"pending", "running"} {
		id := repair("u1", status)
		if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "gateway_repairing") {
			t.Fatalf("removal during a %s source repair returned %d %s", status, r.Code, r.Body)
		}
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		if p == nil || p.PendingDeletion != nil && *p.PendingDeletion || !stored() || len(calls) != 0 {
			t.Fatalf("removal ran during a %s source repair: project %+v calls %v", status, p, calls)
		}
		finish(id)
	}

	var started string
	startRepair = func() {
		startRepair = nil
		started = repair("u1", "running")
	}
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 409 || !strings.Contains(r.Body.String(), "gateway_repairing") {
		t.Fatalf("removal whose owner's gateway entered repair mid-removal returned %d %s", r.Code, r.Body)
	}
	if !stored() || !removed {
		t.Fatalf("removal refused mid-repair left store %t repo removed %t", stored(), removed)
	}
	finish(started)
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 204 {
		t.Fatalf("removal after the repair returned %d %s", r.Code, r.Body)
	}
	p, err := db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if p != nil || stored() {
		t.Fatalf("removal after the repair left project %+v store %t", p, stored())
	}
	finish(other)
}
