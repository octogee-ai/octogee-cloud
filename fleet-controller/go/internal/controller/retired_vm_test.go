package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type retiredGuest struct {
	warmVM
	gone, absent, duplicate bool
	deletes                 int
	snapshotDeletes         int
	originalDisksPresent    bool
}

func (v *retiredGuest) Get(ctx context.Context, z, name string) (*compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return v.warmVM.Get(ctx, z, name)
}
func (v *retiredGuest) List(_ context.Context, _ string, labels map[string]string) ([]compute.VmDescription, error) {
	if labels["octogee-environment"] != "fixture" || labels["octogee-gateway-id"] == "" && labels["octogee-owner-uid"] == "" {
		return nil, errors.New("unexpected inventory scope")
	}
	if v.gone {
		return nil, nil
	}
	if v.duplicate {
		return []compute.VmDescription{v.state, v.state}, nil
	}
	return []compute.VmDescription{v.state}, nil
}
func (v *retiredGuest) Delete(_ context.Context, z, name string) error {
	if v.gone || z != v.state.Zone || name != v.state.Name {
		return errors.New("duplicate or unrelated guest removal")
	}
	v.gone = true
	v.deletes++
	return nil
}
func (v *retiredGuest) EraseDetachedOwnerHome(_ context.Context, home map[string]any, uid string, check func() error) error {
	if !v.gone || v.disks.Home["id"] != home["id"] || uid != v.state.Metadata["octogee-owner-uid"] {
		return errors.New("home scope changed")
	}
	if err := check(); err != nil {
		return err
	}
	if !v.absent {
		v.deletes++
		v.absent = true
	}
	return nil
}

func (v *retiredGuest) ArchiveDisksAbsent(_ context.Context, z string, n []string) (bool, error) {
	return !v.originalDisksPresent && z == "z" && len(n) == 2 && n[0] == "home" && n[1] == "boot", nil
}
func (v *retiredGuest) EraseOwnedSnapshot(_ context.Context, uid string, snapshot map[string]any, check func() error) (bool, error) {
	if e := check(); e != nil {
		return false, e
	}
	if uid != "past" || snapshot["id"] != "818" || !v.absent {
		return false, errors.New("invalid snapshot proof")
	}
	v.snapshotDeletes++
	return true, nil
}
func seedRetiredGuest(t *testing.T, db *platformstate.Store, uid, id string) (*retiredGuest, map[string]any) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	retiredID := "retire-" + id
	home := map[string]any{"zone": "z", "projectId": "fixture", "name": "home", "source": "projects/fixture/zones/z/disks/home", "id": "156"}
	vm := compute.VmDescription{ID: "777", Name: "retained", Zone: "z", Status: "SUSPENDED", Labels: map[string]string{"octogee-owner-uid": uid, "octogee-environment": "fixture", "purpose": "octogee-computer", "octogee-gateway-id": id}, Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}, Disks: []compute.AttachedGuestDisk{{DeviceName: "boot", Boot: true, AutoDelete: true}, {DeviceName: "octogee-home", Source: home["source"].(string)}}}
	v := &retiredGuest{warmVM: warmVM{testVM: testVM{state: vm}, disks: compute.GuestDisks{Home: home, BootImageID: "345", BootDiskID: "789"}}}
	parked := map[string]any{"gatewayId": id, "instanceId": vm.ID, "instanceName": vm.Name, "zone": vm.Zone, "parkedAt": 200, "checkpoint": map[string]any{"outcome": "fresh", "requestedAt": 190, "completedAt": 195}}
	proof := map[string]any{"gatewayId": id, "operationId": retiredID, "version": 1, "completedAt": 300, "runtime": "gce-vm"}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: uid, Persona: map[string]any{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"computer": parked, "homeDisk": home}}, nil))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 250, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "retired", "configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s", "ownerUid": uid, "builderSlug": uid, "retirementVersion": 1, "retirementClaim": map[string]any{"version": 1, "claimedAt": 250, "phase": "claimed", "operationId": retiredID, "previousDesiredStatus": "paused"}}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": retiredID, "kind": "retire-gateway", "status": "succeeded", "createdAt": 250, "createdBy": "fixture", "completedAt": 300, "gatewayId": id, "input": map[string]any{"gatewayId": id, "retirementClaimVersion": 1}, "output": map[string]any{"gatewayId": id, "ownerUid": uid, "parked": parked}, "steps": []any{}}))
	return v, proof
}

func testEraseRetiredVM(t *testing.T, db *platformstate.Store) {
	t.Run("returned", func(t *testing.T) { testCompletedReturnDeletion(t, db) })
	t.Run("admin-requested", func(t *testing.T) { testAdminReturnDeletion(t, db) })
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id, uid = "gw-past", "past"
	const erasureID, deletionID = "erase-computer-fixture", "delete-computer-fixture"

	v, proof := seedRetiredGuest(t, db, uid, id)
	home, vm, retiredID := v.disks.Home, v.state, proof["operationId"].(string)
	check(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{"status": "deletion_scheduled", "deletionId": deletionID, "eraseAfter": 400, "suspendedAt": 300}}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "suspend-computer", "kind": "suspend-user", "status": "succeeded", "createdAt": 250, "createdBy": "fixture", "completedAt": 300, "inputUid": uid, "input": map[string]any{"uid": uid, "deletionId": deletionID}, "steps": []any{}}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": erasureID, "kind": "erase-user", "status": "running", "startedAt": 400, "createdAt": 250, "createdBy": "fixture", "inputUid": uid, "input": map[string]any{"uid": uid, "deletionId": deletionID}, "steps": []any{}}))
	check(db.Jobs.CreateDeletion(ctx, map[string]any{"deletionId": deletionID, "uid": uid, "slug": uid, "version": 1, "requestedBy": "fixture", "requestedAt": 250, "status": "hibernating", "suspendedAt": 300, "suspensionOperationId": "suspend-computer", "cleanupContext": map[string]any{"uid": uid, "slug": uid}, "erasureOperationId": erasureID, "eraseAfter": 400}))
	now := int64(400)
	d := deploymentReconciler{vm: v, store: db, releaseEnvironment: "fixture", now: func() time.Time { return time.UnixMilli(now) }}
	op, err := db.Journal.GetOperation(ctx, erasureID)
	check(err)
	refuse := func() {
		t.Helper()
		if done, err := d.eraseRetiredVM(ctx, *op, uid, id); done || err == nil || v.deletes != 0 {
			t.Fatalf("erasure failed open with %d removals: %v", v.deletes, err)
		}
	}
	refuse()
	check(db.Jobs.PatchDeletion(ctx, deletionID, map[string]any{"retiredGatewayProofs": map[string]any{id: proof}}, nil))
	now = 399
	refuse()
	now = 400
	v.state.ID = "888"
	refuse()
	v.state.ID = vm.ID
	v.state.Status = "RUNNING"
	refuse()
	v.state.Status = vm.Status
	v.duplicate = true
	refuse()
	v.duplicate = false
	v.disks.Home = map[string]any{"id": "different"}
	refuse()
	v.disks.Home = home
	for range 2 {
		done, err := d.eraseRetiredVM(ctx, *op, uid, id)
		check(err)
		if !done || v.deletes != 2 || !v.absent {
			t.Fatal("guest and original home erasure not idempotent")
		}
	}
	// A terminal archive has no parked VM. Its deletion must still carry
	// the original claim, account erasure state and zero-disk proof.
	snap := map[string]any{"projectId": "fixture", "id": "818", "name": "home-archive-archive-fixture", "sourceDiskId": "156", "sourceDisk": home["source"], "sizeGb": 10}
	archive := map[string]any{"phase": "archived", "operationId": "archive-fixture", "snapshot": snap, "bootDisk": map[string]any{"id": "789", "source": "projects/fixture/zones/z/disks/boot"}, "gatewayId": id, "instanceId": "777"}
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeArchive": archive, "computer": platformstate.Clear}}, nil))
	check(db.Journal.PatchOperation(ctx, retiredID, map[string]any{"output": map[string]any{"ownerUid": uid}}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "archive-fixture", "kind": "gateway-vm", "origin": "operator", "status": "succeeded", "createdBy": "fixture", "createdAt": 100, "completedAt": 200, "gatewayId": id, "inputUid": uid, "input": map[string]any{"action": "archive", "uid": uid, "ownerUid": uid, "expectedGatewayId": id, "expectedInstanceId": "777"}, "steps": []any{}, "output": map[string]any{"snapshot": snap, "zeroProvisionedDisks": true}}))
	d.env = map[string]string{"GATEWAY_COMPUTE_PROJECT_ID": "fixture"}
	if done, e := d.eraseRetiredVM(ctx, *op, uid, id); e == nil || done || v.snapshotDeletes != 0 {
		t.Fatal("erased snapshot before account erasing")
	}
	check(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{"status": "erasing", "deletionId": deletionID, "eraseAfter": 400, "suspendedAt": 300}}, nil))
	check(db.Jobs.PatchDeletion(ctx, deletionID, map[string]any{"archiveId": "archive-audit-fixture"}, nil))
	v.originalDisksPresent = true
	if done, e := d.eraseRetiredVM(ctx, *op, uid, id); e == nil || done || v.snapshotDeletes != 0 {
		t.Fatal("erased snapshot while original disks visible")
	}
	v.originalDisksPresent = false
	done, e := d.eraseRetiredVM(ctx, *op, uid, id)
	check(e)
	if !done || v.snapshotDeletes != 1 || v.deletes != 2 {
		t.Fatal("snapshot erasure did not converge")
	}
	check(db.Journal.PatchOperation(ctx, erasureID, map[string]any{"status": "succeeded", "completedAt": now}, nil))
}
