package adminapi

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testHeldReturn(t *testing.T, db *platformstate.Store) {
	type rec = map[string]any
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const uid, slug, from, old, peer = "held-user", "held", "gw-held", "shared-held", "shared-replacement"
	id := "builder-return-gw-held-g1"
	mig := "mig-" + id + ":scheduler:1:claim:123"
	const now = 1000000
	for _, gw := range []string{old, peer, from} {
		root := rec{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		members := []string{}
		if gw == old {
			members = []string{"neighbor"}
		}
		rt := rec{"gatewayId": gw, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{}, "heartbeat": rec{"status": "ready", "lastHeartbeatAt": now, "mountedCustomers": members, "migratingIn": []any{}}, "kubernetes": rec{"status": "ready", "observedAt": now, "totalPods": 1, "readyPods": 1, "pods": []any{rec{"uid": gw + "-pod"}}}}
		if gw == from {
			maps.Copy(root, rec{"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "allocation": rec{"leaseId": "lease", "generation": 1, "claimedByUid": uid}})
			delete(rt, "kubernetes")
			rt["runtime"] = "gce-vm"
			rt["vm"] = rec{"instanceName": "name", "zone": "zone", "instanceId": "85323", "status": "RUNNING", "startedAt": 5}
		}
		check(db.Gateways.CreateRoot(ctx, root))
		check(db.FleetRegistry.Create(ctx, rt))
	}
	for _, user := range []string{uid, "held-peer"} {
		name, gw, state := slug, from, "quiescing"
		if user != uid {
			name, gw, state = "neighbor", old, "serving"
		}
		check(db.Users.Admit(ctx, user, platformstate.AdmitUserInput{Slug: name, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: user, Slug: name, State: state, Epoch: 2, Source: "migrate-user", CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &id}))
		check(db.Users.Patch(ctx, user, rec{"gateway": rec{"gatewayId": gw, "gatewayAssignedAt": 1}}, nil))
	}
	lease := rec{"leaseId": "lease", "generation": 1, "sourceGatewayId": old, "sourceAssignmentEpoch": 1, "targetGatewayId": from, "status": "returning", "returnOperationId": id, "builderSlug": slug, "cause": "manual", "requestedAt": 2, "entitlementTier": "small", "sizingTier": "s"}
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.Users.SetFence(ctx, uid, "migration", rec{"operationId": id, "state": "moving", "phase": "transferring", "startedAt": 1}, "absent"))
	input := rec{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": old, "source": leaseSource}
	failure := `migration forward recovery pending: status 503: /push-rsync-state/gw-held: 500 {"error":"push-rsync-state failed","message":"[migration-activation:held] source has no applied fingerprint; converge it before migration"}`
	attempt := rec{"attempt": 1, "error": failure, "classification": "transient", "steps": []any{rec{"name": "keys-sync-state", "status": "done"}, rec{"name": "transfer-agent-store", "status": "failed"}}}
	handoff := rec{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": old, "migrationId": mig, "forwardRecovery": rec{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": 2}}
	check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "migrate-user", "status": "pending", "createdAt": 1, "createdBy": placementActor, "origin": "automatic", "inputUid": uid, "gatewayId": old, "input": input, "steps": []any{}, "schedulerHandoff": handoff, "schedulerHandoffReleased": false, "attempts": 1, "attemptHistory": []any{attempt}}))
	srv := NewServer(ServerDeps{Store: db, ReleaseEnvironment: "test", InternalServiceKey: "fixture", Now: func() time.Time { return time.UnixMilli(now) }})
	defer srv.Shutdown(ctx)
	post := func(path string, b rec, status int) rec {
		t.Helper()
		raw, e := json.Marshal(b)
		check(e)
		r := httptest.NewRequest("POST", "/api/admin/operations/"+id+"/"+path, strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s returned %d expected %d %s", path, w.Code, status, w.Body.String())
		}
		var out rec
		check(json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	scope := rec{"sourceGatewayId": from, "targetGatewayId": old, "sourceEpoch": 2, "schedulerMigrationId": mig}
	before, e := db.Journal.GetOperation(ctx, id)
	check(e)
	for _, path := range []string{"reconcile-held-native-source", "held-native-offline/reserve", "held-native-offline/stopped-original", "held-native-offline/original-restored"} {
		post(path, rec{"status": "succeeded"}, 400)
		post(path, scope, 503)
	}
	post("held-native-offline/unknown", scope, 404)
	post("held-native-offline/reserve?dryRun=true", scope, 200)
	post("reconcile-held-native-source?dryRun=true", scope, 200)
	maint := maps.Clone(scope)
	maint["attemptId"] = "11111111-2222-3333-4444-555555555555"
	post("maintain-held-shared/acquire?dryRun=true", maint, 200)
	post("maintain-held-shared/acquire", maint, 503)
	post("maintain-held-shared/unknown", maint, 400)
	obs := maps.Clone(scope)
	maps.Copy(obs, rec{"oldPodUid": old + "-pod", "replacementPodUid": peer + "-pod", "replacementGatewayId": peer, "ownerCount": 1})
	path := "hold-native-return-for-shared-drain"
	post(path, obs, 409)
	check(db.ControllerState.PutSharedPoolScaler(ctx, platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1, Replacements: []rec{{"sourceGatewayId": old, "targetGatewayId": peer}}}, true, nil))
	post(path+"?dryRun=true", obs, 200)
	root, e := db.Gateways.GetRoot(ctx, old)
	check(e)
	if root.DesiredStatus != "running" {
		t.Fatal("preview changed gateway")
	}
	first := post(path, obs, 202)
	if repeat := post(path, obs, 202); first["exclusionId"] == nil || first["exclusionId"] != repeat["exclusionId"] {
		t.Fatal("non-idempotent drain")
	}
	obs["ownerCount"] = 2
	post(path, obs, 409)
	post("reconcile-held-native-source?dryRun=true", scope, 409)
	after, e := db.Journal.GetOperation(ctx, id)
	check(e)
	root, e = db.Gateways.GetRoot(ctx, old)
	check(e)
	if after.Revision != before.Revision || root.DesiredStatus != "draining" {
		t.Fatal("held return changed")
	}
	a, e := db.Gateways.GetAssignment(ctx, old, "held-peer")
	check(e)
	m := SharedDrainMove(*a, peer, 2)
	check(checkHeldDrainMove(ctx, db, m, *a, now))
	a.Epoch++
	if checkHeldDrainMove(ctx, db, m, *a, now) == nil {
		t.Fatal("changed epoch still authorized")
	}
}
