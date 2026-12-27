package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The provider succeeded but the controller never saw the result.
type lostSuspend struct{ *warmVM }

func (v lostSuspend) Suspend(ctx context.Context, zone, name string) error {
	if err := v.warmVM.Suspend(ctx, zone, name); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

// Continue the retained-guest fixture after wake. The previous generation's
// unconsumed scheduler retirement must survive either rollback.
func testActivationRollback(t *testing.T, d *deploymentReconciler, guest *warmVM) {
	type rec = map[string]any
	const id, uid, source, prior, op = "gw-alice", "u-alice", "shared-warm", "builder-return-gw-alice-g3", "builder-activate-gw-alice-g4"
	const mig = "mig-" + op
	ctx, db, now := t.Context(), d.store, d.now().UnixMilli()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	old, err := db.Users.Get(ctx, uid)
	check(err)
	prev, err := db.Journal.GetOperation(ctx, prior)
	check(err)
	before, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	oldSurge, oldVM, oldClock := d.surge, d.vm, d.now
	oldEvents := len(guest.events)
	returnID := fmt.Sprintf("mig-%s:scheduler:1:claim:%d", prior, *prev.StartedAt)
	scheduler := rec{"uid": uid, "slug": "alice", "fromGatewayId": id, "toGatewayId": source, "migrationId": returnID}
	receipt := rec{"uid": uid, "slug": "alice", "sourceGatewayId": id, "sharedGatewayId": source, "returnOperationId": prior, "migrationId": returnID, "instanceId": "123", "instanceName": "name", "zone": "zone", "homeDiskId": "33", "homeDiskSource": guest.disks.Home["source"], "cutoverCommittedAt": *prev.CutoverCommittedAt, "completedAt": *prev.CompletedAt}
	check(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoff": scheduler}, nil))
	check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
	defer func() {
		d.vm, d.now = oldVM, oldClock
		guest.state.Status, guest.events, d.surge = "RUNNING", guest.events[:oldEvents], oldSurge
		check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", platformstate.Clear, receipt))
		check(db.Users.SetActivationLease(ctx, uid, old.ActivationLease, platformstate.ActivationLeaseFence{}))
		check(db.Journal.PatchOperation(ctx, prior, rec{"schedulerHandoff": platformstate.Clear}, nil))
		check(db.Gateways.PatchRoot(ctx, id, rec{"desiredStatus": "running", "updatedBy": "fixture"}, nil))
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": before.VM, "vmInstance": before.VMInstance, "heartbeat": before.Heartbeat}, nil))
	}()
	lease := maps.Clone(old.ActivationLease)
	lease["status"], lease["activationOperationId"], lease["requestedAt"], lease["cause"] = "activating", op, now-45, "user"
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	plan, err := migration.ReadSchedulerRetirement(ctx, db, *owner, id, now)
	check(err)
	raw, err := json.Marshal(plan)
	check(err)
	pod := compute.GatewayVMPodName(id, "123")
	handoff := rec{"uid": uid, "slug": "alice", "fromGatewayId": source, "toGatewayId": id, "scheduleTransfer": true, "migrationId": fmt.Sprintf("%s:scheduler:8:claim:%d", mig, now-30)}
	var steps []any
	for i, key := range []string{"keys-sync-state", "pre-sync-state", "rollback:unmount-target"} {
		start := now - 30 + int64(i*8)
		step := rec{"name": key, "status": "done", "startedAt": start, "completedAt": start + 8}
		steps = append(steps, step)
		if i == 2 {
			break
		}
		mode := []string{"keys", "pre"}[i]
		end := start + 7
		task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(mig, mode), Kind: "gateway-rsync-transfer", MigrationID: mig, Slug: "alice", Mode: mode, SourceGatewayID: source, TargetGatewayID: id, Status: "succeeded", Attempt: 1, AttemptID: "attempt-" + mode, CreatedAt: start, UpdatedAt: end, StartedAt: start + 1, CompletedAt: &end}
		if i == 1 {
			msg := "finish-rsync-import refused"
			task.Error = &msg
			task.Status = "failed"
			step["status"] = "failed"
		}
		check(db.MigrationTasks.Claim(ctx, task, "", true))
	}
	check(db.Journal.CreateOperation(ctx, rec{"id": op, "kind": "migrate-user", "origin": "automatic", "status": "failed", "createdAt": now - 40, "startedAt": now - 30, "completedAt": now - 6, "rolledBack": true, "schedulerHandoff": handoff, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": now - 6, "createdBy": "glm-controller-placement-policy", "gatewayId": id, "inputUid": uid, "attempts": 7, "input": rec{"uid": uid, "userSlug": "alice", "source": "builder-activation-lease", "fromGatewayId": source, "toGatewayId": id}, "output": rec{"sharedMoveVersion": "1", "targetPodUid": pod, "priorSchedulerDigest": fmt.Sprintf("%x", sha256.Sum256(raw))}, "steps": steps}))
	failed, err := db.Journal.GetOperation(ctx, op)
	check(err)
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	post := func(suffix string) bool {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/activation-lease/fail-and-park"+suffix, strings.NewReader(`{"leaseId":"wake","generation":4,"targetGatewayId":"gw-alice","operationId":"builder-activate-gw-alice-g4","message":"pre-copy failed"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var reply map[string]any
		return w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &reply) == nil && reply["parked"] == true
	}
	request := func(suffix string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/activation-lease/fail-and-park"+suffix, strings.NewReader(`{"leaseId":"wake","generation":4,"targetGatewayId":"gw-alice","operationId":"builder-activate-gw-alice-g4","message":"pre-copy failed"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	heartbeat := rec{"status": "ready", "lastHeartbeatAt": now, "mountedCustomers": []any{}, "migratingIn": []any{}, "configuredBuilder": rec{"state": "claimed", "generation": 4}, "openclawProcess": rec{"state": "serving"}}
	check(db.FleetRegistry.Patch(ctx, id, rec{"heartbeat": heartbeat}, nil))
	// History, prior scheduler pin and serving epoch must all still match.
	for _, change := range []rec{{"schedulerHandoffReleased": false}, {"steps": steps[:2]}, {"output": rec{"priorSchedulerDigest": "stale"}}} {
		check(db.Journal.PatchOperation(ctx, op, change, nil))
		if post("") {
			t.Fatal("accepted invalid rollback", change)
		}
		check(db.Journal.PatchOperation(ctx, op, rec{"schedulerHandoffReleased": true, "steps": steps, "output": failed.Output}, nil))
	}
	failed, err = db.Journal.GetOperation(ctx, op)
	check(err)
	lease["sourceAssignmentEpoch"] = 1
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
	if post("") {
		t.Fatal("accepted another serving epoch")
	}
	check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
	staleRetirement := func(want string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+id+"/retire-owned", strings.NewReader(`{"ownerUid":"u-alice","generation":4,"leaseId":"wake","reason":"activation-failed","telemetryFenceStatus":"terminal-failure","telemetryFenceOperationId":"builder-activate-gw-alice-g4"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 409 || !strings.Contains(w.Body.String(), want) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	request("?dryRun=true")
	dry, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	if dry.DesiredStatus != "running" {
		t.Fatal("dry run requested a pause")
	}
	// Keep the pre-copy dry run above. Exercise the full suspend with a
	// later failure after Shared quiesced and restored its schedules.
	running, e := db.Gateways.GetRoot(ctx, id)
	check(e)
	guestRecord, e := db.FleetRegistry.Get(ctx, id)
	check(e)
	verify := func() error { return adminapi.CheckRollbackPark(ctx, db, *running, guestRecord, op, now, false) }
	refuse := func(why string) {
		t.Helper()
		if verify() == nil {
			t.Fatal("accepted", why)
		}
	}
	done := now - 2
	history := []any{steps[0], maps.Clone(steps[1].(rec))}
	history[1].(rec)["status"] = "done"
	for i, name := range []string{"wait-for-active-work", "quiesce-source", "remove-schedules", "rollback:unmount-target"} {
		start := now - 14 + int64(3*i)
		status := "done"
		if i == 2 {
			status = "failed"
		}
		history = append(history, rec{"name": name, "status": status, "startedAt": start, "completedAt": start + 3})
	}
	output := maps.Clone(failed.Output)
	output["sourcePodUid"] = "original"
	check(db.Journal.PatchOperation(ctx, op, rec{"steps": history, "output": output, "completedAt": done, "schedulerHandoffReleasedAt": done}, nil))
	hb := rec{"status": "ready", "mountedCustomers": []any{"alice"}, "lastHeartbeatAt": now}
	k := rec{"status": "ready", "pods": []any{rec{"uid": "original"}}, "observedAt": now}
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": source, "runtime": "cluster", "lifecycle": "serving", "createdAt": 1, "release": 1, "helm": rec{}, "heartbeat": hb, "kubernetes": k, "lastError": rec{}}))
	tr := platformstate.ScheduleTransfer{UID: uid, Slug: "alice", MigrationID: mig, SourceGatewayID: source, TargetGatewayID: id, SnapshotAt: now - 10, Records: []any{}, Skipped: []any{}, RestoreAttemptedTo: source, RestoredTo: source, RestoreAttemptedAt: done, RestoredAt: done, RestoreFailures: []any{}}
	check(db.ScheduleTransfers.Create(ctx, tr))
	check(db.Gateways.PatchAssignment(ctx, source, uid, rec{"updatedByOperationId": op, "updatedAt": done}, nil))
	refuse("failed pre-copy")
	pre, e := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(mig, "pre"))
	check(e)
	pre.Status, pre.Error = "succeeded", nil
	check(db.MigrationTasks.Claim(ctx, *pre, pre.Revision, false))
	check(verify())
	// A draining Shared source that is still serving the owner remains eligible, while retired is refused.
	check(db.Gateways.PatchRoot(ctx, source, rec{"desiredStatus": "draining"}, nil))
	check(verify())
	check(db.Gateways.PatchRoot(ctx, source, rec{"desiredStatus": "retired"}, nil))
	refuse("retired Shared source")
	check(db.Gateways.PatchRoot(ctx, source, rec{"desiredStatus": "running"}, nil))

	// A held unreserved guest with an older unavailable boot-recovery probe still passes
	// when its vmImages and heartbeat observations are fresh post-completion.
	heldGuest := *guestRecord
	heldGuest.Heartbeat = maps.Clone(guestRecord.Heartbeat)
	heldGuest.Heartbeat["status"] = "booting"
	heldGuest.Heartbeat["startedAt"] = now - 30
	heldGuest.Heartbeat["openclawProcess"] = rec{"state": "held"}
	heldGuest.VMBootRecovery = maps.Clone(guestRecord.VMBootRecovery)
	heldGuest.VMBootRecovery["ready"] = false
	heldGuest.VMBootRecovery["bundleVersion"] = "unavailable"
	heldGuest.VMBootRecovery["observedAt"] = now - 30
	if err := adminapi.CheckRollbackPark(ctx, db, *running, &heldGuest, op, now, false); err != nil {
		t.Fatalf("expected held unreserved guest with older unavailable boot-recovery sample to pass, got %v", err)
	}
	staleReadyGuest := *guestRecord
	staleReadyGuest.VMBootRecovery = maps.Clone(guestRecord.VMBootRecovery)
	staleReadyGuest.VMBootRecovery["observedAt"] = now - 30
	if err := adminapi.CheckRollbackPark(ctx, db, *running, &staleReadyGuest, op, now, false); err == nil {
		t.Fatal("accepted ready guest with pre-completion vmBootRecovery observation")
	}

	tr.RestoredTo = id
	check(db.ScheduleTransfers.Put(ctx, tr))
	refuse("schedules restored on Builder")
	tr.RestoredTo = source
	check(db.ScheduleTransfers.Put(ctx, tr))
	check(db.Gateways.PatchAssignment(ctx, source, uid, rec{"updatedAt": done - 1}, nil))
	refuse("unrelated serving assignment")
	check(db.Gateways.PatchAssignment(ctx, source, uid, rec{"updatedAt": done}, nil))
	hb["lastHeartbeatAt"] = done - 1
	check(db.FleetRegistry.Patch(ctx, source, rec{"heartbeat": hb}, nil))
	refuse("pre-rollback heartbeat")
	hb["lastHeartbeatAt"] = now
	k["pods"] = []any{rec{"uid": "replacement"}}
	check(db.FleetRegistry.Patch(ctx, source, rec{"heartbeat": hb, "kubernetes": k}, nil))
	refuse("replaced Shared writer")
	k["pods"] = []any{rec{"uid": "original"}}
	check(db.FleetRegistry.Patch(ctx, source, rec{"kubernetes": k}, nil))
	failed, err = db.Journal.GetOperation(ctx, op)
	check(err)
	request("")
	request("")
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	if root.DesiredStatus != "paused" || root.UpdatedBy != op {
		t.Fatalf("rollback did not request a guarded pause %+v", root)
	}
	staleRetirement("activation rollback owns")
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	state := rec{"gatewayId": id, "podUid": pod, "startedAt": now - 60, "status": "ready", "version": "test", "customers": []string{}, "migratingIn": []string{}}
	ready := rec{"openclawUp": true, "handoffReleased": true, "prelaunchState": "serving"}
	d.surge = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case "/health":
			check(json.NewEncoder(w).Encode(rec{"podUid": pod, "status": "ready", "rsyncAttemptFencing": true}))
		case "/surge-ready":
			check(json.NewEncoder(w).Encode(ready))
		case "/fleet-state/" + id:
			check(json.NewEncoder(w).Encode(state))
		default:
			t.Fatal(req.URL.Path)
		}
		return w.Result(), nil
	})}
	for _, key := range []string{"migratingIn", "customers", "terminalTarget"} {
		if key == "terminalTarget" {
			ready[key] = rec{"migrationId": mig}
		} else {
			state[key] = []string{"alice"}
		}
		if err := d.observeVM(ctx, *root, rt); err == nil || len(guest.events) != oldEvents {
			t.Fatal("parked despite", key)
		}
		if key == "terminalTarget" {
			delete(ready, key)
		} else {
			state[key] = []string{}
		}
	}
	guest.disks.BootDiskID = ""
	if err := d.observeVM(ctx, *root, rt); err == nil || len(guest.events) != oldEvents {
		t.Fatal("parked without disk custody")
	}
	guest.disks.BootDiskID = "55"
	d.vm = lostSuspend{guest}
	if err := d.observeVM(ctx, *root, rt); err != context.DeadlineExceeded {
		t.Fatal("expected lost suspension observation", err)
	}
	still, err := db.Users.Get(ctx, uid)
	check(err)
	if still.ActivationLease["status"] != "activating" {
		t.Fatal("lease released before provider observation")
	}
	d.vm = oldVM
	d.now = func() time.Time { return oldClock().Add(5 * time.Minute) }
	hb["lastHeartbeatAt"], k["observedAt"] = d.now().UnixMilli(), d.now().UnixMilli()
	check(db.FleetRegistry.Patch(ctx, source, rec{"heartbeat": hb, "kubernetes": k}, nil))
	check(d.observeVM(ctx, *root, rt))
	parked, err := db.Users.Get(ctx, uid)
	check(err)
	request("")
	actual, err := db.Journal.GetOperation(ctx, op)
	check(err)
	proof, err := db.Users.GetPlacementReceipt(ctx, uid, "wake", 4, "activation-failed")
	check(err)
	live, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if parked.ActivationLease["status"] != "parked" || proof["operationId"] != op || proof["retirementOperationId"] != nil || parked.Gateway.GatewayID != source || !reflect.DeepEqual(owner.Fences, parked.Fences) || !reflect.DeepEqual(failed, actual) || !reflect.DeepEqual(live.VMHome, before.VMHome) || live.VM["status"] != "SUSPENDED" || number(live.VMInstance["replicas"]) != 0 || len(guest.events) != oldEvents+1 {
		t.Fatal("lost custody or changed rollback journal")
	}

	check(db.Gateways.PatchRoot(ctx, id, rec{"updatedBy": "prewarm"}, nil))
	staleRetirement("activation rollback retained")
	next := rec{"leaseId": "next", "generation": 5, "sourceGatewayId": source, "sourceAssignmentEpoch": 2, "entitlementTier": "retained", "sizingTier": "s", "builderSlug": "alice", "status": "requested"}
	check(db.Users.SetActivationLease(ctx, uid, next, platformstate.ActivationLeaseFence{Statuses: []string{"parked"}}))
	staleRetirement("activation rollback retained")
}
