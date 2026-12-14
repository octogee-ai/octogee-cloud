package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type restoreProvider interface {
	VerifyOwnedSnapshot(context.Context, string, map[string]any) error
	RestoreOwnedSnapshot(context.Context, string, map[string]any, string, string, int64, func() error) (map[string]any, error)
}

func storedRestoreTarget(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord) bool {
	a, l := u.Home.HomeArchive, u.ActivationLease
	if root.Allocation == nil || a == nil || a["phase"] != "archived" && a["phase"] != "restoring" || l["status"] != "provisioning" || l["targetGatewayId"] != root.GatewayID || l["leaseId"] != root.Allocation.LeaseID || number(l["generation"]) != int64(root.Allocation.Generation) || a["desktop"] != rt.VMSpec["desktop"] || !reflect.DeepEqual(a["nativeSchedulerRetirement"], anyOrNil(u.Fences.PendingNativeSchedulerRetirement)) {
		return false
	}
	snap := nestedMap(a, "snapshot")
	if snap["sourceDiskId"] != u.Home.HomeDisk["id"] || snap["sourceDisk"] != u.Home.HomeDisk["source"] || asText(snap["id"]) == "" {
		return false
	}
	return a["phase"] == "archived" || a["targetGatewayId"] == root.GatewayID && a["leaseId"] == root.Allocation.LeaseID && number(a["generation"]) == int64(root.Allocation.Generation)
}
func asText(v any) string { s, _ := v.(string); return s }

// A previous live release is reusable only after the exact completed owner
// operation detached that guest. Ordinary missing VM records are not proof.
func verifiedDisposal(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) error {
	pin := nestedMap(u.Home.HomeDisk, "bootImage")
	source := nestedMap(pin, "sourceComputer")
	id, gw, action := textField(pin, "operationId"), textField(source, "gatewayId"), "replace"
	if a := u.Home.HomeArchive; a != nil {
		id, gw, action = textField(a, "operationId"), textField(a, "gatewayId"), "archive"
	}
	if id == "" || gw != root.GatewayID {
		return errComputerChanged
	}
	op, e := tx.Journal.GetOperation(ctx, id)
	if e != nil {
		return e
	}
	if op == nil || op.Status != "succeeded" || op.Kind != "gateway-vm" || op.Input["uid"] != u.UID || value(op.GatewayID) != gw || op.Input["action"] != action {
		return errComputerChanged
	}
	if action == "archive" && op.Output["zeroProvisionedDisks"] != true || action == "replace" && (op.Output["bootDeleted"] != true || pin["homeId"] != u.Home.HomeDisk["id"]) {
		return errComputerChanged
	}
	return nil
}

// Keep the source disk anchor until the new VM proves the restored attachment.
// Disk and VM insertion intents survive a leader loss independently.
func (d *deploymentReconciler) prepareArchivedHome(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord, opts helm.UpsertInstanceOpts) (*compute.BootImageConfig, error) {
	provider, ok := d.vm.(restoreProvider)
	if !ok || !storedRestoreTarget(root, rt, u) {
		return nil, errComputerChanged
	}
	a := maps.Clone(u.Home.HomeArchive)
	snap := nestedMap(a, "snapshot")
	uid, id := u.UID, root.GatewayID
	if e := provider.VerifyOwnedSnapshot(ctx, uid, snap); e != nil {
		return nil, e
	}
	image, e := d.firstImage(ctx, rt.VMSpec, opts, false)
	if e != nil {
		return nil, e
	}
	if image == nil || !image.HomeAdmission || image.Deprecated {
		return nil, errors.New("image cannot admit snapshot-backed storage")
	}
	name := computerName(d.releaseEnvironment, uid)
	zone := textField(u.Home.HomeDisk, "zone")
	sourceZone := zone
	zones, _ := rt.VMSpec["zones"].([]any)
	allowed := false
	for _, candidate := range zones {
		if candidate == sourceZone {
			zone, allowed = sourceZone, true
			break
		}
		if !allowed && len(sourceZone) > 2 && strings.HasPrefix(asText(candidate), sourceZone[:len(sourceZone)-1]) {
			zone, allowed = asText(candidate), true
		}
	}
	if !allowed || len(zone) < 3 {
		return nil, errors.New("snapshot source region unavailable")
	}
	diskName := "home-restore-" + helm.CanonicalFingerprint([]string{uid, textField(snap, "id"), valueOr(textField(a, "previousLeaseId"), root.Allocation.LeaseID)})[:32]
	if a["phase"] == "archived" {
		a["phase"], a["targetGatewayId"], a["leaseId"], a["generation"] = "restoring", id, root.Allocation.LeaseID, root.Allocation.Generation
		a["diskName"], a["zone"], a["targetInstanceName"] = diskName, zone, name
	} else if a["diskName"] != diskName || a["zone"] != zone || a["targetInstanceName"] != name {
		return nil, errComputerChanged
	}
	guard := func(save bool) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "parked-home.restore-demand", ReadOnly: !save}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			selected, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || selected == nil || !reflect.DeepEqual(selected.VMSpec, rt.VMSpec) {
				return errComputerChanged
			}
			owner, err := freshTarget(ctx, tx, *current, selected, d.now().UnixMilli())
			if err != nil {
				return err
			}
			if owner.Revision != u.Revision || !storedRestoreTarget(root, rt, owner) {
				return errComputerChanged
			}
			if !save {
				return nil
			}
			return tx.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeArchive": a}}, &platformstate.UserFence{Revision: owner.Revision})
		})
	}
	save := func() error {
		if e := guard(true); e != nil {
			return e
		}
		refreshed, e := d.store.Users.Get(ctx, uid)
		if e != nil {
			return e
		}
		if refreshed == nil || helm.CanonicalFingerprint(refreshed.Home.HomeArchive) != helm.CanonicalFingerprint(a) {
			return errComputerChanged
		}
		*u = *refreshed
		return nil
	}
	disk := nestedMap(a, "restoredDisk")
	if disk == nil {
		existing, e := d.vm.Get(ctx, zone, name)
		if e != nil {
			return nil, e
		}
		if existing != nil {
			return nil, errors.New("unrecognized VM exists before disk restoration")
		}
		if a["diskInsertRequested"] != true {
			a["diskInsertRequested"] = true
			if e = save(); e != nil {
				return nil, e
			}
		}
		disk, e = provider.RestoreOwnedSnapshot(ctx, uid, snap, zone, diskName, number(rt.VMSpec["homeDiskSizeGb"]), func() error { return guard(false) })
		if e != nil {
			return nil, e
		}
		if disk == nil {
			return nil, errors.New("home snapshot restore still pending")
		}
		a["restoredDisk"] = disk
		if e = save(); e != nil {
			return nil, e
		}
	}
	if disk["zone"] != zone || disk["name"] != diskName || disk["projectId"] != snap["projectId"] || disk["source"] != "projects/"+textField(snap, "projectId")+"/zones/"+zone+"/disks/"+diskName || disk["id"] == snap["sourceDiskId"] || !guestID.MatchString(textField(disk, "id")) {
		return nil, errComputerChanged
	}
	if prior := textField(a, "targetInstanceId"); prior != "" {
		vm, e := d.vm.Get(ctx, zone, name)
		if e != nil {
			return nil, e
		}
		if vm == nil || vm.ID != prior {
			return nil, errComputerChanged
		}
	}
	if a["vmInsertRequested"] != true {
		a["vmInsertRequested"] = true
		if e = save(); e != nil {
			return nil, e
		}
	}
	if e = guard(false); e != nil {
		return nil, e
	}
	u.Home.HomeDisk = disk
	return image, nil
}
func restoredArchive(a map[string]any, vm *compute.VmDescription, disk map[string]any) (map[string]any, error) {
	saved := nestedMap(a, "restoredDisk")
	if a["phase"] != "restoring" || a["vmInsertRequested"] != true || vm.Name != a["targetInstanceName"] || vm.Zone != a["zone"] || saved["id"] != disk["id"] || saved["source"] != disk["source"] || a["targetInstanceId"] != nil && a["targetInstanceId"] != vm.ID {
		return nil, errComputerChanged
	}
	out := map[string]any{"phase": "restored", "restoredInstanceId": vm.ID, "restoredDisk": disk}
	for _, k := range []string{"operationId", "gatewayId", "instanceId", "source", "nativeSchedulerRetirement", "snapshot", "bootDisk", "targetGatewayId", "leaseId", "generation"} {
		if v, ok := a[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}
