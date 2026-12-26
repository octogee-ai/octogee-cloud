package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestWakeHeartbeatMustRemainUnoccupied(t *testing.T) {
	type row = map[string]any
	before := platformstate.FleetRegistryRecord{Heartbeat: row{"lastHeartbeatAt": 1}}
	for name, heartbeat := range map[string]row{
		"other generation": {"configuredBuilder": row{"state": "claimed", "generation": 5}},
		"mounted":          {"mountedCustomers": []any{"alice"}},
		"incoming":         {"migratingIn": []any{"alice"}},
		"migration":        {"openclawProcess": row{"migrationId": "mig-fixture"}},
	} {
		heartbeat["lastHeartbeatAt"] = 2
		if sameWakeCustody(before, platformstate.FleetRegistryRecord{Heartbeat: heartbeat}, 4) {
			t.Errorf("accepted %s", name)
		}
	}
}

type warmVM struct {
	testVM
	disks     compute.GuestDisks
	events    []string
	resumedAt func() time.Time
}

func (v *warmVM) List(context.Context, string, map[string]string) ([]compute.VmDescription, error) {
	return []compute.VmDescription{v.state}, nil
}
func (v *warmVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return v.disks, nil
}

type coldVM struct{ *warmVM }

func (v *coldVM) Start(ctx context.Context, zone, name string) error {
	v.events = append(v.events, "start")
	v.state.LastStartTimestamp = v.resumedAt().UTC().Format(time.RFC3339Nano)
	return v.testVM.Start(ctx, zone, name)
}
func (v *coldVM) Stop(context.Context, string, string) error {
	v.events = append(v.events, "stop")
	v.state.Status = "TERMINATED"
	return nil
}

func (v *warmVM) Resume(context.Context, string, string) error {
	v.events = append(v.events, "resume")
	v.state.Status = "RUNNING"
	if v.resumedAt != nil {
		v.state.LastStartTimestamp = v.resumedAt().UTC().Format(time.RFC3339Nano)
	}
	return nil
}
func (v *warmVM) Suspend(context.Context, string, string) error {
	v.events = append(v.events, "suspend")
	v.state.Status = "SUSPENDED"
	return nil
}
func (v *warmVM) PublishGuestImage(_ context.Context, expected compute.VmDescription, gateway, owner, image string) error {
	if expected.ID != v.state.ID || v.state.Metadata["gateway-id"] != gateway || v.state.Metadata["octogee-owner-uid"] != owner {
		return context.Canceled
	}
	v.events = append(v.events, "publish")
	v.state.Metadata["gateway-image"] = image
	return nil
}

type fixtureAuthority struct {
	release adminapi.ResolvedGatewayRelease
}

func (a fixtureAuthority) ResolveBySourceSHA(context.Context, string) (*adminapi.ResolvedGatewayRelease, error) {
	return &a.release, nil
}

func stoppedReturn(uid, id, shared, operation string, home map[string]any, cutover, completed int64) (park, receipt map[string]any) {
	park = map[string]any{"parked": "stopped", "bootDiskId": "55", "bootImageId": "77", "instanceName": "name", "zone": "zone", "homeDiskId": home["id"], "homeDiskSource": home["source"]}
	receipt = map[string]any{
		"uid": uid, "slug": "alice", "sourceGatewayId": id, "sharedGatewayId": shared, "returnOperationId": operation, "migrationId": "mig-" + operation + ":scheduler:1:claim:120",
		"instanceId": "123", "instanceName": "name", "zone": "zone", "homeDiskId": home["id"], "homeDiskSource": home["source"], "cutoverCommittedAt": cutover, "completedAt": completed,
	}
	return park, receipt
}

func releaseAction(t *testing.T, handler http.Handler, id, sha string) string {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/admin/fleet/state?sections=releases&targetSourceSha="+sha, nil)
	req.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var data map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != 200 {
		t.Fatal(w.Code, err)
	}
	return textField(nestedMap(nestedMap(nestedMap(data, "gatewayReleaseAssessment"), "gateways"), id), "action")
}
func testRetainedGuest(t *testing.T, d *deploymentReconciler, old, rt map[string]any, cold bool) {
	previousNow, previousVM, previousSurge := d.now, d.vm, d.surge
	t.Cleanup(func() { d.now, d.vm, d.surge = previousNow, previousVM, previousSurge })
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	id, uid, source := "gw-alice", "u-alice", "shared-warm"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	home := map[string]any{"id": "33", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home"}
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "parked-fixture"}, func(tx *platformstate.Store) error {
		check(tx.Gateways.DeleteAssignment(ctx, id, uid, nil))
		check(tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: "alice", State: "serving", Epoch: 2, Source: "migrate-user", CreatedAt: 200, UpdatedAt: 200}))
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": source, "gatewayAssignedAt": 200}, "home": map[string]any{"homeDisk": home}}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 3, "targetGatewayId": id, "status": "parked"}, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	rt["status"] = "SUSPENDED"
	// A parked TEST guest carries the normal vm-runtime report captured
	// before suspension. It is neither a repair operation nor proof of boot.
	sample := map[string]any{"instanceId": "123", "observedAt": 200, "retainedPoints": 1, "ready": true, "freeBytes": 3 << 30, "bundleVersion": "previous", "currentPointId": "fixture-" + strings.Repeat("a", 32)}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": rt, "vmBootRecovery": sample}, nil))
	guest := &warmVM{testVM: *d.vm.(*testVM), disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"}}
	guest.state.Status = "SUSPENDED"
	d.vm = guest
	d.surge = &surge.SurgeRuntimeClient{Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/surge-ready" {
			t.Fatal("unexpected VM call")
		}
		return httptest.NewRecorder().Result(), nil
	})}
	now := int64(300)
	d.now = func() time.Time { return time.UnixMilli(now) }
	guest.resumedAt = d.now
	data, _ := json.Marshal(old)
	digest := "sha256:" + strings.Repeat("2", 64)
	var payload map[string]any
	check(json.Unmarshal([]byte(strings.ReplaceAll(string(data), strings.Repeat("1", 64), strings.Repeat("2", 64))), &payload))
	sha := strings.Repeat("a", 40)
	release := adminapi.ResolvedGatewayRelease{Payload: payload, Artifact: payload, PayloadHash: helm.CanonicalFingerprint(payload), SourceSHA: sha, ManifestDigest: digest}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, ReleaseAuthority: fixtureAuthority{release}, InternalServiceKey: "fixture", Now: d.now}).Handler()
	enqueue := func(suffix string, want int) string {
		req := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+id+"/prewarm-guest-release"+suffix, strings.NewReader(`{"uid":"u-alice","environmentRollout":true,"sourceSha":"`+sha+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %d: %s", suffix, rec.Code, rec.Body.String())
		}
		var reply map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &reply))
		return textField(reply, "operationId")
	}
	powerOn, powerOff := "resume", "suspend"
	if cold {
		powerOn, powerOff = "start", "stop"
		d.vm = &coldVM{guest}
		guest.state.Status = "TERMINATED"
		type rec = map[string]any
		live, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		live.VM["status"], live.VM["stopReason"] = "TERMINATED", "idle"
		live.VMInstance["replicas"] = 0
		checkpoint := rec{"checkpointAcknowledgedAt": 150, "lastCheckpoint": rec{"instanceId": "123", "completedAt": 170}}
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": live.VM, "vmInstance": live.VMInstance, "vmHome": checkpoint}, nil))
		const prior = "builder-return-gw-alice-g3"
		const previous = "shared-original"
		park, receipt := stoppedReturn(uid, id, previous, prior, home, 150, 230)
		handoff := rec{"uid": uid, "slug": "alice", "fromGatewayId": id, "toGatewayId": previous, "migrationId": receipt["migrationId"]}
		check(db.Journal.CreateOperation(ctx, rec{"id": prior, "kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": 110, "startedAt": 120, "cutoverCommittedAt": 150, "completedAt": 230, "schedulerHandoffReleased": true, "schedulerHandoff": handoff, "createdBy": "fixture", "inputUid": uid, "input": rec{"uid": uid, "userSlug": "alice", "source": "builder-activation-lease", "fromGatewayId": id, "toGatewayId": previous}, "output": rec{"returnInstance": "123", "nativeSourcePark": park}, "steps": []any{}}))
		check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
		assessment := func(want string) {
			t.Helper()
			if got := releaseAction(t, handler, id, sha); got != want {
				t.Fatalf("cold release decision: %s", got)
			}
		}
		assessment("none")
		enqueue("?dryRun=true", 409)
		check(db.Journal.CreateOperation(ctx, rec{"id": "relocated", "kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": 240, "startedAt": 242, "cutoverCommittedAt": 248, "completedAt": 252, "schedulerHandoffReleased": true, "createdBy": "fixture", "inputUid": uid, "input": rec{"uid": uid, "userSlug": "alice", "source": "continuous-placement-policy", "fromGatewayId": previous, "toGatewayId": source}, "steps": []any{}}))
		check(db.Gateways.PatchAssignment(ctx, source, uid, rec{"updatedByOperationId": "relocated", "updatedAt": 248}, nil))
		assessment("prewarm")
	}
	enqueue("?dryRun=true", 200)
	ops, err := db.Journal.ListOperationsForUID(ctx, uid, "prewarm-gateway", nil)
	check(err)
	if len(ops) != 0 {
		t.Fatal("dry run wrote to journal")
	}
	operation := enqueue("", 202)
	if operation == "" || enqueue("", 202) != operation {
		t.Fatal("duplicate prewarm")
	}
	load := func() platformstate.OperationRecord {
		op, err := db.Journal.GetOperation(ctx, operation)
		check(err)
		return *op
	}
	tick := func() error {
		t.Helper()
		if at := load().NextAttemptAt; at != nil && *at > now {
			before := load()
			check(d.operationTick(ctx))
			if load().Revision != before.Revision {
				t.Fatal("retried prewarm before backoff expired")
			}
			now = *at
		}
		return d.operationTick(ctx)
	}
	for _, bad := range []map[string]any{{"instanceId": "999"}, {"ready": false}, {"operationId": "repair"}} {
		altered := maps.Clone(sample)
		maps.Copy(altered, bad)
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": altered}, nil))
		if err := tick(); err == nil || load().Status != "pending" || len(guest.events) != 0 {
			t.Fatal("accepted unsafe boot recovery")
		}
	}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": sample}, nil))
	sourceStatus := func(status string) {
		check(db.Gateways.PatchRoot(ctx, source, map[string]any{"desiredStatus": status}, nil))
	}
	sourceStatus("draining")
	if err := tick(); err == nil || !strings.Contains(err.Error(), "authority changed: owner source is draining") || load().Status != "pending" || len(guest.events) > 0 {
		t.Fatal("claimed a new guest on a draining source", err)
	}
	sourceStatus("running")
	check(tick())
	if load().Output["prewarmState"] != "booting" {
		t.Fatal("not claimed")
	}
	guest.disks.BootDiskID = "99"
	if err := tick(); err == nil || len(guest.events) > 0 {
		t.Fatal("replaced disk woke")
	}
	guest.disks.BootDiskID = "55"
	for range 3 {
		check(tick())
	}
	if strings.Join(guest.events, ",") != powerOn {
		t.Fatal("published before new healthy evidence", guest.events)
	}
	resumed, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if number(resumed.VM["startedAt"]) <= number(sample["observedAt"]) {
		t.Fatal("resume did not start a new boot")
	}
	now = number(resumed.VM["startedAt"]) + (20 * time.Minute).Milliseconds()
	check(tick())
	rolled := load()
	parked, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	if rolled.Output["prewarmState"] != "rolling-back" || parked.DesiredStatus != "paused" || parked.DesiredRelease != *parked.LiveRelease || int64(parked.DesiredRelease) != number(rolled.Output["previousRelease"]) {
		t.Fatal("overdue guest was not rolled back to its parked release", rolled.Output, parked.DesiredStatus, parked.DesiredRelease)
	}
	for range 3 {
		check(tick())
	}
	failed := load()
	if failed.Status != "failed" || failed.RolledBack == nil || !*failed.RolledBack || value(failed.Error) != "retained guest or operation authority changed: resumed guest published no boot recovery within 20m0s" || failed.Output["prewarmState"] != "parked" || strings.Join(guest.events, ",") != powerOn+","+powerOff {
		t.Fatal("overdue guest left running", failed.Status, failed.Error, failed.Output, guest.events)
	}
	guest.events = nil
	operation = enqueue("", 202)
	guest.disks.BootDiskID = "99"
	if err := tick(); err == nil || load().Status != "pending" || len(guest.events) > 0 ||
		!cold && !strings.Contains(err.Error(), "rollback retry disks") || cold && !strings.Contains(err.Error(), "stopped return disks") {
		t.Fatal("changed disk or missing rollback proof", err)
	}
	guest.disks.BootDiskID = "55"
	check(tick())
	for range 3 {
		check(tick())
	}
	resumed, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	if load().Output["prewarmState"] != "booting" || strings.Join(guest.events, ",") != powerOn {
		t.Fatal("retry did not resume the guest", guest.events)
	}
	bootStamp := func(bundle map[string]any) string {
		t.Helper()
		for _, item := range bundle["containers"].([]any) {
			c := item.(map[string]any)
			if c["name"] == "gateway" {
				return textField(nestedMap(c, "env"), "OCTOGEE_VM_BOOT_FINGERPRINT")
			}
		}
		t.Fatal("missing gateway")
		return ""
	}
	prewarmed, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	if bootStamp(prewarmed) == "" {
		t.Fatal("prewarm did not bind gateway boot to the parked allocation")
	}
	testUnavailableRetryReport(t, db, load(), resumed, now)
	check(tick())
	if len(guest.events) != 1 || load().Output["prewarmState"] != "booting" {
		t.Fatal("published on a negative boot report")
	}
	sample["observedAt"], sample["bundleVersion"] = number(resumed.VM["startedAt"]), prewarmed["version"]
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": sample}, nil))
	// The Shared release can start draining after the original VM
	// resumed. Only the claimed guest with the same serving epoch may finish.
	sourceStatus("draining")
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"epoch": 3}, nil))
	if err := tick(); err == nil || !strings.Contains(err.Error(), "authority changed: owner source assignment changed since the prewarm started") || len(guest.events) != 1 {
		t.Fatal("accepted changed assignment epoch", err)
	}
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"epoch": 2}, nil))
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"state": "quiescing"}, nil))
	if err := tick(); err == nil || !strings.Contains(err.Error(), "authority changed: owner is not served by exactly its source assignment") || len(guest.events) != 1 {
		t.Fatal("accepted quiescing source", err)
	}
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"state": "serving"}, nil))
	now = *load().NextAttemptAt + 100
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": "registry/" + repo + "@" + digest, "digests": []any{"registry/" + repo + "@" + digest}}
	}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "agent": container("agent", "octogee-gateway-builder"), "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	check(tick())
	now += 10
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "agent": container("agent", "octogee-gateway-builder"), "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	for range 4 {
		check(tick())
	}
	op := load()
	if op.Status != "succeeded" || op.Output["prewarmState"] != "parked" || op.Output["homeDiskId"] != "33" || op.Output["bootDiskId"] != "55" || op.Output["instanceId"] != "123" || number(op.Output["guestVerifiedAt"]) != now || number(op.Output["release"]) != 4 || strings.Join(guest.events, ",") != powerOn+",publish,suspend" {
		t.Fatalf("incomplete proof %v %+v", guest.events, op)
	}
	if cold {
		current, err := db.Users.Get(ctx, uid)
		check(err)
		if current.Fences.PendingNativeSchedulerRetirement == nil {
			t.Fatal("cold prewarm dropped scheduler custody")
		}
		return
	}
	sourceStatus("running")
	if enqueue("", 200) != "" {
		t.Fatal("already-current requeued")
	}
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"retained": map[string]any{"isolation": "isolated", "sizingTier": "s", "computer": map[string]any{"runtime": "gce-vm", "homeSizeGiB": 40, "machineType": "e2-standard-4", "provisioningModel": "STANDARD", "bootDisk": map[string]any{"type": "pd-balanced", "sizeGb": 40}}}}}, ""))
	t.Run("fresh-builder-admission", func(t *testing.T) { testBuilderImageAdmission(t, d, source, digest) })
	lease := map[string]any{"status": "requested", "leaseId": "wake", "generation": 4, "sourceGatewayId": source, "sourceAssignmentEpoch": 2, "entitlementTier": "retained", "sizingTier": "s", "builderSlug": "alice"}
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{Statuses: []string{"parked"}}))
	d.releaseEnvironment = "test"
	handler = adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now, ReadSizingKey: func(context.Context, string) (string, error) { return "retained", nil }, VerifyHome: d.verifyHome}).Handler()
	checkHome := func(t *testing.T, suffix string, code int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/home/prepare"+suffix, strings.NewReader(`{"leaseId":"wake","generation":4,"sourceGatewayId":"shared-warm","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"}`))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	// The agent samples images while both writers are frozen. A fast
	// scheduler retirement can suspend it before the next healthy report.
	freeze := func() {
		returned, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		returned.VM["status"], returned.VM["stopReason"] = "SUSPENDED", "idle"
		returned.VMInstance["replicas"] = 0
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": returned.VM, "vmInstance": returned.VMInstance}, nil))
		recovery := maps.Clone(sample)
		recovery["observedAt"], recovery["ready"], recovery["bundleVersion"] = now-50, false, "unavailable"
		gw, edge := container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")
		gw["running"], edge["running"] = false, false
		home := map[string]any{"checkpointAcknowledgedAt": now - 70, "lastCheckpoint": map[string]any{"instanceId": "123", "completedAt": now - 60}}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": home, "vmBootRecovery": recovery, "vmImages": map[string]any{"instanceId": "123", "observedAt": now - 50, "containers": []any{gw, edge}}}, nil))
	}
	freeze()
	prior := "builder-return-" + id + "-g3"
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"updatedBy": prior}, nil))
	checkHome(t, "", 409)
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": prior, "kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": now - 90, "startedAt": now - 80, "cutoverCommittedAt": now - 70, "completedAt": now - 40, "schedulerHandoffReleased": true, "createdBy": "glm-controller-placement-policy", "gatewayId": source, "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": "alice", "source": "builder-activation-lease", "fromGatewayId": id, "toGatewayId": source}, "output": map[string]any{"returnInstance": "123", "nativeSourcePark": map[string]any{"parked": "suspended"}}, "steps": []any{}}))
	frozen, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	rows := frozen.VMImages["containers"].([]any)
	edge := rows[1].(map[string]any)
	save := edge["digests"]
	for _, bad := range []any{nil, []any{"registry/gateway-edge@sha256:" + strings.Repeat("9", 64)}} {
		edge["digests"] = bad
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": frozen.VMImages}, nil))
		checkHome(t, "", 409)
	}
	edge["digests"] = save
	delete(edge, "running")
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": frozen.VMImages}, nil))
	checkHome(t, "", 409)
	freeze()
	// Replay f173740034's native-vm-return.ts and migrate-user.ts records.
	// Only the original guest, exact scheduler claim and latest returned lease
	// witness the pre-cutover ACK. Dry runs must enforce the same custody.
	t.Run("legacy-suspended", func(t *testing.T) {
		type rec = map[string]any
		assert := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		original, err := db.Journal.GetOperation(ctx, prior)
		assert(err)
		live, err := db.FleetRegistry.Get(ctx, id)
		assert(err)
		root, err := db.Gateways.GetRoot(ctx, id)
		assert(err)
		migrationID := fmt.Sprintf("mig-%s:scheduler:1:claim:%d", prior, now-80)
		scheduler := rec{"uid": uid, "slug": "alice", "fromGatewayId": id, "toGatewayId": source, "migrationId": migrationID}
		receipt := rec{"uid": uid, "slug": "alice", "sourceGatewayId": id, "sharedGatewayId": source, "returnOperationId": prior, "migrationId": migrationID, "instanceId": "123", "instanceName": "name", "zone": "zone", "homeDiskId": "33", "homeDiskSource": home["source"], "cutoverCommittedAt": now - 70, "completedAt": now - 42}
		small := maps.Clone(home)
		small["sizeGb"] = 10
		guest.disks.Home = small
		assert(db.Users.Patch(ctx, uid, rec{"home": rec{"homeDisk": small}}, nil))
		assert(db.Gateways.PatchAssignment(ctx, source, uid, rec{"updatedByOperationId": prior}, nil))
		defer func() {
			guest.disks.Home = home
			assert(db.Users.Patch(ctx, uid, rec{"home": rec{"homeDisk": home}}, nil))
			assert(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoffReleased": true, "steps": original.Steps, "schedulerHandoff": platformstate.Clear, "output": original.Output}, nil))
			assert(db.FleetRegistry.Patch(ctx, id, rec{"vmHome": live.VMHome, "vmBootRecovery": live.VMBootRecovery}, nil))
		}()
		for _, name := range []string{"no-placement", "go-control", "only-ts-output", "only-before-cutover-ack", "ts-original-guest", "no-recovery-point", "replaced", "wrong-zone", "wrong-disk", "wrong-claim", "ack-before-start", "ack-outside-request", "failed-stage", "duplicate-cutover", "failed-retirement", "no-activation", "late-verification", "duplicate-placement"} {
			if name == "go-control" || name == "duplicate-placement" {
				leaseID := "lease"
				if name == "duplicate-placement" {
					leaseID = "other"
				}
				assert(db.Users.CreatePlacementReceipt(ctx, uid, rec{"leaseId": leaseID, "generation": 3, "kind": "returned", "at": now - 30, "builderSlug": "alice", "gatewayId": id, "sharedGatewayId": source, "operationId": prior, "operatorTerminated": false}))
			}
			t.Run(name, func(t *testing.T) {
				assert := func(e error) {
					t.Helper()
					if e != nil {
						t.Fatal(e)
					}
				}
				output := rec{"nativeSourcePark": rec{"parked": "suspended"}}
				h, b, r, s := maps.Clone(live.VMHome), maps.Clone(live.VMBootRecovery), maps.Clone(receipt), maps.Clone(scheduler)
				h["checkpointAcknowledgedAt"] = now - 75
				released := false
				steps := []any{}
				last := now - 76
				add := func(step string, end int64) {
					steps = append(steps, rec{"name": step, "status": "done", "startedAt": last, "completedAt": end})
					last = end
				}
				add("request-native-checkpoint", now-74)
				add("cutover-firestore", now-69)
				add("checkpoint-native-computer", now-59)
				add("release-native-writers", now-57)
				add("retire-source-scheduler", now-55)
				add("unmount-source", now-53)
				add("park-native-computer", now-50)
				add("activate-scheduler", now-48)
				add("verify-target", now-45)
				want := 409
				switch name {
				case "go-control":
					released = true
					h, output, want = live.VMHome, original.Output, 200
				case "only-ts-output":
					h = live.VMHome
				case "only-before-cutover-ack":
					output = original.Output
				case "ts-original-guest":
					want = 200
				case "no-recovery-point":
					b["retainedPoints"], b["currentPointId"] = 0, nil
				case "replaced":
					r["instanceId"] = "124"
				case "wrong-zone":
					r["zone"] = "another"
				case "wrong-disk":
					r["homeDiskId"] = "34"
				case "wrong-claim":
					s["migrationId"], r["migrationId"] = migrationID+"1", migrationID+"1"
				case "ack-outside-request":
					h["checkpointAcknowledgedAt"] = now - 73
				case "failed-retirement":
					steps[4].(rec)["status"] = "failed"
				case "no-activation":
					steps = append(steps[:7], steps[8:]...)
				case "late-verification":
					steps[8].(rec)["completedAt"] = now - 41
				case "ack-before-start":
					h["checkpointAcknowledgedAt"] = now - 81
				}
				stage := rec{"name": "stage-scheduler", "status": "done", "startedAt": now - 79, "completedAt": now - 77}
				if name == "failed-stage" {
					stage["status"] = "failed"
				}
				if name == "duplicate-cutover" {
					steps = append([]any{steps[1]}, steps...)
				}
				steps = append([]any{stage}, steps...)
				assert(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", r, "absent"))
				defer func() {
					assert(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", platformstate.Clear, r))
				}()
				assert(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoffReleased": released, "steps": steps, "schedulerHandoff": s, "output": output}, nil))
				assert(db.FleetRegistry.Patch(ctx, id, rec{"vmHome": h, "vmBootRecovery": b}, nil))
				checkHome(t, "?dryRun=true", want)
				checkHome(t, "", want)
				owner, err := db.Users.Get(ctx, uid)
				assert(err)
				if (owner.Home.HomeMigration != nil) != (want == 200) {
					t.Fatal("unexpected preparation state")
				}
				if want == 200 {
					assert(db.Users.Patch(ctx, uid, rec{"home": rec{"homeMigration": platformstate.Clear}}, nil))
				}
				if name != "ts-original-guest" {
					return
				}
				rt, err := db.FleetRegistry.Get(ctx, id)
				assert(err)
				wake := func(expect bool) {
					t.Helper()
					got, err := adminapi.FrozenReturn(ctx, db, root, rt, owner, now)
					assert(err)
					if got != expect {
						t.Fatalf("lease %v, frozen=%v want %v", owner.ActivationLease["status"], got, expect)
					}
				}
				owner.ActivationLease = rec{"status": "parked", "leaseId": "lease", "targetGatewayId": id, "generation": 3}
				wake(true)
				owner.ActivationLease = rec{"status": "provisioning", "leaseId": "wake", "sourceGatewayId": source, "sourceAssignmentEpoch": 2, "targetGatewayId": id, "generation": 4}
				wake(false)
				root.DesiredStatus, root.Allocation.LeaseID, root.Allocation.Generation = "running", "wake", 4
				wake(true)
				root.Allocation.Generation = 5
				wake(false)
			})
		}
	})
	checkHome(t, "?dryRun=true", 200)
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	if owner.Home.HomeMigration != nil {
		t.Fatal("dry preparation wrote state")
	}
	guest.disks.Home = map[string]any{"id": "77", "sizeGb": 30, "source": home["source"]}
	checkHome(t, "", 409)
	guest.disks.Home = home
	checkHome(t, "", 200)
	allocate := func(suffix, p string, code int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate"+suffix, strings.NewReader(`{"leaseId":"wake","generation":4,"sourceGatewayId":"shared-warm","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"`+p+"}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code || code == 200 && suffix == "" && (!strings.Contains(rec.Body.String(), `"outcome":"resumed"`) || !strings.Contains(rec.Body.String(), `"gatewayId":"gw-alice"`)) {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	// An untouched pending background prewarm must yield to a requested wake
	// both in the controller reconciler and during allocation, while an
	// already-running prewarm must still block allocation.
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "stale-prewarm-reconcile", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": now - 10, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": map[string]any{"gatewayId": id, "uid": uid, "mode": "guest-release", "environmentRollout": true, "generation": 3, "payload": payload},
		"steps": []any{},
	}))
	staleOp, err := db.Journal.GetOperation(ctx, "stale-prewarm-reconcile")
	check(err)
	check(d.prewarmGuest(ctx, *staleOp))
	staleOp, err = db.Journal.GetOperation(ctx, "stale-prewarm-reconcile")
	check(err)
	if staleOp.Status != "failed" || staleOp.Output["prewarmState"] != "superseded" || staleOp.NextAttemptAt != nil {
		t.Fatalf("controller did not supersede untouched pending prewarm on wake: %+v", staleOp)
	}
	// An untouched pending background prewarm on a draining Shared source must
	// also yield when a migration off that draining source is queued for the owner.
	check(db.Gateways.PatchRoot(ctx, source, map[string]any{"desiredStatus": "draining"}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "stale-prewarm-drain-move", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": now - 9, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": map[string]any{"gatewayId": id, "uid": uid, "mode": "guest-release", "environmentRollout": true, "generation": 3, "payload": payload},
		"steps": []any{},
	}))
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "drain-move-off-source", "kind": "migrate-user", "status": "pending",
		"createdAt": now - 8, "createdBy": "operator", "gatewayId": "shared-new", "inputUid": uid,
		"input": map[string]any{"uid": uid, "fromGatewayId": source, "toGatewayId": "shared-new"},
		"steps": []any{},
	}))
	drainPrewarm, err := db.Journal.GetOperation(ctx, "stale-prewarm-drain-move")
	check(err)
	check(d.prewarmGuest(ctx, *drainPrewarm))
	drainPrewarm, err = db.Journal.GetOperation(ctx, "stale-prewarm-drain-move")
	check(err)
	if drainPrewarm.Status != "failed" || drainPrewarm.Output["prewarmState"] != "superseded" || drainPrewarm.NextAttemptAt != nil {
		t.Fatalf("controller did not supersede untouched pending prewarm on draining source with queued move: %+v", drainPrewarm)
	}
	check(db.Journal.PatchOperation(ctx, "drain-move-off-source", map[string]any{"status": "succeeded", "completedAt": now}, nil))
	check(db.Gateways.PatchRoot(ctx, source, map[string]any{"desiredStatus": "running"}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "running-prewarm-blocks-alloc", "kind": "prewarm-gateway", "status": "running",
		"createdAt": now - 9, "startedAt": now - 8, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input":  map[string]any{"gatewayId": id, "uid": uid, "mode": "guest-release", "environmentRollout": true, "generation": 3, "payload": payload},
		"output": map[string]any{"prewarmState": "booting"}, "steps": []any{},
	}))
	allocate("", "", 409)
	check(db.Journal.PatchOperation(ctx, "running-prewarm-blocks-alloc", map[string]any{"status": "failed", "completedAt": now, "error": "fixture"}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "stale-prewarm-alloc", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": now - 5, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": map[string]any{"gatewayId": id, "uid": uid, "mode": "guest-release", "environmentRollout": true, "generation": 3, "payload": payload},
		"steps": []any{},
	}))
	allocate("?dryRun=true", "", 200)
	allocPrewarm, err := db.Journal.GetOperation(ctx, "stale-prewarm-alloc")
	check(err)
	if allocPrewarm.Status != "pending" {
		t.Fatalf("dry-run allocation mutated pending prewarm: %+v", allocPrewarm)
	}
	allocate("", `,"parkedGateway":{"gatewayId":"gw-alice","generation":2}`, 409)
	allocate("", "", 200)
	allocPrewarm, err = db.Journal.GetOperation(ctx, "stale-prewarm-alloc")
	check(err)
	if allocPrewarm.Status != "failed" || allocPrewarm.Output["prewarmState"] != "superseded" || allocPrewarm.NextAttemptAt != nil {
		t.Fatalf("allocation did not supersede untouched pending prewarm: %+v", allocPrewarm)
	}
	checkHome(t, "", 200)
	allocate("", `,"parkedGateway":{"gatewayId":"gw-alice","generation":3}`, 200)
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	status, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	guest.disks.Home = map[string]any{"id": "34", "source": home["source"]}
	if err := d.observeVM(ctx, *root, status); err == nil || len(guest.events) != 3 {
		t.Fatal("changed home disk resumed")
	}
	guest.disks.Home = home
	guest.disks.BootDiskID = "56"
	if err := d.observeVM(ctx, *root, status); err == nil || len(guest.events) != 3 {
		t.Fatal("resumed with a replaced boot disk")
	}
	guest.disks.BootDiskID = "55"
	t.Run("stopped-return", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		type rec = map[string]any
		stopped := maps.Clone(status.VM)
		stopped["status"] = "TERMINATED"
		guest.state.Status = "TERMINATED"
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": stopped}, nil))
		stoppedRT, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		op, err := db.Journal.GetOperation(ctx, prior)
		check(err)
		park, receipt := stoppedReturn(uid, id, source, prior, home, now-70, now-40)
		scheduler := rec{"uid": uid, "slug": "alice", "fromGatewayId": id, "toGatewayId": source, "migrationId": receipt["migrationId"]}
		check(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoff": scheduler, "output": rec{"nativeSourcePark": park, "returnInstance": "123"}}, nil))
		before := guest.writes
		if err := d.observeVM(ctx, *root, stoppedRT); err == nil || !strings.Contains(err.Error(), "VM no longer eligible for restart") || guest.writes != before {
			t.Fatal("missing retirement proof should retain ordinary idle checks", err)
		}
		check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
		check(d.observeVM(ctx, *root, stoppedRT))
		if guest.writes != before+1 || guest.state.Status != "RUNNING" {
			t.Fatal("did not cold-start retained guest")
		}
		check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", platformstate.Clear, receipt))
		check(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoff": platformstate.Clear, "output": op.Output}, nil))
		guest.state.Status = "SUSPENDED"
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": status.VM, "vmInstance": status.VMInstance}, nil))
	})
	t.Run("wake a promoted guest after rollout", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Promotion predates the new guest release. Its marker must survive the next lease.
		disk := maps.Clone(home)
		maps.Copy(disk, map[string]any{"projectId": "project", "zone": "zone", "name": "home", "diskType": "pd-balanced"})
		promoted := maps.Clone(status.VMHome)
		promoted["durableRebuildCandidate"] = map[string]any{"phase": "promoted", "uid": uid, "sourceGatewayId": "former", "sourceAssignmentEpoch": 1, "instanceId": guest.state.ID, "home": disk,
			"targetRelease": map[string]any{"release": 2, "openclawSourceSha": old["openclawSourceSha"], "payloadHash": helm.CanonicalFingerprint(old)}}
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": disk}}, nil))
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": promoted}, nil))
		original := *guest
		guest.state.Labels = map[string]string{"purpose": "octogee-rebuild-candidate", "octogee-environment": "test", "octogee-owner-uid": uid, "octogee-gateway-id": id}
		guest.disks.Home = disk
		current, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		guest.state.Labels["purpose"] = "unrelated"
		if d.observeVM(ctx, *root, current) == nil || guest.state.Status != "SUSPENDED" {
			t.Fatal("resumed guest with changed identity")
		}
		guest.state.Labels["purpose"] = "octogee-rebuild-candidate"
		check(d.observeVM(ctx, *root, current))
		resumed, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if guest.state.Status != "RUNNING" || resumed.VM["status"] != "RUNNING" || nestedMap(resumed.VMHome, "durableRebuildCandidate")["phase"] != "promoted" {
			t.Fatal("promoted guest did not resume with its marker")
		}
		*guest = original
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": home}}, nil))
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": status.VM, "vmInstance": status.VMInstance, "vmHome": status.VMHome}, nil))
	})
	status, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	now++
	// A guest can report boot progress before the provider resume returns.
	guest.resumedAt = func() time.Time {
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "booting", "lastHeartbeatAt": now}}, nil))
		return d.now()
	}
	check(d.observeVM(ctx, *root, status))
	guest.resumedAt = d.now
	observed, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if observed.VM["status"] != "RUNNING" || number(observed.VMInstance["replicas"]) != 1 || observed.Heartbeat["status"] != "booting" {
		t.Fatal("lost boot observation or concurrent guest report")
	}
	bundle, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	identity := nestedMap(bundle, "builderIdentity")
	if strings.Join(guest.events, ",") != "resume,publish,suspend,resume" || identity["leaseId"] != "wake" || number(identity["generation"]) != 4 {
		t.Fatal("wrong retained generation", identity, guest.events)
	}
	initEnv := nestedMap(nestedMap(bundle, "init"), "env")
	if initEnv["OCTOGEE_VM_CLAIM_FINGERPRINT"] != helm.CanonicalFingerprint(identity) {
		t.Fatal("retained wake would leave the previous claim on disk")
	}
	if bootStamp(bundle) == "" || bootStamp(bundle) == bootStamp(prewarmed) || bundle["version"] == prewarmed["version"] {
		t.Fatal("waking a new allocation reused the prior gateway boot label")
	}

	t.Run("recover completed resume without starting twice", func(t *testing.T) {
		// Recreate an interrupted observation with the verified guest running
		// and the registry still suspended. The earlier bundle must not grant
		// another generation permission to record this wake.
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": status.VM, "vmInstance": status.VMInstance}, nil))
		pending, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		identity["generation"] = 3
		check(db.Gateways.PutVMRuntime(ctx, id, bundle))
		if err := d.observeVM(ctx, *root, pending); err == nil {
			t.Fatal("accepted a different staged generation")
		}
		identity["generation"] = 4
		check(db.Gateways.PutVMRuntime(ctx, id, bundle))
		_, revision, err := db.Gateways.GetVMRuntime(ctx, id)
		check(err)
		now++
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": now}, "vmStopOnPark": map[string]any{"reason": "fixture"}}, nil))
		if err := d.observeVM(ctx, *root, pending); err == nil {
			t.Fatal("accepted a concurrent stop instruction")
		}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmStopOnPark": platformstate.Clear}, nil))
		pending, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if pending.VM["status"] != "SUSPENDED" {
			t.Fatal("rejected observation updated the registry")
		}
		now++
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": now}}, nil))
		check(d.observeVM(ctx, *root, pending))
		_, after, err := db.Gateways.GetVMRuntime(ctx, id)
		check(err)
		observed, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if observed.VM["status"] != "RUNNING" || number(observed.Heartbeat["lastHeartbeatAt"]) != now || revision != after || len(guest.events) != 4 {
			t.Fatal("recovery lost the heartbeat or repeated a completed side effect")
		}
	})
	now += 100
	if _, err := d.isolatedMovePod(ctx, *root, true); err == nil {
		t.Fatal("stale checkpoint admitted a live migration")
	}
	sample["observedAt"], sample["bundleVersion"] = now, bundle["version"]
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": sample}, nil))
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "agent": container("agent", "octogee-gateway-builder"), "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	pod, err := d.isolatedMovePod(ctx, *root, true)
	check(err)
	if pod.UID != "octogee-gateway-gw-alice-vm-123" || pod.PodIP != guest.state.InternalIP || !pod.Ready {
		t.Fatal("invalid guest transfer endpoint", pod)
	}
	build, err := d.moveBuild(ctx, *root, pod)
	check(err)
	if build != payload["openclawSourceSha"] {
		t.Fatal("builder build missing")
	}
	t.Run("retained-activation-rollback", func(t *testing.T) { testActivationRollback(t, d, guest) })
	guest.state.ID = "124"
	if _, err := d.isolatedMovePod(ctx, *root, true); err == nil {
		t.Fatal("accepted replaced VM")
	}
	guest.state.ID = "123"
	now += 100
	check(db.Users.SetActivationLease(ctx, uid, platformstate.Clear, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))
	check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, nil))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": map[string]any{"leaseId": "operator-prior", "claimedByUid": uid, "generation": 4}, "desiredStatus": "paused", "updatedBy": "return-proof"}, nil))
	returned, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	returned.VM["status"], returned.VM["stopReason"] = "SUSPENDED", "idle"
	returned.VMInstance["replicas"] = 0
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": returned.VM, "vmInstance": returned.VMInstance}, nil))
	guest.state.Status = "SUSPENDED"
	release.Payload, release.Artifact = old, old
	release.PayloadHash = helm.CanonicalFingerprint(old)
	handler = adminapi.NewServer(adminapi.ServerDeps{Store: db, ReleaseAuthority: fixtureAuthority{release}, InternalServiceKey: "fixture", Now: d.now}).Handler()
	give := func(code int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway", strings.NewReader(`{"sourceSha":"`+sha+`","sizingProfile":"retained"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var result map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		if code == 202 && result["gatewayId"] != id {
			t.Fatal("operator created a duplicate computer")
		}
		return textField(result, "operationId")
	}
	freeze()
	give(409)
	type record = map[string]any
	const previous = "shared-before-ship"
	flushed := func(epoch int) record {
		return record{"forwardRecovery": record{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": epoch}}
	}
	check(db.Journal.CreateOperation(ctx, record{
		"id": "return-proof", "kind": "migrate-user", "origin": "operator", "status": "succeeded", "createdAt": now - 90, "startedAt": now - 80,
		"cutoverCommittedAt": now - 70, "completedAt": now - 40, "schedulerHandoffReleased": true, "schedulerHandoff": flushed(0),
		"createdBy": "fixture", "inputUid": uid, "input": record{"uid": uid, "userSlug": "alice", "fromGatewayId": id, "toGatewayId": previous},
		"output": record{"returnInstance": "123", "nativeSourcePark": record{"parked": "suspended"}}, "steps": []any{},
	}))
	check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}}, nil))
	// Product releases the operator hold after the owner settles on Shared.
	// The normal acceptance restore uses --to-isolated without a new hold.
	releaseHold := func(status int) {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/admin/users/"+uid+"/placement", strings.NewReader(`{"managedBy":"cowboy","expectedGatewayId":"`+source+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	releaseHold(200)
	// Simulate a queued environment request from the previous release. It
	// cannot perform a lease prewarm, but would reserve the owner forever.
	check(db.Journal.CreateOperation(ctx, record{
		"id": "old-env-update", "kind": "prewarm-gateway", "status": "pending", "createdAt": now - 1, "createdBy": "fixture", "gatewayId": id, "inputUid": uid, "steps": []any{},
		"input": record{"mode": "guest-release", "environmentRollout": true, "uid": uid, "gatewayId": id, "generation": 4, "sourceSha": sha, "payload": old},
	}))
	stale, e := db.Journal.GetOperation(ctx, "old-env-update")
	check(e)
	events := len(guest.events)
	check(d.advanceOperation(ctx, *stale))
	if e := d.advanceOperation(ctx, *stale); e == nil {
		t.Fatal("replayed stale prewarm")
	}
	settled, e := db.Journal.GetOperation(ctx, stale.ID)
	check(e)
	if settled.Status != "failed" || settled.StartedAt != nil || settled.CompletedAt == nil || settled.Output["prewarmState"] != "ineligible" || settled.Output["returnOperationId"] != "return-proof" || len(guest.events) != events {
		t.Fatal("obsolete prewarm was not refused before guest work")
	}
	assertManagement := func(want string) {
		t.Helper()
		owner, err := db.Users.Get(ctx, uid)
		check(err)
		if owner.OpenClaw.ManagedBy != want {
			t.Fatal("wrong user management", owner.OpenClaw.ManagedBy)
		}
	}
	assertManagement("cowboy")
	// Releasing placement on Shared does not release the operator allocation.
	enqueue("?dryRun=true", 409)
	enqueue("", 409)
	check(db.Journal.PatchOperation(ctx, "return-proof", map[string]any{"output": map[string]any{"returnInstance": "456"}}, nil))
	give(409)
	assertManagement("cowboy")
	check(db.Journal.PatchOperation(ctx, "return-proof", map[string]any{"output": map[string]any{"returnInstance": "123", "nativeSourcePark": map[string]any{"parked": "suspended"}}}, nil))
	// A ship drained the return destination while the isolated VM remained
	// suspended. The current assignment must prove that exact move.
	drain := adminapi.SharedDrainMove(platformstate.GatewayAssignment{GatewayID: previous, UID: uid, Slug: "alice", Epoch: 1}, source, 0)
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.after-drain"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.DeleteAssignment(ctx, source, uid, nil); err != nil {
			return err
		}
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: "alice", Epoch: 2, State: "serving", Source: "migrate-user", CreatedAt: now - 20, UpdatedAt: now - 20, UpdatedByOperationID: &drain.ID}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, record{"gateway": record{"gatewayId": source, "gatewayAssignedAt": now - 20}}, nil)
	}))
	check(db.Journal.CreateOperation(ctx, record{
		"id": drain.ID, "kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": now - 35, "startedAt": now - 30,
		"cutoverCommittedAt": now - 20, "completedAt": now - 10, "schedulerHandoffReleased": true, "schedulerHandoff": flushed(1), "output": record{"sharedMoveVersion": "1"},
		"createdBy": "glm-controller-placement-policy", "inputUid": uid, "gatewayId": source,
		"input": record{"uid": uid, "userSlug": "alice", "fromGatewayId": previous, "toGatewayId": source, "source": drain.Source}, "steps": []any{},
	}))
	giveID := give(202)
	assertManagement("operator")
	releaseHold(409)
	give(409)
	move, err := db.Journal.GetOperation(ctx, giveID)
	check(err)
	warmID := textField(move.Input, "awaitGuestRelease")
	if warmID == "" {
		t.Fatal("migration not linked to verified guest deployment")
	}
	pendingWarm, err := db.Journal.GetOperation(ctx, warmID)
	check(err)
	check(db.Journal.PatchOperation(ctx, drain.ID, record{"schedulerHandoff": flushed(0)}, nil))
	if _, err := readParkedGuest(ctx, db, *pendingWarm, now); err == nil {
		t.Fatal("accepted a gap between the frozen return and Shared drain")
	}
	check(db.Journal.PatchOperation(ctx, drain.ID, record{"schedulerHandoff": flushed(1)}, nil))
	if _, err := readParkedGuest(ctx, db, *pendingWarm, now); err != nil {
		t.Fatalf("operator prewarm after Shared drain: %v", err)
	}
	drained, err := db.Journal.GetOperation(ctx, drain.ID)
	check(err)
	rebuild := maps.Clone(drained.Input)
	rebuild["durableRebuild"], rebuild["expectedSourceEpoch"], rebuild["plannedSharedRestore"] = true, 1, record{"targetPodUid": "new-pod"}
	check(db.Journal.PatchOperation(ctx, drain.ID, record{"input": rebuild, "output": record{"sharedRebuildVersion": "1", "phase": "complete"}}, nil))
	if _, err := readParkedGuest(ctx, db, *pendingWarm, now); err != nil {
		t.Fatalf("operator prewarm after Shared rebuild: %v", err)
	}
	check(db.Journal.PatchOperation(ctx, drain.ID, record{"input": drained.Input, "output": drained.Output}, nil))
	t.Run("several Shared drains after an operator return", func(t *testing.T) {
		served, err := db.Gateways.GetAssignment(ctx, source, uid)
		check(err)
		check(db.Journal.PatchOperation(ctx, drain.ID, record{"status": "failed"}, nil))
		ids := drainSharedChain(t, ctx, db, uid, "alice", 1, now-39, previous, "shared-chainb", "shared-chainc", source)
		requireSharedChain(t, ctx, db, ids, func() (bool, error) {
			root, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			rt, err := db.FleetRegistry.Get(ctx, id)
			check(err)
			owner, err := db.Users.Get(ctx, uid)
			check(err)
			return adminapi.FrozenPrewarmReturn(ctx, db, root, rt, owner, now, "return-proof")
		})
		for _, id := range ids {
			check(db.Journal.PatchOperation(ctx, id, record{"status": "failed"}, nil))
		}
		check(db.Journal.PatchOperation(ctx, drain.ID, record{"status": "succeeded"}, nil))
		check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.restore-drain"}, func(tx *platformstate.Store) error {
			if err := tx.Gateways.DeleteAssignment(ctx, source, uid, nil); err != nil {
				return err
			}
			if err := tx.Gateways.CreateAssignment(ctx, *served); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, uid, record{"gateway": record{"gatewayId": source, "gatewayAssignedAt": served.UpdatedAt}}, nil)
		}))
	})
	check(d.advanceOperation(ctx, *move))
	for range 3 {
		check(d.operationTick(ctx))
	}
	if guest.state.Status != "RUNNING" {
		t.Fatal("operator did not resume original guest")
	}
	now += 100
	operatorBundle, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	sample["observedAt"], sample["bundleVersion"] = now, operatorBundle["version"]
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": sample}, nil))
	digest = "sha256:" + strings.Repeat("1", 64)
	gen, podUID, migrationID := 5, "octogee-gateway-"+id+"-vm-123", ""
	d.surge = prelaunchClient(t, id, testFleetKey(t), podUID, "aaaaaaa-oc2026.12.13", &gen, &podUID, &migrationID)
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "booting", "startedAt": now, "lastHeartbeatAt": now, "mountedCustomers": []string{}, "openclawProcess": map[string]any{"state": "held"}, "configuredBuilder": map[string]any{"state": "claimed", "generation": gen}}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "agent": container("agent", "octogee-gateway-builder"), "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	check(d.operationTick(ctx))
	now += 10
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "booting", "startedAt": now, "lastHeartbeatAt": now, "mountedCustomers": []string{}, "openclawProcess": map[string]any{"state": "held"}, "configuredBuilder": map[string]any{"state": "claimed", "generation": gen}}, "vmImages": map[string]any{"instanceId": "123", "observedAt": now, "agent": container("agent", "octogee-gateway-builder"), "containers": []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}}}, nil))
	check(d.operationTick(ctx))
	warmer, err := db.Journal.GetOperation(ctx, warmID)
	check(err)
	move, err = db.Journal.GetOperation(ctx, giveID)
	check(err)
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	if root.Allocation.Generation != 5 || !strings.HasPrefix(root.Allocation.LeaseID, "operator-") || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != 5 || warmer.Status != "succeeded" || warmer.Output["prewarmState"] != "activation-ready" || move.Status != "pending" || strings.Join(guest.events, ",") != "resume,publish,suspend,resume,resume,publish" {
		t.Fatalf("repeated operator activation failed %v %+v %+v", guest.events, root, warmer)
	}
	epoch := 2
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-alice-coach", StoreID: "10000000-0000-4000-8000-000000000001", Schema: "agent_alice", GatewayID: &source, AssignmentEpoch: &epoch, RecordedAt: 2}))
	if _, err := migration.ReadMove(ctx, db, *move); err != nil {
		t.Fatalf("returned operator move: %v", err)
	}
	output := maps.Clone(warmer.Output)
	output["instanceId"] = "456"
	check(db.Journal.PatchOperation(ctx, warmID, map[string]any{"output": output}, nil))
	if _, err := migration.ReadMove(ctx, db, *move); err == nil {
		t.Fatal("accepted replacement instance")
	}
	check(db.Journal.PatchOperation(ctx, warmID, map[string]any{"output": warmer.Output}, nil))
	check(db.Journal.PatchOperation(ctx, "return-proof", map[string]any{"status": "failed"}, nil))
	if _, err := migration.ReadMove(ctx, db, *move); err == nil {
		t.Fatal("accepted failed return")
	}
	check(db.Journal.PatchOperation(ctx, giveID, map[string]any{"status": "failed", "completedAt": now, "error": "fixture end"}, nil))
	t.Run("same-payload-prewarm-after-rollback-fence", func(t *testing.T) {
		// When latestRelease > liveRelease (e.g. after a prior rollback) and
		// before.PayloadHash == hash, startGuest must fence against
		// root.LatestRelease rather than root.DesiredRelease.
		check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "cowboy"}}, nil))
		check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "customer-parked", "generation": 5, "targetGatewayId": id, "status": "parked"}, platformstate.ActivationLeaseFence{HasLeaseID: false}))
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": map[string]any{"leaseId": "customer-parked", "claimedByUid": uid, "generation": 5}, "desiredStatus": "paused", "updatedBy": "fixture"}, nil))
		rel5, err := db.Gateways.GetRelease(ctx, id, 5)
		check(err)
		note := "inactive rollback tail"
		_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: 5, CreatedAt: now, CreatedBy: "fixture", SourceRelease: new(5), Note: &note, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload), Activate: false, UpdatedBy: "fixture"})
		check(err)
		guest.state.Status = "SUSPENDED"
		parkedRT, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		parkedVM := maps.Clone(parkedRT.VM)
		parkedVM["status"] = "SUSPENDED"
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": parkedVM}, nil))
		check(db.Journal.CreateOperation(ctx, map[string]any{
			"id": "same-payload-after-rollback", "kind": "prewarm-gateway", "status": "pending",
			"createdAt": now, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
			"input": map[string]any{"gatewayId": id, "uid": uid, "mode": "guest-release", "environmentRollout": true, "generation": 5, "payload": rel5.Payload},
			"steps": []any{},
		}))
		sameOp, err := db.Journal.GetOperation(ctx, "same-payload-after-rollback")
		check(err)
		check(d.prewarmGuest(ctx, *sameOp))
		sameOp, err = db.Journal.GetOperation(ctx, "same-payload-after-rollback")
		check(err)
		if sameOp.Status != "running" || sameOp.Output["prewarmState"] != "booting" || number(sameOp.Output["release"]) != 5 {
			t.Fatalf("same-payload prewarm after rollback failed: %+v", sameOp)
		}
	})
}

func TestOnlyUnstartedEnvironmentPrewarmCanBeRefused(t *testing.T) {
	base := platformstate.OperationRecord{Kind: "prewarm-gateway", Status: "pending", Input: map[string]any{"mode": "guest-release", "environmentRollout": true}}
	if !untouchedEnvironmentPrewarm(base) {
		t.Fatal("missing legacy environment prewarm")
	}
	for _, mutate := range []func(*platformstate.OperationRecord){
		func(o *platformstate.OperationRecord) { o.Status = "running" },
		func(o *platformstate.OperationRecord) { o.FirstStartedAt = new(int64) },
		func(o *platformstate.OperationRecord) { o.Steps = []any{"booting"} },
		func(o *platformstate.OperationRecord) { o.Output = map[string]any{"prewarmState": "booting"} },
		func(o *platformstate.OperationRecord) { o.Input["operatorMove"] = "reserved" },
		func(o *platformstate.OperationRecord) { delete(o.Input, "environmentRollout") },
	} {
		op := base
		op.Input = maps.Clone(base.Input)
		mutate(&op)
		if untouchedEnvironmentPrewarm(op) {
			t.Fatal("started, paired or explicit prewarm misclassified")
		}
	}
}

func TestValidateCustomerPrewarmLease(t *testing.T) {
	alloc := platformstate.IsolatedGatewayAllocation{Generation: 27, LeaseID: "lease-27"}
	opAlloc := platformstate.IsolatedGatewayAllocation{Generation: 27, LeaseID: "operator-27"}
	for _, tc := range []struct {
		name  string
		lease map[string]any
		alloc platformstate.IsolatedGatewayAllocation
		ok    bool
	}{
		{"matching parked", map[string]any{"status": "parked", "targetGatewayId": "gw-1", "generation": 27, "leaseId": "lease-27"}, alloc, true},
		{"newer targetless parked", map[string]any{"status": "parked", "targetGatewayId": nil, "generation": 29, "leaseId": "lease-29"}, alloc, true},
		{"same gen targetless parked rejected", map[string]any{"status": "parked", "targetGatewayId": nil, "generation": 27, "leaseId": "lease-27"}, alloc, false},
		{"targetless parked with pendingDemand rejected", map[string]any{"status": "parked", "targetGatewayId": nil, "pendingDemand": map[string]any{"at": 1}, "generation": 29, "leaseId": "lease-29"}, alloc, false},
		{"targetless parked on operator alloc rejected", map[string]any{"status": "parked", "targetGatewayId": nil, "generation": 29, "leaseId": "lease-29"}, opAlloc, false},
		{"wrong target parked rejected", map[string]any{"status": "parked", "targetGatewayId": "gw-other", "generation": 27, "leaseId": "lease-27"}, alloc, false},
		{"requested next gen", map[string]any{"status": "requested", "targetGatewayId": nil, "generation": 28, "sourceGatewayId": "shared-1"}, alloc, true},
		{"requested higher gen", map[string]any{"status": "requested", "targetGatewayId": nil, "generation": 30, "sourceGatewayId": "shared-1"}, alloc, true},
		{"requested same gen rejected", map[string]any{"status": "requested", "targetGatewayId": nil, "generation": 27, "sourceGatewayId": "shared-1"}, alloc, false},
		{"requested wrong source rejected", map[string]any{"status": "requested", "targetGatewayId": nil, "generation": 28, "sourceGatewayId": "shared-other"}, alloc, false},
	} {
		got := validateCustomerPrewarmLease(tc.lease, "gw-1", "shared-1", tc.alloc)
		if (got == "") != tc.ok {
			t.Errorf("%s: got=%q wantOk=%v", tc.name, got, tc.ok)
		}
	}
}

func testUnavailableRetryReport(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord, rt *platformstate.FleetRegistryRecord, now int64) {
	t.Helper()
	ctx := t.Context()
	sample := maps.Clone(rt.VMBootRecovery)
	sample["ready"], sample["bundleVersion"], sample["observedAt"] = false, "unavailable", now
	if err := db.FleetRegistry.Patch(ctx, rt.GatewayID, map[string]any{"vmBootRecovery": sample}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := number(rt.VM["startedAt"]) + guestResumeReportBound.Milliseconds()
	if _, err := readParkedGuest(ctx, db, op, deadline-1); err != nil {
		t.Fatal("negative boot sample should still wait", err)
	}
	if _, err := readParkedGuest(ctx, db, op, deadline); !errors.Is(err, errGuestReportOverdue) {
		t.Fatal("negative boot sample lost rollback deadline", err)
	}
}

func TestGuestAgentPublishedWaitsForRestartBeforePrewarmSuspend(t *testing.T) {
	oldDigest := "sha256:" + strings.Repeat("1", 64)
	newDigest := "sha256:" + strings.Repeat("2", 64)
	desired := "registry/octogee-gateway-builder@" + newDigest
	oldRef := "registry/octogee-gateway-builder@" + oldDigest
	publishedAt := int64(100_000)

	agentRow := func(ref string, running bool) map[string]any {
		return map[string]any{"name": "agent", "running": running, "imageReference": ref, "digests": []any{ref}}
	}

	// Still reporting old agent image after PublishGuestImage must not suspend.
	if guestAgentPublished(map[string]any{"observedAt": publishedAt + 2_000, "agent": agentRow(oldRef, true)}, desired, publishedAt, publishedAt+2_000) {
		t.Fatal("allowed suspend while old agent was still running")
	}
	// New agent image observed before or at the exact publishedAt millisecond must not suspend.
	if guestAgentPublished(map[string]any{"observedAt": publishedAt - 1, "agent": agentRow(desired, true)}, desired, publishedAt, publishedAt+2_000) {
		t.Fatal("allowed suspend on pre-publish agent observation")
	}
	if guestAgentPublished(map[string]any{"observedAt": publishedAt, "agent": agentRow(desired, true)}, desired, publishedAt, publishedAt+2_000) {
		t.Fatal("allowed suspend on same-millisecond pre-publish agent observation")
	}
	// Stopped new agent must not suspend.
	if guestAgentPublished(map[string]any{"observedAt": publishedAt + 5_000, "agent": agentRow(desired, false)}, desired, publishedAt, publishedAt+5_000) {
		t.Fatal("allowed suspend while new agent was not running")
	}
	// Running new agent observed after publishedAt satisfies the gate immediately.
	if !guestAgentPublished(map[string]any{"observedAt": publishedAt + 12_000, "agent": agentRow(desired, true)}, desired, publishedAt, publishedAt+12_000) {
		t.Fatal("did not unblock after restarted agent reported desired image")
	}
	// Legacy agent (no agent field) must wait out guestAgentRestartGrace plus a fresh observation.
	beforeGrace := publishedAt + guestAgentRestartGrace.Milliseconds() - 1
	if guestAgentPublished(map[string]any{"observedAt": beforeGrace}, desired, publishedAt, beforeGrace) {
		t.Fatal("allowed legacy agent suspend before restart grace elapsed")
	}
	atGrace := publishedAt + guestAgentRestartGrace.Milliseconds()
	if guestAgentPublished(map[string]any{"observedAt": beforeGrace}, desired, publishedAt, atGrace) {
		t.Fatal("allowed legacy agent suspend on stale pre-grace observation")
	}
	if !guestAgentPublished(map[string]any{"observedAt": atGrace}, desired, publishedAt, atGrace) {
		t.Fatal("did not unblock legacy agent once fresh post-grace observation arrived")
	}
	// Matching metadata with no guestImagePublishedAt must still reject an old agent or missing agent row.
	if guestAgentPublished(map[string]any{"observedAt": publishedAt, "agent": agentRow(oldRef, true)}, desired, 0, publishedAt) {
		t.Fatal("allowed suspend without publishedAt while agent still ran old digest")
	}
	if guestAgentPublished(map[string]any{"observedAt": publishedAt}, desired, 0, publishedAt) {
		t.Fatal("allowed suspend without publishedAt and without agent row")
	}
	if !guestAgentPublished(map[string]any{"observedAt": publishedAt, "agent": agentRow(desired, true)}, desired, 0, publishedAt) {
		t.Fatal("did not unblock matching metadata when agent already reported desired digest")
	}
	// Stalled old agent digest past guestResumeReportBound becomes overdue for rollback.
	started := publishedAt - 1_000
	op := platformstate.OperationRecord{
		Status:    "running",
		StartedAt: &started,
		Output:    map[string]any{"prewarmState": "booting", "guestImagePublishedAt": publishedAt},
	}
	payload := map[string]any{
		"imageRepository":  "registry/octogee-gateway",
		"imageTag":         "tag@" + newDigest,
		"profileImages":    map[string]any{"isolated": map[string]any{"imageRepository": "registry/octogee-gateway-builder", "imageTag": "tag@" + newDigest}},
		"gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": "tag@" + newDigest},
	}
	rt := &platformstate.FleetRegistryRecord{
		VM:       map[string]any{"status": "RUNNING"},
		VMImages: map[string]any{"observedAt": publishedAt + guestResumeReportBound.Milliseconds() - 1, "agent": agentRow(oldRef, true)},
	}
	if guestAgentPublishOverdue(op, rt, payload, publishedAt+guestResumeReportBound.Milliseconds()-1) {
		t.Fatal("marked agent wait overdue before bound elapsed")
	}
	rt.VMImages["observedAt"] = publishedAt + guestResumeReportBound.Milliseconds()
	if !guestAgentPublishOverdue(op, rt, payload, publishedAt+guestResumeReportBound.Milliseconds()) {
		t.Fatal("did not mark stalled old agent overdue at bound")
	}
}
