package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

// Pin the replacement and original VM before disposal. A resumed operation
// may finish after the VM disappears only with its own durable source pin.
func (c *computerChange) replaceBoot(ctx context.Context, vm *compute.VmDescription, disk compute.GuestDisks, check func() error) (map[string]any, error) {
	verifier, ok := c.d.vm.(retainedHomeVerifier)
	if !ok {
		return nil, errors.New("retained disk verification unavailable")
	}
	source := map[string]any{"name": c.name, "zone": c.zone, "instanceId": c.instance, "gatewayId": c.id}
	old := nestedMap(c.home, "bootImage")
	if old["operationId"] != c.op.ID {
		if vm == nil || !imageName.MatchString(disk.BootImageName) {
			return nil, errors.New("original boot identity unavailable")
		}
		project := valueOr(textField(c.spec, "imageProject"), textField(c.home, "projectId"))
		family := textField(c.spec, "imageFamily")
		if !imageName.MatchString(project) || !imageName.MatchString(family) {
			return nil, errors.New("no compatible boot image family is configured")
		}
		candidate, e := c.d.vm.ReadFamilyImage(ctx, project, family)
		if e != nil {
			return nil, e
		}
		if candidate == nil || !candidate.HomeAdmission || candidate.Status != "READY" || candidate.Deprecated || !imageName.MatchString(candidate.Image) || !guestID.MatchString(candidate.ID) {
			return nil, errors.New("target image cannot attach the retained home")
		}
		pin := map[string]any{"id": candidate.ID, "name": candidate.Image, "project": project, "homeAdmission": true, "homeId": c.home["id"], "operationId": c.op.ID, "previous": map[string]any{"id": disk.BootImageID, "name": disk.BootImageName}, "sourceComputer": source}
		return nil, c.guard(ctx, func(tx *platformstate.Store, u *platformstate.PlatformUserRecord, _ *platformstate.FleetRegistryRecord) error {
			if r := u.Fences.PendingNativeSchedulerRetirement; r != nil {
				valid, e := adminapi.ConfirmedSchedulerRetirement(ctx, tx, *u)
				if e != nil {
					return e
				}
				if !valid || r["instanceName"] != c.name || r["zone"] != c.zone || r["sourceGatewayId"] != c.id && u.ActivationLease["targetGatewayId"] != c.id {
					return errComputerChanged
				}
				if r["instanceId"] != c.instance {
					previous := nestedMap(old, "sourceComputer")
					if old["id"] != disk.BootImageID || old["name"] != disk.BootImageName || old["homeId"] != c.home["id"] || old["homeAdmission"] != true || textField(previous, "gatewayId") == "" || previous["name"] != c.name || previous["zone"] != c.zone || previous["instanceId"] != r["instanceId"] && !reflect.DeepEqual(old["nativeSchedulerRetirement"], r) {
						return errors.New("scheduler retirement predecessor is unconfirmed")
					}
					pin["nativeSchedulerRetirement"] = r
				}
			}
			home := maps.Clone(c.home)
			home["bootImage"] = pin
			patch := map[string]any{"homeDisk": home}
			// The new pin replaces the only proof that a backup record of
			// the previously deleted computer is out of date.
			stale, e := adminapi.ReplacedHomeBackup(ctx, tx, u)
			if e != nil {
				return e
			}
			if stale {
				patch["homeCheckpoint"] = platformstate.Clear
			}
			return tx.Users.Patch(ctx, u.UID, map[string]any{"home": patch}, &platformstate.UserFence{Revision: u.Revision})
		})
	}
	previous := nestedMap(old, "previous")
	if !reflect.DeepEqual(old["sourceComputer"], source) || old["homeId"] != c.home["id"] || old["homeAdmission"] != true || !imageName.MatchString(textField(old, "project")) || !imageName.MatchString(textField(old, "name")) || !guestID.MatchString(textField(previous, "id")) || vm != nil && (previous["name"] != disk.BootImageName || previous["id"] != disk.BootImageID) {
		return nil, errComputerChanged
	}
	pinned, e := c.d.vm.ReadImage(ctx, textField(old, "project"), textField(old, "name"))
	if e != nil {
		return nil, e
	}
	if pinned == nil || !pinned.HomeAdmission || pinned.ID != old["id"] || pinned.Image != old["name"] || pinned.Status != "READY" {
		return nil, errors.New("replacement image changed")
	}
	if vm != nil {
		return nil, c.dispose(ctx, disk.BootDiskID, check)
	}
	if e = verifier.VerifyDetachedOwnerHome(ctx, c.home, c.uid); e != nil {
		return nil, e
	}
	out := map[string]any{"instanceName": c.name, "previous": previous, "home": c.home, "image": old, "bootDeleted": true, "resumeRequired": true}
	if c.force {
		out["force"] = true
	}
	// The journal expires this operation. The kept disk outlives it, so the
	// disk carries the proof that its previous computer was deleted.
	pin := maps.Clone(old)
	pin["bootDeletedAt"] = c.d.now().UnixMilli()
	home := maps.Clone(c.home)
	home["bootImage"] = pin
	return out, c.publish(ctx, map[string]any{"homeDisk": home}, out)
}
