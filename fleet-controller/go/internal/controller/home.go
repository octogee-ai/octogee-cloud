package controller

import (
	"context"
	"errors"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func (d *deploymentReconciler) verifyHome(ctx context.Context, u platformstate.PlatformUserRecord, computer map[string]any) error {
	capacity := number(computer["homeSizeGiB"])
	unavailable := errors.New("home inventory unavailable or requires migration")
	if d.vm == nil || capacity <= 0 || u.UID == "" || d.releaseEnvironment != "test" && d.releaseEnvironment != "prod" {
		return unavailable
	}
	machines, err := d.vm.List(ctx, "", map[string]string{"octogee-environment": d.releaseEnvironment, "octogee-owner-uid": strings.ToLower(u.UID), "purpose": "octogee-computer"})
	if err != nil {
		return err
	}
	home := u.Home.HomeDisk
	if home == nil && len(machines) == 0 && u.Home.HomeStorage == nil && u.Home.Computer == nil && u.Home.HomeCheckpoint == nil {
		return nil
	}
	if home == nil || !guestID.MatchString(textField(home, "id")) || textField(home, "source") == "" || number(home["sizeGb"]) < 1 {
		return unavailable
	}
	if number(home["sizeGb"]) > capacity {
		if u.Home.Computer != nil {
			return adminapi.ErrRetainedComputerPlanMismatch
		}
		return unavailable
	}
	if stored := u.Home.HomeStorage; stored != nil {
		disk := nestedMap(stored, "disk")
		if stored["runtime"] != "gce-vm" || disk["id"] != home["id"] || disk["source"] != home["source"] {
			return unavailable
		}
	}
	if a := u.Home.HomeArchive; a["phase"] == "archived" || a["phase"] == "restoring" {
		provider, ok := d.vm.(restoreProvider)
		snap := nestedMap(a, "snapshot")
		if a["phase"] == "restoring" && len(machines) == 1 {
			vm := machines[0]
			disk := nestedMap(a, "restoredDisk")
			verifier, ok := d.vm.(diskVerifier)
			if !ok || a["vmInsertRequested"] != true || vm.Name != a["targetInstanceName"] || vm.Zone != a["zone"] || vm.Metadata["octogee-owner-uid"] != u.UID || a["targetInstanceId"] != nil && a["targetInstanceId"] != vm.ID {
				return unavailable
			}
			proof, e := verifier.VerifiedGuestDisks(ctx, vm, u.UID, textField(a, "targetGatewayId"))
			if e != nil {
				return e
			}
			if disk["id"] == nil || disk["id"] != proof.Home["id"] || disk["source"] != proof.Home["source"] {
				return unavailable
			}
		} else if len(machines) != 0 {
			return unavailable
		}
		if !ok || snap["sourceDiskId"] != home["id"] || snap["sourceDisk"] != home["source"] {
			return unavailable
		}
		return provider.VerifyOwnedSnapshot(ctx, u.UID, snap)
	}
	if u.Home.Computer == nil {
		promoted, err := d.promotedHomeVM(ctx, &u, machines)
		if err != nil {
			return err
		}
		if promoted != nil {
			machines = []compute.VmDescription{*promoted}
		}
	}
	switch len(machines) {
	case 0:
		if u.Home.Computer != nil {
			return unavailable
		}
		verifier, ok := d.vm.(retainedHomeVerifier)
		if !ok {
			return unavailable
		}
		return verifier.VerifyDetachedOwnerHome(ctx, home, u.UID)
	case 1:
		vm := machines[0]
		id := vm.Metadata["gateway-id"]
		if id == "" || vm.Metadata["octogee-owner-uid"] != u.UID || vm.Status != "SUSPENDED" && vm.Status != "TERMINATED" {
			return unavailable
		}
		r, err := d.store.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		rt, err := d.store.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		if c := u.Home.Computer; c != nil && rt == nil {
			if err := adminapi.DetachedComputer(ctx, d.store, &u); err != nil {
				return err
			}
			spec, err := vmSpec(d.env["GATEWAY_VM_SPEC_JSON"], nil, computer)
			if err != nil || id != c["gatewayId"] || !recordedComputer(vm, &u, d.releaseEnvironment) {
				return unavailable
			}
			if !detachedFitsPlan(vm, spec, home) {
				return adminapi.ErrRetainedComputerPlanMismatch
			}
			if !compatibleDetached(vm, spec, home) {
				return unavailable
			}
		} else {
			if r == nil || r.DesiredStatus != "paused" || r.RetirementClaim != nil || r.RuntimeRestartFence != nil || r.GatewayClass != "isolated" || checkVMStorage(*r, &u) != nil || !adminapi.CurrentBuilderHome(r, rt, &u) || value(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != vm.ID || rt.VM["status"] != vm.Status {
				return unavailable
			}
			if vmhealth.BootRecoveryBlocked(rt) {
				ok, err := adminapi.FrozenReturn(ctx, d.store, r, rt, &u, d.now().UnixMilli())
				if err != nil {
					return err
				}
				if !ok {
					return unavailable
				}
			}
		}
		verifier, ok := d.vm.(diskVerifier)
		if !ok {
			return unavailable
		}
		proof, err := verifier.VerifiedGuestDisks(ctx, vm, u.UID, id)
		if err != nil {
			return err
		}
		if proof.Home["id"] == home["id"] && proof.Home["source"] == home["source"] && number(proof.Home["sizeGb"]) == number(home["sizeGb"]) {
			return nil
		}
	}
	return unavailable
}

// A durable rebuild retains the previous computer under its ordinary labels.
// Resolve the promoted home through its paused allocation and exact instance,
// never by adopting an arbitrary guest with the candidate label.
func (d *deploymentReconciler) promotedHomeVM(ctx context.Context, u *platformstate.PlatformUserRecord, ordinary []compute.VmDescription) (*compute.VmDescription, error) {
	roots, err := d.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: u.UID})
	if err != nil {
		return nil, err
	}
	var vm *compute.VmDescription
	for i := range roots {
		root := &roots[i]
		if root.DesiredStatus != "paused" {
			continue
		}
		rt, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return nil, err
		}
		if rt == nil || rt.VMHome["durableRebuildCandidate"] == nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
			continue
		}
		if vm != nil || !adminapi.CurrentBuilderHome(root, rt, u) {
			return nil, errors.New("promoted home ownership changed")
		}
		vm, err = operateVM(ctx, d.vm, *root, *rt, "observe", nil)
		if err != nil {
			return nil, err
		}
		if !d.promotedInstance(rt, vm) {
			return nil, errors.New("promoted computer identity changed")
		}
	}
	if vm != nil {
		for _, prior := range ordinary {
			id := prior.Metadata["gateway-id"]
			if prior.Status != "TERMINATED" || prior.Metadata["octogee-owner-uid"] != u.UID || id == "" || prior.ID == vm.ID {
				return nil, errors.New("unexpected computer alongside promoted home")
			}
			rt, err := d.store.FleetRegistry.Get(ctx, id)
			if err != nil {
				return nil, err
			}
			if rt == nil || rt.VM["instanceId"] != prior.ID || rt.VM["zone"] != prior.Zone || rt.VM["instanceName"] != prior.Name {
				return nil, errors.New("previous computer identity changed")
			}
			retired := nestedMap(rt.VMHome, "durableRebuildRetiredHome")
			disk := nestedMap(retired, "home")
			if retired["uid"] != u.UID || retired["instanceId"] != prior.ID || !adminapi.ValidRebuildDisk(disk) || disk["id"] == u.Home.HomeDisk["id"] || disk["source"] == u.Home.HomeDisk["source"] {
				return nil, errors.New("previous computer home is not retired")
			}
		}
	}
	return vm, nil
}

// A promoted guest keeps the labels from candidate creation.
func (d *deploymentReconciler) promotedInstance(rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	if rt.VMHome["durableRebuildCandidate"] == nil {
		return true
	}
	return (d.releaseEnvironment == "test" || d.releaseEnvironment == "prod") && vm != nil && vm.ID == rt.VM["instanceId"] && vm.Name == rt.VM["instanceName"] && vm.Zone == rt.VM["zone"] &&
		vm.ExternalIP == "" && vm.Labels["purpose"] == "octogee-rebuild-candidate" && vm.Labels["octogee-environment"] == d.releaseEnvironment && vm.Labels["octogee-owner-uid"] == strings.ToLower(textField(rt.VMInstance, "ownerUid")) && vm.Labels["octogee-gateway-id"] == rt.GatewayID
}
