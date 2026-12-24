package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresRetriedSharedMoveKeepsRetirementReceipt(t *testing.T) {
	t.Parallel()
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	testAutomaticShared(t, db, true)
}

func testAutomaticShared(t *testing.T, db *platformstate.Store, retried bool) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	const from, to, uid, slug = "shared-old", "shared-new", "auto-uid", "auto"
	var pods [2]surge.SurgePod
	var shas [2]string
	for i, id := range []string{from, to} {
		n := string(rune('a' + i))
		sha := strings.Repeat(n, 40)
		shas[i] = sha
		tag := "r@sha256:" + strings.Repeat(n, 64)
		payload := map[string]any{"openclawSourceSha": sha, "imageRepository": "reg/gw", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/edge", "imageTag": tag}}
		pods[i] = surge.SurgePod{Name: id + "-name", UID: id + "-pod", PodIP: []string{"10.1.1.1", "10.1.1.2"}[i], Ready: true, ObservedGatewayImage: "reg/gw:" + tag, ObservedEdgeImage: "reg/edge:" + tag}
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": []string{"draining", "running"}[i], "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli()}, "kubernetes": map[string]any{"status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"uid": pods[i].UID, "name": pods[i].Name}}, "observedAt": now.UnixMilli()}, "openclawHealthyBuild": sha}))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	row := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Epoch: 7, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}
	check(db.Gateways.CreateAssignment(ctx, row))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}}, nil))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-auto-coach", GatewayID: &row.GatewayID, AssignmentEpoch: &row.Epoch, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_auto", RecordedAt: 1}))
	move := adminapi.SharedDrainMove(row, to, 0)
	move.Pair = "" // No paired target on this draining root.
	_, err := move.Enqueue(ctx, db, now.UnixMilli(), true)
	check(err)
	before := enqueueWithParkedReplacement(t, db, move, now.UnixMilli())
	id := move.ID
	op, e := db.Journal.GetOperation(ctx, id)
	check(e)
	initial, e := migration.ReadMove(ctx, db, *op)
	check(e)
	for _, reason := range []string{"operator", "wrong-epoch", "in-progress", "existing-fence"} {
		other := initial
		switch reason {
		case "operator":
			role := "operator"
			other.Operation.Origin = &role
		case "wrong-epoch":
			other.Assignment.Epoch++
		case "in-progress":
			other.Operation.Progress = []any{"live"}
		case "existing-fence":
			other.User.Fences.Migration = map[string]any{"operationId": "other"}
		}
		if automaticSharedPolicy(other) {
			t.Fatalf("accepted %s", reason)
		}
	}
	_, key, e := ed25519.GenerateKey(rand.Reader)
	check(e)
	raw, e := x509.MarshalPKCS8PrivateKey(key)
	check(e)
	target := pods[1].UID
	client := &surge.SurgeRuntimeClient{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		if b["migrationId"] != "mig-"+id || b["slug"] != slug || b["uid"] != uid || req.URL.Path != "/durable-rebuild-preflight/"+textField(b, "gatewayId") {
			t.Fatal("unscoped preflight")
		}
		w := httptest.NewRecorder()
		if b["gatewayId"] == from {
			if nestedMap(b, "sharedSource")["sourcePodUid"] != pods[0].UID || nestedMap(b, "sharedSource")["sourceOpenClawSourceSha"] != shas[0] {
				t.Fatal("unbound source")
			}
			check(json.NewEncoder(w).Encode(map[string]any{"durableExclusionReceipts": true, "sourcePodUid": pods[0].UID, "sourceOpenClawSourceSha": shas[0]}))
		} else {
			if nestedMap(b, "sharedEligibility")["targetPodUid"] != pods[1].UID || b["targetOpenClawSourceSha"] != shas[1] {
				t.Fatal("unbound destination")
			}
			check(json.NewEncoder(w).Encode(map[string]any{"eligible": true, "targetPodUid": target, "targetOpenClawSourceSha": shas[1]}))
		}
		return w.Result(), nil
	})}
	d := deploymentReconciler{store: db, now: func() time.Time { return now }, surge: client}
	attempt := func() error { return d.armSharedPlan(ctx, initial, pods[0], pods[1], func() error { return nil }) }
	target = "replacement"
	if attempt() == nil {
		t.Fatal("wrong destination accepted")
	}
	target = pods[1].UID
	now = now.Add(4 * time.Minute)
	if attempt() == nil {
		t.Fatal("stale observation accepted")
	}
	now = now.Add(-4 * time.Minute)
	if d.armSharedPlan(ctx, initial, pods[0], pods[1], func() error { return context.Canceled }) == nil {
		t.Fatal("lost pod accepted")
	}
	returned := textField(before.Fences.PendingNativeSchedulerRetirement, "returnOperationId")
	check(db.Journal.PatchOperation(ctx, returned, map[string]any{"status": "failed"}, nil))
	if err := attempt(); !errors.Is(err, errSharedSelection) {
		t.Fatalf("claimed without a confirmed receipt: %v", err)
	}
	check(db.Journal.PatchOperation(ctx, returned, map[string]any{"status": "succeeded"}, nil))
	check(attempt())
	if attempt() == nil {
		t.Fatal("old operation claim reused")
	}
	cur, e := db.Journal.GetOperation(ctx, id)
	check(e)
	u, e := db.Users.Get(ctx, uid)
	check(e)
	a, e := db.Gateways.GetAssignment(ctx, from, uid)
	check(e)
	if cur.Status != "running" || cur.StartedAt == nil || cur.Output["phase"] != "quiescing" || cur.Output["sharedRebuildVersion"] != "1" || cur.Input["durableRebuild"] != true || nestedMap(cur.Input, "plannedSharedRestore")["targetPodUid"] != target || nestedMap(cur.Input, "sourceRelease")["openclawSourceSha"] != shas[0] || nestedMap(cur.Input, "targetRelease")["openclawSourceSha"] != shas[1] || a.State != "quiescing" || u.Fences.Migration["operationId"] != id || u.Fences.Migration["state"] != "preparing" {
		t.Fatal("partial Shared claim")
	}
	assertStepSequence(t, cur.Steps, []struct{ name, status string }{{"quiesce-source", "running"}})
	testSupersededDrainRebuild(t, &d, db, *cur)
	for range 2 {
		if !retried {
			break
		}
		preflight := d.surge.Transport
		id = retryRolledBackSharedMove(t, &d, *cur, pods, before)
		d.surge.Transport = preflight
		op, e = db.Journal.GetOperation(ctx, id)
		check(e)
		initial, e = migration.ReadMove(ctx, db, *op)
		check(e)
		check(attempt())
		cur, e = db.Journal.GetOperation(ctx, id)
		check(e)
	}
	testAutomaticSharedExecution(t, &d, *cur, pods)
	u, e = db.Users.Get(ctx, uid)
	check(e)
	if u.Gateway.GatewayID == from || !reflect.DeepEqual(u.Home.Computer, before.Home.Computer) ||
		!reflect.DeepEqual(u.Home.HomeDisk, before.Home.HomeDisk) ||
		!reflect.DeepEqual(u.Fences.PendingNativeSchedulerRetirement, before.Fences.PendingNativeSchedulerRetirement) {
		t.Fatal("Shared relocation must leave the parked replacement and its original scheduler receipt intact")
	}
}

func retryRolledBackSharedMove(t *testing.T, d *deploymentReconciler, op platformstate.OperationRecord, pods [2]surge.SurgePod, before *platformstate.PlatformUserRecord) string {
	t.Helper()
	ctx, db, now := t.Context(), d.store, d.now().UnixMilli()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, slug := textField(op.Input, "uid"), textField(op.Input, "userSlug")
	from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	receipt := before.Fences.PendingNativeSchedulerRetirement
	d.k8s = kube.NewClient("fixture", &sharedRebuildPods{endpoints: map[string]surge.SurgePod{from: pods[0], to: pods[1]}})
	d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		ack := map[string]any{"slug": slug, "migrationId": "mig-" + op.ID}
		switch action := strings.Split(req.URL.Path, "/")[1]; action {
		case "fleet-state":
			ack = map[string]any{"gatewayId": from, "startedAt": 1, "podUid": pods[0].UID, "customers": []string{slug}, "migratingIn": []any{}, "status": "ready"}
		case "scheduler":
			ack["operationId"], ack["phase"], ack["drained"] = b["migrationId"], b["phase"], true
		case "resume":
			ack["resumed"] = true
		default:
			t.Fatal(action)
		}
		w := httptest.NewRecorder()
		check(json.NewEncoder(w).Encode(ack))
		return w.Result(), nil
	})
	read := func() platformstate.OperationRecord {
		t.Helper()
		current, err := db.Journal.GetOperation(ctx, op.ID)
		check(err)
		return *current
	}
	check(d.compensateAutomatic(ctx, read()))
	check(d.advanceOperation(ctx, read()))
	rolled := read()
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	if rolled.Status != "failed" || rolled.SourceRuntimeRecovery["sharedSourceRollback"] != "complete" || !reflect.DeepEqual(owner.Fences.PendingNativeSchedulerRetirement, receipt) {
		t.Fatalf("rollback ended as %s with receipt %v", rolled.Status, owner.Fences.PendingNativeSchedulerRetirement)
	}

	check(db.Users.SetActivationLease(ctx, uid, recoveryMap{"status": "parked", "generation": 1, "leaseId": "parked-lease", "targetGatewayId": "gw-parked-" + slug}, platformstate.ActivationLeaseFence{}))
	for id, mounted := range map[string][]string{from: {slug}, to: {"neighbor"}} {
		check(db.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"status": "ready", "lastHeartbeatAt": now, "mountedCustomers": mounted}))
	}
	srv := sharedRetryServer(t, d)
	returned := textField(receipt, "returnOperationId")
	for _, step := range []struct {
		status string
		want   int
	}{{"failed", 409}, {"succeeded", 200}} {
		check(db.Journal.PatchOperation(ctx, returned, map[string]any{"status": step.status}, nil))
		if rec := postSharedRetry(srv, op.ID, "?dryRun=true"); rec.Code != step.want {
			t.Fatalf("return %s: retry got %d want %d: %s", step.status, rec.Code, step.want, rec.Body.String())
		}
	}
	rec := postSharedRetry(srv, op.ID, "")
	var reply map[string]any
	check(json.Unmarshal(rec.Body.Bytes(), &reply))
	if rec.Code != 202 {
		t.Fatalf("retry got %d: %s", rec.Code, rec.Body.String())
	}
	return textField(reply, "retryOperationId")
}

// Shared custody comes from the completed return and the retained disk. An
// unready replacement cannot be activated, but need not wake for a Shared move.
func enqueueWithParkedReplacement(t *testing.T, db *platformstate.Store, move adminapi.PlacementMove, now int64) *platformstate.PlatformUserRecord {
	t.Helper()
	before := seedParkedReplacement(t, db, move, func() {
		_, err := move.Enqueue(t.Context(), db, now, false)
		var denial *adminapi.HTTPRefusalError
		if !errors.As(err, &denial) || denial.Body["reason"] != "scheduler retirement unconfirmed" {
			t.Fatalf("missing original return should prevent drain, got %v", err)
		}
	})
	if _, err := move.Enqueue(t.Context(), db, now, false); err != nil {
		t.Fatal(err)
	}
	return before
}

func seedParkedReplacement(t *testing.T, db *platformstate.Store, move adminapi.PlacementMove, missingReturn func()) *platformstate.PlatformUserRecord {
	t.Helper()
	type rec = map[string]any
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	vm := "gw-parked-" + move.Slug
	old, diskID, next := "111", "222", "333"
	if move.Slug != "auto" {
		old, diskID, next = "1110", "2220", "3330"
	}
	prior := "builder-return-" + vm + "-g1"
	migrationID := "mig-" + prior + ":scheduler:1:claim:3000"
	receipt := rec{
		"uid": move.UID, "slug": move.Slug, "returnOperationId": prior, "migrationId": migrationID,
		"sourceGatewayId": vm, "sharedGatewayId": move.From, "instanceName": "home-" + move.Slug, "instanceId": old, "zone": "zone",
		"homeDiskId": diskID, "homeDiskSource": "volume", "cutoverCommittedAt": 4000, "completedAt": 5000,
	}
	computer := rec{
		"gatewayId": vm, "instanceName": "home-" + move.Slug, "instanceId": next, "zone": "zone", "parkedAt": 6000,
		"checkpoint": rec{"outcome": "stale"}, "bootRecovery": detachedRecovery(next, false, nil),
	}
	disk := rec{"id": diskID, "source": "volume", "sizeGb": 10}
	check(db.Users.Patch(ctx, move.UID, rec{"home": rec{"computer": computer, "homeDisk": disk}}, nil))
	check(db.Users.SetFence(ctx, move.UID, "pendingNativeSchedulerRetirement", receipt, "absent"))
	before, err := db.Users.Get(ctx, move.UID)
	check(err)
	missingReturn()
	check(db.Journal.CreateOperation(ctx, rec{
		"id": prior, "kind": "migrate-user", "status": "succeeded", "createdBy": "fixture", "createdAt": 2800,
		"inputUid": move.UID, "input": rec{"uid": move.UID, "userSlug": move.Slug, "fromGatewayId": vm, "toGatewayId": move.From, "source": "builder-activation-lease"},
		"steps": []any{}, "completedAt": 5100, "cutoverCommittedAt": 4000,
		"schedulerHandoff": rec{"uid": move.UID, "slug": move.Slug, "fromGatewayId": vm, "toGatewayId": move.From, "migrationId": migrationID},
		"output":           rec{"nativeSourcePark": rec{"parked": "suspended"}},
	}))
	return before
}

func testSupersededDrainRebuild(t *testing.T, d *deploymentReconciler, db *platformstate.Store, op platformstate.OperationRecord) {
	t.Helper()
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const uid, slug, old, guest = "prior-user", "prior", "shared-original", "builder-prior"
	const activation = "builder-activate-" + guest + "-g2"
	from, to := textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	a := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, State: "quiescing", Epoch: 1, Source: "migrate-user", CreatedAt: 1000, UpdatedAt: op.CreatedAt}
	op.ID = adminapi.SharedDrainMove(a, to, 0).ID
	op.InputUID = new(uid)
	op.Input = maps.Clone(op.Input)
	op.Input["uid"], op.Input["userSlug"], op.Input["expectedSourceEpoch"] = uid, slug, a.Epoch
	a.UpdatedByOperationID = &op.ID
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, a))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": a.CreatedAt}, "openclaw": map[string]any{"status": "complete"}}, nil))
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": op.ID, "state": "preparing", "startedAt": op.CreatedAt}, "absent"))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"status": "failed", "leaseId": "prior-lease", "generation": 2, "sourceGatewayId": old, "sourceAssignmentEpoch": 0, "targetGatewayId": guest, "activationOperationId": activation, "failedAt": 300}, platformstate.ActivationLeaseFence{}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": activation, "kind": "migrate-user", "status": "failed", "createdBy": "fixture", "inputUid": uid, "gatewayId": guest, "createdAt": 100, "completedAt": 200, "expireAt": platformstate.JournalExpiry(op.CreatedAt), "rolledBack": true, "input": map[string]any{"uid": uid, "userSlug": slug, "source": "builder-activation-lease", "fromGatewayId": old, "toGatewayId": guest}, "steps": []any{}}))
	load := func() error { return d.rebuildRun(op).loadAutomatic(ctx, db, &op) }
	check(load())
	creator := op.CreatedBy
	op.CreatedBy = new("other")
	if load() == nil {
		t.Error("accepted an unrelated operation creator")
	}
	op.CreatedBy = creator
	check(db.Gateways.PatchRoot(ctx, from, map[string]any{"desiredStatus": "running"}, nil))
	if load() == nil {
		t.Error("accepted a source that is no longer draining")
	}
	check(db.Gateways.PatchRoot(ctx, from, map[string]any{"desiredStatus": "draining"}, nil))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "release-test-assignment"}, func(tx *platformstate.Store) error {
		if e := tx.Users.SetGatewayMirror(ctx, uid, nil, nil); e != nil {
			return e
		}
		return tx.Gateways.DeleteAssignment(ctx, from, uid, nil)
	}))
}
