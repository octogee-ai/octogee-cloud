package controller

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"maps"
	"strings"
	"testing"
)

type detachedFixture struct {
	*firstVMFixture
	stops, bindings, starts int
	replacementCalls        int
	providerProof           bool
}

func (v *detachedFixture) VerifiedGuestDisks(ctx context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	disks, err := v.firstVMFixture.VerifiedGuestDisks(ctx, vm, uid, id)
	disks.BootImageName = "sample"
	return disks, err
}
func (v *detachedFixture) VerifyBootReplacement(_ context.Context, w compute.BootReplacementWindow) (bool, error) {
	v.replacementCalls++
	if w.PreviousInstanceID != "200" || w.InstanceID != "4503" || w.StartedAt != 17 || w.EndedAt != 19 || w.InstanceName != "original-computer" || w.Zone != "zone" {
		return false, errors.New("unexpected proof window")
	}
	return v.providerProof, nil
}
func (v *detachedFixture) List(context.Context, string, map[string]string) ([]compute.VmDescription, error) {
	return []compute.VmDescription{v.state}, nil
}
func (v *detachedFixture) Stop(context.Context, string, string) error {
	if v.state.Status != "SUSPENDED" {
		return errors.New("not suspended")
	}
	v.stops++
	v.state.Status = "TERMINATED"
	return nil
}
func (v *detachedFixture) RebindParked(ctx context.Context, vm compute.VmDescription, updates map[string]string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	if vm.ID != v.state.ID || vm.Status != "TERMINATED" {
		return errors.New("not stopped")
	}
	v.bindings++
	v.state.Labels["octogee-gateway-id"] = updates["gateway-id"]
	maps.Copy(v.state.Metadata, updates)
	return errors.New("lost binding acknowledgement")
}
func (v *detachedFixture) Start(context.Context, string, string) error {
	v.starts++
	v.state.LastStartTimestamp = "2026-06-01T00:03:00Z"
	v.state.Status = "RUNNING"
	return nil
}
func testDetachedBoot(t *testing.T, d *deploymentReconciler, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, m *firstVMFixture) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid := value(root.OwnerUID)
	type row = map[string]any
	slug := value(root.BuilderSlug)
	restored := slug == "rearmed"
	prior, from := "gw-previous-"+slug, "shared-"+slug
	replaced := slug == "replaced" || slug == "interruption"
	instance := "4499"
	if slug == "replaced" {
		instance = "4502"
	}
	if slug == "interruption" {
		instance = "4503"
	}
	if restored {
		instance = "4501"
	}

	computer := map[string]any{"gatewayId": prior, "instanceName": "original-computer", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": map[string]any{"outcome": "stale", "requestedAt": nil, "completedAt": nil}}
	home := row{"computer": computer}
	receipt := row{"uid": uid, "slug": slug, "sourceGatewayId": prior, "sharedGatewayId": from, "returnOperationId": "builder-return-" + prior + "-g1", "migrationId": "old-" + slug, "homeDiskId": m.home["id"], "homeDiskSource": m.home["source"], "instanceId": instance, "instanceName": computer["instanceName"], "zone": "zone", "cutoverCommittedAt": 9, "completedAt": 10}
	if replaced {
		receipt["instanceId"] = "100"
		m.home["bootImage"] = row{"id": "101", "project": "project", "name": "sample", "homeId": m.home["id"], "previous": row{"id": "99"}, "homeAdmission": true, "operationId": "boot-" + prior + "-200-101", "sourceComputer": row{"gatewayId": prior, "instanceId": "200", "name": computer["instanceName"], "zone": "zone"}}
		home["homeDisk"] = m.home
		for _, o := range []struct {
			from, to, image string
			start           int
		}{{"100", "200", "99", 12}, {"200", instance, "101", 17}} {
			op := row{"id": "ship-" + slug + "-" + o.image, "kind": "prewarm-gateway", "status": "succeeded", "gatewayId": prior, "inputUid": uid, "input": row{"uid": uid, "gatewayId": prior, "generation": 1, "sourceSha": strings.Repeat("a", 40), "bootImageId": o.image}, "createdBy": "fixture", "createdAt": o.start - 1, "firstStartedAt": o.start, "startedAt": o.start, "completedAt": o.start + 3, "steps": []any{row{"name": "verify-prewarmed-computer", "status": "done", "detail": "instance=" + o.to + " bootImage=" + o.image, "completedAt": o.start + 1}}, "output": row{"prewarmState": "parked", "previousInstanceId": o.from, "instanceId": o.to, "bootImageId": o.image}}
			if slug == "interruption" && o.image == "101" {
				op["output"] = row{"prewarmState": "ineligible"}
				op["steps"] = []any{}
				op["startedAt"] = 19
			}
			check(db.Journal.CreateOperation(ctx, op))
		}
	}
	if restored {
		receipt["homeDiskId"], receipt["homeDiskSource"], receipt["instanceId"] = "10", "original-source", "4400"
		receipt["sourceGatewayId"] = "gw-before-snapshot"
		home["homeArchive"] = row{"phase": "restored", "gatewayId": receipt["sourceGatewayId"], "nativeSchedulerRetirement": maps.Clone(receipt), "leaseId": "old-lease", "generation": 2, "targetGatewayId": prior, "restoredInstanceId": instance, "restoredDisk": maps.Clone(m.home), "snapshot": row{"sourceDiskId": "10", "sourceDisk": "original-source"}}
	}
	check(db.Users.Patch(ctx, uid, row{"home": home}, nil))
	check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
	check(db.Journal.CreateOperation(ctx, row{"id": receipt["returnOperationId"], "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "steps": []any{}, "completedAt": 11, "output": row{"nativeSourcePark": row{"parked": "suspended"}}, "cutoverCommittedAt": 9, "inputUid": uid, "input": row{"uid": uid, "fromGatewayId": receipt["sourceGatewayId"], "toGatewayId": from}, "schedulerHandoff": row{"uid": uid, "slug": slug, "migrationId": receipt["migrationId"], "fromGatewayId": receipt["sourceGatewayId"], "toGatewayId": from}}))

	v := &detachedFixture{firstVMFixture: m}
	v.state = compute.VmDescription{ID: instance, Name: "original-computer", Zone: "zone", Status: "SUSPENDED", InternalIP: "10.0.0.4", MachineType: "e2-standard-4", ProvisioningModel: compute.ProvisioningStandard, MetadataFingerprint: "finger", Labels: map[string]string{"octogee-owner-uid": uid, "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": prior}, Metadata: map[string]string{"gateway-id": prior, "octogee-owner-uid": uid}, ServiceAccounts: []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	d.vm = v
	u, err := db.Users.Get(ctx, uid)
	check(err)
	check(d.verifyHome(ctx, *u, 30))
	if restored {
		if d.firstBoot(ctx, root, rt) == nil || v.bindings+v.stops+v.starts != 0 {
			t.Fatal("archive reused before prior activation released")
		}
		check(db.Users.CreatePlacementReceipt(ctx, uid, row{"leaseId": "old-lease", "generation": 2, "kind": "activation-failed", "at": 490, "builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small", "gatewayId": prior, "sharedGatewayId": from, "requestedAt": 400, "wakeDurationMs": 90, "operationId": "failed-archive-activation", "operatorTerminated": false}))
		check(db.Journal.CreateOperation(ctx, row{"id": "failed-archive-activation", "kind": "migrate-user", "status": "failed", "createdAt": 410, "createdBy": "fixture", "inputUid": uid, "input": row{"uid": uid, "toGatewayId": prior}, "steps": []any{}}))
	}
	v.state.ID = "changed"
	if d.verifyHome(ctx, *u, 30) == nil || d.firstBoot(ctx, root, rt) == nil || v.bindings+v.stops+v.starts != 0 {
		t.Fatal("adopted changed VM")
	}
	v.state.ID = instance
	if replaced {
		if slug == "interruption" {
			if d.firstBoot(ctx, root, rt) == nil || v.replacementCalls == 0 || v.starts+v.stops+v.bindings != 0 {
				t.Fatal("replacement gap accepted or provider not consulted")
			}
			v.providerProof = true
		}
		m.changed = true
		if d.firstBoot(ctx, root, rt) == nil || v.starts+v.stops+v.bindings != 0 {
			t.Fatal("wrong boot image accepted")
		}
		m.changed = false
	}
	if err = d.firstBoot(ctx, root, rt); err == nil || v.bindings != 1 || v.stops != 1 || v.starts != 0 {
		t.Fatalf("missing binding attempt: %v", err)
	}
	u, err = db.Users.Get(ctx, uid)
	check(err)
	if u.Home.Computer == nil || restored && u.Home.HomeArchive["leaseId"] != "old-lease" {
		t.Fatal("lost custody after interrupted rebind")
	}
	// A second registry claiming the same VM must block the retry.
	fields := initialRegistry(prior, 1)
	fields["runtime"] = "gce-vm"
	fields["vm"] = row{"instanceId": instance, "instanceName": computer["instanceName"], "zone": "zone", "status": "TERMINATED"}
	check(db.FleetRegistry.Create(ctx, fields))
	if d.firstBoot(ctx, root, rt) == nil || v.starts != 0 {
		t.Fatal("ignored competing registration")
	}
	check(db.FleetRegistry.Delete(ctx, prior))
	check(d.firstBoot(ctx, root, rt))
	u, err = db.Users.Get(ctx, uid)
	check(err)
	status, err := db.FleetRegistry.Get(ctx, root.GatewayID)
	check(err)
	if restored && (u.Home.HomeArchive["targetGatewayId"] != root.GatewayID || u.Home.HomeArchive["leaseId"] != "lease" || number(u.Home.HomeArchive["generation"]) != 3) {
		t.Fatal("restored archive missing new custody")
	}
	if u.Fences.PendingNativeSchedulerRetirement["migrationId"] != receipt["migrationId"] {
		t.Fatal("released scheduler without acknowledgment")
	}
	if u.Home.Computer != nil || u.Home.HomeDisk["id"] != "11" || status.VM["instanceId"] != instance || v.bindings != 1 || v.stops != 1 || v.starts != 1 || v.writes != 0 {
		t.Fatal("lost original guest or repeated adoption")
	}
}
