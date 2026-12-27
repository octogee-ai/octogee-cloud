package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const migrationOwnerMMID = "abcdefghijklmnopqrstuvwxyz"

func migrationFixture() (*anchorFixture, middleware.BoundTenant, middleware.BoundTenant) {
	store, src := snapshotFixture()
	src.GatewayID, src.PodName = "shared-a", "octogee-gateway-shared-a-0"
	store.users["u1"].Gateway.GatewayID = src.GatewayID
	owner := migrationOwnerMMID
	store.users["u1"].MattermostUserID = &owner
	store.assignments = map[string][]platformstate.GatewayAssignment{"shared-a": {{GatewayID: src.GatewayID, UID: "u1", Slug: "alice", Epoch: 2}}}
	store.roots = map[string]*platformstate.GatewayRoot{"shared-a": {GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1}}
	store.fleet = map[string]*platformstate.FleetRegistryRecord{"shared-a": {GatewayID: "shared-a", Lifecycle: "serving", Release: 1}}
	dst := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-b", PodName: "octogee-gateway-shared-b-0", PodUID: "p2"}
	store.roots["shared-b"] = &platformstate.GatewayRoot{GatewayID: "shared-b", GatewayClass: "shared", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1}
	store.fleet["shared-b"] = &platformstate.FleetRegistryRecord{GatewayID: "shared-b", Lifecycle: "serving", Release: 1}
	started := int64(800000)
	op := &platformstate.OperationRecord{ID: "test", Kind: "migrate-user", Status: "running", StartedAt: &started, Input: recoveryObject{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}}
	a := &store.assignments["shared-a"][0]
	a.State, a.Source, a.CreatedAt, a.UpdatedAt, a.UpdatedByOperationID = "quiescing", "onboarding", 3, 900000, &op.ID
	store.users["u1"].Fences.Migration = recoveryObject{"state": "moving", "operationId": op.ID, "startedAt": started}
	row := agentRow{Kind: "agent", AgentID: "octogee-alice-coach", StoreID: "11111111-aaaa-bbbb-cccc-dddddddddddd", Schema: "coach", GatewayID: &a.GatewayID, AssignmentEpoch: &a.Epoch, RecordedAt: 200}
	return &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store, operation: op}, rows: []agentRow{row}}, src, dst
}

func anchorCall(t *testing.T, store FleetBrokerStore, b middleware.BoundTenant, body recoveryObject, status int) recoveryObject {
	t.Helper()
	path := "/agent-anchors/read"
	if _, ok := body["anchors"]; ok {
		path = "/agent-anchors/report"
	}
	body["gatewayId"], body["revisionId"], body["slug"] = b.GatewayID, b.GatewayID, "alice"
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	deps := FleetDeps{Store: store, Now: func() time.Time { return time.UnixMilli(1000000) }}
	if pg, ok := store.(*PlatformStateFleetStore); ok {
		enforcement := middleware.TenantEnforcementOptions{Store: &middleware.PlatformStateTenantAdapter{Store: pg.Store}}
		h := middleware.NewTenantEnforcementMiddleware(enforcement, http.StripPrefix("/internal/fleet", NewHandler(deps)))
		req := httptest.NewRequest(http.MethodPost, "/internal/fleet"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), b)))
		if res.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", path, res.Code, status, res.Body.String())
		}
		var result recoveryObject
		if status != http.StatusNoContent {
			if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	return postFleet(t, deps, b, path, string(raw), status)
}

func postgresHandoff(t *testing.T, scenario string) (*PlatformStateFleetStore, middleware.BoundTenant, middleware.BoundTenant, agentRow, agentRow) {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "migration-anchor-fixture")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("migration_anchors_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	check(err)
	t.Cleanup(func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) })
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	store := &PlatformStateFleetStore{Store: db}
	f, src, dst := migrationFixture()
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: recoveryObject{}, CreatedAt: int64(1), ProvisioningStartedAt: int64(2)}))
	a := f.assignments[src.GatewayID][0]
	isolated := scenario != "shared"
	if isolated {
		src.GatewayID = "alice-s-12345678"
		src.PodName = "octogee-gateway-" + src.GatewayID + "-6d9b7bbd6-qqq4p"
		src.PodUID = "335be102-0000-0000-0000-000000000000"
		src.OwnerUID = "u1"
		f.operation.Input["fromGatewayId"] = src.GatewayID
		a.GatewayID, a.State, a.UpdatedByOperationID = src.GatewayID, "serving", nil
	}
	if scenario == "returning" {
		f.operation.ID = "builder-return-" + src.GatewayID + "-g3"
		f.operation.Input["source"] = "builder-activation-lease"
		f.users["u1"].Fences.Migration["operationId"] = f.operation.ID
		a.State, a.UpdatedByOperationID = "quiescing", &f.operation.ID
		check(db.Users.SetActivationLease(ctx, "u1", recoveryObject{"leaseId": "lease", "targetGatewayId": src.GatewayID, "generation": 3, "status": "returning", "returnOperationId": f.operation.ID}, platformstate.ActivationLeaseFence{}))
	}
	for _, gw := range []string{src.GatewayID, dst.GatewayID} {
		root := recoveryObject{"gatewayId": gw, "createdAt": int64(1), "createdBy": "op", "updatedAt": int64(1), "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		runtime := recoveryObject{"gatewayId": gw, "release": 1, "lifecycle": "serving", "createdAt": int64(1), "runtime": "cluster", "helm": recoveryObject{}, "heartbeat": recoveryObject{}, "lastError": recoveryObject{}}
		if isolated && gw == src.GatewayID {
			root["gatewayClass"], root["ownerUid"], root["builderSlug"], root["liveRelease"] = "isolated", src.OwnerUID, "alice", 1
			if scenario == "returning" {
				root["allocation"] = recoveryObject{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease", "generation": 3, "claimedByUid": "u1"}
			}
			runtime["kubernetes"] = recoveryObject{"observedAt": 990000, "status": "ready", "totalPods": 1, "pods": []any{recoveryObject{"name": src.PodName, "uid": src.PodUID}}}
		}
		check(db.Gateways.CreateRoot(ctx, root))
		check(db.FleetRegistry.Create(ctx, runtime))
	}
	check(db.Journal.CreateOperation(ctx, recoveryObject{"id": f.operation.ID, "status": "running", "kind": "migrate-user", "createdAt": int64(3), "createdBy": "fixture", "startedAt": int64(800000), "input": f.operation.Input}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, a); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", recoveryObject{"gatewayId": src.GatewayID, "gatewayAssignedAt": int64(3)}, nil)
	}))
	check(db.Users.Patch(ctx, "u1", recoveryObject{"mattermostUserId": migrationOwnerMMID}, nil))
	check(db.Users.SetFence(ctx, "u1", "migration", f.users["u1"].Fences.Migration, nil))
	row := f.rows[0]
	row.GatewayID = &src.GatewayID
	if scenario == "returning" {
		gen := 3
		row.Generation, row.AssignmentEpoch = &gen, nil
	}
	check(db.AgentStores.Put(ctx, "u1", row))
	project := row
	project.AgentID = "octogee-alice-proj-app1-coach"
	project.StoreID = "22222222-aaaa-bbbb-cccc-dddddddddddd"
	project.Schema = "project"
	check(db.AgentStores.Put(ctx, "u1", project))
	check(db.Workspaces.Put(ctx, recoveryObject{"slug": "alice", "id": "alice", "ownerUid": "u1", "updatedAt": int64(1)}))
	check(db.Workspaces.PutProject(ctx, recoveryObject{
		"workspaceSlug": "alice", "projectSlug": "app1", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app1",
		"provisioningState": "active", "visibility": "private", "checkoutEnabled": true, "status": "archived", "archived": true,
		"agent": recoveryObject{"enabled": true}, "commercialLifecycleStatus": "archived", "updatedAt": int64(1),
	}))
	return store, src, dst, row, project
}
func TestPostgresBuilderReturn(t *testing.T) {
	store, src, dst, row, project := postgresHandoff(t, "isolated")
	read := recoveryObject{"migrationId": "mig-test", "uid": "u1"}
	got := anchorCall(t, store, src, read, 200)
	if !sameRecoveryValue(got["anchors"], []any{anchorWire(row), anchorWire(project)}) || !sameRecoveryValue(got["archivedAgentIds"], []string{project.AgentID}) {
		t.Fatal(got)
	}
	anchorCall(t, store, dst, read, 403)
	src.PodUID = "335be102-0000-0000-0000-000000000001"
	anchorCall(t, store, src, read, 403)
}

func TestPostgresHandoffRetainsInactiveProjectWithoutActivatingIt(t *testing.T) {
	for _, class := range []string{"shared", "isolated"} {
		t.Run(class, func(t *testing.T) {
			store, src, dst, coach, project := postgresHandoff(t, class)
			err := store.Store.Workspaces.PatchProject(t.Context(), "alice", "app1", recoveryObject{
				"status": "building", "archived": false, "commercialLifecycleStatus": "active",
				"agent": recoveryObject{"enabled": true, "status": "error"},
			}, "")
			if err != nil {
				t.Fatal(err)
			}
			read := recoveryObject{"uid": "u1"}
			if class == "isolated" {
				read["migrationId"] = "mig-test"
			}
			got := anchorCall(t, store, src, read, 200)
			if got["archivedAgentIds"] != nil || !sameRecoveryValue(got["anchors"], []any{anchorWire(coach), anchorWire(project)}) {
				t.Fatalf("lost or archived live store: %v", got)
			}
			if !sameRecoveryValue(got["inactiveProjectAgentIds"], []string{project.AgentID}) {
				t.Fatal("failed activation required a runtime entry", got)
			}
			if class == "isolated" {
				// The receiver cannot take custody until the assignment is quiesced.
				anchorCall(t, store, dst, read, 403)
				return
			}
			target := anchorCall(t, store, dst, recoveryObject{"migrationId": "mig-test"}, 200)
			if !sameRecoveryValue(target["inactiveProjectAgentIds"], []string{project.AgentID}) {
				t.Fatal("target activation scope changed", target)
			}
			anchorCall(t, store, dst, recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "quiescing", "migration": target["migration"], "anchors": []any{anchorWire(coach)}, "configuredAgentIds": []string{coach.AgentID}}, 204)
			stores, err := store.Store.AgentStores.List(t.Context(), "u1")
			if err != nil || len(stores) != 2 {
				t.Fatal("partial target report pruned retained project", err)
			}
		})
	}
}

// Mirrors fleet-broker-client.ts readAgentAnchors({slug,migrationId}) and
// agent-anchor-record.ts reportAgentAnchors({uid,slug,...,migration}).
func TestPostgresProvisionerMigrationAnchors(t *testing.T) {
	store, src, dst, row, project := postgresHandoff(t, "shared")
	db := store.Store
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := recoveryObject{"migrationId": "mig-test"}
	result := anchorCall(t, store, dst, read, 200)
	m := asObject(result["migration"])
	if !sameRecoveryValue(m, recoveryObject{"migrationId": "mig-test", "claimStartedAt": 800000, "sourceGatewayId": "shared-a", "sourceEpoch": 2}) ||
		!sameRecoveryValue(result["assignment"], recoveryObject{"uid": "u1", "epoch": 2, "state": "quiescing"}) || result["sharedToShared"] != true || result["mattermostUserId"] != migrationOwnerMMID ||
		!sameRecoveryValue(result["anchors"], []any{anchorWire(row), anchorWire(project)}) {
		t.Fatal(result)
	}
	current := anchorCall(t, store, src, recoveryObject{"uid": "u1"}, 200)
	for _, receipt := range []recoveryObject{result, current} {
		if !sameRecoveryValue(receipt["archivedAgentIds"], []string{project.AgentID}) {
			t.Fatal(receipt)
		}
	}
	if !sameRecoveryValue(current["migration"], m) || current["sharedToShared"] != nil || current["mattermostUserId"] != nil {
		t.Fatal(current)
	}
	report := recoveryObject{"uid": "u1", "migration": m, "assignmentEpoch": 2, "assignmentState": "quiescing", "anchors": []any{anchorWire(row)}, "configuredAgentIds": []string{row.AgentID}}
	anchorCall(t, store, dst, report, 204)
	rows, err := db.AgentStores.List(ctx, "u1")
	check(err)
	if len(rows) != 2 {
		t.Fatalf("migration pruned stores: %+v", rows)
	}
	for _, got := range rows {
		if str(got.GatewayID) != "shared-a" || got.AssignmentEpoch == nil || *got.AssignmentEpoch != 2 || got.AgentID == row.AgentID && got.RecordedAt != 1000000 {
			t.Fatal(got)
		}
	}
	report["anchors"] = []any{testAnchor("2", "other")}
	anchorCall(t, store, dst, report, 409)
	report["anchors"] = []any{anchorWire(row)}
	check(db.Journal.PatchOperation(ctx, "test", recoveryObject{"startedAt": int64(850000)}, nil))
	anchorCall(t, store, dst, report, 403)
	check(db.Journal.PatchOperation(ctx, "test", recoveryObject{"cutoverCommittedAt": int64(860000)}, nil))
	anchorCall(t, store, dst, read, 403)
	anchorCall(t, store, src, recoveryObject{"uid": "u1"}, 403)
}
func TestSharedMigrationOwnerFromUserRecord(t *testing.T) {
	f, _, dst := migrationFixture()
	read := recoveryObject{"migrationId": "mig-test"}
	if got := anchorCall(t, f, dst, read, 200); got["mattermostUserId"] != migrationOwnerMMID {
		t.Fatal("missing Shared target owner")
	}
	invalid := "*"
	for _, id := range []*string{nil, &invalid} {
		f.users["u1"].MattermostUserID = id
		if got := anchorCall(t, f, dst, read, 200); got["mattermostUserId"] != nil || got["sharedToShared"] != true {
			t.Fatal("invalid owner identity must be omitted without changing migration authority")
		}
	}
}

func TestMigrationAnchorsBoundToJournal(t *testing.T) {
	f, src, dst := migrationFixture()
	read := recoveryObject{"migrationId": "mig-test"}
	f.operation.UserMigrationV2 = recoveryObject{"phase": "sourceQuiesced", "operationId": "test", "migrationId": "mig-test", "uid": "u1", "slug": "alice", "sourceGatewayId": "shared-a", "targetGatewayId": "shared-b", "sourceAssignmentMode": "assigned", "sourceEpoch": 2}
	anchorCall(t, f, dst, read, 200)
	f.operation.UserMigrationV2["sourceEpoch"] = 3
	anchorCall(t, f, dst, read, 403)
	f.operation.UserMigrationV2 = nil
	f.operation.SchedulerHandoff = recoveryObject{"forwardRecovery": recoveryObject{"sharedTargetImportHold": recoveryObject{"gatewayId": "shared-b"}}}
	anchorCall(t, f, dst, read, 403)
	f.operation.SchedulerHandoff = nil
	f.assignments["shared-b"] = []platformstate.GatewayAssignment{{GatewayID: "shared-b", UID: "u1", Slug: "alice", Epoch: 3, State: "serving"}}
	anchorCall(t, f, dst, read, 403)
	delete(f.assignments, "shared-b")
	for _, invalid := range []recoveryObject{
		{"migrationId": "mig-test", "uid": "u2"},
		{"migrationId": "mig-unknown"},
		{"migrationId": true},
		{"migrationId": "mig-test", "migration": recoveryObject{"migrationId": "mig-test"}},
		{"migrationId": "mig-test", "freshRuntimeStoreRestore": recoveryObject{}},
		{"migrationId": "mig-test", "anchors": []any{}},
	} {
		anchorCall(t, f, dst, invalid, 403)
	}
	rolledBack := false
	f.operation.Status = "failed"
	f.operation.RolledBack = &rolledBack
	f.operation.StartedAt = nil
	f.operation.AttemptHistory = []any{recoveryObject{"startedAt": 700000}}
	anchorCall(t, f, dst, read, 403)
	got := anchorCall(t, f, src, read, 200)
	if !sameInt(asObject(got["migration"])["claimStartedAt"], 700000) {
		t.Fatal(got)
	}
	rolledBack = true
	anchorCall(t, f, src, read, 403)
}
func TestMigrationAnchorsBuilderTarget(t *testing.T) {
	f, src, dst := migrationFixture()
	u := f.users["u1"]
	root := f.roots[dst.GatewayID]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug = "isolated", &u.UID, u.Slug
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 2, ClaimedByUID: u.UID}
	f.operation.Input["source"] = "builder-activation-lease"
	f.operation.ID = "builder-activate-shared-b-g2"
	u.Fences.Migration["operationId"] = f.operation.ID
	u.ActivationLease = platformstate.UserActivationLease{"leaseId": "lease", "generation": 2, "status": "activating", "sourceGatewayId": src.GatewayID, "targetGatewayId": dst.GatewayID, "sourceAssignmentEpoch": 2}
	read := recoveryObject{"migrationId": "mig-" + f.operation.ID}
	got := anchorCall(t, f, dst, read, 200)
	if got["mattermostUserId"] != nil || got["sharedToShared"] != nil || got["builderToShared"] != nil || asObject(got["migration"])["sourceGatewayId"] != src.GatewayID {
		t.Fatal(got)
	}
	anchorCall(t, f, dst, recoveryObject{"migration": got["migration"], "anchors": []any{}, "assignmentEpoch": 2, "assignmentState": "quiescing"}, 403)
	// The target also sends an ordinary checkpoint on shutdown, before cutover.
	coach := f.rows[0]
	project := coach
	project.AgentID, project.Schema, project.StoreID = "octogee-alice-proj-dinner-coach", "dinner", "22222222-aaaa-bbbb-cccc-dddddddddddd"
	f.rows = append(f.rows, project)
	report := recoveryObject{"anchors": []any{anchorWire(project), anchorWire(coach)}, "configuredAgentIds": []string{coach.AgentID, project.AgentID}}
	anchorCall(t, f, dst, report, 403)
	for _, row := range f.rows {
		if str(row.GatewayID) != src.GatewayID || row.AssignmentEpoch == nil || *row.AssignmentEpoch != 2 || row.Generation != nil {
			t.Fatalf("target shutdown moved %s", row.AgentID)
		}
	}
	f.rows = f.rows[:1]
	u.ActivationLease["status"] = "failed"
	anchorCall(t, f, dst, read, 403)
	anchorCall(t, f, src, read, 200)
	root.Allocation.Generation++
	anchorCall(t, f, src, read, 403)
	// Once the assignment has moved, ordinary reports must work.
	root.Allocation.Generation--
	u.ActivationLease["status"] = "active"
	u.Gateway.GatewayID = dst.GatewayID
	u.Fences.Migration = nil
	f.assignments = map[string][]platformstate.GatewayAssignment{dst.GatewayID: {{GatewayID: dst.GatewayID, UID: u.UID, Slug: *u.Slug, State: "serving", Epoch: 3}}}
	anchorCall(t, f, dst, report, 204)
	if len(f.rows) != 2 {
		t.Fatal("missing assigned Builder anchors")
	}
	for _, row := range f.rows {
		if str(row.GatewayID) != dst.GatewayID || row.Generation == nil || *row.Generation != 2 || row.AssignmentEpoch != nil {
			t.Fatalf("wrong assigned Builder anchor for %s", row.AgentID)
		}
	}
}
func TestMigrationAnchorsIsolatedSource(t *testing.T) {
	f, src, dst := migrationFixture()
	root, rt, user := f.roots[src.GatewayID], f.fleet[src.GatewayID], f.users["u1"]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug, root.LiveRelease = "isolated", &user.UID, user.Slug, &root.DesiredRelease
	cluster := "cluster"
	rt.Runtime = &cluster
	rt.Kubernetes = recoveryObject{"status": "not-ready", "totalPods": 1, "observedAt": 990000, "pods": []any{recoveryObject{"name": src.PodName, "uid": src.PodUID}}}
	f.rows = append(f.rows, agentRow{Kind: "gateway-state"}, agentRow{Kind: "auxiliary"}, agentRow{Kind: "agent", AgentID: fallbackAgent})
	read := recoveryObject{"migrationId": "mig-test", "uid": "u1"}
	got := anchorCall(t, f, src, read, 200)
	if len(got) != 1 || !sameRecoveryValue(got["anchors"], []any{anchorWire(f.rows[0])}) {
		t.Fatal(got)
	}
	got = anchorCall(t, f, dst, read, 200)
	if got["builderToShared"] != true || got["sharedToShared"] != nil || got["mattermostUserId"] != nil {
		t.Fatal(got)
	}
	project := f.rows[0]
	project.AgentID, project.Schema, project.StoreID = "octogee-alice-proj-harbor-coach", "project", "22222222-aaaa-bbbb-cccc-dddddddddddd"
	f.rows = append(f.rows, project)
	archived := "archived"
	for _, tt := range []struct {
		owner             string
		configured, carry bool
	}{
		{"u1", true, true}, {"u2", true, false}, {"u1", false, false},
	} {
		p := platformstate.WorkspaceProject{ProjectSlug: "harbor", OwnerUID: tt.owner, CommercialLifecycleStatus: &archived}
		if tt.configured {
			p.Agent = recoveryObject{}
		}
		f.projects = map[string][]platformstate.WorkspaceProject{"alice": {p, {ProjectSlug: "other", OwnerUID: "u1", Agent: recoveryObject{}, Status: &archived}}}
		for _, peer := range []middleware.BoundTenant{src, dst} {
			result := anchorCall(t, f, peer, read, 200)
			if tt.carry && !sameRecoveryValue(result["archivedAgentIds"], []string{project.AgentID}) || !tt.carry && result["archivedAgentIds"] != nil {
				t.Fatal(result)
			}
		}
	}
	rt.Kubernetes["observedAt"] = 800000
	anchorCall(t, f, src, read, 403)
	rt.Kubernetes["observedAt"] = 990000
	f.assignments["other"] = []platformstate.GatewayAssignment{{UID: user.UID}}
	anchorCall(t, f, src, read, 403)
}
func TestMigrationAnchorsSurge(t *testing.T) {
	f, src, _ := migrationFixture()
	src.PodUID = "11111111-aaaa-bbbb-cccc-dddddddddddd"
	dst := src
	dst.PodUID = "22222222-aaaa-bbbb-cccc-dddddddddddd"
	id := "surge-shared-a-" + dst.PodUID
	a := &f.assignments["shared-a"][0]
	a.UpdatedByOperationID = &id
	f.users["u1"].Fences.Migration["operationId"] = id
	read := recoveryObject{"migrationId": id}
	got := anchorCall(t, f, dst, read, 200)
	if !sameInt(asObject(got["migration"])["claimStartedAt"], a.UpdatedAt) {
		t.Fatal(got)
	}
	anchorCall(t, f, src, read, 403)
	own := anchorCall(t, f, src, recoveryObject{"uid": "u1", "migrationId": id}, 200)
	if own["migration"] != nil || !sameRecoveryValue(own["anchors"], got["anchors"]) {
		t.Fatal(own)
	}
	next := dst
	next.PodUID = "33333333-aaaa-bbbb-cccc-dddddddddddd"
	a.SharedSurgeForwardRecovery = recoveryObject{"operationId": id, "targetPodUid": dst.PodUID, "receivingPodUid": next.PodUID}
	anchorCall(t, f, dst, read, 403)
	anchorCall(t, f, next, read, 200)
	f.rows[0].AssignmentEpoch = nil
	anchorCall(t, f, src, recoveryObject{"uid": "u1"}, 409)
}

func TestBuilderReturnPreSync(t *testing.T) {
	f, src, dst := migrationFixture()
	user, root := f.users["u1"], f.roots[src.GatewayID]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug, root.LiveRelease = "isolated", &user.UID, user.Slug, &root.DesiredRelease
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 2, ClaimedByUID: user.UID}
	marker := user.Fences.Migration
	a := &f.assignments[src.GatewayID][0]
	a.State = "serving"
	a.UpdatedByOperationID = nil
	marker["state"], marker["phase"] = "preparing", "preparing"
	read := recoveryObject{"migrationId": "mig-test", "uid": user.UID}
	anchorCall(t, f, src, read, 200)
	anchorCall(t, f, dst, read, 403)
	marker["phase"] = "transferring"
	anchorCall(t, f, src, read, 403)
	delete(marker, "phase")
	anchorCall(t, f, src, read, 200)
	marker["operationId"] = "other"
	anchorCall(t, f, src, read, 403)
	marker["operationId"] = "test"
	a.State = "quiescing"
	a.UpdatedByOperationID = &f.operation.ID
	anchorCall(t, f, src, read, 403)
	marker["state"] = "moving"
	anchorCall(t, f, src, read, 200)
}

func TestPostgresLeasedBuilderReturn(t *testing.T) {
	store, src, dst, row, _ := postgresHandoff(t, "returning")
	id := "builder-return-" + src.GatewayID + "-g3"
	read := recoveryObject{"migrationId": "mig-" + id}
	result := anchorCall(t, store, dst, read, 200)
	if result["builderToShared"] != true || result["sharedToShared"] != nil {
		t.Fatal("missing return roster scope")
	}
	migration := asObject(result["migration"])
	report := recoveryObject{"uid": "u1", "migration": migration, "assignmentEpoch": 2, "assignmentState": "quiescing", "anchors": []any{anchorWire(row)}, "configuredAgentIds": []string{row.AgentID}}
	anchorCall(t, store, dst, report, 204)
	stores, err := store.Store.AgentStores.List(t.Context(), "u1")
	if err != nil || len(stores) != 2 {
		t.Fatal(err)
	}
	for _, r := range stores {
		if str(r.GatewayID) != src.GatewayID || r.Generation == nil || *r.Generation != 3 {
			t.Fatal("lost allocation before cutover")
		}
	}
	for key, val := range map[string]any{"leaseId": "other", "generation": 4, "status": "active", "targetGatewayId": "another", "returnOperationId": "other"} {
		lease := recoveryObject{"leaseId": "lease", "generation": 3, "status": "returning", "targetGatewayId": src.GatewayID, "returnOperationId": id}
		lease[key] = val
		if err := store.Store.Users.SetActivationLease(t.Context(), "u1", lease, platformstate.ActivationLeaseFence{}); err != nil {
			t.Fatal(err)
		}
		anchorCall(t, store, dst, read, 403)
		anchorCall(t, store, dst, report, 403)
	}
}

func TestAllocatedBuilderAnchorsFollowCredentialBootstrapGate(t *testing.T) {
	at, other := int64(2), "u2"
	for _, tc := range []struct {
		name   string
		change func(*platformstate.GatewayRoot, *middleware.BoundTenant)
		status int
	}{
		{"running allocated gateway", func(*platformstate.GatewayRoot, *middleware.BoundTenant) {}, 200},
		{"retire after set", func(r *platformstate.GatewayRoot, _ *middleware.BoundTenant) { r.RetireAfter = &at }, 403},
		{"retirement claim set", func(r *platformstate.GatewayRoot, _ *middleware.BoundTenant) {
			r.RetirementClaim = recoveryObject{"operationId": "retire-1", "version": 1}
		}, 403},
		{"paused", func(r *platformstate.GatewayRoot, _ *middleware.BoundTenant) { r.DesiredStatus = "paused" }, 403},
		{"no pod name", func(_ *platformstate.GatewayRoot, b *middleware.BoundTenant) { b.PodName = "" }, 403},
		{"pod suffix ending in a dash", func(_ *platformstate.GatewayRoot, b *middleware.BoundTenant) { b.PodName += "-" }, 403},
		{"another owner", func(r *platformstate.GatewayRoot, _ *middleware.BoundTenant) { r.OwnerUID = &other }, 403},
	} {
		for route, migrationID := range map[string]string{"own anchors": "", "source migration": "mig-test"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				f, src, _ := migrationFixture()
				user, root := f.users["u1"], f.roots[src.GatewayID]
				root.GatewayClass, root.OwnerUID, root.BuilderSlug, root.LiveRelease = "isolated", &user.UID, user.Slug, &root.DesiredRelease
				root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 2, ClaimedByUID: user.UID}
				a := &f.assignments[src.GatewayID][0]
				a.State, a.UpdatedByOperationID = "serving", nil
				user.Fences.Migration["state"] = "preparing"
				tc.change(root, &src)
				read := recoveryObject{"uid": user.UID}
				if migrationID != "" {
					read["migrationId"] = migrationID
				}
				anchorCall(t, f, src, read, tc.status)
			})
		}
	}
}
