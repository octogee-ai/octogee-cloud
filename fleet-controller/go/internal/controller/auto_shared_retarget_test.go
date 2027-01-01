package controller

import (
	"context"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// addSpareSharedGateway registers a ready, empty Shared gateway on the release
// of like. Its pod runs the images of that gateway's pod.
func addSpareSharedGateway(t *testing.T, db *platformstate.Store, like, id string, pod surge.SurgePod, now time.Time) surge.SurgePod {
	t.Helper()
	ctx := t.Context()
	pod.Name, pod.UID, pod.PodIP = id+"-name", id+"-pod", "10.1.1.3"
	release, err := db.Gateways.GetRelease(ctx, like, 1)
	if err != nil {
		t.Fatal(err)
	}
	release.GatewayID = id
	if err := errors.Join(
		db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}),
		db.Gateways.CreateInitialRelease(ctx, *release),
		db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli(), "mountedCustomers": []string{}}, "kubernetes": map[string]any{"status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"uid": pod.UID, "name": pod.Name}}, "observedAt": now.UnixMilli()}, "openclawHealthyBuild": release.Payload["openclawSourceSha"]}),
	); err != nil {
		t.Fatal(err)
	}
	return pod
}

func recordSharedHeartbeat(t *testing.T, db *platformstate.Store, id, member string, now time.Time) {
	t.Helper()
	recordHeartbeatAt(t, db, id, now.UnixMilli(), map[string]any{"status": "ready", "mountedCustomers": []string{member}})
}

// recordHeartbeatAt is for a test with a fixed time. RecordHeartbeat stamps the database's clock, which
// is too far ahead of that time once the test has run for 15 seconds.
func recordHeartbeatAt(t *testing.T, db *platformstate.Store, id string, at int64, heartbeat map[string]any) {
	t.Helper()
	if err := db.FleetRegistry.RecordHeartbeat(t.Context(), id, heartbeat); err != nil {
		t.Fatal(err)
	}
	rt, err := db.FleetRegistry.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	rt.Heartbeat["lastHeartbeatAt"] = at
	if err := db.FleetRegistry.Patch(t.Context(), id, map[string]any{"heartbeat": rt.Heartbeat}, nil); err != nil {
		t.Fatal(err)
	}
}

func postSharedRetarget(srv *adminapi.Server, id, to, query string) *httptest.ResponseRecorder {
	return postOperatorAction(srv, id, "retarget-shared-rebuild"+query, "fixture-retarget", `{"toGatewayId":"`+to+`","reason":"previous destination no longer available"}`)
}

func testSharedRetarget(t *testing.T, d *deploymentReconciler, op platformstate.OperationRecord, pod surge.SurgePod) (platformstate.OperationRecord, surge.SurgePod) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() platformstate.OperationRecord {
		t.Helper()
		current, e := db.Journal.GetOperation(ctx, op.ID)
		check(e)
		return *current
	}
	now := d.now()
	uid, slug, old := textField(op.Input, "uid"), textField(op.Input, "userSlug"), textField(op.Input, "toGatewayId")
	const to = "shared-spare"
	clock := deploymentReconciler{store: db}
	at := now.Add(-30 * time.Minute)
	clock.now = func() time.Time { return at }
	conflict := &surge.SchedulerError{Status: 409, Code: "fresh target restore not confirmed"}
	for _, cause := range []error{errRebuildStores, errors.Join(conflict, errRebuildStores),
		&surge.SchedulerError{Status: 409, Code: "migration import busy or held"}, conflict} {
		for attempt := 1; attempt <= 3; attempt++ {
			check(clock.trackRebuildStall(ctx, op, cause))
			op = read()
			if op.Status != "running" || number(op.Output["failures"]) != int64(attempt) ||
				(op.NextAttemptAt != nil) != (attempt == 3 && cause == conflict) {
				t.Fatalf("unexpected retry for %v on attempt %d", cause, attempt)
			}
		}
	}
	if number(op.Output["stalledSince"]) != at.UnixMilli() || *op.NextAttemptAt != at.Add(15*time.Second).UnixMilli() ||
		len(selectOperations([]platformstate.OperationRecord{op}, *op.NextAttemptAt-1)) != 0 ||
		len(selectOperations([]platformstate.OperationRecord{op}, *op.NextAttemptAt)) != 1 {
		t.Fatal("restore backoff changed stall timing or did not hold the worker")
	}
	metrics := adminapi.NewMetricsRegistry()
	check(clock.observeStalls(ctx, metrics))
	if !strings.Contains(metrics.Render(), `operation_id="`+op.ID+`",kind="migrate-user",reason="repeated-failure",state="retrying"} 1`) || read().Revision != op.Revision {
		t.Fatal("restore delay hid the stall alert or changed the claim")
	}
	at = now.Add(-time.Second)
	check(clock.trackRebuildStall(ctx, op, conflict))
	op = read()
	if op.NextAttemptAt == nil || *op.NextAttemptAt != now.UnixMilli() {
		t.Fatal("restore backoff postponed parking")
	}
	check(d.trackRebuildStall(ctx, op, conflict))
	op = read()
	if op.Status != "pending" || op.StallPark == nil || len(selectOperations([]platformstate.OperationRecord{op}, now.UnixMilli())) != 0 {
		t.Fatal("parked operation scheduled")
	}
	pod = addSpareSharedGateway(t, db, old, to, pod, now)
	d.now = func() time.Time { return now.Add(15 * time.Second) }
	server := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: d.now, Identity: fixtureAdminIdentity()})
	defer server.Shutdown(ctx)
	post := func(dest, query string, status int) {
		t.Helper()
		if rec := postSharedRetarget(server, op.ID, dest, query); rec.Code != status {
			t.Fatalf("retarget got %d want %d %s", rec.Code, status, rec.Body.String())
		}
	}
	heartbeat := func(id, member string) { recordSharedHeartbeat(t, db, id, member, now) }
	post(old, "", 409)
	heartbeat(old, slug)
	post(to, "", 409)
	heartbeat(old, "neighbor")
	heartbeat(to, slug)
	post(to, "", 409)
	heartbeat(to, "neighbor")
	post(to, "?dryRun=true", 200)
	if read().Revision != op.Revision {
		t.Fatal("preview changed operation")
	}
	agent := "octogee-" + slug + "-coach"
	inv, e := db.AgentStores.List(ctx, uid)
	check(e)
	if len(inv) != 1 {
		t.Fatal("missing inventory")
	}
	original := inv[0]
	original.Revision = ""
	receipt := map[string]any{"podUid": nestedMap(op.Input, "plannedSharedRestore")["targetPodUid"], "roster": []string{agent}, "sourceAnchors": []any{original}, "reservedAt": now.UnixMilli()}
	attempt := maps.Clone(op.RestoreAttempt)
	attempt["freshRuntimeStoreReceipt"] = receipt
	update := func() {
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"restoreAttempt": attempt}, opFence(op)))
		op = read()
	}
	update()
	post(to, "?dryRun=true", 200)
	next := int(number(op.Input["expectedSourceEpoch"])) + 1
	fresh := platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, Schema: "fresh_uncommitted", StoreID: "11111111-0000-0000-0000-000000000009", RecordedAt: now.UnixMilli(), GatewayID: &old, AssignmentEpoch: &next}
	check(db.AgentStores.Put(ctx, uid, fresh))
	post(to, "?dryRun=true", 409)
	receipt["boundAt"] = now.UnixMilli()
	receipt["anchors"] = []any{map[string]any{"agentId": agent, "schema": original.Schema, "storeId": fresh.StoreID}}
	update()
	post(to, "?dryRun=true", 409)
	receipt["anchors"] = []any{map[string]any{"agentId": agent, "schema": fresh.Schema, "storeId": fresh.StoreID}}
	update()
	post(to, "?dryRun=true", 200)
	cleaned := 0
	server = adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: d.now, Identity: fixtureAdminIdentity(), CleanupRetargetStores: func(_ context.Context, q adminapi.RetargetStores, assertCurrent func() error) (map[string]any, error) {
		if q.UID != uid || q.Old != old || q.From != op.Input["fromGatewayId"] || len(q.Source) != 1 || len(q.Bound) != 1 || q.Source[0].Schema != original.Schema || q.Bound[0].StoreID != fresh.StoreID {
			t.Fatal("cleanup slipped custody")
		}
		check(assertCurrent())
		cleaned++
		return map[string]any{"droppedSchemas": []string{fresh.Schema}, "revokedSourceSchemas": []string{original.Schema}}, nil
	}})
	defer server.Shutdown(ctx)
	post(to, "?dryRun=true", 200)
	if cleaned != 0 {
		t.Fatal("preview touched storage")
	}
	post(to, "", 202)
	inv, e = db.AgentStores.List(ctx, uid)
	check(e)
	if cleaned != 1 || len(inv) != 1 || inv[0].Schema != original.Schema || inv[0].StoreID != original.StoreID || value(inv[0].GatewayID) != value(original.GatewayID) {
		t.Fatal("source anchors not restored")
	}
	post(to, "", 409)
	current := read()
	if current.RestoreAttempt != nil || current.SchedulerHandoff != nil || current.Output["phase"] != "saved" || !validRetarget(current) || current.SourceRuntimeRecovery["targetPreflight"] != nil || current.Input["toGatewayId"] != to {
		t.Fatal("dispatch was not safely cleared", current.Output)
	}
	a, e := db.Gateways.GetAssignment(ctx, old, uid)
	check(e)
	u, e := db.Users.Get(ctx, uid)
	check(e)
	transfer, e := db.ScheduleTransfers.Get(ctx, uid, "mig-"+op.ID)
	check(e)
	if a != nil || u.Fences.RestoreFence != nil || u.Fences.Migration["operationId"] != op.ID || transfer.TargetGatewayID != to {
		t.Fatal("retarget incomplete")
	}
	if d.advanceOperation(ctx, op) == nil {
		t.Fatal("stale resume permitted")
	}
	check(d.advanceOperation(ctx, current))
	return read(), pod
}
