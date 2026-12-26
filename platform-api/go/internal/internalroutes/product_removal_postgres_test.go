package internalroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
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
	encryptor, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: encryptor})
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
	project := map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}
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

	report(oldStore, 204)
	if stored() {
		t.Fatal("delayed report restored a deleted anchor")
	}
	for _, owner := range []string{"u1", "u10"} {
		removed, err := db.AgentStores.RemovedProjectAgents(ctx, owner, []string{agent})
		must(err)
		if removed[agent] != (owner == "u1") {
			t.Fatalf("wrong retirement scope for %s", owner)
		}
	}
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
	unanchored, err := db.Workspaces.ListProjects(ctx, "alice")
	must(err)
	if len(unanchored) != 1 || unanchored[0].StoreGeneration == "" {
		t.Fatal("missing generation before unanchored removal")
	}
	remove()
	must(db.Workspaces.ReserveProject(ctx, project))
	const delayed = "44444444-aaaa-bbbb-cccc-dddddddddddd"
	report(delayed, 204)
	if stored() {
		t.Fatal("legacy report bound an unproven project")
	}
	report(delayed, 409, unanchored[0].StoreGeneration)
	if stored() {
		t.Fatal("prior generation bound a store after unanchored deletion")
	}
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

func TestPostgresProjectRemovalSurvivesAGitHostDeadlock(t *testing.T) {
	db, must := removalStore(t), mustSucceed(t)
	deletes := 0
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", Token: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			deletes++
			if deletes == 1 {
				return projectResponse(500, `{"message":"pq: deadlock detected (40P01)"}`), nil
			}
			return projectResponse(204, ""), nil
		}
		if deletes > 1 {
			return projectResponse(404, ""), nil
		}
		return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
	})}})
	must(err)
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != http.StatusNoContent {
		t.Fatalf("removal returned %d %s", r.Code, r.Body)
	}
	p, err := db.Workspaces.GetProject(t.Context(), "alice", "app")
	must(err)
	if p != nil {
		t.Fatalf("removal left project %+v", p)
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
	retrier := projects.NewProductProjectRetryHandler(projects.ProjectsDeps{Store: &projects.PlatformStateProjectsStore{Store: db}})
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git, ProjectRetrier: retrier})
	call := func(method, path, body string, status int, code string) {
		t.Helper()
		if r := productCall(h, method, "/workspaces/alice/projects"+path, body); r.Code != status || !strings.Contains(r.Body.String(), code) {
			t.Fatalf("%s %s returned %d %s; want %d %s", method, path, r.Code, r.Body, status, code)
		}
	}
	const agent = "octogee-alice-proj-app-coach"
	const added = `{"projectSlug":"new","ownerUid":"u1"}`
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u2", CreatedAt: 1}))

	pid := "app"
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + pid, Kind: "project-agent-mattermost", ProjectID: &pid, PersonalToken: "fixture"}))
	hold()
	call("DELETE", "/app", "", 409, "owner_moving")
	call("POST", "/app/archive", "", 409, "owner_moving")
	call("POST", "/app/restore", "", 409, "owner_moving")
	call("PATCH", "/app", `{"commercialLifecycleStatus":"archived"}`, 409, "owner_moving")
	call("PATCH", "/app", `{"agent":{"status":"error"}}`, 409, "owner_moving")
	call("PATCH", "/app", `{"ownerUid":"u2"}`, 409, "owner_moving")
	call("PATCH", "/app", `{"recipe":"static","agent":{"status":"ready","voice":"Cora"}}`, 200, "Cora")
	call("POST", "/app/agent/sync", `{"actorUid":"u1","provision":true}`, 409, "owner_moving")
	call("POST", "/app/retry-provisioning", `{"actorUid":"u1"}`, 409, "owner_moving")
	call("POST", "", added, 409, "owner_moving")
	call("POST", "", `{"projectSlug":"app","ownerUid":"u2","commercialLifecycleStatus":"archived"}`, 409, "owner_moving")
	call("POST", "", `{"projectSlug":"app","commercialLifecycleStatus":"archived"}`, 409, "owner_moving")
	rows, err := db.Workspaces.ListProjects(ctx, "alice")
	must(err)
	u, err := db.Users.Get(ctx, "u1")
	must(err)
	if len(rows) != 1 || rows[0].PendingDeletion != nil && *rows[0].PendingDeletion || slices.Contains(u.Agents.AgentIDs, agent) || len(calls) != 0 {
		t.Fatalf("refused changes left projects %+v agents %v calls %v", rows, u.Agents.AgentIDs, calls)
	}

	must(db.Users.AddAgents(ctx, "u1", []string{agent}))
	call("POST", "/app/agent/sync", `{"actorUid":"u1","name":"Rex","provision":true}`, 409, "owner_moving")
	if p, err := db.Workspaces.GetProject(ctx, "alice", "app"); err != nil || p.Agent["status"] != "ready" || p.Agent["identity"] != nil {
		t.Fatalf("refused setup of a registered agent left %+v, %v", p.Agent, err)
	}
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "fresh", "ownerUid": "u1", "agent": map[string]any{"status": "provisioning"}}))
	call("POST", "/fresh/agent/sync", `{"actorUid":"u1","provision":true}`, 409, "owner_moving")
	if p, err := db.Workspaces.GetProject(ctx, "alice", "fresh"); err != nil || p.Agent["status"] != "error" {
		t.Fatalf("refused first setup left %+v, %v; a user can only repeat a failed setup", p.Agent, err)
	}

	release()
	must(db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": "deletion_scheduled"}}, nil))
	call("POST", "/app/agent/sync", `{"actorUid":"u1","provision":true}`, 403, "account_inactive")
	if len(calls) != 0 {
		t.Fatalf("agent setup for a closing account called %v", calls)
	}
	must(db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": "active"}}, nil))
	call("POST", "", added, 201, `"new"`)
	call("DELETE", "/app", "", 409, "owner_moving")
	if p, err := db.Workspaces.GetProject(ctx, "alice", "app"); err != nil || p == nil {
		t.Fatalf("move that began mid-removal lost the project: %v", err)
	}
	release()
	call("DELETE", "/app", "", 204, "")
}

func TestPostgresArchiveAndRestoreThatAMoveOvertakesFinishWhenRepeated(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const agent = "octogee-alice-proj-app-coach"
	must(db.Users.AddAgents(ctx, "u1", []string{agent}))
	overtake, repoArchived := false, false
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		var body struct{ Archived bool }
		if r.Method != "PATCH" || r.URL.Path != "/api/v1/repos/alice/app" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Errorf("unexpected host request %s %s", r.Method, r.URL.Path)
		}
		repoArchived = body.Archived
		if overtake {
			must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "move", "state": "preparing", "startedAt": 100}, "absent"))
		}
		return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
	})
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: transport}, Token: func() string { return "fixture" }})
	must(err)
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	archived := func() bool {
		t.Helper()
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		return p.Archived != nil && *p.Archived
	}
	for _, action := range []string{"archive", "restore"} {
		want := action == "archive"
		path := "/workspaces/alice/projects/app/" + action
		overtake = true
		if r := productCall(h, "POST", path, ""); r.Code != 409 || !strings.Contains(r.Body.String(), "owner_moving") {
			t.Fatalf("%s that a move overtook returned %d %s", action, r.Code, r.Body)
		}
		if archived() == want || repoArchived != want {
			t.Fatalf("%s during a move left project archived %t, repository archived %t", action, archived(), repoArchived)
		}
		must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, nil))
		overtake = false
		if r := productCall(h, "POST", path, ""); r.Code != 200 {
			t.Fatalf("repeated %s returned %d %s", action, r.Code, r.Body)
		}
		if archived() != want || repoArchived != want {
			t.Fatalf("repeated %s left project archived %t, repository archived %t", action, archived(), repoArchived)
		}
	}
	u, err := db.Users.Get(ctx, "u1")
	must(err)
	if !slices.Contains(u.Agents.AgentIDs, agent) {
		t.Fatalf("restored project's agent is missing from %v", u.Agents.AgentIDs)
	}
}

func mustSucceed(t *testing.T) func(error) {
	return func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// chatProjectStore has a project whose agent can be set up in a chat channel.
func chatProjectStore(t *testing.T) *platformstate.Store {
	t.Helper()
	ctx, db, must := t.Context(), removalStore(t), mustSucceed(t)
	ws, err := db.Workspaces.Get(ctx, "alice")
	must(err)
	must(db.Workspaces.Patch(ctx, "alice", map[string]any{"mattermostTeamId": "team"}, ws.Revision))
	pid := "app"
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "channel", "createdAt": 1}))
	return db
}

const agentBot = "abcdefghijklmnopqrstuvwxyz"

// agentChat is a chat host that knows one project agent and its tokens.
type agentChat struct {
	mu                                   sync.Mutex
	live                                 map[string]string
	issued                               int
	answer, creator                      string
	revokeFails, checkFails, joinRefused bool
	listFails, listHangs, proofFails     bool
	accountRemoved                       bool
	joins                                int
	onCreate, onJoin, onList, onIssue    func()
}

func newAgentChat() *agentChat {
	return &agentChat{live: map[string]string{"token-other": "Another integration"}, answer: `{"id":"token-%d","token":"value-%d"}`, creator: "admin"}
}

func (c *agentChat) host(t *testing.T) *hosts.MattermostChatHost {
	return hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "admin-token", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		status, body, after := c.reply(t, r)
		if after != nil {
			after()
		}
		return projectResponse(status, body), nil
	})}})
}

func (c *agentChat) reply(t *testing.T, r *http.Request) (int, string, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var body map[string]string
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	caller := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch request := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v4"); request {
	case "GET /users/me":
		number, isAgent := strings.CutPrefix(caller, "value-")
		switch {
		case !isAgent:
			return 200, `{"id":"admin"}`, nil
		case c.checkFails:
			return 503, `{}`, nil
		case c.live["token-"+number] == "":
			return 401, `{}`, nil
		}
		return 200, `{"id":"` + agentBot + `"}`, nil
	case "GET /bots/" + agentBot:
		if c.proofFails {
			return 503, `{}`, nil
		}
		return 200, `{"owner_id":"` + c.creator + `","description":"` + hosts.ProjectAgentDescription + `"}`, nil
	case "GET /users/" + agentBot + "/tokens":
		if c.listHangs {
			<-r.Context().Done()
		}
		if c.listFails || c.listHangs {
			return 503, `{}`, nil
		}
		list := []map[string]string{}
		for id, description := range c.live {
			list = append(list, map[string]string{"id": id, "description": description})
		}
		raw, err := json.Marshal(list)
		if err != nil {
			t.Error(err)
		}
		return 200, string(raw), c.onList
	case "POST /users/" + agentBot + "/tokens":
		c.issued++
		c.live[fmt.Sprintf("token-%d", c.issued)] = body["description"]
		return 200, fmt.Sprintf(c.answer, c.issued, c.issued), c.onIssue
	case "POST /users/tokens/revoke":
		if c.revokeFails {
			return 500, `{}`, nil
		}
		delete(c.live, body["token_id"])
	case "POST /bots":
		return 200, `{"user_id":"` + agentBot + `"}`, c.onCreate
	case "POST /teams/team/members":
		c.joins++
		if c.joinRefused {
			return 404, `{}`, c.onJoin
		}
		return 200, `{}`, c.onJoin
	case "DELETE /users/" + agentBot:
		c.accountRemoved = true
	default:
		if r.Method == http.MethodDelete {
			t.Errorf("unexpected %s", request)
		}
	}
	return 200, `{"user_id":"` + agentBot + `"}`, nil
}

func agentSetup(t *testing.T, db *platformstate.Store, chat *agentChat) func() int {
	return agentSetupOn(t, &FullPlatformStateAdapter{Store: db}, chat)
}

func agentSetupOn(t *testing.T, store PlatformStateAPIStore, chat *agentChat) func() int {
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store, ChatHost: chat.host(t)})
	return func() int {
		return productCall(h, "POST", "/workspaces/alice/projects/app/agent/sync", `{"actorUid":"u1","provision":true}`).Code
	}
}

func agentToken(t *testing.T, db *platformstate.Store) string {
	t.Helper()
	secret, err := db.Secrets.Get(t.Context(), "u1", platformstate.ProjectAgentSecretPrefix+"app")
	mustSucceed(t)(err)
	if secret == nil {
		return ""
	}
	return secret.PersonalToken
}

func TestPostgresNextAgentSetupRepairsTheToken(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
	}{
		{"revocation fails", `{"id":"token-%d","token":"value-%d"}`},
		{"token has no id", `{"token":"value-%[2]d"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, must := t.Context(), chatProjectStore(t), mustSucceed(t)
			lifecycle := func(status string) {
				t.Helper()
				must(db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": status}}, nil))
			}
			chat := newAgentChat()
			working := chat.answer
			chat.answer, chat.revokeFails, chat.onIssue = tc.answer, true, func() { lifecycle("suspended") }
			setup := agentSetup(t, db, chat)
			if code := setup(); code == 200 || len(chat.live) != 2 {
				t.Fatalf("overtaken setup returned %d and left %v", code, chat.live)
			}
			chat.answer, chat.onIssue = working, nil
			lifecycle("active")
			chat.revokeFails = false
			if code := setup(); code != 200 {
				t.Fatalf("next setup returned %d", code)
			}
			if stored := agentToken(t, db); stored != "value-2" || chat.live["token-1"] != "" || chat.live["token-2"] == "" || chat.live["token-other"] == "" {
				t.Fatalf("stored %s, live tokens %v", stored, chat.live)
			}
			if code := setup(); code != 200 || chat.issued != 2 || chat.live["token-2"] == "" {
				t.Fatalf("a repeated setup returned %d, issued %d tokens and left %v", code, chat.issued, chat.live)
			}
			chat.checkFails = true
			if code := setup(); code == 200 || chat.issued != 2 || agentToken(t, db) != "value-2" {
				t.Fatalf("a setup that could not check the stored token returned %d, issued %d tokens and stored %s", code, chat.issued, agentToken(t, db))
			}
			chat.checkFails = false
			delete(chat.live, "token-2")
			if code := setup(); code != 200 || chat.issued != 3 || agentToken(t, db) != "value-3" || chat.live["token-3"] == "" {
				t.Fatalf("a setup with a dead stored token returned %d, stored %s and left %v", code, agentToken(t, db), chat.live)
			}
		})
	}
}

func TestPostgresAgentSetupDuringOtherProjectChanges(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		chatFails    bool
		code         int
		status       string
	}{
		{"an edit", `tagline = 'New', agent = agent || '{"voice":"Cora"}'`, false, 200, "provisioning"},
		{"an edit, then chat fails", `tagline = 'New', agent = agent || '{"voice":"Cora"}'`, true, 502, "error"},
		{"the archiving", `commercial_lifecycle_status = 'archived'`, false, 502, "error"},
		{"the deletion", `pending_deletion = true`, false, 502, "provisioning"},
		{"a transfer", `owner_uid = 'u2'`, false, 502, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, chat, must := t.Context(), chatProjectStore(t), newAgentChat(), mustSucceed(t)
			must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u2", CreatedAt: 1}))
			change := func() {
				if _, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspace_projects SET "+tc.change+" WHERE project_slug = 'app'"); err != nil {
					t.Error(err)
				}
			}
			if chat.joinRefused = tc.chatFails; tc.chatFails {
				chat.onJoin = change
			} else {
				chat.onIssue = change
			}
			code := agentSetup(t, db, chat)()
			p, err := db.Workspaces.GetProject(ctx, "alice", "app")
			must(err)
			if code != tc.code || p.Agent["status"] != tc.status || (p.Agent["activationId"] != nil) != (code == 200) || strings.Contains(tc.change, "voice") && p.Agent["voice"] != "Cora" {
				t.Fatalf("setup returned %d and left the agent %v", code, p.Agent)
			}
			if stored := agentToken(t, db) != ""; stored != (code == 200) || (chat.live["token-1"] != "") != stored {
				t.Fatalf("token stored %t, live %v", stored, chat.live)
			}
		})
	}
}

func TestPostgresAgentSetupOfACallerThatLeavesIsRecordedAsFailed(t *testing.T) {
	db, chat := chatProjectStore(t), newAgentChat()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	chat.onJoin = leave
	d := PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ChatHost: chat.host(t)}
	if err := d.ProvisionProjectAgent(ctx, "u1", "alice", "app"); err == nil {
		t.Fatal("a setup without a caller succeeded")
	}
	p, err := db.Workspaces.GetProject(t.Context(), "alice", "app")
	mustSucceed(t)(err)
	if p.Agent["status"] != "error" {
		t.Fatalf("the setup left the agent %v", p.Agent)
	}
}

func TestPostgresNextAgentSetupRevokesTokensThatACrashLeft(t *testing.T) {
	ctx, db, chat, must := t.Context(), chatProjectStore(t), newAgentChat(), mustSucceed(t)
	setup := agentSetup(t, db, chat)
	chat.live["token-old"], chat.revokeFails = olderProjectAgentToken, true
	if code := setup(); code != 200 || chat.live["token-old"] == "" {
		t.Fatalf("a setup that revoked nothing returned %d and left %v", code, chat.live)
	}
	chat.revokeFails = false
	if code := setup(); code != 200 || chat.issued != 1 || len(chat.live) != 2 || chat.live["token-1"] == "" || chat.live["token-other"] == "" {
		t.Fatalf("the next setup returned %d, issued %d tokens and left %v", code, chat.issued, chat.live)
	}
	pid, bot, later := "app", agentBot, time.Now().Add(time.Hour).UnixMilli()
	chat.live["token-9"] = projectAgentToken
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + pid, Kind: "project-agent-mattermost", ProjectID: &pid, MattermostUserID: &bot, PersonalToken: "value-9", CreatedAt: &later}))
	if code := setup(); code != 200 || chat.live["token-9"] == "" {
		t.Fatalf("a setup with a token that another writer stored returned %d and left %v", code, chat.live)
	}
}

func TestPostgresAgentSetupNeedsAnAccountOfItsOwn(t *testing.T) {
	for _, tc := range []struct{ name, neighbor, creator string }{
		{"another workspace could own the name", "alice-proj-app", "admin"},
		{"no setup created the account", "alice-b", "someone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, must := t.Context(), chatProjectStore(t), mustSucceed(t)
			_, err := db.Pool().Exec(ctx, "INSERT INTO "+db.Schema()+".users(uid, slug) VALUES ('neighbor', $1)", tc.neighbor)
			must(err)
			chat := newAgentChat()
			chat.creator = tc.creator
			setup := agentSetup(t, db, chat)
			refused := func(token string) {
				t.Helper()
				if code := setup(); code == 200 || chat.issued != 0 || chat.joins != 0 || agentToken(t, db) != token {
					t.Fatalf("setup returned %d, joined %d times, issued %d tokens and stored %q", code, chat.joins, chat.issued, agentToken(t, db))
				}
			}
			refused("")
			pid, bot := "app", agentBot
			must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + pid, Kind: "project-agent-mattermost", ProjectID: &pid, MattermostUserID: &bot, PersonalToken: "value-9"}))
			refused("value-9")
			chat.live["token-9"] = projectAgentToken
			if code := setup(); code != 200 || chat.issued != 0 || agentToken(t, db) != "value-9" || chat.live["token-9"] == "" {
				t.Fatalf("a setup with a working token returned %d, issued %d tokens and left %v", code, chat.issued, chat.live)
			}
		})
	}
}

// claimHooks calls beforeClaim before a setup claims its project and afterClaim
// before it reads the claimed project.
type claimHooks struct {
	*FullPlatformStateAdapter
	beforeClaim, afterClaim func()
}

func (h *claimHooks) RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any, agent map[string]any, secret *platformstate.UserSecret) error {
	if agent["setupId"] == nil {
		return h.FullPlatformStateAdapter.RecordAgentSetup(ctx, p, setup, agent, secret)
	}
	h.beforeClaim()
	err := h.FullPlatformStateAdapter.RecordAgentSetup(ctx, p, setup, agent, secret)
	h.afterClaim()
	return err
}

// lostClaim answers every claim with an error, although it stores it if stored.
type lostClaim struct {
	*FullPlatformStateAdapter
	stored bool
}

func (l lostClaim) RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any, agent map[string]any, secret *platformstate.UserSecret) error {
	if agent["setupId"] != nil && !l.stored {
		return errors.New("connection lost")
	}
	if err := l.FullPlatformStateAdapter.RecordAgentSetup(ctx, p, setup, agent, secret); err != nil || agent["setupId"] == nil {
		return err
	}
	return errors.New("connection lost")
}

func TestPostgresAgentSetupThatLosesItsClaimIsRecordedAsFailed(t *testing.T) {
	for _, stored := range []bool{true, false} {
		db, chat := chatProjectStore(t), newAgentChat()
		setAgent(t, db, `{"enabled":true,"status":"provisioning"}`)
		code := agentSetupOn(t, lostClaim{&FullPlatformStateAdapter{Store: db}, stored}, chat)()
		if agent := projectAgent(t, db); code != 502 || agent["status"] != "error" || chat.issued != 0 {
			t.Errorf("claim stored %t: setup returned %d and left the agent %v", stored, code, agent)
		}
	}
}

func TestPostgresRepeatThatFailsToClaimKeepsTheResultOfTheFinishedSetup(t *testing.T) {
	for name, refuse := range map[string]bool{"claim fails": false, "move refuses the repeat": true} {
		t.Run(name, func(t *testing.T) {
			db, chat := chatProjectStore(t), newAgentChat()
			setAgent(t, db, `{"enabled":true,"status":"provisioning","setupId":"setup-1"}`)
			finish := func() {
				setAgent(t, db, `{"enabled":true,"status":"provisioning","setupId":"setup-1","activationId":"activation-1"}`)
			}
			agentSetupOn(t, finishedMeanwhile{&FullPlatformStateAdapter{Store: db}, refuse, finish}, chat)()
			if agent := projectAgent(t, db); agent["status"] != "provisioning" || agent["activationId"] != "activation-1" || agent["lastError"] != nil {
				t.Fatalf("the repeat left the agent %v", agent)
			}
		})
	}
}

// finishedMeanwhile lets another setup finish right before a repeat fails.
type finishedMeanwhile struct {
	*FullPlatformStateAdapter
	refuse bool
	finish func()
}

func (f finishedMeanwhile) RefuseSetup(ctx context.Context, uid string) error {
	if !f.refuse {
		return f.FullPlatformStateAdapter.RefuseSetup(ctx, uid)
	}
	f.finish()
	return platformstate.ErrUserMoving
}

func (f finishedMeanwhile) RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any, agent map[string]any, secret *platformstate.UserSecret) error {
	if agent["setupId"] == nil {
		return f.FullPlatformStateAdapter.RecordAgentSetup(ctx, p, setup, agent, secret)
	}
	f.finish()
	return errors.New("connection lost")
}

func TestPostgresAgentSetupNeedsCleanupLookupsOnlyWithoutAWorkingToken(t *testing.T) {
	for name, fail := range map[string]func(*agentChat, bool){
		"list fails":  func(c *agentChat, on bool) { c.listFails = on },
		"list hangs":  func(c *agentChat, on bool) { c.listHangs = on },
		"proof fails": func(c *agentChat, on bool) { c.proofFails = on },
	} {
		t.Run(name, func(t *testing.T) {
			db, chat := chatProjectStore(t), newAgentChat()
			d := PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ChatHost: chat.host(t)}
			setup := func(limit time.Duration) error {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				return d.ProvisionProjectAgent(ctx, "u1", "alice", "app")
			}
			fail(chat, true)
			if err := setup(time.Second); err == nil || projectAgent(t, db)["status"] != "error" || chat.issued != 0 {
				t.Fatalf("the first setup: %v, issued %d tokens and left the agent %v", err, chat.issued, projectAgent(t, db))
			}
			fail(chat, false)
			mustSucceed(t)(setup(10 * time.Second))
			fail(chat, true)
			chat.live["token-old"] = projectAgentToken
			err := setup(10 * time.Second)
			if agent := projectAgent(t, db); err != nil || agent["status"] != "provisioning" || agent["activationId"] == nil || agent["lastError"] != nil || chat.issued != 1 || len(chat.live) != 3 {
				t.Fatalf("the repeat: %v, left the agent %v, live %v", err, agent, chat.live)
			}
		})
	}
}

func TestPostgresAgentOfAProjectArchivedDuringARepeatRunsAgainAfterTheRestore(t *testing.T) {
	ctx, db, chat, must := t.Context(), chatProjectStore(t), newAgentChat(), mustSucceed(t)
	setup := agentSetup(t, db, chat)
	if code := setup(); code != 200 {
		t.Fatalf("the first setup returned %d", code)
	}
	mark := func(status string) {
		_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspace_projects SET commercial_lifecycle_status = $1 WHERE project_slug = 'app'", status)
		must(err)
	}
	serves := func() bool {
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		return usersnapshot.ProjectServes(*p, agentToken(t, db) != "")
	}
	chat.onJoin = func() { mark("archived") }
	if code := setup(); code != 200 || serves() {
		t.Fatalf("the repeat returned %d, and the archived project's agent runs %t", code, serves())
	}
	mark("active")
	if agent := projectAgent(t, db); !serves() || agent["status"] != "provisioning" || agent["activationId"] == nil {
		t.Fatalf("after the restore the agent does not run: %v", agent)
	}
}

func TestPostgresAgentSetupKeepsATokenThatAnotherWriterStoresMeanwhile(t *testing.T) {
	ctx, db, chat, must := t.Context(), chatProjectStore(t), newAgentChat(), mustSucceed(t)
	setup := agentSetup(t, db, chat)
	if code := setup(); code != 200 {
		t.Fatalf("the first setup returned %d", code)
	}
	chat.onJoin = func() {
		pid, bot, now := "app", agentBot, time.Now().UnixMilli()
		chat.mu.Lock()
		chat.live["token-9"] = projectAgentToken
		chat.mu.Unlock()
		must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + pid, Kind: "project-agent-mattermost", ProjectID: &pid, MattermostUserID: &bot, PersonalToken: "value-9", CreatedAt: &now}))
	}
	if code := setup(); code != 200 || agentToken(t, db) != "value-9" || chat.live["token-9"] == "" {
		t.Fatalf("setup returned %d, stored %s and left %v", code, agentToken(t, db), chat.live)
	}
}

func TestPostgresAgentSetupKeepsAnEditRightBeforeItsClaim(t *testing.T) {
	db, chat := chatProjectStore(t), newAgentChat()
	edit := func() {
		if _, err := db.Pool().Exec(t.Context(), "UPDATE "+db.Schema()+`.workspace_projects SET agent = agent || '{"voice":"Cora"}', revision = revision + 1 WHERE project_slug = 'app'`); err != nil {
			t.Error(err)
		}
	}
	code := agentSetupOn(t, &claimHooks{&FullPlatformStateAdapter{Store: db}, edit, func() {}}, chat)()
	if agent := projectAgent(t, db); code != 200 || agent["voice"] != "Cora" || agent["activationId"] == nil || agentToken(t, db) == "" {
		t.Fatalf("setup returned %d and left the agent %v", code, agent)
	}
}

func TestPostgresRefusedRepeatDoesNotFailTheRunningAgentSetup(t *testing.T) {
	db, chat, must := chatProjectStore(t), newAgentChat(), mustSucceed(t)
	setup, repeat, started := agentSetup(t, db, chat), 0, false
	chat.onJoin = func() {
		if started {
			return
		}
		started = true
		must(db.Users.SetFence(t.Context(), "u1", "migration", map[string]any{"operationId": "move", "state": "preparing", "startedAt": 100}, "absent"))
		repeat = setup()
		if agent := projectAgent(t, db); agent["status"] != "error" {
			t.Errorf("the refused repeat left the agent %v", agent)
		}
		_, err := db.Pool().Exec(t.Context(), "UPDATE "+db.Schema()+".users SET migration_marker = NULL WHERE uid = 'u1'")
		must(err)
	}
	code := setup()
	if agent := projectAgent(t, db); code != 200 || repeat != 409 || agent["status"] != "provisioning" || agent["lastError"] != nil || agent["activationId"] == nil || agentToken(t, db) == "" {
		t.Fatalf("the setup returned %d and its repeat %d; agent %v", code, repeat, agent)
	}
}

func setAgent(t *testing.T, db *platformstate.Store, agent string) {
	t.Helper()
	_, err := db.Pool().Exec(t.Context(), "UPDATE "+db.Schema()+".workspace_projects SET agent = $1::jsonb WHERE project_slug = 'app'", agent)
	mustSucceed(t)(err)
}

func projectAgent(t *testing.T, db *platformstate.Store) map[string]any {
	t.Helper()
	p, err := db.Workspaces.GetProject(t.Context(), "alice", "app")
	mustSucceed(t)(err)
	return p.Agent
}

func checkOneAgentToken(t *testing.T, db *platformstate.Store, chat *agentChat, older, newer int) {
	t.Helper()
	p, err := db.Workspaces.GetProject(t.Context(), "alice", "app")
	mustSucceed(t)(err)
	stored := strings.Replace(agentToken(t, db), "value", "token", 1)
	if older != 200 || newer != 200 || chat.live[stored] == "" || chat.live["token-other"] == "" || len(chat.live) != 2 {
		t.Errorf("the older setup returned %d and the newer one %d; stored %s, live %v", older, newer, stored, chat.live)
	}
	if p.Agent["status"] != "provisioning" || p.Agent["activationId"] == nil || p.Agent["lastError"] != nil {
		t.Errorf("the setups left the agent %v", p.Agent)
	}
}

func TestPostgresNewerAgentSetupFinishesDuringAnOlderOne(t *testing.T) {
	for _, step := range []string{"before the claim", "after the claim", "join", "list", "issue"} {
		t.Run(step, func(t *testing.T) {
			db, chat := chatProjectStore(t), newAgentChat()
			newer, started := 0, false
			var setup func() int
			during := func(at string) func() {
				return func() {
					if at == step && !started {
						started = true
						newer = setup()
					}
				}
			}
			chat.onJoin, chat.onList, chat.onIssue = during("join"), during("list"), during("issue")
			store := &claimHooks{&FullPlatformStateAdapter{Store: db}, during("before the claim"), during("after the claim")}
			setup = agentSetupOn(t, store, chat)
			older := setup()
			checkOneAgentToken(t, db, chat, older, newer)
		})
	}
}

func TestPostgresOvertakenAgentSetupReportsTheFailureOfTheNewerOne(t *testing.T) {
	for _, step := range []string{"before the claim", "after the claim", "issue"} {
		t.Run(step, func(t *testing.T) {
			db, chat := chatProjectStore(t), newAgentChat()
			newer, started := 0, false
			var setup func() int
			during := func(at string) func() {
				return func() {
					if at == step && !started {
						started, chat.joinRefused = true, true
						newer = setup()
						chat.joinRefused = false
					}
				}
			}
			chat.onIssue = during("issue")
			setup = agentSetupOn(t, &claimHooks{&FullPlatformStateAdapter{Store: db}, during("before the claim"), during("after the claim")}, chat)
			older := setup()
			p, err := db.Workspaces.GetProject(t.Context(), "alice", "app")
			mustSucceed(t)(err)
			if older != 502 || newer != 502 || p.Agent["status"] != "error" || agentToken(t, db) != "" || len(chat.live) != 1 {
				t.Fatalf("the older setup returned %d and the newer one %d; agent %v, live %v", older, newer, p.Agent, chat.live)
			}
		})
	}
}

func TestPostgresOlderAgentSetupFinishesDuringANewerOne(t *testing.T) {
	for _, step := range []string{"before the claim", "after the claim", "join", "list", "issue"} {
		t.Run(step, func(t *testing.T) {
			db, chat := chatProjectStore(t), newAgentChat()
			paused, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			wait := func(c <-chan struct{}, problem string) {
				select {
				case <-c:
				case <-time.After(10 * time.Second):
					t.Error(problem)
				}
			}
			started, resumed, older := false, false, 0
			during := func(at string) func() {
				return func() {
					switch {
					case at == step && !started:
						started = true
						close(paused)
						wait(release, "the newer setup issued no token while the older one waited")
					case at == "issue" && started && !resumed:
						resumed = true
						resume()
						wait(done, "the older setup did not finish")
					}
				}
			}
			chat.onJoin, chat.onList, chat.onIssue = during("join"), during("list"), during("issue")
			setup := agentSetupOn(t, &claimHooks{&FullPlatformStateAdapter{Store: db}, during("before the claim"), during("after the claim")}, chat)
			go func() { defer close(done); older = setup() }()
			defer func() { resume(); <-done }()
			wait(paused, "the older setup never reached its step")
			newer := setup()
			if t.Failed() {
				return
			}
			checkOneAgentToken(t, db, chat, older, newer)
		})
	}
}

func TestPostgresFailedAgentSetupRemovesAnErasedOwnersAccount(t *testing.T) {
	for creator, removed := range map[string]bool{"admin": true, "someone": false} {
		t.Run("created by "+creator, func(t *testing.T) {
			ctx, db, chat := t.Context(), chatProjectStore(t), newAgentChat()
			chat.creator, chat.joinRefused = creator, true
			setup := agentSetup(t, db, chat)
			if code := setup(); code == 200 || chat.accountRemoved {
				t.Fatalf("a refused join returned %d, active owner's account removed %t", code, chat.accountRemoved)
			}
			erased := false
			chat.onCreate = func() {
				_, err := db.Pool().Exec(ctx, "DELETE FROM "+db.Schema()+".users WHERE uid = 'u1'")
				erased = err == nil
			}
			if code := setup(); code == 200 || !erased || chat.accountRemoved != removed {
				t.Fatalf("setup returned %d, owner erased %t, account removed %t", code, erased, chat.accountRemoved)
			}
		})
	}
}

func TestPostgresAgentSetupThatAMoveOvertakesKeepsTheRoster(t *testing.T) {
	for _, tc := range []struct {
		name, start string
		token       string
		chat        int
		status      int
		code, agent string
		before      string
	}{
		{"chat fails for a running agent", "/api/v4/bots", "fixture-old", 500, 502, "project_agent_failed", "ready", `{"enabled":true,"status":"ready","activationId":"activation-1"}`},
		{"chat fails for a new agent", "/api/v4/bots", "", 500, 502, "project_agent_failed", "error", `{"enabled":true,"status":"provisioning"}`},
		{"token is issued", "/api/v4/users/abcdefghijklmnopqrstuvwxyz/tokens", "", 200, 409, "owner_moving", "error", `{"enabled":true,"status":"provisioning"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, must := t.Context(), chatProjectStore(t), mustSucceed(t)
			pid := "app"
			secretID := platformstate.ProjectAgentSecretPrefix + pid
			setAgent(t, db, tc.before)
			if tc.token != "" {
				must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: secretID, Kind: "project-agent-mattermost", ProjectID: &pid, PersonalToken: tc.token}))
			}
			chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/tokens") {
					return projectResponse(200, `[]`), nil
				}
				if r.URL.Path == "/api/v4/bots/"+agentBot {
					return projectResponse(200, `{"owner_id":"admin","description":"Project agent"}`), nil
				}
				if r.URL.Path == "/api/v4/users/me" {
					return projectResponse(200, `{"id":"admin"}`), nil
				}
				status := 200
				if r.URL.Path == tc.start {
					must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "move", "state": "preparing", "startedAt": 100}, "absent"))
					status = tc.chat
				} else if tc.chat != 200 {
					status = tc.chat
				}
				return projectResponse(status, `{"id":"token-1","user_id":"abcdefghijklmnopqrstuvwxyz","token":"fixture"}`), nil
			})}})
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ChatHost: chat})
			if r := productCall(h, "POST", "/workspaces/alice/projects/app/agent/sync", `{"actorUid":"u1","provision":true}`); r.Code != tc.status || !strings.Contains(r.Body.String(), tc.code) {
				t.Fatalf("setup returned %d %s", r.Code, r.Body)
			}
			p, err := db.Workspaces.GetProject(ctx, "alice", "app")
			must(err)
			secret, err := db.Secrets.Get(ctx, "u1", secretID)
			must(err)
			if p.Agent["status"] != tc.agent || tc.agent == "ready" && p.Agent["activationId"] != "activation-1" || (secret != nil) != (tc.token != "") {
				t.Fatalf("setup during the move left agent %v and a token %t", p.Agent, secret != nil)
			}
		})
	}
}

func TestPostgresClosedAccountReceivesNoProject(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, path, body string, status int, contains string) {
		t.Helper()
		if r := productCall(h, method, "/workspaces/alice/projects"+path, body); r.Code != status || !strings.Contains(r.Body.String(), contains) {
			t.Fatalf("%s %s %s returned %d %s; want %d %s", method, path, body, r.Code, r.Body, status, contains)
		}
	}
	lifecycle := func(uid, status string) {
		t.Helper()
		must(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{"status": status}}, nil))
	}
	refused := func(uid string) {
		t.Helper()
		owner := `"ownerUid":"` + uid + `"`
		call("POST", "", `{"projectSlug":"new",`+owner+`}`, 403, "account_inactive")
		call("POST", "", `{"projectSlug":"app",`+owner+`}`, 403, "account_inactive")
		call("PATCH", "/app", `{`+owner+`}`, 403, "account_inactive")
		call("POST", "", `{"projectSlug":"new"}`, 403, "account_inactive")
		created, err := db.Workspaces.GetProject(ctx, "alice", "new")
		must(err)
		app, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		if created != nil || app.OwnerUID != "u1" {
			t.Fatalf("%s received a project: %+v, %+v", uid, created, app)
		}
	}
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u2", CreatedAt: 1}))
	for _, status := range []string{"suspended", "deletion_scheduled", "erasing"} {
		lifecycle("u2", status)
		refused("u2")
	}
	must(db.Users.SetFence(ctx, "u2", "migration", map[string]any{"operationId": "left-behind", "state": "preparing", "startedAt": 100}, "absent"))
	refused("u2")
	refused("erased")
	refused("")
	call("PATCH", "/app", `{"ownerUid":null}`, 403, "account_inactive")

	must(db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "op", "state": "preparing", "startedAt": 100}, "absent"))
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u0", CreatedAt: 1}))
	lifecycle("u0", "suspended")
	refused("u0")
	refused("u2")
	refused("")
	call("POST", "", `{"projectSlug":"app","recipe":"static"}`, 409, "owner_moving")
	must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, nil))

	must(db.Users.SetFence(ctx, "u2", "migration", platformstate.Clear, nil))
	lifecycle("u2", "active")
	lifecycle("u1", "deletion_scheduled")
	call("POST", "", `{"projectSlug":"app","ownerUid":"u1","recipe":"static"}`, 201, "static")
	call("PATCH", "/app", `{"commercialLifecycleStatus":"archived"}`, 200, "archived")
	call("PATCH", "/app", `{"ownerUid":"u2"}`, 200, `"u2"`)
}

func TestPostgresProjectTransfersLockTheirOwnersInOneOrder(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	store := &FullPlatformStateAdapter{Store: db}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u2", CreatedAt: 1}))
	for _, tc := range []struct {
		name, from, to string
		transfer       func(revision string) error
	}{
		{"put", "u1", "u2", func(string) error {
			return store.PutWorkspaceProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u2"})
		}},
		{"patch", "u2", "u1", func(revision string) error {
			return store.PatchWorkspaceProject(ctx, "alice", "app", map[string]any{"ownerUid": "u1"}, revision)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := mustSucceed(t)
			_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspace_projects SET owner_uid = $1 WHERE project_slug = 'app'", tc.from)
			must(err)
			p, err := db.Workspaces.GetProject(ctx, "alice", "app")
			must(err)
			blocker, err := db.Pool().Begin(ctx)
			must(err)
			defer func() { _ = blocker.Rollback(ctx) }()
			_, err = blocker.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users WHERE uid = 'u1' FOR UPDATE")
			must(err)
			done := make(chan error, 1)
			go func() { done <- tc.transfer(p.Revision) }()
			waitForLock(t, db, 1, func() bool { return false })
			if _, err := blocker.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users WHERE uid = 'u2' FOR UPDATE NOWAIT"); err != nil {
				t.Fatalf("the transfer holds the second owner while it waits for the first: %v", err)
			}
			must(blocker.Rollback(ctx))
			must(<-done)
			p, err = db.Workspaces.GetProject(ctx, "alice", "app")
			must(err)
			if p.OwnerUID != tc.to {
				t.Fatalf("project went to %s", p.OwnerUID)
			}
		})
	}
}

// waitForLock returns once so many transactions wait for a lock, or finished
// reports true. The timeout also covers a pool without a free connection.
func waitForLock(t *testing.T, db *platformstate.Store, want int, finished func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for waiting := 0; waiting < want && !finished(); time.Sleep(5 * time.Millisecond) {
		if err := db.Pool().QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'", db.Schema()).Scan(&waiting); err != nil {
			t.Fatalf("no transaction waited for a lock: %v", err)
		}
	}
}

// overtake starts late, waits until it needs the locked user, and commits change
// before it lets late go on.
func overtake(t *testing.T, db *platformstate.Store, uid string, late func(), change string) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	blocker, err := db.Pool().Begin(ctx)
	must(err)
	defer func() { _ = blocker.Rollback(ctx) }()
	_, err = blocker.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users WHERE uid = $1 FOR UPDATE", uid)
	must(err)
	done := make(chan struct{})
	go func() { defer close(done); late() }()
	defer func() {
		_ = blocker.Rollback(ctx)
		<-done
	}()
	waitForLock(t, db, 1, func() bool { return false })
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = db.Pool().Exec(bounded, change)
	must(err)
}

func TestPostgresSetupAgainLeavesAProjectThatChangedMeanwhile(t *testing.T) {
	for _, change := range []string{"tagline = 'New'", "owner_uid = 'u2'"} {
		t.Run(change, func(t *testing.T) {
			ctx, db := t.Context(), removalStore(t)
			update := func(set string) string {
				return "UPDATE " + db.Schema() + ".workspace_projects SET " + set + " WHERE project_slug = 'app'"
			}
			if _, err := db.Pool().Exec(ctx, update("provisioning_state = 'failed'")); err != nil {
				t.Fatal(err)
			}
			if err := db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u2", CreatedAt: 1}); err != nil {
				t.Fatal(err)
			}
			retrier := projects.NewProductProjectRetryHandler(projects.ProjectsDeps{Store: &projects.PlatformStateProjectsStore{Store: db}})
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ProjectRetrier: retrier})
			var answer *httptest.ResponseRecorder
			overtake(t, db, "u1", func() {
				answer = productCall(h, "POST", "/workspaces/alice/projects/app/retry-provisioning", `{"actorUid":"u1"}`)
			}, update(change))
			if answer.Code != 409 || !strings.Contains(answer.Body.String(), "project_not_retryable") {
				t.Fatalf("returned %d %s", answer.Code, answer.Body)
			}
			if p, err := db.Workspaces.GetProject(ctx, "alice", "app"); err != nil || *p.ProvisioningState != "failed" || p.ProvisioningError != nil {
				t.Fatalf("the late setup changed the project: %+v, %v", p, err)
			}
		})
	}
}

func TestPostgresPutsThatRaceForOneProjectCheckTheOwnerTheyFind(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	store := &FullPlatformStateAdapter{Store: db}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, uid := range []string{"u2", "u3"} {
		must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	}
	must(db.Users.SetFence(ctx, "u2", "migration", map[string]any{"operationId": "op", "state": "preparing", "startedAt": 100}, "absent"))
	for _, tc := range []struct {
		slug, late, status string
		refused            error
	}{
		{"app", "u3", "active", platformstate.ErrUserMoving},
		{"app", "u1", "active", platformstate.ErrUserMoving},
		{"app", "u1", "suspended", platformstate.ErrAccountInactive},
		{"fresh", "u3", "active", platformstate.ErrUserMoving},
	} {
		t.Run(tc.slug+" to "+tc.status+" "+tc.late, func(t *testing.T) {
			must(db.Users.Patch(ctx, tc.late, map[string]any{"accountLifecycle": map[string]any{"status": tc.status}}, nil))
			if tc.slug == "app" {
				_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspace_projects SET owner_uid='u1' WHERE project_slug='app'")
				must(err)
			}
			var late error
			overtake(t, db, tc.late, func() {
				late = store.PutWorkspaceProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": tc.slug, "ownerUid": tc.late})
			}, "INSERT INTO "+db.Schema()+".workspace_projects (workspace_slug, project_slug, owner_uid) VALUES ('alice', '"+tc.slug+"', 'u2') ON CONFLICT (workspace_slug, project_slug) DO UPDATE SET owner_uid = 'u2'")
			if !errors.Is(late, tc.refused) {
				t.Fatalf("the late put returned %v, want %v", late, tc.refused)
			}
			p, err := db.Workspaces.GetProject(ctx, "alice", tc.slug)
			must(err)
			if p.OwnerUID != "u2" {
				t.Fatalf("project belongs to %s", p.OwnerUID)
			}
		})
	}
}

func TestPostgresAgentSetupThatALifecycleChangeOvertakes(t *testing.T) {
	const bot, tokenID = "abcdefghijklmnopqrstuvwxyz", "tokenidtokenidtokenidtoken"
	closing := func(ctx context.Context, db *platformstate.Store) error {
		_, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: "u1", Actor: "fixture", Now: time.Now().UnixMilli()})
		return err
	}
	suspension := func(ctx context.Context, db *platformstate.Store) error {
		return db.Users.Patch(ctx, "u1", map[string]any{"accountLifecycle": map[string]any{"status": "suspended"}}, nil)
	}
	moving := func(ctx context.Context, db *platformstate.Store) error {
		return db.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "op", "state": "preparing", "startedAt": 100}, "absent")
	}
	erased := func(ctx context.Context, db *platformstate.Store) error {
		_, err := db.Pool().Exec(ctx, "DELETE FROM "+db.Schema()+".users WHERE uid = 'u1'")
		return err
	}
	reassigned := func(ctx context.Context, db *platformstate.Store) error {
		if err := erased(ctx, db); err != nil {
			return err
		}
		_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".users SET slug = 'alice' WHERE uid = 'neighbor'")
		return err
	}
	closingShared := func(ctx context.Context, db *platformstate.Store) error {
		if err := closing(ctx, db); err != nil {
			return err
		}
		_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".users SET slug = 'alice-proj-app' WHERE uid = 'neighbor'")
		return err
	}
	for _, tc := range []struct {
		name         string
		change       func(context.Context, *platformstate.Store) error
		neighbor     string
		revokeStatus int
		status       int
		code         string
		botRemoved   bool
	}{
		{"closing", closing, "alice-b", 200, 403, "account_inactive", true},
		{"closing, revocation fails", closing, "alice-b", 500, 403, "account_inactive", true},
		{"closing, a neighbor could own the name", closingShared, "alice-b", 200, 403, "account_inactive", false},
		{"erased", erased, "alice-b", 200, 403, "account_inactive", true},
		{"erased, a new owner has the address", reassigned, "alice-b", 200, 403, "account_inactive", false},
		{"suspension", suspension, "alice-b", 200, 403, "account_inactive", false},
		{"move", moving, "alice-b", 200, 409, "owner_moving", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, must := t.Context(), chatProjectStore(t), mustSucceed(t)
			pid := "app"
			must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "neighbor", CreatedAt: 1}))
			_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".users SET slug = $1 WHERE uid = 'neighbor'", tc.neighbor)
			must(err)
			var revoked, gone bool
			chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch request := r.Method + " " + r.URL.Path; {
				case request == "GET /api/v4/users/"+bot+"/tokens":
					return projectResponse(200, `[]`), nil
				case request == "POST /api/v4/users/"+bot+"/tokens":
					must(tc.change(ctx, db))
				case request == "POST /api/v4/users/tokens/revoke":
					body, err := io.ReadAll(r.Body)
					must(err)
					revoked = strings.Contains(string(body), tokenID)
					return projectResponse(tc.revokeStatus, `{}`), nil
				case request == "GET /api/v4/bots/"+bot:
					return projectResponse(200, `{"owner_id":"admin","description":"Project agent"}`), nil
				case request == "GET /api/v4/users/me":
					return projectResponse(200, `{"id":"admin"}`), nil
				case request == "DELETE /api/v4/users/"+bot:
					gone = true
				case r.Method == "DELETE":
					t.Errorf("unexpected %s", request)
				}
				return projectResponse(200, `{"id":"`+tokenID+`","user_id":"`+bot+`","token":"fixture"}`), nil
			})}})
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ChatHost: chat})
			if r := productCall(h, "POST", "/workspaces/alice/projects/app/agent/sync", `{"actorUid":"u1","provision":true}`); r.Code != tc.status || !strings.Contains(r.Body.String(), tc.code) {
				t.Fatalf("setup returned %d %s", r.Code, r.Body)
			}
			secret, err := db.Secrets.Get(ctx, "u1", platformstate.ProjectAgentSecretPrefix+pid)
			must(err)
			if secret != nil || !revoked || gone != tc.botRemoved {
				t.Fatalf("token stored %t, revoked %t; chat account removed %t", secret != nil, revoked, gone)
			}
			body := `{"kind":"project-agent-mattermost","projectId":"app","mattermostUserId":"` + bot + `","personalToken":"fixture"}`
			if r := productCall(h, "PUT", "/users/u1/secrets/"+platformstate.ProjectAgentSecretPrefix+pid, body); r.Code != tc.status || !strings.Contains(r.Body.String(), tc.code) {
				t.Fatalf("storing a token returned %d %s", r.Code, r.Body)
			}
		})
	}
}

func TestPostgresProjectChangesReportABusyOwner(t *testing.T) {
	ctx, db := t.Context(), removalStore(t)
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
	})}, Token: func() string { return "fixture" }})
	if err != nil {
		t.Fatal(err)
	}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	blocker, err := db.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	var waiting sync.WaitGroup
	for _, c := range []struct{ method, path, body string }{
		{"POST", "", `{"projectSlug":"new","ownerUid":"u1"}`},
		{"DELETE", "/app", ""},
		{"POST", "/app/archive", ""},
		{"POST", "/app/agent/sync", `{"actorUid":"u1","provision":true}`},
	} {
		waiting.Go(func() {
			r := productCall(h, c.method, "/workspaces/alice/projects"+c.path, c.body)
			if r.Code != 503 || !strings.Contains(r.Body.String(), "store_busy") || r.Header().Get("Retry-After") != "5" {
				t.Errorf("%s %s behind a lock returned %d %s", c.method, c.path, r.Code, r.Body)
			}
		})
	}
	waiting.Wait()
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
		waitForLock(t, db, waiting, func() bool { return len(done) > 0 })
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
