package internalroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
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
	project := map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}
	must(db.Workspaces.PutProject(ctx, project))
	agent := "octogee-alice-proj-app-coach"
	must(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 1, "createdBy": "op", "updatedAt": 1, "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	must(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": "shared-a", "release": 1, "lifecycle": "serving", "createdAt": 1, "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}, "kubernetes": map[string]any{}}))
	must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", Epoch: 2, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", map[string]any{"gatewayId": "shared-a", "gatewayAssignedAt": int64(3)}, nil)
	}))
	broker := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}})
	bound := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", PodName: "octogee-gateway-shared-a-p1", PodUID: "p1"}
	projectSchema := "agent_alice_app"
	report := func(storeID string, want int, proof ...string) {
		t.Helper()
		ids := []string{"octogee-alice-coach"}
		anchors := []map[string]string{{"agentId": ids[0], "schema": "coach", "storeId": "11111111-aaaa-bbbb-cccc-dddddddddddd"}}
		if storeID != "" {
			ids = append(ids, agent)
			anchors = append(anchors, map[string]string{"agentId": agent, "schema": projectSchema, "storeId": storeID})
		}
		payload := map[string]any{"slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": ids, "anchors": anchors}
		if len(proof) > 0 {
			payload["projectStoreBirths"] = map[string]string{storeID: proof[0]}
		}
		body, err := json.Marshal(payload)
		must(err)
		req := httptest.NewRequest(http.MethodPost, "/agent-anchors/report", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		broker.ServeHTTP(w, req.WithContext(middleware.WithBoundTenant(req.Context(), bound)))
		if w.Code != want {
			t.Fatalf("anchor report %d, want %d, got %s", w.Code, want, w.Body.String())
		}
	}
	const oldStore = "fedcba98-1234-1234-1234-123456789012"
	report(oldStore, 204)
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
		var coach, app bool
		for _, row := range rows {
			coach = coach || row.AgentID == "octogee-alice-coach"
			app = app || row.AgentID == agent
		}
		if !coach {
			t.Fatalf("missing workspace coach: %+v", rows)
		}
		return app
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
	// A serving roster can omit the project before a delayed removal is retried.
	report("", 204)
	if !stored() {
		t.Fatal("partial report dropped a project store before removal committed")
	}
	// Prove that an obsolete deletion cannot retire an active store. The
	// project revision check runs after the store retirement in the transaction.
	must(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"updatedAt": int64(109)}, p.Revision))
	if err := adapter.FinalizeRemoval(ctx, p, nil); err == nil {
		t.Fatal("removal accepted an obsolete project revision")
	}
	retired, err := db.AgentStores.RetiredProjectStores(ctx, "u1", []string{oldStore})
	must(err)
	if len(retired) != 0 || !stored() {
		t.Fatal("failed removal changed store custody")
	}
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != 204 {
		t.Fatalf("removal retried after the move returned %d %s", r.Code, r.Body)
	}
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	if p != nil || stored() || !removed {
		t.Fatalf("removal after the move left project %+v store %t repo removed %t", p, stored(), removed)
	}

	report(oldStore, 409)
	must(db.Workspaces.ReserveProject(ctx, project))
	// A delayed old report and a new store use the very same agent ID.
	report(oldStore, 409)
	retired, err = db.AgentStores.RetiredProjectStores(ctx, "u10", []string{oldStore})
	must(err)
	if len(retired) != 0 {
		t.Fatal("retirement escaped the project owner's scope")
	}
	// The old gateway can have a second in-flight identity it never registered.
	// An older supervisor has no proof field. Its coach must still be recorded.
	must(db.AgentStores.Delete(ctx, "u1", "octogee-alice-coach"))
	report("22222222-aaaa-bbbb-cccc-000000000000", 204)
	if stored() {
		t.Fatal("accepted a different unreported store from an anchored predecessor")
	}
	previous, err := db.Workspaces.ListProjects(ctx, "alice")
	must(err)
	if len(previous) != 1 || previous[0].StoreGeneration == "" {
		t.Fatal("no generation after anchored removal")
	}
	projectSchema = "agent_alice_replacement"
	report(oldStore, 409, previous[0].StoreGeneration)
	if stored() {
		t.Fatal("retired UUID reappeared under a new schema with a current proof")
	}
	report("33333333-aaaa-bbbb-cccc-dddddddddddd", 204, previous[0].StoreGeneration)
	if !stored() {
		t.Fatal("new store refused")
	}
	report(oldStore, 409)

	remove := func() {
		t.Helper()
		current, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		must(adapter.PrepareRemoval(ctx, current, func(platformstate.ProjectGrant) error { return nil }))
		current, err = db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		must(adapter.FinalizeRemoval(ctx, current, nil))
	}
	remove()
	must(db.Workspaces.ReserveProject(ctx, project))
	// This incarnation is deleted before the gateway's first report arrives.
	remove()
	must(db.Workspaces.ReserveProject(ctx, project))
	const delayed = "44444444-aaaa-bbbb-cccc-dddddddddddd"
	report(delayed, 204)
	if stored() {
		t.Fatal("legacy report bound an unproven project")
	}
	report(delayed, 409, "stale")
	projects, err := db.Workspaces.ListProjects(ctx, "alice")
	must(err)
	if len(projects) != 1 || projects[0].StoreGeneration == "" {
		t.Fatal("reused project has no store generation")
	}
	generation := projects[0].StoreGeneration
	batch, err := db.Workspaces.ListProjectsMany(ctx, []string{"alice"})
	must(err)
	if len(batch["alice"]) != 1 || batch["alice"][0].StoreGeneration != generation {
		t.Fatal("snapshot and broker generation differ")
	}
	const fresh = "55555555-aaaa-bbbb-cccc-dddddddddddd"
	report(fresh, 204, generation)
	report(fresh, 204)
	remove()
	must(db.Workspaces.ReserveProject(ctx, project))
	report(delayed, 409, generation)
}
