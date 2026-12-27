package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// An administrator deletes a former Builder owner. The Builder's retired root
// was already swept, and the Shared gateway retires before suspension runs.
func testAdminReturnDeletion(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type row = map[string]any
	const uid, id, shared, prior, admin = "swept", "gw-swept", "shared-0123456789ab", "swept-move", "administrator"
	v, proof := seedRetiredGuest(t, db, uid, id)
	retirement := proof["operationId"].(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	now := int64(500)
	transport := &retiringGateway{gateway: shared}
	d := deploymentReconciler{vm: v, store: db, releaseEnvironment: "fixture", namespace: "fixture", k8s: kube.NewClient("fixture", transport), env: cleanupTestEnv(srv.URL), now: func() time.Time { return time.UnixMilli(now) }}
	input := row{"uid": uid, "userSlug": uid, "gatewayId": id, "retirementClaimVersion": 1}
	check(db.Journal.PatchOperation(ctx, retirement, row{"input": input, "output": row{}}, nil))
	check(db.Gateways.DeleteRoot(ctx, id, nil))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: shared, UID: uid, Slug: uid, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.SetGatewayMirror(ctx, uid, row{"gatewayId": shared, "gatewayAssignedAt": 100}, nil))
	check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", row{"uid": uid, "slug": uid, "sourceGatewayId": id, "sharedGatewayId": shared, "returnOperationId": prior, "migrationId": "handoff", "homeDiskId": v.disks.Home["id"], "homeDiskSource": v.disks.Home["source"], "instanceId": v.state.ID, "instanceName": v.state.Name, "zone": v.state.Zone, "cutoverCommittedAt": 100, "completedAt": 150}, nil))
	check(db.Journal.CreateOperation(ctx, row{"id": prior, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "inputUid": uid, "input": row{"uid": uid, "fromGatewayId": id, "toGatewayId": shared}, "schedulerHandoff": row{"uid": uid, "slug": uid, "fromGatewayId": id, "toGatewayId": shared, "migrationId": "handoff"}, "steps": []any{}, "cutoverCommittedAt": 100, "completedAt": 151}))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: admin, Now: now, EraseNow: true})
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
	suspend := func() error { return d.advanceOperation(ctx, get(plan.SuspensionOperationID)) }

	// Every record of the deletion must name the same requester.
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": "other"}, nil))
	if err := suspend(); !errors.Is(err, errDeletionChanged) || job().Status != "suspension_pending" {
		t.Fatalf("suspension accepted another requester: %v", err)
	}
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": admin}, nil))
	check(suspend())
	check(suspend())
	if job().CleanupContext == nil {
		t.Fatal("suspension did not start")
	}

	// A missing gateway is not evidence. Its completed retirement is.
	check(db.Gateways.DeleteRoot(ctx, shared, nil))
	unmounted := func() bool { return hasUnmount(get(plan.SuspensionOperationID).Steps) }
	if err := suspend(); err == nil || unmounted() {
		t.Fatalf("missing gateway accepted as unmounted: %v", err)
	}
	drain := "shared-pool-retire-" + shared
	check(db.Journal.CreateOperation(ctx, row{"id": drain, "kind": "retire-gateway", "status": "running", "origin": "automatic", "createdAt": 510, "createdBy": "fixture", "gatewayId": shared, "input": row{"gatewayId": shared, "retirementClaimVersion": 1}, "steps": []any{}}))
	if err := suspend(); err == nil || unmounted() {
		t.Fatalf("running retirement accepted as unmounted: %v", err)
	}
	check(db.Journal.PatchOperation(ctx, drain, row{"status": "succeeded", "completedAt": 520}, nil))
	now = 600
	check(suspend())
	if !unmounted() {
		t.Fatal("retired Shared gateway still awaits an unmount")
	}

	// The journal must prove the swept Builder belonged to this account.
	for _, bad := range []row{
		{"input": row{"uid": uid, "userSlug": "other", "gatewayId": id, "retirementClaimVersion": 1}},
		{"input": row{"uid": "other", "userSlug": uid, "gatewayId": id, "retirementClaimVersion": 1}},
		{"input": row{"uid": uid, "userSlug": uid, "gatewayId": id}},
		{"status": "failed"},
		{"rolledBack": true},
	} {
		check(db.Journal.PatchOperation(ctx, retirement, bad, nil))
		if err := suspend(); !errors.Is(err, errDeletionChanged) || len(job().RetiredGatewayProofs) != 0 {
			t.Fatalf("swept Builder accepted with %v: %v", bad, err)
		}
		check(db.Journal.PatchOperation(ctx, retirement, row{"input": input, "status": "succeeded", "completedAt": 300, "rolledBack": false}, nil))
	}
	for range 3 {
		if get(plan.SuspensionOperationID).Status == "succeeded" {
			break
		}
		check(suspend())
	}
	if got := job(); got.Status != "hibernating" || got.RetiredGatewayProofs[id]["runtime"] != "gce-vm" || got.RetiredGatewayProofs[id]["operationId"] != retirement {
		t.Fatalf("suspension incomplete: %s %v", got.Status, got.RetiredGatewayProofs)
	}

	check(d.advanceOperation(ctx, get(plan.ErasureOperationID)))
	erase := get(plan.ErasureOperationID)
	ready, err := d.retireAccountGateways(ctx, erase, job())
	check(err)
	if !ready {
		t.Fatal("erasure lost the retirement proof")
	}
	check(d.beginErasure(ctx, erase))
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": "other"}, nil))
	if done, err := d.eraseRetiredVM(ctx, erase, uid, id); !errors.Is(err, errDeletionChanged) || done || v.deletes != 0 {
		t.Fatalf("VM removed for another requester: %v", err)
	}
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"requestedBy": admin}, nil))
	done, err := d.eraseRetiredVM(ctx, erase, uid, id)
	check(err)
	if !done || v.deletes != 2 {
		t.Fatal("retained VM and disk were not erased")
	}
	check(d.finishErasure(ctx, erase, job()))
	if job().ReceiptFor(uid) != "verified" {
		t.Fatal("missing verified completion")
	}
}
