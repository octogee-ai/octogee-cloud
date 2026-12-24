package controller

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRuntimeSelection(t *testing.T) {
	id, vm, cluster := "gw", "gce-vm", "cluster"
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated"}
	for _, tc := range []struct {
		name     string
		record   *platformstate.FleetRegistryRecord
		observed bool
		want     string
		fail     bool
	}{
		{"new needs policy", nil, false, "", false},
		{"observed deployment", nil, true, cluster, false},
		{"prior installation", &platformstate.FleetRegistryRecord{GatewayID: id, Helm: map[string]any{"releaseName": "octogee-gw-gw", "deploymentName": "octogee-gateway-gw", "lastAppliedAt": 1}}, false, cluster, false},
		{"VM", &platformstate.FleetRegistryRecord{GatewayID: id, Runtime: &vm}, false, vm, false},
		{"wrong gateway", &platformstate.FleetRegistryRecord{GatewayID: "other"}, false, "", true},
		{"overlap", &platformstate.FleetRegistryRecord{GatewayID: id, Runtime: &vm}, true, "", true},
		{"stale observed pods", &platformstate.FleetRegistryRecord{GatewayID: id, Runtime: &vm, Kubernetes: map[string]any{"status": "not-ready", "totalPods": 2}}, false, "", true},
		{"VM unstamped", &platformstate.FleetRegistryRecord{GatewayID: id, VMInstance: map[string]any{}}, false, "", true},
		{"VM stamped cluster", &platformstate.FleetRegistryRecord{GatewayID: id, Runtime: &cluster, VM: map[string]any{}}, false, "", true},
	} {
		if got, err := gatewayRuntime(root, tc.record, tc.observed); got != tc.want || (err != nil) != tc.fail {
			t.Errorf("%s: %q, %v", tc.name, got, err)
		}
	}
	gib := 25
	root.Allocation = &platformstate.IsolatedGatewayAllocation{EphemeralHomeGiB: &gib}
	if got, err := gatewayRuntime(root, nil, false); err != nil || got != "cluster" {
		t.Fatal("ephemeral home requires cluster")
	}
	if _, err := gatewayRuntime(root, &platformstate.FleetRegistryRecord{GatewayID: id, Runtime: &vm}, false); err == nil {
		t.Fatal("ephemeral VM accepted")
	}
}

func TestIsolatedComputerPolicy(t *testing.T) {
	name := "builder-vm"
	profiles := map[string]any{
		name:              map[string]any{"isolation": "isolated", "sizingTier": "s", "computer": map[string]any{"runtime": "gce-vm", "desktop": "x11", "machineType": "e2-standard-4", "provisioningModel": "SPOT", "bootDisk": map[string]any{"type": "pd-balanced", "sizeGb": 40}, "homeSizeGiB": 55}},
		"builder-cluster": map[string]any{"isolation": "isolated", "sizingTier": "s", "computer": map[string]any{"runtime": "cluster"}},
	}
	root := platformstate.GatewayRoot{GatewayID: "isolated", GatewayClass: "isolated"}
	if _, err := gatewayComputer(root, profiles, false); err == nil {
		t.Fatal("ambiguous tier selected")
	}
	root.SizingProfile = &name
	policy, err := gatewayComputer(root, profiles, false)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"zones":["a","b"],"serviceAccountEmail":"fixture","subnetwork":"subnet","imageFamily":"family"}`
	spec, err := vmSpec(raw, map[string]any{"imageFamily": "pinned", "machineType": "old"}, policy)
	if err != nil || spec["imageFamily"] != "pinned" || spec["machineType"] != "e2-standard-4" || number(spec["homeDiskSizeGb"]) != 55 {
		t.Fatal("shape update did not retain applied boot identity")
	}
	policyDefaultBoot := map[string]any{"runtime": "gce-vm", "desktop": "x11", "machineType": "e2-standard-4", "provisioningModel": "SPOT", "bootDisk": map[string]any{"sizeGb": 40}, "homeSizeGiB": 55}
	defaultSpec, err := vmSpec(raw, nil, policyDefaultBoot)
	if err != nil || defaultSpec["bootDiskType"] != "pd-balanced" {
		t.Fatalf("omitted bootDisk.type should default to pd-balanced: spec=%v err=%v", defaultSpec, err)
	}
	delete(policy, "bootDisk")
	if _, err := vmSpec(raw, nil, policy); err == nil {
		t.Fatal("no boot disk accepted")
	}
	slug := "alice"
	root.OwnerUID, root.BuilderSlug = &slug, &slug
	user := &platformstate.PlatformUserRecord{UID: slug, Slug: &slug}
	current := map[string]any{"id": "123", "source": "native"}
	user.Home.HomeStorage = map[string]any{"runtime": "gce-vm", "disk": current}
	if err := checkVMStorage(root, user); err == nil {
		t.Fatal("unverified home accepted")
	}
	user.Home.HomeDisk = current
	if err := checkVMStorage(root, user); err != nil {
		t.Fatal(err)
	}
}
