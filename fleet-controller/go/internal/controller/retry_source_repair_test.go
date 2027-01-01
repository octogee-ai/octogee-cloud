package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testRepairedSharedRetry(t *testing.T, d *deploymentReconciler, parent platformstate.OperationRecord, pods [2]surge.SurgePod, retry func(string, int) string) {
	t.Helper()
	ctx, db, at := t.Context(), d.store, d.now().UnixMilli()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	read := func(id string) platformstate.OperationRecord {
		t.Helper()
		op, e := db.Journal.GetOperation(ctx, id)
		check(e)
		if op == nil {
			t.Fatal("missing", id)
		}
		return *op
	}
	gw, to := textField(parent.Input, "fromGatewayId"), textField(parent.Input, "toGatewayId")
	uid, slug := textField(parent.Input, "uid"), textField(parent.Input, "userSlug")
	check(db.Users.SetActivationLease(ctx, uid, recoveryMap{"status": "parked", "generation": 1, "leaseId": "repaired-lease", "targetGatewayId": "gw-parked-" + slug}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	before := seedParkedReplacement(t, db, adminapi.PlacementMove{UID: uid, Slug: slug, From: gw}, func() {
		retry("?dryRun=true", 409)
	})
	retry("?dryRun=true", 200)
	src, dst := pods[0], pods[1]
	src.ObservedGatewayImage, src.ObservedEdgeImage = dst.ObservedGatewayImage, dst.ObservedEdgeImage
	scaler, e := db.ControllerState.GetSharedPoolScaler(ctx)
	check(e)
	if scaler == nil {
		scaler = &platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1}
	}
	scaler.Replacements = append(scaler.Replacements, recoveryMap{"sourceGatewayId": gw, "targetGatewayId": to})
	check(db.ControllerState.PutSharedPoolScaler(ctx, *scaler, scaler.Revision == "", nil))
	root, e := db.Gateways.GetRoot(ctx, gw)
	check(e)
	target, e := db.Gateways.GetRelease(ctx, to, 1)
	check(e)
	images, e := adminapi.RecoveryImages(target.Payload)
	check(e)
	const id = "source-repair-fixture"
	auth, e := sourcerecovery.Capture(ctx, db, root, id)
	check(e)
	sha := strings.Repeat("d", 40)
	in := recoveryMap{"sourceSha": sha, "schedulerStateRecovery": true, "images": images, "root": auth.Root, "assignments": auth.Assignments, "postgresAgentStores": auth.Stores, "payload": target.Payload}
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": id, "kind": "restart-gateway", "gatewayId": gw, "createdBy": "operator", "createdAt": at, "startedAt": at, "status": "running", "steps": []any{}, "input": recoveryMap{"gatewayId": gw, "sourceRecovery": in}}))
	var agents []string
	for _, s := range auth.Stores {
		agents = append(agents, textField(s, "agentId"))
	}
	fence := recoveryMap{"kind": "source-recovery", "phase": "dispatched", "attemptId": id, "auditId": id, "gatewayId": gw, "startedAt": at,
		"target":         recoveryMap{"podUid": src.UID, "podName": src.Name, "sourceSha": sha, "images": images, "agents": auth.Agents, "postgresAgentStores": auth.Stores, "schedulerStateRecovery": true},
		"doctor":         recoveryMap{"requestId": id, "releaseKey": "key", "startedAt": at, "completedAt": at, "verifiedAgentIds": agents},
		"installedImage": recoveryMap{"podUid": src.UID, "gatewayImageId": src.ObservedGatewayImage, "verifiedAt": at}}
	check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, gw, nil, fence))
	r := sourceRepair{d: d, op: read(id), gw: gw, input: in, images: images, payload: target.Payload, pod: kube.ObjectMeta{UID: src.UID, Name: src.Name}, fence: fence}
	check(r.finish(ctx, recoveryWorkload{}, recoveryMap{"version": 1, "bootId": "boot", "attemptId": id, "health": true}))
	repair := read(id)
	release := nestedMap(repair.SourceRuntimeRecovery, "release")
	rollID := textField(release, "operationId")
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"status": "succeeded", "completedAt": at, "output": recoveryMap{"gatewayId": gw, "release": release}}, opFence(repair)))
	original, e := db.Gateways.GetRelease(ctx, gw, 1)
	check(e)
	old := textField(original.Payload, "imageTag")
	check(db.FleetRegistry.Patch(ctx, gw, recoveryMap{"openclawHealthyBuild": target.Payload["openclawSourceSha"], "helm": recoveryMap{"imageTag": old}}, nil))
	recordHeartbeatAt(t, db, gw, at, recoveryMap{"status": "ready", "version": old, "mountedCustomers": []string{"back", "repaired"}})
	retry("?dryRun=true", 409)
	src.GatewayContainerID, src.EdgeContainerID = "g", "edge"
	health := &surge.SurgePodHealth{StartedAt: at - 120000, Version: old, Status: "ready", HandoffReleased: true, MountedCustomers: []string{"back", "repaired"}}
	r.op = read(id)
	wrongPod := src
	wrongPod.UID = "replacement"
	if r.commitDraining(ctx, wrongPod, health) == nil {
		t.Fatal("replacement source accepted")
	}
	wrongPod = src
	wrongPod.ObservedGatewayImage = pods[0].ObservedGatewayImage
	if r.commitDraining(ctx, wrongPod, health) == nil || read(rollID).Status != "pending" {
		t.Fatal("old digest accepted")
	}
	// A heartbeat carries the database's time, which can be ahead of the controller's.
	recordHeartbeatAt(t, db, gw, at+10_000, recoveryMap{"status": "ready", "version": old, "mountedCustomers": []string{"back", "repaired"}})
	otherRoster := *health
	otherRoster.MountedCustomers = []string{"back"}
	if e := r.commitDraining(ctx, src, &otherRoster); e == nil || !strings.Contains(e.Error(), "mounted roster") {
		t.Fatalf("heartbeat ahead of the controller: %v", e)
	}
	recordHeartbeatAt(t, db, gw, at, recoveryMap{"status": "ready", "version": old, "mountedCustomers": []string{"back", "repaired"}})
	check(r.commitDraining(ctx, src, health))
	live, e := db.Gateways.GetRoot(ctx, gw)
	check(e)
	pinned, e := db.Gateways.GetRelease(ctx, gw, 2)
	check(e)
	if held, e := d.holdDrainingRepair(ctx, *live, pinned); e != nil || !held {
		t.Fatal("released to Helm", e)
	}
	currentRT, e := db.FleetRegistry.Get(ctx, gw)
	check(e)
	if *live.LiveRelease != 2 || currentRT.Helm["imageTag"] != old || currentRT.Heartbeat["version"] != old || currentRT.Release != 2 {
		t.Fatal("unexpected Helm or runtime evidence")
	}
	if ok, e := d.drainingSourceVersion(ctx, *live, src, old); e != nil || !ok {
		t.Fatalf("lost version receipt: %v", e)
	}
	changedContainer := src
	changedContainer.EdgeContainerID = "another"
	if ok, e := d.drainingSourceVersion(ctx, *live, changedContainer, old); e != nil || ok {
		t.Fatal("accepted changed container")
	}
	if read(rollID).Status != "succeeded" {
		t.Fatal("rollout incomplete")
	}
	receipt := read(id).SourceRuntimeRecovery
	wrong := maps.Clone(receipt)
	wrong["podUid"] = "replaced"
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"sourceRuntimeRecovery": wrong}, opFence(read(id))))
	retry("?dryRun=true", 409)
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"sourceRuntimeRecovery": receipt}, opFence(read(id))))
	retry("?dryRun=true", 200)
	child := read(retry("", 202))
	if child.Input["sharedSourceRepairId"] != id || child.Input["sharedRebuildRetryOf"] != parent.ID || !reflect.DeepEqual(parent, read(parent.ID)) {
		t.Fatal("retry evidence lost")
	}
	s, e := migration.ReadMove(ctx, db, child)
	check(e)
	check(verifyRepairedRetry(ctx, db, s, src, dst, at))
	changed := dst
	changed.UID = "replacement"
	if verifyRepairedRetry(ctx, db, s, pods[0], dst, at) == nil || verifyRepairedRetry(ctx, db, s, src, changed, at) == nil {
		t.Fatal("old source image or replacement destination accepted")
	}
	lease := func(l any) {
		t.Helper()
		check(db.Users.SetActivationLease(ctx, uid, l, platformstate.ActivationLeaseFence{}))
	}
	custody := before.Fences.PendingNativeSchedulerRetirement
	unsigned := recoveryMap{"uid": uid}
	parentTransfer := "mig-" + parent.ID
	for _, tc := range []struct {
		name         string
		change, undo func()
	}{
		{"receipt", func() {
			check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", unsigned, custody))
		}, func() {
			check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", custody, unsigned))
		}},
		{"assignment", func() {
			check(db.Gateways.PatchAssignment(ctx, gw, uid, recoveryMap{"epoch": s.Request.Epoch + 1}, nil))
		}, func() {
			check(db.Gateways.PatchAssignment(ctx, gw, uid, recoveryMap{"epoch": s.Request.Epoch}, nil))
		}},
		{"transfer", func() {
			check(db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: uid, MigrationID: parentTransfer, Slug: slug, SourceGatewayID: gw, TargetGatewayID: to, SnapshotAt: at, Records: []any{}, Skipped: []any{}}))
		}, func() {
			_, err := db.Pool().Exec(ctx, "DELETE FROM "+db.Schema()+".schedule_transfers WHERE uid=$1", uid)
			check(err)
		}},
		{"pending demand", func() {
			lease(recoveryMap{"status": "parked", "generation": 1, "leaseId": "repaired-lease", "targetGatewayId": "gw-parked-" + slug, "pendingDemand": recoveryMap{"requestedAt": at}})
		}, func() { lease(before.ActivationLease) }},
		{"Builder request", func() {
			lease(recoveryMap{"status": "requested", "generation": 2, "leaseId": "next-lease", "sourceGatewayId": gw, "sourceAssignmentEpoch": s.Request.Epoch})
		}, func() { lease(before.ActivationLease) }},
		{"missing lease", func() { lease(platformstate.Clear) }, func() { lease(before.ActivationLease) }},
	} {
		tc.change()
		if err := verifyRepairedRetry(ctx, db, s, src, dst, at); err == nil {
			t.Errorf("accepted changed %s", tc.name)
		}
		tc.undo()
		if err := verifyRepairedRetry(ctx, db, s, src, dst, at); err != nil {
			t.Fatalf("%s: still refused after it was restored: %v", tc.name, err)
		}
	}
	if _, err := sharedPlanProof(ctx, db, s, src, dst, at); err == nil {
		t.Fatal("accepted cross-build fallback")
	}
	// Stop the real migration immediately after the first claim.
	stop := errors.New("claim observed")
	sm := migration.SharedMove{Source: src, Target: dst, Worker: migration.TransferWorker{DB: db, Client: d.surge, Now: d.now, Pod: platformstate.MigrationTransferLeasePod{Name: "controller", UID: "test"}, PrepareStores: d.prepareStores}, Preflight: func(context.Context, migration.HandoffRequest, func(context.Context) error) error { return nil }, CheckPair: func(_ context.Context, current migration.MoveState) error {
		if current.Operation.Status == "running" {
			return stop
		}
		return nil
	}}
	if sm.Run(ctx, child) == nil || read(child.ID).Status != "pending" {
		t.Fatal("claimed without receipt check")
	}
	sm.VerifyRetry = func(c context.Context, tx *platformstate.Store, current migration.MoveState, now int64) error {
		return verifyRepairedRetry(c, tx, current, src, dst, now)
	}
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"sourceRuntimeRecovery": wrong}, opFence(read(id))))
	if sm.Run(ctx, child) == nil || read(child.ID).Status != "pending" {
		t.Fatal("claimed after loss of proof")
	}
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"sourceRuntimeRecovery": receipt}, opFence(read(id))))
	if err := sm.Run(ctx, child); !errors.Is(err, stop) {
		t.Fatalf("handoff not claimed: %v", err)
	}
	after, e := db.Users.Get(ctx, uid)
	check(e)
	if !reflect.DeepEqual(after.Fences.PendingNativeSchedulerRetirement, before.Fences.PendingNativeSchedulerRetirement) || !reflect.DeepEqual(before.ActivationLease, after.ActivationLease) {
		t.Fatal("changed parked Builder custody")
	}
	if read(child.ID).Output["sharedMoveVersion"] != "1" || !reflect.DeepEqual(parent, read(parent.ID)) {
		t.Fatal("handoff replaced prior history")
	}
}
