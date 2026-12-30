package controller

import (
	"context"
	"encoding/json"
	"time"

	"maps"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type archivedGuest struct {
	*firstVMFixture
	snapshot                   map[string]any
	deletes, erasures, backups int
	stops                      int
	gone, wrong, rebuilt       bool
}

func (v *archivedGuest) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return &v.state, nil
}
func (v *archivedGuest) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return compute.GuestDisks{Home: v.home, BootImageID: "101", BootImageName: "sample", BootDiskID: "88"}, nil
}
func (v *archivedGuest) ArchiveStoppedHome(_ context.Context, uid string, vm compute.VmDescription, h map[string]any, name string, check func() error) (map[string]any, error) {
	if e := check(); e != nil {
		return nil, e
	}
	if uid != "u-retained" || h["id"] != v.home["id"] || vm.Status != "TERMINATED" {
		return nil, errComputerChanged
	}
	v.snapshot = map[string]any{"projectId": "project", "name": name, "sourceDisk": h["source"], "sourceDiskId": h["id"], "id": "246", "sizeGb": 30}
	return v.snapshot, nil
}
func (v *archivedGuest) VerifyOwnedSnapshot(_ context.Context, uid string, s map[string]any) error {
	if v.wrong || uid != "u-retained" || s["id"] != v.snapshot["id"] || s["sourceDisk"] != v.snapshot["sourceDisk"] {
		return errComputerChanged
	}
	return nil
}
func (v *archivedGuest) Stop(context.Context, string, string) error {
	v.stops++
	v.state.Status = "TERMINATED"
	return nil
}
func (v *archivedGuest) Delete(_ context.Context, zone, name string) error {
	if v.gone || zone != v.state.Zone || name != v.state.Name {
		return errComputerChanged
	}
	v.deletes++
	v.gone = true
	v.writes = 0
	return nil
}
func (v *archivedGuest) EraseDetachedOwnerHome(_ context.Context, h map[string]any, uid string, check func() error) error {
	if !v.gone || h["id"] != v.home["id"] || uid != "u-retained" {
		return errComputerChanged
	}
	if e := check(); e != nil {
		return e
	}
	v.erasures++
	return nil
}
func (v *archivedGuest) ArchiveDisksAbsent(_ context.Context, z string, n []string) (bool, error) {
	return z == v.state.Zone && len(n) == 2 && n[1] == "boot" && v.erasures == 1, nil
}
func (v *archivedGuest) RestoreOwnedSnapshot(ctx context.Context, uid string, s map[string]any, z, n string, minimum int64, check func() error) (map[string]any, error) {
	if e := v.VerifyOwnedSnapshot(ctx, uid, s); e != nil {
		return nil, e
	}
	if e := check(); e != nil {
		return nil, e
	}
	if !v.gone || minimum != 30 || !strings.HasPrefix(n, "home-restore-") {
		return nil, errComputerChanged
	}
	v.home = map[string]any{"name": n, "id": "717", "source": "projects/project/zones/" + z + "/disks/" + n, "sizeGb": float64(30), "zone": z, "projectId": "project", "diskType": "pd-balanced"}
	return v.home, nil
}
func (v *archivedGuest) PlaceAcrossZones(ctx context.Context, z []string, o compute.VmCreateOpts, b bool) (*compute.VmDescription, error) {
	gateway := o.Metadata["gateway-id"]
	if v.rebuilt {
		// The provider fixture names one gateway per owner. A rebuilt owner gets another.
		o.Metadata = maps.Clone(o.Metadata)
		o.Metadata["gateway-id"] = "gw-retained"
	}
	vm, e := v.firstVMFixture.PlaceAcrossZones(ctx, z, o, b)
	if e != nil {
		return nil, e
	}
	vm.Metadata["gateway-id"] = gateway
	vm.ID = "731"
	vm.Disks = []compute.AttachedGuestDisk{{Source: "projects/project/zones/zone/disks/boot", Boot: true, AutoDelete: true}, {Source: textField(v.home, "source"), DeviceName: "octogee-home"}}
	v.gone = false
	return vm, nil
}
func (v *archivedGuest) EraseOwnedSnapshot(ctx context.Context, uid string, s map[string]any, check func() error) (bool, error) {
	if e := v.VerifyOwnedSnapshot(ctx, uid, s); e != nil {
		return false, e
	}
	if e := check(); e != nil {
		return false, e
	}
	v.backups++
	return true, nil
}
func testArchivedGuest(t *testing.T, d *deploymentReconciler, m *firstVMFixture) {
	const uid, id, from = "u-retained", "gw-retained", "shared-retained"
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	v := &archivedGuest{firstVMFixture: m}
	d.vm = v
	d.env = maps.Clone(d.env)
	d.env["GATEWAY_TEST_HOME_ARCHIVE_GRANT"] = uid + ":small"
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, ReleaseEnvironment: "test", TestHomeArchiveGrant: d.env["GATEWAY_TEST_HOME_ARCHIVE_GRANT"], Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
		return adminapi.VerifiedIdentity{OwnerID: "fixture-operator", Operator: true, OperatorOnly: true}, nil
	}}})
	defer srv.Shutdown(ctx)
	var reply map[string]any
	request := func(route, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/admin/"+route, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s failed: %d %s", route, w.Code, w.Body.String())
		}
		reply = nil
		check(json.Unmarshal(w.Body.Bytes(), &reply))
		return textField(reply, "operationId")
	}
	owner := func() *platformstate.PlatformUserRecord { u, e := db.Users.Get(ctx, uid); check(e); return u }
	step := func(opID, status string) {
		t.Helper()
		op, e := db.Journal.GetOperation(ctx, opID)
		check(e)
		if op == nil || len(selectOperations([]platformstate.OperationRecord{*op}, d.now().UnixMilli())) != 1 {
			t.Fatal("operation was not selected", opID)
		}
		check(d.advanceOperation(ctx, *op))
		op, e = db.Journal.GetOperation(ctx, opID)
		check(e)
		if op.Status != status {
			t.Fatalf("expected %s, got %s: %s", status, op.Status, value(op.Error))
		}
	}
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	m.state.Status = "TERMINATED"
	m.state.Disks = []compute.AttachedGuestDisk{{Source: "projects/project/zones/zone/disks/boot", Boot: true, AutoDelete: true}, {Source: textField(m.home, "source"), DeviceName: "octogee-home"}}
	m.home["diskType"] = "pd-balanced"
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": m.home}}, nil))
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": map[string]any{"instanceName": m.state.Name, "zone": "zone", "instanceId": m.state.ID, "status": "TERMINATED"}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 1, "status": "parked", "targetGatewayId": id, "returnOperationId": "return-computer"}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))
	const route = "users/u-retained/vm/archive"
	request(route, "{}", 409)
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "return-computer", "kind": "migrate-user", "createdAt": 10, "createdBy": "fixture", "status": "succeeded", "steps": []any{}, "inputUid": uid, "input": map[string]any{"uid": uid, "fromGatewayId": id, "toGatewayId": from}, "output": map[string]any{"nativeSourcePark": map[string]any{"parked": "stopped"}}}))
	request(route+"?dryRun=true", "{}", 200)
	if owner().Home.HomeArchive != nil {
		t.Fatal("dry run created custody")
	}
	// Prove automatic policy uses the same admission, then roll back the
	// plan to exercise operator submission against this very same guest.
	rollback := db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.archive-auto"}, func(tx *platformstate.Store) error {
		u, e := tx.Users.Get(ctx, uid)
		if e != nil {
			return e
		}
		deps := &adminapi.ServerDeps{ReleaseEnvironment: "test", TestHomeArchiveGrant: uid + ":small", Now: time.Now}
		rejected := maps.Clone(u.ActivationLease)
		rejected["pendingDemand"] = map[string]any{"eventKey": "event"}
		if queued, e := adminapi.MaybeArchiveReturnedHome(ctx, tx, deps, u, rejected, ""); e != nil || queued {
			t.Fatal("automatic archive over pending demand", e)
		}
		queued, e := adminapi.MaybeArchiveReturnedHome(ctx, tx, deps, u, u.ActivationLease, "")
		if e != nil || !queued {
			t.Fatal("automatic archive missed", e)
		}
		return context.Canceled
	})
	if rollback != context.Canceled {
		t.Fatal("fixture rollback", rollback)
	}
	opID := request(route, "{}", 202)
	if request(route, "{}", 202) != opID {
		t.Fatal("duplicate archive changed identity")
	}
	if opID == "" || owner().Fences.ComputerRecovery["operationId"] != opID {
		t.Fatal("missing archive fence")
	}
	step(opID, "running")
	if owner().Home.HomeArchive["phase"] != "snapshot-ready" {
		t.Fatal("missing snapshot receipt")
	}
	v.wrong = true
	step(opID, "failed")
	if v.deletes != 0 || v.erasures != 0 {
		t.Fatal("disposal despite missing proof")
	}
	v.wrong = false
	if request(route, "{}", 202) != opID {
		t.Fatal("retry changed operation")
	}
	step(opID, "running")
	step(opID, "succeeded")
	if v.deletes != 1 || v.erasures != 1 || owner().Home.HomeArchive["phase"] != "archived" || owner().Fences.ComputerRecovery != nil {
		t.Fatal("archive completion not atomic")
	}
	check(adminapi.ArchivedHomeProof(ctx, db, owner()))
	earlier := map[string]any{"targetGatewayId": id, "leaseId": "failed-lease", "generation": 1}
	if e := adminapi.FailedRestoreReleased(ctx, db, uid, earlier); e == nil {
		t.Fatal("rearmed without failed activation receipt")
	}
	check(db.Users.CreatePlacementReceipt(ctx, uid, map[string]any{"leaseId": "failed-lease", "generation": 1, "kind": "activation-failed", "at": 490, "builderSlug": "retained", "cause": "activity", "sizingTier": "s", "entitlementTier": "small", "gatewayId": id, "sharedGatewayId": from, "requestedAt": 400, "wakeDurationMs": 90, "operationId": "failed-activation", "operatorTerminated": false}))
	if e := adminapi.FailedRestoreReleased(ctx, db, uid, earlier); e == nil {
		t.Fatal("rearmed before original journal was terminal")
	}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "failed-activation", "kind": "migrate-user", "status": "failed", "createdAt": 410, "createdBy": placementBackupActor, "inputUid": uid, "input": map[string]any{"uid": uid, "toGatewayId": id}, "steps": []any{}}))
	check(adminapi.FailedRestoreReleased(ctx, db, uid, earlier))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running", "allocation": map[string]any{"leaseId": "lease2", "generation": 2, "claimedByUid": uid}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease2", "generation": 2, "status": "provisioning", "targetGatewayId": id, "sourceGatewayId": from, "sourceAssignmentEpoch": 1}, platformstate.ActivationLeaseFence{Statuses: []string{"parked"}}))
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeMigration": map[string]any{"phase": "complete", "preparedFor": map[string]any{"leaseId": "lease2", "generation": 2, "sizingKey": "small"}}}}, nil))
	root, e := db.Gateways.GetRoot(ctx, id)
	check(e)
	rt, e := db.FleetRegistry.Get(ctx, id)
	check(e)
	v.wrong = true
	if err := d.firstBoot(ctx, *root, rt); err == nil || m.writes != 0 {
		t.Fatal("restored invalid snapshot")
	}
	v.wrong = false
	check(d.firstBoot(ctx, *root, rt))
	a := owner().Home.HomeArchive
	if a["phase"] != "restored" || a["restoredInstanceId"] != "731" || owner().Home.HomeDisk["id"] != "717" {
		t.Fatal("restored disk not published")
	}
	activation := "builder-activate-" + id + "-g2"
	release := "release-home-backup-" + opID
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": release, "kind": "gateway-vm", "status": "pending", "origin": "automatic", "createdBy": placementBackupActor, "createdAt": 500, "steps": []any{}, "inputUid": uid, "gatewayId": id, "input": map[string]any{"action": "release-home-backup", "ownerUid": uid, "uid": uid, "gatewayId": id, "archiveOperationId": opID, "snapshotId": "246", "activationOperationId": activation}}))
	step(release, "running")
	check(db.Users.CreatePlacementReceipt(ctx, uid, map[string]any{"leaseId": "lease2", "generation": 2, "kind": "activated", "at": 500, "builderSlug": "retained", "cause": "activity", "sizingTier": "s", "entitlementTier": "small", "gatewayId": id, "sharedGatewayId": from, "requestedAt": 400, "wakeDurationMs": 100, "operationId": activation, "operatorTerminated": false}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": activation, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdBy": placementBackupActor, "createdAt": 500, "steps": []any{}, "inputUid": uid, "input": map[string]any{"uid": uid, "source": "builder-activation-lease", "fromGatewayId": from, "toGatewayId": id}, "cutoverCommittedAt": 501, "schedulerHandoff": map[string]any{"uid": uid, "fromGatewayId": from, "toGatewayId": id, "scheduleTransfer": true, "stageAfterCutover": true}}))
	step(release, "running")
	if v.backups != 0 {
		t.Fatal("backup erased before native readiness")
	}
	recovery := map[string]any{"instanceId": "731", "observedAt": 510, "ready": true, "freeBytes": int64(4 << 30), "retainedPoints": 0, "currentPointId": nil}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": recovery}, nil))
	step(release, "succeeded")
	if v.backups != 1 || owner().Home.HomeArchive != nil {
		t.Fatal("backup retained despite proof")
	}
	const bound = "gateways/gw-retained/vm/replace"
	request(bound, `{"force":true,"acceptBootDataLoss":true}`, 400)
	request(bound, "{}", 409)
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.cutover"}, func(tx *platformstate.Store) error {
		if e := tx.Gateways.DeleteAssignment(ctx, from, uid, nil); e != nil {
			return e
		}
		if e := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: "retained", Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 500, UpdatedAt: 500}); e != nil {
			return e
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 500}, "home": map[string]any{"projectStorageNativeBoot": false}}, nil)
	}))
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	m.state.Status = "TERMINATED"
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": map[string]any{"name": "20261226T222800Z.tar.gz", "instanceId": "731"}}}, nil))
	replace := request(bound, "{}", 202)
	request(bound, "{}", 409)
	step(replace, "running")
	if nestedMap(owner().Home.HomeDisk, "bootImage")["operationId"] != replace || v.deletes != 1 {
		t.Fatal("replacement skipped image pin")
	}
	step(replace, "running")
	step(replace, "succeeded")
	if v.deletes != 2 || v.erasures != 1 || owner().Home.HomeDisk["id"] != "717" || owner().Home.HomeCheckpoint != nil {
		t.Fatal("replacement did not keep the protected disk alone")
	}
	checkpoint := map[string]any{"name": "20261228T013342Z.tar.gz", "generation": "1798421624257763", "size": 2048, "sha256": strings.Repeat("a", 64), "instanceId": "735", "completedAt": 490, "coverage": "builder-home-v2", "writerProtocol": 2}
	// A stale owner-parked VM may be replaced only after explicit acceptance
	// and under the same Shared placement. A failed retry must reuse its claim.
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.return"}, func(tx *platformstate.Store) error {
		if e := tx.Gateways.DeleteAssignment(ctx, id, uid, nil); e != nil {
			return e
		}
		if e := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: "retained", Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 600, UpdatedAt: 600}); e != nil {
			return e
		}
		parked := map[string]any{"gatewayId": id, "instanceId": "735", "instanceName": m.state.Name, "zone": m.state.Zone, "vmSpec": rt.VMSpec, "parkedAt": 600, "checkpoint": map[string]any{"outcome": "stale", "requestedAt": 500, "completedAt": nil}}
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 600}, "home": map[string]any{"computer": parked, "homeCheckpoint": checkpoint}}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease2", "generation": 2, "status": "parked", "targetGatewayId": id}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))
	const parked = "users/u-retained/vm/replace"
	const force = `{"force":true,"acceptBootDataLoss":true}`
	request(parked, "{}", 409)
	request(parked, `{"force":true}`, 400)
	request(parked, force+"{}", 400)
	request(parked, force+" ", 202)
	fenced := owner().Fences.ComputerRecovery
	recoveryID := textField(fenced, "operationId")
	if recoveryID == "" || number(fenced["assignmentEpoch"]) != 3 || fenced["instanceId"] != "735" {
		t.Fatal("missing recovery fence")
	}
	v.gone = false
	step(recoveryID, "failed")
	if v.deletes != 2 || owner().Fences.ComputerRecovery == nil || owner().Home.HomeCheckpoint["generation"] != checkpoint["generation"] {
		t.Fatal("unexpected VM replacement or fence release")
	}
	m.state.ID = "735"
	foreign := maps.Clone(checkpoint)
	foreign["instanceId"] = "736"
	setCheckpoint := func(cp map[string]any) {
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": cp}}, nil))
	}
	retry := func() {
		t.Helper()
		if request(parked, force, 202) != recoveryID {
			t.Fatal("force recovery retry changed claim")
		}
	}
	rejectForeign := func(deletes int) {
		t.Helper()
		step(recoveryID, "failed")
		u := owner()
		if v.deletes != deletes || u.Home.HomeCheckpoint["instanceId"] != "736" || u.Home.Computer["instanceId"] != "735" || u.Fences.ComputerRecovery["operationId"] != recoveryID {
			t.Fatal("replacement consumed a different guest's checkpoint or lost the original claim")
		}
		setCheckpoint(checkpoint)
		retry()
	}
	setCheckpoint(foreign)
	retry()
	rejectForeign(2)
	step(recoveryID, "running")
	step(recoveryID, "running")
	if !v.gone || v.deletes != 3 || owner().Home.HomeCheckpoint["instanceId"] != "735" {
		t.Fatal("expected the original checkpoint to survive VM deletion")
	}
	// Publication must recheck custody even after the old VM is gone.
	setCheckpoint(foreign)
	rejectForeign(3)
	step(recoveryID, "succeeded")
	if v.deletes != 3 || v.erasures != 1 || owner().Home.Computer != nil || owner().Fences.ComputerRecovery != nil {
		t.Fatal("force recovery convergence failed")
	}

	replaced, e := db.Journal.GetOperation(ctx, recoveryID)
	check(e)
	if owner().Home.HomeCheckpoint != nil || nestedMap(replaced.Output, "homeCheckpoint")["generation"] != checkpoint["generation"] {
		t.Fatal("replacement did not retire the predecessor checkpoint into the journal")
	}
	// The next computer parks while still bound to its gateway, its owner is on
	// Shared and a background update never finishes. One request rebuilds it
	// from the home disk, whatever left it there.
	v.gone = false
	m.state.ID, m.state.Status = "741", "RUNNING"
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": map[string]any{"instanceName": m.state.Name, "zone": "zone", "instanceId": "741", "status": "RUNNING"}, "vmInstance": map[string]any{"ownerUid": uid, "builderSlug": "retained", "replicas": 1}}, nil))
	request(parked+"?dryRun=true", force, 200)
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": map[string]any{"name": "20261227T222800Z.tar.gz", "generation": "9007199254740995", "size": 2048, "sha256": strings.Repeat("a", 64), "instanceId": "741", "completedAt": 690, "writerProtocol": 2}}}, nil))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "stuck-update", "kind": "prewarm-gateway", "status": "running", "createdBy": "fixture", "createdAt": 700, "startedAt": 701, "steps": []any{}, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "gatewayId": id, "mode": "guest-release", "generation": 2}, "output": map[string]any{"prewarmState": "booting"}}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move-in-flight", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 702, "steps": []any{}, "inputUid": uid, "input": map[string]any{"uid": uid, "fromGatewayId": from, "toGatewayId": id}}))
	request(parked, force, 409)
	check(db.Journal.PatchOperation(ctx, "move-in-flight", map[string]any{"status": "failed", "completedAt": 703, "error": "cancelled"}, nil))
	request(parked, "{}", 404)
	const give = "users/u-retained/isolated-gateway"
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"kept": map[string]any{"isolation": "isolated", "sizingTier": "s", "computer": map[string]any{"runtime": "gce-vm", "homeSizeGiB": 30, "machineType": "e2-standard-4", "provisioningModel": "STANDARD", "bootDisk": map[string]any{"type": "pd-balanced", "sizeGb": 40}}}}}, ""))
	if request(give, `{"sizingProfile":"kept"}`, 409); reply["code"] != "user-has-isolated-gateway" || !strings.Contains(textField(reply, "error"), "POST /api/admin/users/u-retained/vm/replace") {
		t.Fatalf("refused give does not name the rebuild: %v", reply)
	}
	rebuild := request(parked, force, 202)
	stuck, e := db.Journal.GetOperation(ctx, "stuck-update")
	check(e)
	old, e := db.Gateways.GetRoot(ctx, id)
	check(e)
	if stuck.Status != "failed" || stuck.Output["prewarmState"] != "superseded" || old.DesiredStatus != "paused" || owner().Fences.ComputerRecovery["instanceId"] != "741" {
		t.Fatal("rebuild left the stuck update or its gateway running, or took no claim")
	}
	step(rebuild, "running")
	if v.stops != 1 || v.deletes != 3 {
		t.Fatal("parked computer was not powered off first")
	}
	step(rebuild, "running")
	step(rebuild, "running")
	step(rebuild, "succeeded")
	done, e := db.Journal.GetOperation(ctx, rebuild)
	check(e)
	retire := textField(done.Output, "retireOperationId")
	old, e = db.Gateways.GetRoot(ctx, id)
	check(e)
	unbound, e := db.FleetRegistry.Get(ctx, id)
	check(e)
	if kept := owner(); v.deletes != 4 || v.erasures != 1 || kept.Home.HomeDisk["id"] != "717" || kept.Home.Computer != nil || kept.Home.HomeCheckpoint != nil || textField(nestedMap(done.Output, "homeCheckpoint"), "instanceId") != "741" || kept.Fences.ComputerRecovery != nil || unbound.VM != nil || retire == "" || old.DesiredStatus != "retired" || old.RetirementClaim["operationId"] != retire {
		t.Fatal("rebuild did not keep the home disk, release the computer and retire its gateway")
	}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	transport := &retiringGateway{gateway: id, attempts: 1}
	chart, env := d.k8s, d.env
	d.runner, d.k8s, d.env = transport, kube.NewClient("fixture", transport), maps.Clone(env)
	maps.Copy(d.env, map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"})
	step(retire, "succeeded")
	d.runner, d.k8s, d.env = nil, chart, env
	if unbound, e = db.FleetRegistry.Get(ctx, id); e != nil || unbound != nil {
		t.Fatal("retired gateway kept its registration", e)
	}
	// The same give that was refused while the parked computer existed now
	// starts a new gateway, and its first boot attaches the kept home disk.
	live, e := db.Gateways.GetRelease(ctx, id, 1)
	check(e)
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: from, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: live.Payload, PayloadHash: live.PayloadHash}))
	// An earlier version of the replacement left the backup record of the
	// deleted computer behind. It must not hold the next start.
	stale := nestedMap(done.Output, "homeCheckpoint")
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": stale}}, nil))
	request(give, `{"sizingProfile":"kept"}`, 202)
	owned, e := db.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid, GatewayClass: "isolated"})
	check(e)
	var next platformstate.GatewayRoot
	for _, r := range owned {
		if r.DesiredStatus == "running" {
			next = r
		}
	}
	fields := initialRegistry(next.GatewayID, 1)
	fields["runtime"], fields["vmSpec"] = "gce-vm", rt.VMSpec
	check(db.FleetRegistry.Create(ctx, fields))
	fresh, e := db.FleetRegistry.Get(ctx, next.GatewayID)
	check(e)
	v.rebuilt = true
	other := maps.Clone(stale)
	other["instanceId"] = "999"
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": other}}, nil))
	if e := d.firstBoot(ctx, next, fresh); e == nil || !v.gone {
		t.Fatal("started without the backup of a computer that was never replaced", e)
	}
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": stale}}, nil))
	// The journal drops a finished replacement after its retention window.
	// The owner may return, or be given a computer, long after that.
	check(db.Journal.DeleteOperation(ctx, rebuild))
	check(d.firstBoot(ctx, next, fresh))
	booted, e := db.FleetRegistry.Get(ctx, next.GatewayID)
	check(e)
	if booted.VM["instanceId"] != "731" || v.gone || m.state.Metadata["gateway-id"] != next.GatewayID || owner().Home.HomeDisk["id"] != "717" || owner().Home.HomeCheckpoint != nil {
		t.Fatal("new gateway did not boot on the kept home disk alone")
	}
	// Without this receipt the new computer refuses the files of the move.
	moving, e := db.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
	check(e)
	assigned, e := db.Gateways.GetAssignment(ctx, from, uid)
	check(e)
	if len(moving) != 1 || assigned == nil {
		t.Fatal("the give did not leave one pending move from Shared")
	}
	receipt := nestedMap(booted.VMInstance, "firstOperatorHome")
	if want := (map[string]any{"operationId": moving[0].ID, "leaseId": next.Allocation.LeaseID, "sourceGatewayId": from, "sourceEpoch": float64(assigned.Epoch),
		"instanceId": "731", "replacedInstanceId": "741", "bootDiskId": "88", "bootImageId": "101", "homeDiskId": "717", "homeDiskSource": m.home["source"]}); !reflect.DeepEqual(receipt, want) {
		t.Fatalf("the move cannot prove the computer it goes to: %v", receipt)
	}
	// That give fails too, the computer parks with an unusable boot disk and
	// its retirement is refused. The same rebuild request ends that as well.
	open, e := db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	check(e)
	for _, op := range open {
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "completedAt": 800, "error": "boot disk full"}, nil))
	}
	second := next.GatewayID
	m.state.Status, m.state.Disks = "SUSPENDED", []compute.AttachedGuestDisk{{Source: "projects/project/zones/zone/disks/boot", Boot: true, AutoDelete: true}, {Source: textField(m.home, "source"), DeviceName: "octogee-home"}}
	check(db.Gateways.PatchRoot(ctx, second, map[string]any{"desiredStatus": "paused"}, nil))
	check(db.FleetRegistry.Patch(ctx, second, map[string]any{"vm": map[string]any{"instanceName": m.state.Name, "zone": "zone", "instanceId": "731", "status": "SUSPENDED"}, "vmBootRecovery": map[string]any{"instanceId": "731", "ready": false}}, nil))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.retire"}, func(tx *platformstate.Store) error {
		root, e := tx.Gateways.GetRoot(ctx, second)
		if e != nil {
			return e
		}
		return adminapi.ClaimRetirement(ctx, tx, root, "retire-refused", "operator", d.now().UnixMilli(), map[string]any{})
	}))
	step("retire-refused", "failed")
	if refused, e := db.Journal.GetOperation(ctx, "retire-refused"); e != nil || value(refused.Error) != "retirement authority changed: guest" {
		t.Fatal("retirement was not refused for the computer's boot state", e, value(refused.Error))
	}
	// The record of the first deleted computer is still there. A second
	// replacement must not lose the proof that it is out of date.
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeCheckpoint": stale}}, nil))
	again := request(parked, force, 202)
	for _, want := range []string{"running", "running", "running", "succeeded"} {
		step(again, want)
	}
	done, e = db.Journal.GetOperation(ctx, again)
	check(e)
	if done.Output["retireOperationId"] != "retire-refused" || v.deletes != 5 || owner().Home.HomeDisk["id"] != "717" {
		t.Fatal("rebuild did not resume the refused retirement")
	}
	if owner().Home.HomeCheckpoint != nil {
		t.Fatal("a second rebuild kept the backup record of the first deleted computer")
	}
	transport = &retiringGateway{gateway: second, attempts: 1}
	d.runner, d.k8s, d.env = transport, kube.NewClient("fixture", transport), maps.Clone(env)
	maps.Copy(d.env, map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"})
	step("retire-refused", "succeeded")
	d.runner, d.k8s, d.env = nil, chart, env
}
