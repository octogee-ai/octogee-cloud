package controller

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type candidateCleanupVM struct {
	testVM
	disks        compute.GuestDisks
	listed       []compute.VmDescription
	deletedVMs   []string
	erasedDisks  []string
	eraseErr     error
	deleteErr    error
	keepAfterDel bool
}

func (v *candidateCleanupVM) Get(_ context.Context, zone, name string) (*compute.VmDescription, error) {
	if v.state.Name == "" || v.state.Zone != zone || v.state.Name != name {
		return nil, nil
	}
	copyVM := v.state
	return &copyVM, nil
}

func (v *candidateCleanupVM) List(_ context.Context, _ string, _ map[string]string) ([]compute.VmDescription, error) {
	if len(v.listed) > 0 {
		return append([]compute.VmDescription(nil), v.listed...), nil
	}
	if v.state.Name == "" {
		return nil, nil
	}
	return []compute.VmDescription{v.state}, nil
}

func (v *candidateCleanupVM) Delete(_ context.Context, zone, name string) error {
	if v.deleteErr != nil {
		return v.deleteErr
	}
	v.deletedVMs = append(v.deletedVMs, zone+"/"+name)
	if !v.keepAfterDel && v.state.Zone == zone && v.state.Name == name {
		v.state = compute.VmDescription{}
	}
	return nil
}

func (v *candidateCleanupVM) VerifiedGuestDisks(_ context.Context, _ compute.VmDescription, _, _ string) (compute.GuestDisks, error) {
	return v.disks, nil
}

func (v *candidateCleanupVM) EraseDetachedOwnerHome(_ context.Context, home map[string]any, _ string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	if v.eraseErr != nil {
		return v.eraseErr
	}
	v.erasedDisks = append(v.erasedDisks, textField(home, "source"))
	return nil
}

// Interrupt the real journal worker across both external effects. The fake
// models an absent disk on retry after a lost deletion acknowledgement.
type interruptedCleanupVM struct {
	*candidateCleanupVM
	afterDelete func()
}

func (v *interruptedCleanupVM) Delete(ctx context.Context, zone, name string) error {
	if err := v.candidateCleanupVM.Delete(ctx, zone, name); err != nil {
		return err
	}
	v.afterDelete()
	return nil
}
func (v *interruptedCleanupVM) EraseDetachedOwnerHome(ctx context.Context, home map[string]any, uid string, check func() error) error {
	if len(v.erasedDisks) > 0 && v.erasedDisks[0] == textField(home, "source") {
		return check()
	}
	if err := v.candidateCleanupVM.EraseDetachedOwnerHome(ctx, home, uid, check); err != nil {
		return err
	}
	return errors.New("lost disk deletion acknowledgement")
}

type noopRetireKube struct {
	mockKubeTransport
	helm.LoggingRunner
}

func (n *noopRetireKube) RemoveInstance(context.Context, string, string) error { return nil }

func (n *noopRetireKube) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if strings.Contains(req.Path, "/pods") {
		return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{"metadata":{"resourceVersion":"1"},"items":[]}`)}, nil
	}
	return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{}`)}, nil
}

func TestPreparingRebuildCandidateGuards(t *testing.T) {
	uid := "OwnerUID1"
	gce := "gce-vm"
	cluster := "cluster"
	root := &platformstate.GatewayRoot{GatewayID: "cand-1", GatewayClass: "isolated", OwnerUID: &uid}
	rt := &platformstate.FleetRegistryRecord{
		GatewayID: "cand-1",
		Runtime:   &gce,
		VMHome:    map[string]any{"durableRebuildCandidate": map[string]any{"phase": "preparing", "uid": uid}},
	}
	if _, gotUID, ok := preparingRebuildCandidate(root, rt); !ok || gotUID != uid {
		t.Fatalf("expected valid preparing candidate, got ok=%v uid=%q", ok, gotUID)
	}
	for name, mutate := range map[string]func(platformstate.GatewayRoot, platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord){
		"promoted": func(r platformstate.GatewayRoot, f platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord) {
			f.VMHome = map[string]any{"durableRebuildCandidate": map[string]any{"phase": "promoted", "uid": uid}}
			return r, f
		},
		"retired-home": func(r platformstate.GatewayRoot, f platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord) {
			f.VMHome = map[string]any{"durableRebuildCandidate": map[string]any{"phase": "preparing", "uid": uid}, "durableRebuildRetiredHome": map[string]any{"uid": uid}}
			return r, f
		},
		"wrong-uid": func(r platformstate.GatewayRoot, f platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord) {
			f.VMHome = map[string]any{"durableRebuildCandidate": map[string]any{"phase": "preparing", "uid": "other"}}
			return r, f
		},
		"cluster-runtime": func(r platformstate.GatewayRoot, f platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord) {
			f.Runtime = &cluster
			return r, f
		},
		"shared-class": func(r platformstate.GatewayRoot, f platformstate.FleetRegistryRecord) (platformstate.GatewayRoot, platformstate.FleetRegistryRecord) {
			r.GatewayClass = "shared"
			return r, f
		},
	} {
		r, f := mutate(*root, *rt)
		if _, _, ok := preparingRebuildCandidate(&r, &f); ok {
			t.Fatalf("%s: unexpectedly accepted as preparing candidate", name)
		}
	}
}

func TestDeleteRebuildCandidateVM(t *testing.T) {
	uid, slug, id := "FixtureOwnerUID1", "fixtureowner", "fixtureowner-m-cand0001"
	gce := "gce-vm"
	candDisk := map[string]any{
		"id": "530293816876931946", "name": "octogee-computer-test-rebuild-cand-home",
		"zone": "us-central1-b", "projectId": "fixture-project", "sizeGb": int64(50), "diskType": "pd-balanced",
		"source": "projects/fixture-project/zones/us-central1-b/disks/octogee-computer-test-rebuild-cand-home",
	}
	ownerDisk := map[string]any{
		"id": "111111111111111111", "name": "octogee-computer-test-owner-home",
		"zone": "us-central1-f", "projectId": "fixture-project", "sizeGb": int64(50), "diskType": "pd-balanced",
		"source": "projects/fixture-project/zones/us-central1-f/disks/octogee-computer-test-owner-home",
	}
	makeState := func() (retirement, *candidateCleanupVM) {
		vm := compute.VmDescription{
			ID: "5369097349434514282", Name: "octogee-computer-test-rebuild-cand", Zone: "us-central1-b", Status: "RUNNING",
			Labels: map[string]string{
				"octogee-environment": "test",
				"octogee-owner-uid":   strings.ToLower(uid),
				"octogee-gateway-id":  strings.ToLower(id),
				"purpose":             "octogee-rebuild-candidate",
			},
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
			},
		}
		fake := &candidateCleanupVM{
			testVM: testVM{state: vm},
			disks:  compute.GuestDisks{Home: candDisk, BootDiskID: "999", BootImageID: "888"},
		}
		r := retirement{
			rebuildCandidate: true,
			root:             &platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", OwnerUID: &uid, BuilderSlug: &slug},
			rt: &platformstate.FleetRegistryRecord{
				GatewayID: id, Runtime: &gce,
				VM: map[string]any{"instanceId": vm.ID, "instanceName": vm.Name, "zone": vm.Zone, "status": "RUNNING"},
				VMHome: map[string]any{"durableRebuildCandidate": map[string]any{
					"phase": "preparing", "uid": uid, "instanceId": vm.ID, "home": candDisk,
				}},
			},
			user: &platformstate.PlatformUserRecord{UID: uid, Home: platformstate.UserHomeState{HomeDisk: ownerDisk}},
		}
		return r, fake
	}

	t.Run("deletes running candidate VM and detached home disk", func(t *testing.T) {
		r, fake := makeState()
		d := &deploymentReconciler{vm: fake, releaseEnvironment: "test"}
		checks := 0
		if err := d.deleteRebuildCandidateVM(t.Context(), r, func() error { checks++; return nil }); err != nil {
			t.Fatalf("deleteRebuildCandidateVM failed: %v", err)
		}
		if len(fake.deletedVMs) != 1 || fake.deletedVMs[0] != "us-central1-b/octogee-computer-test-rebuild-cand" {
			t.Fatalf("unexpected deleted VMs: %v", fake.deletedVMs)
		}
		if len(fake.erasedDisks) != 1 || fake.erasedDisks[0] != candDisk["source"] {
			t.Fatalf("unexpected erased disks: %v", fake.erasedDisks)
		}
		if checks != 2 {
			t.Fatalf("expected 2 authority checks (before VM delete and before disk erase), got %d", checks)
		}
	})

	t.Run("refuses to delete ordinary octogee-computer VM", func(t *testing.T) {
		r, fake := makeState()
		fake.state.Labels["purpose"] = "octogee-computer"
		d := &deploymentReconciler{vm: fake, releaseEnvironment: "test"}
		if err := d.deleteRebuildCandidateVM(t.Context(), r, func() error { return nil }); err == nil {
			t.Fatal("expected refusal for octogee-computer VM")
		}
		if len(fake.deletedVMs) != 0 || len(fake.erasedDisks) != 0 {
			t.Fatalf("mutated ordinary VM or disk: vms=%v disks=%v", fake.deletedVMs, fake.erasedDisks)
		}
	})

	t.Run("refuses to delete if home disk matches owner real home disk", func(t *testing.T) {
		r, fake := makeState()
		fake.disks.Home = ownerDisk
		d := &deploymentReconciler{vm: fake, releaseEnvironment: "test"}
		if err := d.deleteRebuildCandidateVM(t.Context(), r, func() error { return nil }); err == nil {
			t.Fatal("expected refusal when home disk matches owner HomeDisk")
		}
		if len(fake.deletedVMs) != 0 || len(fake.erasedDisks) != 0 {
			t.Fatalf("mutated owner VM or disk: vms=%v disks=%v", fake.deletedVMs, fake.erasedDisks)
		}
	})

	t.Run("idempotent when VM already deleted and still erases detached home disk", func(t *testing.T) {
		r, fake := makeState()
		fake.state = compute.VmDescription{}
		d := &deploymentReconciler{vm: fake, releaseEnvironment: "test"}
		if err := d.deleteRebuildCandidateVM(t.Context(), r, func() error { return nil }); err != nil {
			t.Fatalf("expected idempotent cleanup when VM absent, got %v", err)
		}
		if len(fake.deletedVMs) != 0 || len(fake.erasedDisks) != 1 {
			t.Fatalf("expected 0 VM deletes and 1 disk erase, got vms=%v disks=%v", fake.deletedVMs, fake.erasedDisks)
		}
	})

	t.Run("fences VM deletion when authority check fails", func(t *testing.T) {
		r, fake := makeState()
		d := &deploymentReconciler{vm: fake, releaseEnvironment: "test"}
		sentinel := errors.New("authority lost")
		if err := d.deleteRebuildCandidateVM(t.Context(), r, func() error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
		if len(fake.deletedVMs) != 0 || len(fake.erasedDisks) != 0 {
			t.Fatalf("deleted after authority failure: vms=%v disks=%v", fake.deletedVMs, fake.erasedDisks)
		}
	})
}

func testExpiredRebuildCandidate(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	uid, slug, srcID := "u-exp-cand", "expcand", "expcand-m-src"
	ownerDisk := map[string]any{
		"id": "100001", "name": "octogee-computer-test-u-exp-cand-home",
		"zone": "us-central1-f", "projectId": "fixture-project", "sizeGb": int64(50), "diskType": "pd-balanced",
		"source": "projects/fixture-project/zones/us-central1-f/disks/octogee-computer-test-u-exp-cand-home",
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 100}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Expired Candidate"}, CreatedAt: 100, ProvisioningStartedAt: 101}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": srcID, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1,
		"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "m",
		"ownerUid": uid, "builderSlug": slug,
		"allocation": map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-exp", "generation": 25, "claimedByUid": uid},
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: srcID, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 66, CreatedAt: 100, UpdatedAt: 100,
	}))
	check(db.Users.Patch(ctx, uid, map[string]any{
		"gateway":  map[string]any{"gatewayId": srcID, "gatewayAssignedAt": 100},
		"openclaw": map[string]any{"status": "complete"},
		"home":     map[string]any{"homeDisk": ownerDisk},
	}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{
		"leaseId": "lease-exp", "generation": 25, "targetGatewayId": srcID, "status": "active",
	}, platformstate.ActivationLeaseFence{HasLeaseID: true}))

	seedCandidate := func(id, vmID, vmName, diskID, desiredStatus string, createdAt int64, sourceEpoch int, phase string) (*platformstate.GatewayRoot, *platformstate.FleetRegistryRecord, *candidateCleanupVM, map[string]any) {
		candDisk := map[string]any{
			"id": diskID, "name": vmName + "-home", "zone": "us-central1-b", "projectId": "fixture-project",
			"sizeGb": int64(50), "diskType": "pd-balanced",
			"source": "projects/fixture-project/zones/us-central1-b/disks/" + vmName + "-home",
		}
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": id, "createdAt": createdAt, "createdBy": "fixture", "updatedAt": createdAt, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "desiredStatus": desiredStatus, "configSchemaVersion": 1,
			"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "m",
			"ownerUid": uid, "builderSlug": slug,
			"allocation": map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-exp", "generation": 25, "claimedByUid": uid},
		}))
		vmStatus := "RUNNING"
		if desiredStatus == "paused" {
			vmStatus = "TERMINATED"
		}
		check(db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId": id, "runtime": "gce-vm", "createdAt": createdAt, "release": 1, "lifecycle": "provisioning",
			"helm": map[string]any{}, "lastError": map[string]any{},
			"heartbeat":  map[string]any{"status": "booting", "mountedCustomers": []string{}, "migratingIn": []string{}},
			"vm":         map[string]any{"instanceId": vmID, "instanceName": vmName, "zone": "us-central1-b", "internalIp": "10.128.0.81", "status": vmStatus},
			"vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
			"vmHome": map[string]any{"durableRebuildCandidate": map[string]any{
				"phase": phase, "uid": uid, "sourceGatewayId": srcID, "sourceAssignmentEpoch": sourceEpoch,
				"instanceId": vmID, "home": candDisk,
			}},
			// Held rebuild candidates report ready=false / bundleVersion=unavailable.
			"vmBootRecovery": map[string]any{
				"instanceId": vmID, "observedAt": createdAt + 5000, "ready": false,
				"bundleVersion": "unavailable", "freeBytes": int64(50 << 30), "retainedPoints": 1,
				"currentPointId": "octogee-computer-" + strings.Repeat("a", 32),
			},
		}))
		check(db.Gateways.PutVMRuntime(ctx, id, map[string]any{"gatewayId": id, "version": "v1"}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		vm := compute.VmDescription{
			ID: vmID, Name: vmName, Zone: "us-central1-b", InternalIP: "10.128.0.81", Status: vmStatus,
			Labels: map[string]string{
				"octogee-environment": "test", "octogee-owner-uid": strings.ToLower(uid),
				"octogee-gateway-id": strings.ToLower(id), "purpose": "octogee-rebuild-candidate",
			},
			Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid},
		}
		fake := &candidateCleanupVM{
			testVM: testVM{state: vm},
			disks:  compute.GuestDisks{Home: candDisk, BootDiskID: "77" + diskID, BootImageID: "88" + diskID},
		}
		return root, rt, fake, candDisk
	}

	k := &noopRetireKube{}
	nowMs := int64(1_000_000)
	d := &deploymentReconciler{
		store: db, releaseEnvironment: "test", namespace: "fixture",
		runner: k, k8s: kube.NewClient("fixture", k),
		now: func() time.Time { return time.UnixMilli(nowMs) },
		env: map[string]string{
			"OPENCLAW_AGENT_STORE_ADMIN_DSN":  dsn,
			"OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn,
			"GKE_WORKLOAD_IDENTITY_PROJECT":   "none",
		},
	}

	// 1. Expired preparing candidate with BootRecoveryBlocked:
	// observeVM retires it instead of looping on "first boot superseded", and retireGateway deletes the VM + candidate disk.
	root1, rt1, vm1, disk1 := seedCandidate("expcand-m-expired1", "5369097349434514282", "octogee-computer-test-rebuild-exp1", "530293816876931946", "running", 1_000_000, 66, "preparing")
	d.vm = vm1
	nowMs = 1_000_000 + (30 * time.Minute).Milliseconds()
	check(d.observeVM(ctx, *root1, rt1))

	afterClaim, err := db.Gateways.GetRoot(ctx, root1.GatewayID)
	check(err)
	opID1 := expiredRebuildPreparationOperationID(root1.GatewayID)
	if afterClaim.DesiredStatus != "retired" || afterClaim.RetirementClaim["operationId"] != opID1 {
		t.Fatalf("expected retirement claim %s, got status=%s claim=%v", opID1, afterClaim.DesiredStatus, afterClaim.RetirementClaim)
	}
	op1, err := db.Journal.GetOperation(ctx, opID1)
	check(err)
	if op1 == nil || op1.Kind != "retire-gateway" || op1.Status != "pending" || value(op1.CreatedBy) != adminapi.ExpiredRebuildPreparationActor {
		t.Fatalf("unexpected retirement op: %+v", op1)
	}
	check(d.advanceOperation(ctx, *op1))
	op1, err = db.Journal.GetOperation(ctx, opID1)
	check(err)
	if op1.Status != "succeeded" {
		t.Fatalf("expected succeeded retirement, got status=%s err=%s", op1.Status, value(op1.Error))
	}
	if len(vm1.deletedVMs) != 1 || len(vm1.erasedDisks) != 1 || vm1.erasedDisks[0] != disk1["source"] {
		t.Fatalf("expected VM and candidate disk deleted, got vms=%v disks=%v", vm1.deletedVMs, vm1.erasedDisks)
	}
	if goneRT, err := db.FleetRegistry.Get(ctx, root1.GatewayID); err != nil || goneRT != nil {
		t.Fatalf("expected fleetRegistry removed, got rt=%v err=%v", goneRT, err)
	}
	if goneBundle, _, err := db.Gateways.GetVMRuntime(ctx, root1.GatewayID); err != nil || goneBundle != nil {
		t.Fatalf("expected vmRuntime removed, got bundle=%v err=%v", goneBundle, err)
	}
	ownerAfter, err := db.Users.Get(ctx, uid)
	check(err)
	if ownerAfter.Home.HomeDisk["id"] != ownerDisk["id"] || ownerAfter.Home.Computer != nil || ownerAfter.Gateway.GatewayID != srcID {
		t.Fatalf("owner real home/placement unexpectedly modified: gw=%v disk=%v computer=%v", ownerAfter.Gateway, ownerAfter.Home.HomeDisk, ownerAfter.Home.Computer)
	}

	// 2. Active/unrolled-back migrate-user targeting candidate blocks automatic retirement even after 30m.
	root2, rt2, vm2, _ := seedCandidate("expcand-m-busy2", "5369097349434514283", "octogee-computer-test-rebuild-exp2", "530293816876931947", "running", 1_000_000, 66, "preparing")
	d.vm = vm2
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rebuild-busy-2", "kind": "migrate-user", "status": "failed", "origin": "operator", "createdBy": "op",
		"createdAt": 1_100_000, "completedAt": 1_200_000, "steps": []any{}, "rolledBack": false,
		"input": map[string]any{"uid": uid, "fromGatewayId": srcID, "toGatewayId": root2.GatewayID, "durableRebuild": true},
	}))
	retired, err := d.maybeRetireRebuildCandidate(ctx, *root2, rt2)
	check(err)
	if retired {
		t.Fatal("retired candidate despite unrolled-back rebuild migration targeting it")
	}

	// 3. Promoted candidate is NEVER touched even after 30m.
	root3, rt3, vm3, _ := seedCandidate("expcand-m-promoted3", "5369097349434514284", "octogee-computer-test-rebuild-exp3", "530293816876931948", "running", 1_000_000, 66, "promoted")
	d.vm = vm3
	retired, err = d.maybeRetireRebuildCandidate(ctx, *root3, rt3)
	check(err)
	if retired {
		t.Fatal("retired a promoted candidate")
	}

	// 4. Superseded candidate whose sourceAssignmentEpoch is behind owner's current serving epoch retires immediately (< 30m).
	nowMs = 2_000_000
	root4, rt4, vm4, disk4 := seedCandidate("expcand-m-superseded4", "5369097349434514285", "octogee-computer-test-rebuild-exp4", "530293816876931949", "running", nowMs-60_000, 65, "preparing")
	d.vm = vm4
	check(d.observeVM(ctx, *root4, rt4))
	op4, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(root4.GatewayID))
	check(err)
	if op4 == nil || op4.Status != "pending" {
		t.Fatalf("expected immediate retirement for superseded epoch candidate, got %+v", op4)
	}
	check(d.advanceOperation(ctx, *op4))
	op4, err = db.Journal.GetOperation(ctx, op4.ID)
	check(err)
	if op4.Status != "succeeded" || len(vm4.deletedVMs) != 1 || len(vm4.erasedDisks) != 1 || vm4.erasedDisks[0] != disk4["source"] {
		t.Fatalf("superseded candidate cleanup incomplete: status=%s err=%s vms=%v disks=%v", op4.Status, value(op4.Error), vm4.deletedVMs, vm4.erasedDisks)
	}

	// 5. Completed durable rebuild rollback allows expired paused candidate retirement and VM/disk deletion.
	root5, rt5, vm5, disk5 := seedCandidate("expcand-m-rolledback5", "5369097349434514286", "octogee-computer-test-rebuild-exp5", "530293816876931950", "paused", 1_000_000, 66, "preparing")
	d.vm = vm5
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rebuild-rolledback-5", "kind": "migrate-user", "status": "failed", "origin": "operator", "createdBy": "op",
		"inputUid": uid, "createdAt": 1_100_000, "completedAt": 1_200_000, "steps": []any{}, "rolledBack": true,
		"input":  map[string]any{"uid": uid, "fromGatewayId": srcID, "toGatewayId": root5.GatewayID, "durableRebuild": true, "targetInstanceId": "5369097349434514286"},
		"output": map[string]any{"durableRebuildRollbackCompleted": true},
	}))
	nowMs = 1_000_000 + (30 * time.Minute).Milliseconds()
	check(d.observeVM(ctx, *root5, rt5))
	op5, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(root5.GatewayID))
	check(err)
	if op5 == nil || op5.Status != "pending" {
		t.Fatalf("expected retirement for expired rolled-back candidate, got %+v", op5)
	}
	check(d.advanceOperation(ctx, *op5))
	op5, err = db.Journal.GetOperation(ctx, op5.ID)
	check(err)
	if op5.Status != "succeeded" || len(vm5.deletedVMs) != 1 || len(vm5.erasedDisks) != 1 || vm5.erasedDisks[0] != disk5["source"] {
		t.Fatalf("rolled-back candidate cleanup incomplete: status=%s err=%s vms=%v disks=%v", op5.Status, value(op5.Error), vm5.deletedVMs, vm5.erasedDisks)
	}

	// A refused isolated workspace checkpoint leaves a running candidate
	// unreserved, never restored. Only a fully resumed source releases it.
	declined, live, guest, unused := seedCandidate("expcand-m-declined", "5369097349434514292", "octogee-computer-test-rebuild-declined", "530293816876931956", "running", 1_000_000, 66, "preparing")
	d.vm = guest
	declineID := "rebuild-" + strings.Repeat("e", 64)
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": declineID, "kind": "migrate-user", "status": "failed", "origin": "automatic", "createdBy": "rollout",
		"inputUid": uid, "gatewayId": declined.GatewayID, "createdAt": 1_100_000, "startedAt": 1_101_000, "completedAt": 1_104_000, "rolledBack": true,
		"error": "source flush failed repeatedly before checkpoint, original Builder resumed",
		"input": map[string]any{
			"uid": uid, "userSlug": slug, "source": "operator-durable-rebuild", "durableRebuild": true, "environmentBuilderRollout": true,
			"fromGatewayId": srcID, "toGatewayId": declined.GatewayID, "expectedSourceEpoch": 66,
			"sourceInstanceId": "5369097349434514250", "targetInstanceId": guest.state.ID,
		},
		"steps": []any{
			map[string]any{"name": "reserve-target", "status": "done", "startedAt": 1_101_000, "completedAt": 1_102_000},
			map[string]any{"name": "quiesce-source", "status": "failed", "startedAt": 1_102_000, "completedAt": 1_103_000},
			map[string]any{"name": "resume-source", "status": "done", "startedAt": 1_103_000, "completedAt": 1_104_000},
		},
		"output": map[string]any{"rebuildVersion": "1", "phase": "failed"},
	}))
	retired, err = d.maybeRetireRebuildCandidate(ctx, *declined, live)
	check(err)
	if retired {
		t.Fatal("candidate retired without a source resume receipt")
	}
	check(db.Journal.PatchOperation(ctx, declineID, map[string]any{
		"output": map[string]any{"rebuildVersion": "1", "phase": "failed", "durableRebuildFlushDeclineCompleted": true},
	}, nil))
	receipt, err := db.Journal.GetOperation(ctx, declineID)
	check(err)
	resumed, err := db.Users.Get(ctx, uid)
	check(err)
	marker := nestedMap(live.VMHome, "durableRebuildCandidate")
	replaced := *live
	replaced.VM = maps.Clone(live.VM)
	replaced.VM["instanceId"] = "5369097349434514293"
	eligible, err := retirableRebuildCandidate(ctx, db, declined, &replaced, resumed, marker, uid)
	check(err)
	if eligible {
		t.Fatal("the old recovery receipt released a replacement VM")
	}
	for reason, alter := range map[string]func(*platformstate.OperationRecord){
		"partial resume":       func(op *platformstate.OperationRecord) { op.Steps = op.Steps[:2] },
		"resume failed":        func(op *platformstate.OperationRecord) { op.Steps[2].(map[string]any)["status"] = "failed" },
		"shared source":        func(op *platformstate.OperationRecord) { op.Input["sourcePodUid"] = "pod" },
		"target input changed": func(op *platformstate.OperationRecord) { op.Input["targetInstanceId"] = "123" },
		"source saved":         func(op *platformstate.OperationRecord) { op.SourceRuntimeRecovery = map[string]any{"savedAt": nowMs} },
		"restore started":      func(op *platformstate.OperationRecord) { op.RestoreAttempt = map[string]any{"phase": "dispatched"} },
		"committed":            func(op *platformstate.OperationRecord) { op.CutoverCommittedAt = &nowMs },
	} {
		changed := *receipt
		changed.Input, changed.Steps = maps.Clone(receipt.Input), cloneOperationSteps(receipt.Steps)
		alter(&changed)
		if completedRebuildDecline(changed, resumed, declined.GatewayID, marker, live) {
			t.Fatalf("unsafe candidate retirement after flush refusal: %s", reason)
		}
	}
	// A later preview can reuse the prepared VM. An approval change after
	// quiescing records the source resume without a rollback flag.
	approvalID := "rebuild-" + strings.Repeat("a", 64)
	approvalInput := maps.Clone(receipt.Input)
	delete(approvalInput, "environmentBuilderRollout")
	approvalOutput := map[string]any{"rebuildVersion": "1", "phase": "failed"}
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": approvalID, "kind": "migrate-user", "status": "failed", "origin": "operator", "createdBy": "operator",
		"inputUid": uid, "gatewayId": declined.GatewayID, "createdAt": 1_105_000, "startedAt": 1_106_000, "completedAt": 1_109_000,
		"input": approvalInput, "output": approvalOutput, "error": "durable rebuild input changed since preview",
		"steps": []any{
			map[string]any{"name": "reserve-target", "status": "done", "startedAt": 1_106_000, "completedAt": 1_107_000},
			map[string]any{"name": "quiesce-source", "status": "failed", "startedAt": 1_107_000, "completedAt": 1_108_000},
			map[string]any{"name": "resume-source", "status": "done", "startedAt": 1_108_000, "completedAt": 1_109_000},
		},
	}))
	for reason, patch := range map[string]map[string]any{
		"other failure":        {"error": "source flush failed repeatedly before checkpoint, original Builder resumed"},
		"unfinished":           {"completedAt": platformstate.Clear},
		"restore started":      {"restoreAttempt": map[string]any{"phase": "dispatched"}},
		"conflicting rollback": {"rolledBack": true},
		"unexpected output":    {"output": map[string]any{"rebuildVersion": "1", "phase": "failed", "sourceFlushRefusals": 3}},
	} {
		check(db.Journal.PatchOperation(ctx, approvalID, patch, nil))
		retired, err = d.maybeRetireRebuildCandidate(ctx, *declined, live)
		check(err)
		if retired {
			t.Fatalf("approval decline released the candidate despite %s", reason)
		}
		check(db.Journal.PatchOperation(ctx, approvalID, map[string]any{
			"error": "durable rebuild input changed since preview", "completedAt": 1_109_000, "output": approvalOutput,
			"rolledBack": platformstate.Clear, "restoreAttempt": platformstate.Clear,
		}, nil))
	}
	check(d.observeVM(ctx, *declined, live))
	retire, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(declined.GatewayID))
	check(err)
	if retire == nil || retire.Status != "pending" {
		t.Fatal("expired candidate still held after source resumed")
	}
	check(d.advanceOperation(ctx, *retire))
	retire, err = db.Journal.GetOperation(ctx, retire.ID)
	check(err)
	if retire.Status != "succeeded" || len(guest.deletedVMs) != 1 || len(guest.erasedDisks) != 1 || guest.erasedDisks[0] != unused["source"] {
		t.Fatalf("declined candidate cleanup: status=%s error=%s", retire.Status, value(retire.Error))
	}

	// 6. Manual operator retirement of a paused preparing candidate with BootRecoveryBlocked succeeds and deletes VM + candidate disk.
	nowMs = 3_000_000
	root6, _, vm6, disk6 := seedCandidate("expcand-m-manual6", "5369097349434514287", "octogee-computer-test-rebuild-exp6", "530293816876931951", "paused", nowMs-60_000, 66, "preparing")
	d.vm = vm6
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "operator-retire-candidate"}, func(tx *platformstate.Store) error {
		cur, err := tx.Gateways.GetRoot(ctx, root6.GatewayID)
		if err != nil {
			return err
		}
		return adminapi.ClaimRetirement(ctx, tx, cur, "op-manual-retire-cand6", "operator-1", nowMs, map[string]any{})
	}))
	op6, err := db.Journal.GetOperation(ctx, "op-manual-retire-cand6")
	check(err)
	check(d.advanceOperation(ctx, *op6))
	op6, err = db.Journal.GetOperation(ctx, op6.ID)
	check(err)
	if op6.Status != "succeeded" || len(vm6.deletedVMs) != 1 || len(vm6.erasedDisks) != 1 || vm6.erasedDisks[0] != disk6["source"] {
		t.Fatalf("manual paused candidate retirement failed: status=%s err=%s vms=%v disks=%v", op6.Status, value(op6.Error), vm6.deletedVMs, vm6.erasedDisks)
	}

	// 7. Unrelated active migration fence (e.g. builder-return from source to shared blocked on ambiguous store owner)
	// still allows retiring an unused preparing candidate, while keeping the owner's migration fence intact.
	nowMs = 4_000_000
	root7, _, vm7, disk7 := seedCandidate("expcand-m-unrelated7", "5369097349434514288", "octogee-computer-test-rebuild-exp7", "530293816876931952", "paused", nowMs-60_000, 66, "preparing")
	d.vm = vm7
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "builder-return-unrelated-7", "kind": "migrate-user", "status": "running", "origin": "automatic", "createdBy": "glm-controller-placement-policy",
		"gatewayId": "shared-target", "createdAt": nowMs - 10_000, "startedAt": nowMs - 9_000, "steps": []any{},
		"input": map[string]any{"uid": uid, "fromGatewayId": srcID, "toGatewayId": "shared-target"},
	}))
	migFence := map[string]any{"operationId": "builder-return-unrelated-7", "state": "moving"}
	check(db.Users.SetFence(ctx, uid, "migration", migFence, nil))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "operator-retire-candidate-unrelated-mig"}, func(tx *platformstate.Store) error {
		cur, err := tx.Gateways.GetRoot(ctx, root7.GatewayID)
		if err != nil {
			return err
		}
		return adminapi.ClaimRetirement(ctx, tx, cur, "op-manual-retire-cand7", "operator-1", nowMs, map[string]any{})
	}))
	op7, err := db.Journal.GetOperation(ctx, "op-manual-retire-cand7")
	check(err)
	check(d.advanceOperation(ctx, *op7))
	op7, err = db.Journal.GetOperation(ctx, op7.ID)
	check(err)
	if op7.Status != "succeeded" || len(vm7.deletedVMs) != 1 || len(vm7.erasedDisks) != 1 || vm7.erasedDisks[0] != disk7["source"] {
		t.Fatalf("candidate retirement under unrelated migration fence failed: status=%s err=%s vms=%v disks=%v", op7.Status, value(op7.Error), vm7.deletedVMs, vm7.erasedDisks)
	}
	ownerWithFence, err := db.Users.Get(ctx, uid)
	check(err)
	if ownerWithFence.Fences.Migration["operationId"] != "builder-return-unrelated-7" {
		t.Fatalf("unrelated migration fence unexpectedly modified: %+v", ownerWithFence.Fences.Migration)
	}

	// 8. A migration fence targeting the candidate itself MUST still block retirement.
	root8, rt8, vm8, _ := seedCandidate("expcand-m-targeted8", "5369097349434514289", "octogee-computer-test-rebuild-exp8", "530293816876931953", "running", 1_000_000, 66, "preparing")
	d.vm = vm8
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "mig-targets-cand-8", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "op",
		"gatewayId": root8.GatewayID, "createdAt": nowMs - 5_000, "startedAt": nowMs - 4_000, "steps": []any{},
		"input": map[string]any{"uid": uid, "fromGatewayId": srcID, "toGatewayId": root8.GatewayID, "durableRebuild": true},
	}))
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": "mig-targets-cand-8", "state": "moving"}, migFence))
	retired, err = d.maybeRetireRebuildCandidate(ctx, *root8, rt8)
	check(err)
	if retired {
		t.Fatal("retired candidate despite active migration fence targeting it")
	}
	check(db.Users.SetFence(ctx, uid, "migration", platformstate.Clear, map[string]any{"operationId": "mig-targets-cand-8", "state": "moving"}))

	// 9. A candidate whose init step keeps failing retires before the TTL and records why.
	root9, rt9, vm9, _ := seedCandidate("expcand-m-initfail9", "5369097349434514290", "octogee-computer-test-rebuild-exp9", "530293816876931954", "running", nowMs-300_000, 66, "preparing")
	d.vm = vm9
	check(db.Gateways.PutVMRuntime(ctx, root9.GatewayID, map[string]any{"gatewayId": root9.GatewayID, "version": "v1", "renderedAt": nowMs - 290_000}))
	reportInit := func(failures int) {
		rt9.VM["startedAt"] = nowMs - 280_000
		check(db.FleetRegistry.Patch(ctx, root9.GatewayID, map[string]any{"vm": rt9.VM, "vmImages": map[string]any{
			"instanceId": "5369097349434514290", "observedAt": nowMs, "containers": []any{},
			"initFailure": map[string]any{"bundleVersion": "v1", "renderedAt": nowMs - 290_000, "failures": failures, "error": "exited 1: Permission denied"},
		}}, nil))
		rt9, err = db.FleetRegistry.Get(ctx, root9.GatewayID)
		check(err)
	}
	reportInit(4)
	retired, err = d.maybeRetireRebuildCandidate(ctx, *root9, rt9)
	check(err)
	if retired {
		t.Fatal("retired a candidate that may still start")
	}
	reportInit(5)
	check(d.observeVM(ctx, *root9, rt9))
	op9, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(root9.GatewayID))
	check(err)
	if op9 == nil || op9.Input["reason"] != "init failed 5 times in a row: exited 1: Permission denied" {
		t.Fatalf("expected retirement with the init failure, got %+v", op9)
	}
	check(d.advanceOperation(ctx, *op9))
	op9, err = db.Journal.GetOperation(ctx, op9.ID)
	check(err)
	if op9.Status != "succeeded" || len(vm9.deletedVMs) != 1 {
		t.Fatalf("failed candidate cleanup incomplete: status=%s err=%s vms=%v", op9.Status, value(op9.Error), vm9.deletedVMs)
	}
	// Settle both earlier moves so the real deletion transaction is admitted.
	for _, moveID := range []string{"builder-return-unrelated-7", "mig-targets-cand-8"} {
		check(db.Journal.PatchOperation(ctx, moveID, map[string]any{"status": "failed", "completedAt": nowMs - 2}, nil))
	}
	// Deletion can cancel a queued operation before the first worker claim.
	// Its empty VM has no rollback receipt because the source never yielded.
	root, rt, vm, disk := seedCandidate("expcand-m-cancel10", "5369097349434514291", "octogee-computer-test-rebuild-exp10", "530293816876931955", "paused", nowMs-60000, 66, "preparing")
	d.vm = vm
	const id = "rebuild-deleting-10"
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": id, "kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "op", "inputUid": uid, "gatewayId": root.GatewayID, "createdAt": nowMs - 1, "steps": []any{},
		"input": map[string]any{"uid": uid, "userSlug": slug, "source": "operator-durable-rebuild", "fromGatewayId": srcID, "toGatewayId": root.GatewayID, "expectedSourceEpoch": 66, "durableRebuild": true, "targetInstanceId": "5369097349434514291"},
	}))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "op", Now: nowMs, EraseNow: true})
	check(err)
	cancelled, err := db.Journal.GetOperation(ctx, id)
	check(err)
	if cancelled == nil || value(cancelled.CancelledByDeletionID) != plan.DeletionID || cancelled.Status != "failed" {
		t.Fatal("expected queued rebuild cancelled by erasure")
	}
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	cand := nestedMap(rt.VMHome, "durableRebuildCandidate")
	canRetire := func() (bool, error) { return retirableRebuildCandidate(ctx, db, root, rt, owner, cand, uid) }
	ok, err := canRetire()
	check(err)
	if !ok {
		t.Fatal("deletion could not retire the unused candidate")
	}
	if ok, err := retirableRebuildCandidate(ctx, db, root, rt, nil, cand, uid); err != nil || ok {
		t.Fatalf("candidate without owner: ok=%t error=%v", ok, err)
	}
	for name, change := range map[string]func(*platformstate.OperationRecord){
		"claimed":         func(o *platformstate.OperationRecord) { o.FirstStartedAt = &nowMs },
		"changed target":  func(o *platformstate.OperationRecord) { o.Input["targetInstanceId"] = "other" },
		"changed source":  func(o *platformstate.OperationRecord) { o.Input["fromGatewayId"] = "other" },
		"later epoch":     func(o *platformstate.OperationRecord) { o.Input["expectedSourceEpoch"] = 67 },
		"different owner": func(o *platformstate.OperationRecord) { o.Input["uid"] = "other" },
		"restoring":       func(o *platformstate.OperationRecord) { o.RestoreAttempt = map[string]any{"phase": "dispatched"} },
		"scheduler claim": func(o *platformstate.OperationRecord) { o.SchedulerHandoff = map[string]any{"migrationId": id} },
		"cutover":         func(o *platformstate.OperationRecord) { o.CutoverCommittedAt = &nowMs },
		"no cancellation": func(o *platformstate.OperationRecord) { o.CancelledByDeletionID = nil },
	} {
		changed := *cancelled
		changed.Input = maps.Clone(cancelled.Input)
		change(&changed)
		if cancelledBeforeRebuild(changed, owner, root.GatewayID, cand) {
			t.Errorf("%s allowed retirement", name)
		}
	}
	nowMs += (31 * time.Minute).Milliseconds()
	check(d.observeVM(ctx, *root, rt))
	cleanup, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(root.GatewayID))
	check(err)
	if cleanup == nil {
		t.Fatal("missing candidate retirement")
	}
	// Change persisted authority between scheduling and execution.
	setDeletion := func(deletionID string) {
		lc := owner.AccountLifecycle
		check(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{
			"deletionId": deletionID, "status": lc.Status, "suspendedAt": *lc.SuspendedAt, "eraseAfter": *lc.EraseAfter,
		}}, nil))
	}
	advance := func(op *platformstate.OperationRecord, wantStatus, reason string) *platformstate.OperationRecord {
		t.Helper()
		check(d.advanceOperation(ctx, *op))
		result, err := db.Journal.GetOperation(ctx, op.ID)
		check(err)
		if result == nil || result.Status != wantStatus || !strings.Contains(value(result.Error), reason) {
			t.Fatalf("expected %s %q, got %+v", wantStatus, reason, result)
		}
		return result
	}
	retry := func(failed *platformstate.OperationRecord) *platformstate.OperationRecord {
		t.Helper()
		check(db.Journal.PatchOperation(ctx, failed.ID, convergence.RearmRetirementPatch(), &platformstate.OperationFence{Revision: failed.Revision, Statuses: []string{"failed"}}))
		next, err := db.Journal.GetOperation(ctx, failed.ID)
		check(err)
		return next
	}
	setDeletion("another-deletion")
	failed := advance(cleanup, "failed", "rebuild candidate")
	if len(vm.deletedVMs) != 0 || len(vm.erasedDisks) != 0 {
		t.Fatal("stale deletion removed a resource")
	}
	setDeletion(plan.DeletionID)
	d.vm = &interruptedCleanupVM{vm, func() { setDeletion("changed-after-vm") }}
	failed = advance(retry(failed), "failed", "rebuild candidate")
	if len(vm.deletedVMs) != 1 || len(vm.erasedDisks) != 0 {
		t.Fatal("disk erased after deletion changed")
	}
	setDeletion(plan.DeletionID)
	failed = advance(retry(failed), "failed", "lost disk deletion acknowledgement")
	if len(vm.deletedVMs) != 1 || len(vm.erasedDisks) != 1 {
		t.Fatal("expected both resources gone before final retry")
	}
	setDeletion("changed-after-disk")
	failed = advance(retry(failed), "failed", "rebuild candidate")
	if len(vm.deletedVMs) != 1 || len(vm.erasedDisks) != 1 {
		t.Fatal("stale retry repeated deletion")
	}
	setDeletion(plan.DeletionID)
	advance(retry(failed), "succeeded", "")
	if len(vm.deletedVMs) != 1 || vm.deletedVMs[0] != "us-central1-b/octogee-computer-test-rebuild-exp10" || len(vm.erasedDisks) != 1 || vm.erasedDisks[0] != disk["source"] {
		t.Fatal("expected only the candidate VM and its disk to be removed")
	}
}

func TestCompletedDurableRebuildRollbackAndOwnerHomeGuards(t *testing.T) {
	rolledBack := true
	cutoverAt := int64(123)
	validOp := platformstate.OperationRecord{
		Kind:       "migrate-user",
		Status:     "failed",
		RolledBack: &rolledBack,
		Input: map[string]any{
			"uid":              "u1",
			"toGatewayId":      "cand-1",
			"durableRebuild":   true,
			"targetInstanceId": "vm-cand",
		},
		Output: map[string]any{
			"durableRebuildRollbackCompleted": true,
		},
	}
	cand := map[string]any{
		"uid":        "u1",
		"instanceId": "vm-cand",
		"home":       map[string]any{"id": "disk-cand", "source": "projects/p/zones/z/disks/cand"},
	}

	if !completedDurableRebuildRollback(validOp, "cand-1", cand) {
		t.Fatal("expected valid durable rebuild rollback to match")
	}
	for name, mutate := range map[string]func(*platformstate.OperationRecord){
		"wrong kind":        func(op *platformstate.OperationRecord) { op.Kind = "rollout" },
		"not failed":        func(op *platformstate.OperationRecord) { op.Status = "succeeded" },
		"not rolled back":   func(op *platformstate.OperationRecord) { f := false; op.RolledBack = &f },
		"cutover committed": func(op *platformstate.OperationRecord) { op.CutoverCommittedAt = &cutoverAt },
		"not durable":       func(op *platformstate.OperationRecord) { op.Input["durableRebuild"] = false },
		"wrong uid":         func(op *platformstate.OperationRecord) { op.Input["uid"] = "u2" },
		"wrong gateway":     func(op *platformstate.OperationRecord) { op.Input["toGatewayId"] = "cand-2" },
		"missing output":    func(op *platformstate.OperationRecord) { op.Output["durableRebuildRollbackCompleted"] = false },
		"wrong instance":    func(op *platformstate.OperationRecord) { op.Input["targetInstanceId"] = "vm-other" },
	} {
		copyOp := validOp
		copyInput := map[string]any{}
		for k, v := range validOp.Input {
			copyInput[k] = v
		}
		copyOutput := map[string]any{}
		for k, v := range validOp.Output {
			copyOutput[k] = v
		}
		copyOp.Input = copyInput
		copyOp.Output = copyOutput
		mutate(&copyOp)
		if completedDurableRebuildRollback(copyOp, "cand-1", cand) {
			t.Fatalf("%s: unexpectedly accepted rollback", name)
		}
	}

	root := &platformstate.GatewayRoot{GatewayID: "cand-1"}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "cand-1", VM: map[string]any{"instanceId": "vm-cand"}}
	unrelated := &platformstate.PlatformUserRecord{
		UID:     "u1",
		Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "src-1"},
		Home: platformstate.UserHomeState{
			Computer: map[string]any{"gatewayId": "src-1", "instanceId": "vm-src"},
			HomeDisk: map[string]any{"id": "disk-src", "source": "projects/p/zones/z/disks/src"},
		},
	}
	if candidateOwnsOwnerHome(unrelated, root, rt, cand) {
		t.Fatal("unrelated owner home falsely matched candidate")
	}
	if !candidateOwnsOwnerHome(&platformstate.PlatformUserRecord{Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "cand-1"}}, root, rt, cand) {
		t.Fatal("owner Gateway match not detected")
	}
	if !candidateOwnsOwnerHome(&platformstate.PlatformUserRecord{Home: platformstate.UserHomeState{Computer: map[string]any{"instanceId": "vm-cand"}}}, root, rt, cand) {
		t.Fatal("owner Home.Computer.instanceId match not detected")
	}
	if !candidateOwnsOwnerHome(&platformstate.PlatformUserRecord{Home: platformstate.UserHomeState{HomeDisk: map[string]any{"source": "projects/p/zones/z/disks/cand"}}}, root, rt, cand) {
		t.Fatal("owner HomeDisk.source match not detected")
	}
}
