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

type rollbackFact struct{ text string }

func (e *rollbackFact) Error() string { return e.text }

var (
	errSourceUnreadable   = &rollbackFact{"original Builder guest could not be read; the rollback retries"}
	errSourceNameHeld     = &rollbackFact{"original Builder guest still exists or another instance holds its name"}
	errSourceHomeUnproven = &rollbackFact{"original Builder guest is gone but its home disk is missing, attached or unverified"}
	errSourceImage        = &rollbackFact{"recorded boot image for the original Builder home is unavailable; choose no other image"}
	errSourceCreate       = &rollbackFact{"original Builder guest could not be recreated on its home disk; the rollback retries"}
)

func (r *rollbackRun) adoptable(vm *compute.VmDescription) bool {
	plan := nestedMap(r.Receipt, "sourceRecreation")
	created, err := time.Parse(time.RFC3339Nano, vm.CreationTimestamp)
	return plan["phase"] == "creating" && err == nil && created.UnixMilli() >= number(plan["requestedAt"]) && vm.ID != r.Op.Input["sourceInstanceId"] &&
		vm.Metadata["gateway-id"] == r.Source.Root.GatewayID && vm.Metadata["octogee-owner-uid"] == r.User.UID
}

func (r *rollbackRun) sourceGone(ctx context.Context) error {
	if r.Phase != "armed" && r.Phase != "target-excluded" || r.Recreated() != nil {
		return errRebuildOwner
	}
	vm := r.Source.Runtime.VM
	found, err := r.d.vm.Get(ctx, textField(vm, "zone"), textField(vm, "instanceName"))
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceUnreadable, err)
	}
	if found != nil && !r.adoptable(found) {
		return errSourceNameHeld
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
	if plan == nil {
		image, err := r.recreationImage(ctx)
		if err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			return r.recordRecreation(ctx, tx, map[string]any{"phase": "creating", "requestedAt": r.d.now().UnixMilli(), "homeDiskId": r.Disks["sourceHomeDiskId"], "image": image})
		})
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
		if err := r.current(ctx); err != nil {
			return err
		}
		return r.sourceGone(ctx)
	}
	vm, disks, err := r.d.createFirstVM(ctx, *r.Source.Root, r.Source.Runtime, opts, bridge, r.User, image, check)
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceCreate, err)
	}
	home := r.User.Home.HomeDisk
	created, e1 := time.Parse(time.RFC3339Nano, vm.CreationTimestamp)
	started, e2 := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
	if e1 != nil || e2 != nil || created.UnixMilli() < number(plan["requestedAt"]) || vm.ID == r.Op.Input["sourceInstanceId"] || disks.Home["id"] != r.Disks["sourceHomeDiskId"] || disks.Home["id"] != home["id"] || disks.Home["source"] != home["source"] || disks.BootImageID != pin["id"] || !guestID.MatchString(disks.BootDiskID) {
		return errRebuildOwner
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
