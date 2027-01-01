package controller

import (
	"context"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type detachedFixture struct {
	*firstVMFixture
	stops, bindings, starts int
	replacementCalls        int
	providerProof           bool
	diskError               error
}

func (v *detachedFixture) VerifiedGuestDisks(ctx context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	if v.diskError != nil {
		return compute.GuestDisks{}, v.diskError
	}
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
func detachedRecovery(instance string, ready bool, point any) map[string]any {
	count := 0
	if point != nil {
		count = 1
	}
	return map[string]any{
		"instanceId": instance, "ready": ready, "retainedPoints": count, "currentPointId": point,
		"bundleVersion": "unavailable", "observedAt": 6500, "freeBytes": int64(4 << 30),
	}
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
	if slug == "operator" {
		// The owner moved between Shared gateways after the original return.
		from = "shared-before-operator"
	}
	expired := slug == "expired" || slug == "expiredimage"
	replaced := slug == "replaced" || slug == "interruption" || slug == "expiredimage"
	instance := "4499"
	if slug == "replaced" {
		instance = "4502"
	}
	if slug == "interruption" {
		instance = "4503"
	}
	if slug == "operator" {
		instance = "4506"
	}
	if restored {
		instance = "4501"
	}

	if expired {
		now := d.now
		defer func() { d.now = now }()
		d.now = func() time.Time { return time.UnixMilli(platformstate.JournalExpiry(12) + 1) }
		instance = "4504"
		if replaced {
			instance = "4505"
		}
	}
	computer := map[string]any{"gatewayId": prior, "instanceName": "original-computer", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": map[string]any{"outcome": "stale", "requestedAt": nil, "completedAt": nil}}
	home := row{"computer": computer}
	receipt := row{"uid": uid, "slug": slug, "sourceGatewayId": prior, "sharedGatewayId": from, "returnOperationId": "builder-return-" + prior + "-g1", "migrationId": "old-" + slug, "homeDiskId": m.home["id"], "homeDiskSource": m.home["source"], "instanceId": instance, "instanceName": computer["instanceName"], "zone": "zone", "cutoverCommittedAt": 9, "completedAt": 10}
	if expired {
		receipt["returnOperationId"] = "builder-return-" + prior + "-g2"
		receipt["migrationId"] = "mig-builder-return-" + prior + "-g2:scheduler:2:claim:7"
	}
	if replaced {
		receipt["instanceId"] = "100"
		m.home["bootImage"] = row{"id": "101", "project": "project", "name": "sample", "homeId": m.home["id"], "previous": row{"id": "99"}, "homeAdmission": true, "operationId": "boot-" + prior + "-200-101", "sourceComputer": row{"gatewayId": prior, "instanceId": "200", "name": computer["instanceName"], "zone": "zone"}}
		home["homeDisk"] = m.home
		if expired {
			m.home["bootImage"].(row)["nativeSchedulerRetirement"] = maps.Clone(receipt)
		} else {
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
	}
	if restored {
		receipt["homeDiskId"], receipt["homeDiskSource"], receipt["instanceId"] = "10", "original-source", "4400"
		receipt["sourceGatewayId"] = "gw-before-snapshot"
		home["homeArchive"] = row{"phase": "restored", "gatewayId": receipt["sourceGatewayId"], "nativeSchedulerRetirement": maps.Clone(receipt), "leaseId": "old-lease", "generation": 2, "targetGatewayId": prior, "restoredInstanceId": instance, "restoredDisk": maps.Clone(m.home), "snapshot": row{"sourceDiskId": "10", "sourceDisk": "original-source"}}
	}
	check(db.Users.Patch(ctx, uid, row{"home": home}, nil))
	check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
	if expired {
		check(db.Users.CreatePlacementReceipt(ctx, uid, row{"leaseId": "previous", "generation": 2, "kind": "returned", "at": 12, "builderSlug": slug, "operationId": receipt["returnOperationId"], "gatewayId": prior, "sharedGatewayId": from, "operatorTerminated": false}))
	} else {
		check(db.Journal.CreateOperation(ctx, row{"id": receipt["returnOperationId"], "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "steps": []any{}, "completedAt": 11, "output": row{"nativeSourcePark": row{"parked": "suspended"}}, "cutoverCommittedAt": 9, "inputUid": uid, "input": row{"uid": uid, "fromGatewayId": receipt["sourceGatewayId"], "toGatewayId": from}, "schedulerHandoff": row{"uid": uid, "slug": slug, "migrationId": receipt["migrationId"], "fromGatewayId": receipt["sourceGatewayId"], "toGatewayId": from}}))

	}
	v := &detachedFixture{firstVMFixture: m}
	v.state = compute.VmDescription{ID: instance, Name: "original-computer", Zone: "zone", Status: "SUSPENDED", InternalIP: "10.0.0.4", MachineType: "e2-standard-4", ProvisioningModel: compute.ProvisioningStandard, MetadataFingerprint: "finger", Labels: map[string]string{"octogee-owner-uid": uid, "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": prior}, Metadata: map[string]string{"gateway-id": prior, "octogee-owner-uid": uid}, ServiceAccounts: []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	d.vm = v
	u, err := db.Users.Get(ctx, uid)
	check(err)
	profile := row{"runtime": "gce-vm", "desktop": "x11", "machineType": "e2-standard-4", "provisioningModel": "STANDARD", "homeSizeGiB": 30, "bootDisk": row{"type": "pd-balanced", "sizeGb": 40}}
	if slug == "replaced" || slug == "operator" {
		setSample := func(ready bool, point any) {
			t.Helper()
			computer["bootRecovery"] = detachedRecovery(instance, ready, point)
			check(db.Users.Patch(ctx, uid, row{"home": row{"computer": computer}}, nil))
			u, err = db.Users.Get(ctx, uid)
			check(err)
		}
		for _, point := range []any{nil, "boot-" + strings.Repeat("a", 32)} {
			setSample(false, point)
			if d.verifyHome(ctx, *u, profile) == nil || d.firstBoot(ctx, root, rt) == nil || v.starts+v.stops+v.bindings+v.writes != 0 {
				t.Fatalf("unready detached replacement accepted with currentPointId=%v", point)
			}
		}
		// A ready sample with zero retained points can proceed through rebind.
		setSample(true, nil)
	}
	check(d.verifyHome(ctx, *u, profile))
	if slug == "operator" {
		// Refuse a provider error or changed disk before publishing preparation
		// or stopping the VM. The next attempt must start with the same custody.
		reject := func(want error) {
			t.Helper()
			err := d.firstBoot(ctx, root, rt)
			if !errors.Is(err, want) || v.bindings+v.stops+v.starts+v.writes != 0 {
				t.Fatalf("unsafe storage preparation: %v, expected %v", err, want)
			}
			current, err := db.Users.Get(ctx, uid)
			check(err)
			if current.Revision != u.Revision || current.Home.HomeMigration != nil {
				t.Fatal("storage refusal changed owner state")
			}
		}
		v.diskError = errors.New("disk lookup unavailable")
		reject(v.diskError)
		v.diskError = nil
		m.home["id"] = "22"
		reject(errComputerChanged)
		m.home["id"] = "11"
	}
	if restored {
		if d.firstBoot(ctx, root, rt) == nil || v.bindings+v.stops+v.starts != 0 {
			t.Fatal("archive reused before prior activation released")
		}
		check(db.Users.CreatePlacementReceipt(ctx, uid, row{"leaseId": "old-lease", "generation": 2, "kind": "activation-failed", "at": 490, "builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small", "gatewayId": prior, "sharedGatewayId": from, "requestedAt": 400, "wakeDurationMs": 90, "operationId": "failed-archive-activation", "operatorTerminated": false}))
		check(db.Journal.CreateOperation(ctx, row{"id": "failed-archive-activation", "kind": "migrate-user", "status": "failed", "createdAt": 410, "createdBy": "fixture", "inputUid": uid, "input": row{"uid": uid, "toGatewayId": prior}, "steps": []any{}}))
	}
	v.state.ID = "changed"
	if d.verifyHome(ctx, *u, profile) == nil || d.firstBoot(ctx, root, rt) == nil || v.bindings+v.stops+v.starts != 0 {
		t.Fatal("adopted changed VM")
	}
	v.state.ID = instance
	if slug == "detached" {
		for key, bad := range map[string]any{"machineType": "e2-standard-2", "homeDiskSizeGb": 50, "provisioningModel": "SPOT"} {
			old := rt.VMSpec[key]
			rt.VMSpec[key] = bad
			if _, _, err := d.rebindComputer(ctx, root, rt, helm.UpsertInstanceOpts{}, "10.0.0.1", u, migration.ParkedRetirement{}, func() error { return nil }); err == nil || v.bindings+v.stops+v.starts != 0 {
				t.Fatalf("unexpected rebind after %s changed", key)
			}
			rt.VMSpec[key] = old
		}
	}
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
	if slug == "operator" {
		proof := nestedMap(u.Home.HomeMigration, "preparedFor")
		if !preparedOperatorRebind(u.Home.HomeMigration, "operator-move", "shared-operator", 1) || proof["bootDiskId"] != "102" || proof["leaseId"] != root.Allocation.LeaseID || u.ActivationLease["status"] != "parked" {
			t.Fatal("interrupted operator rebind lost preparation or changed the customer lease")
		}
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

func testDetachedAdmission(t *testing.T, d *deploymentReconciler, payload map[string]any) {
	type row = map[string]any
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, source, prior = "u-ten", "ten", "shared-ten", "gw-old-ten"
	home := row{"id": "818", "projectId": "project", "zone": "zone", "name": "ten-home", "source": "projects/project/zones/zone/disks/ten-home", "sizeGb": 10}
	parked := row{"gatewayId": prior, "instanceName": "ten-vm", "instanceId": "819", "zone": "zone", "parkedAt": 1, "checkpoint": row{"outcome": "stale"}}
	v := &detachedFixture{firstVMFixture: &firstVMFixture{home: home}}
	v.state = compute.VmDescription{ID: "819", Name: "ten-vm", Zone: "zone", Status: "SUSPENDED", MachineType: "e2-standard-2", ProvisioningModel: compute.ProvisioningSpot,
		Labels:          map[string]string{"octogee-owner-uid": uid, "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": prior},
		Metadata:        map[string]string{"gateway-id": prior, "octogee-owner-uid": uid, "octogee-computer-desktop": "omarchy"},
		ServiceAccounts: []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	d = &deploymentReconciler{store: db, vm: v, releaseEnvironment: "test", now: d.now, env: d.env}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: row{"name": "Ten"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, row{"gateway": row{"gatewayId": source, "gatewayAssignedAt": 1}, "home": row{"homeDisk": home, "computer": parked}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, row{"leaseId": "renew", "generation": 2, "sourceGatewayId": source, "sourceAssignmentEpoch": 1, "status": "requested", "entitlementTier": "ten", "sizingTier": "m"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Identity: fixtureAdminIdentity(), Now: d.now, ReadSizingKey: func(context.Context, string) (string, error) { return "ten", nil }, VerifyHome: d.verifyHome}).Handler()
	post := func(path string, status int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/admin/users/"+uid+path, strings.NewReader(`{"leaseId":"renew","generation":2,"sourceGatewayId":"shared-ten","sourceAssignmentEpoch":1,"sizingKey":"ten","sizingTier":"m"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	profile := func(field string, value any) {
		t.Helper()
		c := row{"runtime": "gce-vm", "desktop": "omarchy", "machineType": "e2-standard-2", "provisioningModel": "SPOT", "homeSizeGiB": 10, "bootDisk": row{"type": "pd-ssd", "sizeGb": 80}}
		c[field] = value
		check(db.Config.PatchOrchestrator(ctx, row{"sizingProfiles": row{"ten": row{"isolation": "isolated", "sizingTier": "m", "computer": c}}}, ""))
	}
	const prepare, allocate = "/home/prepare", "/isolated-gateway/allocate"
	profile("homeSizeGiB", 50)
	post(prepare, 409)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	if u.Home.HomeMigration != nil {
		t.Fatal("prepared undersized home")
	}
	profile("homeSizeGiB", 10)
	post(prepare, 200)
	// A matching preparation cannot authorize later in-place changes to the profile.
	for field, value := range map[string]any{"homeSizeGiB": 50, "machineType": "e2-standard-4", "provisioningModel": "STANDARD", "desktop": "x11"} {
		profile(field, value)
		post(allocate, 409)
	}
	profile("homeSizeGiB", 10)
	v.state.ID = "820"
	post(allocate, 409)
	v.state.ID = "819"
	roots, err := db.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid})
	check(err)
	u, err = db.Users.Get(ctx, uid)
	check(err)
	if len(roots) != 0 || u.ActivationLease["status"] != "requested" || u.ActivationLease["targetGatewayId"] != nil || u.Home.HomeDisk["id"] != "818" || u.Home.Computer["instanceId"] != "819" || v.starts+v.stops+v.bindings+v.writes != 0 {
		t.Fatal("incompatible allocation changed placement or computer")
	}
	post(allocate, 200)
	u, err = db.Users.Get(ctx, uid)
	check(err)
	if u.ActivationLease["status"] != "provisioning" || u.Home.Computer["instanceId"] != "819" {
		t.Fatal("compatible 10 GiB computer did not advance with retained custody")
	}
}
