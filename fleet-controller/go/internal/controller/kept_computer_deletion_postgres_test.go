package controller

import (
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The owner kept a computer from an earlier plan and later used a Builder
// without a home disk. Deleting the account must still remove that computer.
func TestPostgresAccountDeletionRemovesAComputerKeptBesideAClusterBuilder(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type row = map[string]any
	const uid, kept, cluster, shared = "keeper", "gw-kept-computer", "gw-cluster-builder", "shared-keeper"
	v, _ := seedRetiredGuest(t, db, uid, kept)
	now := int64(500)
	d := deploymentReconciler{vm: v, store: db, releaseEnvironment: "fixture", now: func() time.Time { return time.UnixMilli(now) }}

	retiredCluster := "retire-" + cluster
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": cluster, "createdAt": 310, "createdBy": "fixture", "updatedAt": 350, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "retired", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "sizingTier": "s", "ownerUid": uid, "builderSlug": uid,
		"allocation":        row{"leaseId": "lease-cluster", "generation": 4, "claimedByUid": uid, "ephemeralHomeGiB": 4},
		"retirementVersion": 1, "retirementClaim": row{"version": 1, "claimedAt": 350, "phase": "claimed", "operationId": retiredCluster, "previousDesiredStatus": "running"}}))
	check(db.Journal.CreateOperation(ctx, row{"id": retiredCluster, "kind": "retire-gateway", "status": "succeeded", "createdAt": 350, "createdBy": "fixture", "completedAt": 360, "gatewayId": cluster, "input": row{"gatewayId": cluster, "retirementClaimVersion": 1}, "output": row{"gatewayId": cluster, "ownerUid": uid}, "steps": []any{}}))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: shared, UID: uid, Slug: uid, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 400, UpdatedAt: 400}))
	check(db.Users.SetGatewayMirror(ctx, uid, row{"gatewayId": shared, "gatewayAssignedAt": 400}, nil))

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
	check(d.advanceOperation(ctx, get(plan.SuspensionOperationID)))
	check(d.advanceOperation(ctx, get(plan.SuspensionOperationID)))
	suspend := get(plan.SuspensionOperationID)
	ready := false
	for range 4 {
		if ready, err = d.retireAccountGateways(ctx, suspend, job()); err != nil || ready {
			break
		}
	}
	check(err)
	proofs := job().RetiredGatewayProofs
	if !ready || proofs[kept]["runtime"] != "gce-vm" || proofs[cluster]["runtime"] != "cluster" || len(proofs) != 2 {
		t.Fatalf("deletion did not account for both gateways: ready=%v %v", ready, proofs)
	}
	if v.deletes != 0 {
		t.Fatal("computer removed before the erasure date")
	}

	// Simulate completion of the external sign-in and Shared unmount steps.
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"status": "hibernating", "suspendedAt": now}, nil))
	check(db.Journal.PatchOperation(ctx, suspend.ID, row{"status": "succeeded", "completedAt": now}, opFence(suspend)))
	now = plan.EraseAfter
	check(d.advanceOperation(ctx, get(plan.ErasureOperationID)))
	erase := get(plan.ErasureOperationID)
	check(d.beginErasure(ctx, erase))
	for id, proof := range job().RetiredGatewayProofs {
		switch proof["runtime"] {
		case "gce-vm":
			done, err := d.eraseRetiredVM(ctx, erase, uid, id)
			check(err)
			if !done {
				t.Fatalf("computer of %s not erased", id)
			}
		case "cluster":
			check(d.cleanupSleepSnapshot(ctx, id))
		}
	}
	if !v.gone || !v.absent || v.deletes != 2 {
		t.Fatalf("kept computer or its home disk survived the deletion: vm gone=%v, disk gone=%v", v.gone, v.absent)
	}
	check(d.finishErasure(ctx, erase, job()))
	roots, err := db.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid})
	check(err)
	if job().ReceiptFor(uid) != "verified" || len(roots) != 0 {
		t.Fatalf("deletion not verified or gateways left: %d roots", len(roots))
	}
}
