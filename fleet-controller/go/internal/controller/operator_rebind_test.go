package controller

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestOperatorRebindRequiresOnlyOriginalPendingMove(t *testing.T) {
	uid, slug, target, actor := "owner", "alice", "alice-hobby", "operator"
	const source = "shared-a"
	root := platformstate.GatewayRoot{
		GatewayID: target, OwnerUID: &uid, BuilderSlug: &slug, GatewayClass: "isolated",
		CreatedBy: actor, CreatedAt: 23, LatestRelease: 1, DesiredRelease: 1,
		Allocation: &platformstate.IsolatedGatewayAllocation{LeaseID: "operator-1", ClaimedByUID: uid, Generation: 1},
	}
	move := platformstate.OperationRecord{
		ID: "give", Kind: "migrate-user", Status: "pending", GatewayID: &target, InputUID: &uid,
		CreatedBy: &actor, CreatedAt: root.CreatedAt, Input: map[string]any{
			"source": "operator-isolated-gateway", "uid": uid, "userSlug": slug, "fromGatewayId": source, "toGatewayId": target,
		},
	}
	type op = platformstate.OperationRecord
	unrelated := op{ID: "other", Input: map[string]any{"uid": "elsewhere"}}
	started, cancelled, replaced := move, move, move
	started.FirstStartedAt = &root.CreatedAt
	cancelled.CancellationRequestedAt = &root.CreatedAt
	replaced.CreatedAt++
	for _, tc := range []struct {
		name   string
		source string
		ops    []op
		want   string
	}{
		{"only original", source, []op{unrelated, move}, move.ID},
		{"missing", source, []op{unrelated}, ""},
		{"wrong source", "shared-b", []op{move}, ""},
		{"started", source, []op{started}, ""},
		{"cancelled", source, []op{cancelled}, ""},
		{"different allocation", source, []op{replaced}, ""},
		{"duplicate", source, []op{move, move}, ""},
		{"owner busy", source, []op{move, {InputUID: &uid}}, ""},
		{"target busy", source, []op{{GatewayID: &target}, move}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := firstBootOperation(root, tc.source, tc.ops, true); got.ID != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("move = %q (%v), want %q", got.ID, err, tc.want)
			}
		})
	}
}

func TestOperatorRebindRequiresPreparedSourceEpoch(t *testing.T) {
	proof := map[string]any{"operatorMoveId": "give", "sourceGatewayId": "shared-a", "sourceAssignmentEpoch": float64(0)}
	home := map[string]any{"preparedFor": proof}
	if !preparedOperatorRebind(home, "give", "shared-a", 0) ||
		preparedOperatorRebind(home, "give", "shared-b", 0) ||
		preparedOperatorRebind(home, "give", "shared-a", 1) ||
		preparedOperatorRebind(home, "other", "shared-a", 0) {
		t.Fatal("prepared source must match the original move, Shared gateway and epoch")
	}
	delete(proof, "sourceAssignmentEpoch")
	if preparedOperatorRebind(home, "give", "shared-a", 0) {
		t.Fatal("missing epoch accepted as zero")
	}
}

func TestOperatorRebindChecksBootDiskBeforeStoppingGuest(t *testing.T) {
	type rec = map[string]any
	home := rec{"id": "11", "sizeGb": 30, "zone": "zone", "source": "projects/project/zones/zone/disks/home"}
	vm := &detachedFixture{firstVMFixture: &firstVMFixture{home: home}}
	vm.state = compute.VmDescription{
		ID: "4499", Zone: "zone", Name: "original", Status: "SUSPENDED", MachineType: "e2-standard-4",
		ProvisioningModel: compute.ProvisioningStandard,
		Labels:            map[string]string{"octogee-owner-uid": "owner", "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": "previous"},
		Metadata:          map[string]string{"gateway-id": "previous", "octogee-owner-uid": "owner"},
		ServiceAccounts:   []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}},
	}
	root := platformstate.GatewayRoot{GatewayID: "next"}
	rt := &platformstate.FleetRegistryRecord{VMSpec: rec{
		"desktop": "x11", "zones": []any{"zone"}, "homeDiskSizeGb": 30, "machineType": vm.state.MachineType,
		"serviceAccountEmail": "fixture", "provisioningModel": "STANDARD",
	}}
	u := &platformstate.PlatformUserRecord{UID: "owner"}
	u.OpenClaw.ManagedBy = "operator"
	u.Home.HomeDisk = home
	u.Home.Computer = rec{"gatewayId": "previous", "instanceId": vm.state.ID, "instanceName": vm.state.Name, "zone": vm.state.Zone}
	d := deploymentReconciler{vm: vm, releaseEnvironment: "test"}
	checks := 0
	run := func(boot string) error {
		u.Home.HomeMigration = rec{"preparedFor": rec{"bootDiskId": boot}}
		_, _, err := d.rebindComputer(t.Context(), root, rt, helm.UpsertInstanceOpts{}, "10.0.0.1", u, migration.ParkedRetirement{}, func() error {
			checks++
			return errComputerChanged
		})
		return err
	}
	if run("other") == nil || checks != 0 || vm.stops != 0 {
		t.Fatal("changed boot disk reached the write guard")
	}
	if run("102") != errComputerChanged || checks != 1 || vm.stops != 0 {
		t.Fatal("the original guest must still pass the final authority check before stop")
	}
}
