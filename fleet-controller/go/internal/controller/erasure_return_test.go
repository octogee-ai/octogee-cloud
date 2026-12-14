package controller

import (
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The completed scheduler handoff and the retired computer are distinct
// authorities. Exercise both from an ordinary Shared account deletion.
func testCompletedReturnDeletion(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type row = map[string]any
	const uid, id, shared, prior = "returner", "gw-returned", "shared-return", "past-move"
	v, _ := seedRetiredGuest(t, db, uid, id)
	now := int64(500)
	d := deploymentReconciler{vm: v, store: db, releaseEnvironment: "fixture", now: func() time.Time { return time.UnixMilli(now) }}
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: shared, UID: uid, Slug: uid, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.SetGatewayMirror(ctx, uid, row{"gatewayId": shared, "gatewayAssignedAt": 100}, nil))
	receipt := row{"uid": uid, "slug": uid, "sourceGatewayId": id, "sharedGatewayId": shared, "returnOperationId": prior, "migrationId": "handoff", "homeDiskId": v.disks.Home["id"], "homeDiskSource": v.disks.Home["source"], "instanceId": v.state.ID, "instanceName": v.state.Name, "zone": v.state.Zone, "cutoverCommittedAt": 100, "completedAt": 150}
	const key = "pendingNativeSchedulerRetirement"
	set := func(r any) { t.Helper(); check(db.Users.SetFence(ctx, uid, key, r, nil)) }
	set(receipt)
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: uid, Now: now})
	check(err)
	get := func(id string) platformstate.OperationRecord {
		t.Helper()
		op, e := db.Journal.GetOperation(ctx, id)
		check(e)
		return *op
	}
	job := func() *platformstate.UserDeletionJob {
		t.Helper()
		j, e := db.Jobs.GetDeletion(ctx, plan.DeletionID)
		check(e)
		return j
	}
	refuse := func() {
		t.Helper()
		if err := d.advanceOperation(ctx, get(plan.SuspensionOperationID)); !errors.Is(err, errDeletionChanged) || job().Status != "suspension_pending" {
			t.Fatalf("suspension accepted bad custody: %v", err)
		}
	}
	refuse()
	handoff := row{"uid": uid, "slug": uid, "fromGatewayId": id, "toGatewayId": shared, "migrationId": "handoff"}
	check(db.Journal.CreateOperation(ctx, row{"id": prior, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "inputUid": uid, "input": row{"uid": uid, "fromGatewayId": id, "toGatewayId": shared}, "schedulerHandoff": handoff, "steps": []any{}, "cutoverCommittedAt": 100, "completedAt": 151}))
	badFields := row{"uid": "else", "slug": "else", "sourceGatewayId": "else", "sharedGatewayId": "else", "migrationId": "wrong", "cutoverCommittedAt": 101, "completedAt": 152, "instanceId": "", "homeDiskId": "0", "homeDiskSource": "wrong"}
	for k, bad := range badFields {
		r := maps.Clone(receipt)
		r[k] = bad
		set(r)
		refuse()
	}
	set(receipt)
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": "other"}, nil))
	refuse()
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": uid}, nil))
	check(db.Journal.PatchOperation(ctx, prior, row{"status": "failed"}, nil))
	refuse()
	check(db.Journal.PatchOperation(ctx, prior, row{"status": "succeeded", "completedAt": 151}, nil))
	check(db.Users.SetFence(ctx, uid, "sourceTransferFence", row{"uid": uid}, "absent"))
	refuse()
	check(db.Users.SetFence(ctx, uid, "sourceTransferFence", platformstate.Clear, nil))
	check(d.advanceOperation(ctx, get(plan.SuspensionOperationID)))
	check(d.advanceOperation(ctx, get(plan.SuspensionOperationID)))
	suspend := get(plan.SuspensionOperationID)
	ready, err := d.retireAccountGateways(ctx, suspend, job())
	check(err)
	if ready || job().RetiredGatewayProofs[id]["runtime"] != "gce-vm" {
		t.Fatal("missing independent retirement proof")
	}
	// Simulate completion of the external sign-in and Shared unmount steps.
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"status": "hibernating", "suspendedAt": now}, nil))
	check(db.Journal.PatchOperation(ctx, suspend.ID, row{"status": "succeeded", "completedAt": now}, opFence(suspend)))
	if err := d.advanceOperation(ctx, get(plan.ErasureOperationID)); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("early erase: %v", err)
	}
	now = plan.EraseAfter
	check(d.advanceOperation(ctx, get(plan.ErasureOperationID)))
	erase := get(plan.ErasureOperationID)
	check(d.beginErasure(ctx, erase))
	refuseVM := func() {
		t.Helper()
		if done, err := d.eraseRetiredVM(ctx, erase, uid, id); err == nil || done || v.deletes != 0 {
			t.Fatalf("VM removed without evidence: %v", err)
		}
	}
	set(platformstate.Clear)
	refuseVM()
	changed := maps.Clone(receipt)
	changed["completedAt"] = 149
	set(changed)
	refuseVM()
	set(receipt)
	badHandoff := maps.Clone(handoff)
	badHandoff["slug"] = "other"
	check(db.Journal.PatchOperation(ctx, prior, row{"schedulerHandoff": badHandoff}, nil))
	refuseVM()
	check(db.Journal.PatchOperation(ctx, prior, row{"schedulerHandoff": handoff}, nil))
	done, err := d.eraseRetiredVM(ctx, erase, uid, id)
	check(err)
	if !done || v.deletes != 2 {
		t.Fatal("matching VM and disk were not erased")
	}
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	expected, err := json.Marshal(receipt)
	check(err)
	actual, err := json.Marshal(owner.Fences.PendingNativeSchedulerRetirement)
	check(err)
	if string(expected) != string(actual) || get(suspend.ID).Output["nativeSchedulerRetirementDigest"] != contentDigest(expected) {
		t.Fatal("scheduler receipt changed")
	}
	check(db.Journal.PatchOperation(ctx, prior, row{"schedulerHandoff": badHandoff}, nil))
	if err := d.finishErasure(ctx, erase, job()); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("finalized without return authority: %v", err)
	}
	check(db.Journal.PatchOperation(ctx, prior, row{"schedulerHandoff": handoff}, nil))
	check(d.finishErasure(ctx, erase, job()))
	if job().ReceiptFor(uid) != "verified" {
		t.Fatal("missing verified completion")
	}
}
