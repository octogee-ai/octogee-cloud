package controller

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func detachedDemand(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) error {
	if u.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
		if err := adminapi.DetachedOperatorComputer(ctx, tx, u); err != nil {
			return err
		}
		move, epoch, err := operatorRebindMove(ctx, tx, root, u)
		if err != nil {
			return err
		}
		if !preparedOperatorRebind(u.Home.HomeMigration, move, u.Gateway.GatewayID, epoch) {
			return errComputerChanged
		}
		return nil
	}
	if err := adminapi.DetachedComputer(ctx, tx, u); err != nil {
		return err
	}
	rows, err := tx.Gateways.ListAssignments(ctx, root.GatewayID, 0)
	if err != nil {
		return err
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, u.UID, "", []string{"running", "pending"})
	if err != nil {
		return err
	}
	if len(rows) != 0 || len(ops) != 0 {
		return errComputerChanged
	}
	return nil
}

func parkedLineage(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, now int64) (migration.ParkedRetirement, error) {
	if u.Home.Computer == nil {
		return migration.ParkedRetirement{}, nil
	}
	projected := *u
	if u.Home.HomeArchive != nil {
		next, err := adminapi.DetachedArchive(ctx, tx, u)
		if err != nil {
			return migration.ParkedRetirement{}, err
		}
		projected.Home.HomeArchive = next
	}
	return migration.ReadParkedRetirement(ctx, tx, projected, root.GatewayID, now)
}

func recordedComputer(vm compute.VmDescription, u *platformstate.PlatformUserRecord, env string) bool {
	c := u.Home.Computer
	return (env == "test" || env == "prod") && numericID.MatchString(vm.ID) && vm.ID == c["instanceId"] && vm.Name == c["instanceName"] && vm.Zone == c["zone"] && vm.Zone == u.Home.HomeDisk["zone"] && vm.ExternalIP == "" && vm.Metadata["octogee-owner-uid"] == u.UID && vm.Labels["purpose"] == "octogee-computer" && vm.Labels["octogee-environment"] == env && vm.Labels["octogee-owner-uid"] == strings.ToLower(u.UID)
}

// Rebinding keeps the original VM and disk. Until a separate resize
// operation has converged, never promise a shape this VM cannot supply.
func compatibleDetached(vm compute.VmDescription, spec, home map[string]any) bool {
	zones, _ := spec["zones"].([]any)
	return slices.Contains(zones, any(vm.Zone)) && vm.HasIdentity(textField(spec, "serviceAccountEmail")) && detachedFitsPlan(vm, spec, home)
}

// The properties a plan chooses: home size, machine, provisioning and desktop.
func detachedFitsPlan(vm compute.VmDescription, spec, home map[string]any) bool {
	size := number(spec["homeDiskSizeGb"])
	desktop := vm.Metadata["octogee-computer-desktop"]
	return size >= 10 && number(home["sizeGb"]) == size && vm.MachineType == spec["machineType"] &&
		string(vm.ProvisioningModel) == spec["provisioningModel"] && (desktop == "" || desktop == spec["desktop"])
}

type computerBinder interface {
	diskVerifier
	RebindParked(context.Context, compute.VmDescription, map[string]string, func() error) error
}

// Reuse only the previously parked physical machine. A retry may observe
// either the old binding, a completed label update, or the new binding.
func (d *deploymentReconciler) rebindComputer(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, opts helm.UpsertInstanceOpts, bridge string, u *platformstate.PlatformUserRecord, lineage migration.ParkedRetirement, check func() error) (*compute.VmDescription, compute.GuestDisks, error) {
	empty := compute.GuestDisks{}
	fail := errors.New("detached guest identity or allocation changed")
	binder, ok := d.vm.(computerBinder)
	spec, c, home := rt.VMSpec, u.Home.Computer, u.Home.HomeDisk
	target, old := root.GatewayID, textField(c, "gatewayId")
	zone, name := textField(c, "zone"), textField(c, "instanceName")
	if !ok || old == target || !imageName.MatchString(name) || net.ParseIP(bridge) == nil || textField(spec, "desktop") == "" {
		return nil, empty, fail
	}
	labels := map[string]string{"purpose": "octogee-computer", "octogee-owner-uid": strings.ToLower(u.UID), "octogee-environment": d.releaseEnvironment}
	found, err := d.vm.List(ctx, "", labels)
	if err != nil {
		return nil, empty, err
	}
	if len(found) != 1 || !recordedComputer(found[0], u, d.releaseEnvironment) {
		return nil, empty, fail
	}
	metadata := map[string]string{"gateway-id": target, "gateway-image": opts.ImageRepository + ":" + opts.ImageTag, "octogee-api-url": "http://" + bridge + ":3001", "octogee-owner-uid": u.UID, "octogee-environment": d.releaseEnvironment, "octogee-computer-desktop": textField(spec, "desktop")}
	var boot string
	for range 4 {
		vm, err := d.vm.Get(ctx, zone, name)
		if err != nil {
			return nil, empty, err
		}
		if vm == nil || !recordedComputer(*vm, u, d.releaseEnvironment) || !compatibleDetached(*vm, spec, home) {
			return nil, empty, fail
		}
		id, label := vm.Metadata["gateway-id"], vm.Labels["octogee-gateway-id"]
		if id != old && id != target || label != strings.ToLower(target) && label != strings.ToLower(old) || id == target && label != strings.ToLower(target) {
			return nil, empty, fail
		}
		disks, err := binder.VerifiedGuestDisks(ctx, *vm, u.UID, id)
		if err != nil {
			return nil, empty, err
		}
		if !numericID.MatchString(disks.BootDiskID) || boot != "" && disks.BootDiskID != boot || disks.Home["id"] != home["id"] || disks.Home["source"] != home["source"] || number(disks.Home["sizeGb"]) != number(home["sizeGb"]) {
			return nil, empty, fail
		}
		// The preparation predates this call, including any previous leader's
		// partial rebind. A replacement boot disk cannot start a new lineage.
		if u.OpenClaw.ManagedBy == "operator" && nestedMap(u.Home.HomeMigration, "preparedFor")["bootDiskId"] != disks.BootDiskID {
			return nil, empty, fail
		}
		boot = disks.BootDiskID
		if pin := nestedMap(home, "bootImage"); pin != nil && (pin["id"] != disks.BootImageID || pin["name"] != disks.BootImageName || pin["homeId"] != home["id"] || pin["homeAdmission"] != true) {
			return nil, empty, fail
		}
		if err := lineage.Verify(ctx, d.vm, *vm, disks); err != nil {
			return nil, empty, err
		}
		if err := check(); err != nil {
			return nil, empty, err
		}
		if id == old {
			switch vm.Status {
			case "SUSPENDED":
				err = d.vm.Stop(ctx, zone, name)
			case "TERMINATED":
				err = binder.RebindParked(ctx, *vm, metadata, check)
			default:
				return nil, empty, fail
			}
		} else {
			for k, v := range metadata {
				if vm.Metadata[k] != v {
					return nil, empty, fail
				}
			}
			switch vm.Status {
			case "TERMINATED":
				err = d.vm.Start(ctx, zone, name)
			case "RUNNING":
				if net.ParseIP(vm.InternalIP) == nil {
					return nil, empty, fail
				}
				return vm, disks, nil
			default:
				return nil, empty, fail
			}
		}
		if err != nil {
			return nil, empty, err
		}
	}
	return nil, empty, fail
}
