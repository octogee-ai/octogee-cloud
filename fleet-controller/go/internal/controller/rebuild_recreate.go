package controller

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type readableFact struct{ text string }

func (e *readableFact) Error() string { return e.text }

var (
	errSourceUnreadable   = &readableFact{"original Builder guest could not be read; the rollback retries"}
	errSourceNameHeld     = &readableFact{"original Builder guest still exists or another instance holds its name"}
	errSourceHomeUnproven = &readableFact{"original Builder guest is gone but its home disk is missing, attached or unverified"}
	errSourceImage        = &readableFact{"recorded boot image for the original Builder home is unavailable; choose no other image"}
	errSourceCreate       = &readableFact{"original Builder guest could not be recreated on its home disk; the rollback retries"}
	errSourceUnrecorded   = &readableFact{"a guest on the original Builder home does not match this rollback's recreation; an operator must review it"}
	errRecreatedGuestLost = &readableFact{"recreated Builder guest was deleted before the rollback completed; its home disk is kept detached and this rollback creates no second guest; an operator must decide"}
)

// The original name must stay vacant unless the verified replacement
// itself occupies it. A legacy guest may have had a different name.
func (r *rollbackRun) checkSourceName(ctx context.Context, replacement *compute.VmDescription) error {
	vm := r.Source.Runtime.VM
	zone, name := textField(vm, "zone"), textField(vm, "instanceName")
	found, err := r.d.vm.Get(ctx, zone, name)
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceUnreadable, err)
	}
	if replacement != nil && replacement.Name == name && replacement.Zone == zone {
		if found == nil || found.Name != name || found.Zone != zone || found.ID != replacement.ID ||
			found.Metadata["gateway-id"] != r.Source.Root.GatewayID || found.Metadata["octogee-owner-uid"] != r.User.UID {
			return errSourceNameHeld
		}
	} else if found != nil {
		return errSourceNameHeld
	}
	return nil
}

func (r *rollbackRun) sourceGone(ctx context.Context) error {
	if r.Phase != "armed" && r.Phase != "target-excluded" || r.Recreated() != nil {
		return errRebuildOwner
	}
	if err := r.checkSourceName(ctx, nil); err != nil {
		return err
	}
	verifier, ok := r.d.vm.(retainedHomeVerifier)
	if !ok {
		return errSourceHomeUnproven
	}
	if err := verifier.VerifyDetachedOwnerHome(ctx, r.User.Home.HomeDisk, r.User.UID); err != nil {
		return fmt.Errorf("%w: %w", errSourceHomeUnproven, err)
	}
	return nil
}

func (r *rollbackRun) recreatedLost(ctx context.Context) error {
	c := r.Recreated()
	if c == nil {
		return nil
	}
	found, err := r.d.vm.Get(ctx, textField(c, "zone"), textField(c, "instanceName"))
	if err != nil || found != nil {
		return nil
	}
	verifier, ok := r.d.vm.(retainedHomeVerifier)
	if !ok {
		return errSourceHomeUnproven
	}
	if err := verifier.VerifyDetachedOwnerHome(ctx, r.User.Home.HomeDisk, r.User.UID); err != nil {
		return fmt.Errorf("%w: %w", errSourceHomeUnproven, err)
	}
	return errRecreatedGuestLost
}

func (r *rollbackRun) recreationImage(ctx context.Context) (map[string]any, error) {
	home := r.User.Home.HomeDisk
	pin := nestedMap(home, "bootImage")
	project, name := textField(pin, "project"), textField(pin, "name")
	var image *compute.BootImageConfig
	var err error
	if pin != nil {
		if pin["homeId"] != home["id"] || pin["homeAdmission"] != true {
			return nil, errSourceImage
		}
		image, err = r.d.vm.ReadImage(ctx, project, name)
	} else {
		spec := r.Source.Runtime.VMSpec
		project = valueOr(textField(spec, "imageProject"), r.d.env["GATEWAY_COMPUTE_PROJECT_ID"])
		image, err = r.d.vm.ReadFamilyImage(ctx, project, textField(spec, "imageFamily"))
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSourceImage, err)
	}
	if image == nil || image.Status != "READY" || image.Deprecated || !image.HomeAdmission || !imageName.MatchString(project) || !imageName.MatchString(image.Image) || !numericID.MatchString(image.ID) || pin != nil && (image.ID != pin["id"] || image.Image != name) {
		return nil, errSourceImage
	}
	return map[string]any{"project": project, "name": image.Image, "id": image.ID}, nil
}

func (r *rollbackRun) recordRecreation(ctx context.Context, tx *platformstate.Store, plan map[string]any) error {
	receipt := maps.Clone(r.Receipt)
	receipt["sourceRecreation"] = plan
	recovery := maps.Clone(r.Op.SourceRuntimeRecovery)
	recovery["parkedRollback"] = receipt
	return tx.Journal.PatchOperation(ctx, r.Op.ID, map[string]any{"sourceRuntimeRecovery": recovery, "lastProgressAt": r.d.now().UnixMilli()}, opFence(*r.Op))
}

func (r *rollbackRun) recreate(ctx context.Context) error {
	plan := nestedMap(r.Receipt, "sourceRecreation")
	if r.Receipt["sourceRecreation"] == nil {
		image, err := r.recreationImage(ctx)
		if err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			return r.recordRecreation(ctx, tx, map[string]any{"phase": "creating", "requestedAt": r.d.now().UnixMilli(), "homeDiskId": r.Disks["sourceHomeDiskId"], "image": image})
		})
	}
	requested := number(plan["requestedAt"])
	if r.Phase != "target-excluded" || plan["phase"] != "creating" || requested <= 0 ||
		requested < number(nestedMap(r.Receipt, "targetExclusion")["observedAt"]) || plan["homeDiskId"] != r.User.Home.HomeDisk["id"] {
		return errRebuildOwner
	}
	pin := nestedMap(plan, "image")
	image, err := r.d.vm.ReadImage(ctx, textField(pin, "project"), textField(pin, "name"))
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceImage, err)
	}
	if image == nil || image.Status != "READY" || !image.HomeAdmission || image.ID != pin["id"] || image.Image != pin["name"] {
		return errSourceImage
	}
	image.Project = textField(pin, "project")
	opts, _, err := r.d.releaseOptions(ctx, *r.Source.Root, r.Source.Release)
	if err != nil {
		return err
	}
	bridge, err := r.d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	check := func() error {
		if err := r.stopped(ctx); err != nil {
			return err
		}
		return r.sourceGone(ctx)
	}
	source := *r.Source.Runtime
	if nestedMap(source.VMHome, "durableRebuildCandidate")["phase"] == "promoted" {
		source.VMHome = maps.Clone(source.VMHome)
		delete(source.VMHome, "durableRebuildCandidate")
	}
	vm, disks, err := r.d.createFirstVM(ctx, *r.Source.Root, &source, opts, bridge, r.User, image, check)
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceCreate, err)
	}
	created, e1 := time.Parse(time.RFC3339Nano, vm.CreationTimestamp)
	started, e2 := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
	if e1 != nil || e2 != nil || created.UnixMilli() < requested || started.Before(created) ||
		vm.ID == r.Op.Input["sourceInstanceId"] || vm.ID == r.Op.Input["targetInstanceId"] || !guestID.MatchString(disks.BootDiskID) {
		return errSourceUnrecorded
	}
	for _, key := range []string{"sourceBootDiskId", "sourceHomeDiskId", "targetBootDiskId", "targetHomeDiskId"} {
		if disks.BootDiskID == r.Disks[key] {
			return errSourceUnrecorded
		}
	}
	if err := r.checkSourceName(ctx, vm); err != nil {
		return err
	}
	if err := r.stopped(ctx); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if !reflect.DeepEqual(nestedMap(r.Receipt, "sourceRecreation"), plan) {
			return errRebuildOwner
		}
		now := r.d.now().UnixMilli()
		rt := r.Source.Runtime
		state := maps.Clone(rt.VM)
		state["instanceName"], state["zone"], state["instanceId"], state["internalIp"], state["status"] = vm.Name, vm.Zone, vm.ID, vm.InternalIP, vm.Status
		state["startedAt"], state["provisioningModel"], state["stopReason"], state["updatedAt"] = started.UnixMilli(), string(vm.ProvisioningModel), nil, now
		instance := maps.Clone(rt.VMInstance)
		instance["replicas"] = 1
		if err := tx.FleetRegistry.Patch(ctx, rt.GatewayID, map[string]any{"vm": state, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
			return err
		}
		done := maps.Clone(plan)
		done["phase"], done["instanceId"], done["instanceName"], done["zone"], done["bootDiskId"], done["createdAt"] = "created", vm.ID, vm.Name, vm.Zone, disks.BootDiskID, now
		return r.recordRecreation(ctx, tx, done)
	})
}
