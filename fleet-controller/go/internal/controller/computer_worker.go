package controller

import (
	"context"
	"errors"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type archiveProvider interface {
	retiredHomeEraser
	ArchiveStoppedHome(context.Context, string, compute.VmDescription, map[string]any, string, func() error) (map[string]any, error)
	VerifyOwnedSnapshot(context.Context, string, map[string]any) error
	ArchiveDisksAbsent(context.Context, string, []string) (bool, error)
}

type computerChange struct {
	d                                  *deploymentReconciler
	op                                 platformstate.OperationRecord
	id, uid, name, zone, instance      string
	archive, force, bound, parked      bool
	spec, home, record, recovery, plan map[string]any
}

var errComputerChanged = errors.New("computer ownership, recovery claim or disk identity changed")

func (d *deploymentReconciler) changeComputer(ctx context.Context, op platformstate.OperationRecord) operationResult {
	c := computerChange{d: d, op: op, id: value(op.GatewayID), uid: value(op.InputUID), archive: op.Input["action"] == "archive", force: op.Input["force"] == true, bound: op.Input["gatewayId"] != nil}
	origin := value(op.Origin)
	if d.vm == nil || c.id == "" || c.uid == "" || op.Input["uid"] != c.uid || origin != "operator" && !(c.archive && origin == "automatic" && value(op.CreatedBy) == "glm-controller-return-home-archive") ||
		c.bound && (c.archive || op.Input["gatewayId"] != c.id || op.Input["ownerUid"] != nil || op.Input["force"] != nil) ||
		!c.bound && op.Input["ownerUid"] != c.uid || c.archive && op.Input["force"] != nil || !c.archive && op.Input["action"] != "replace" {
		return failed("expected a journaled, owner-bound computer request")
	}
	if err := c.guard(ctx, nil); err != nil {
		return failed(err.Error())
	}
	out, err := c.advance(ctx)
	if err != nil {
		return failed(err.Error())
	}
	return operationResult{done: out != nil, output: out}
}

type computerWrite func(*platformstate.Store, *platformstate.PlatformUserRecord, *platformstate.FleetRegistryRecord) error

func (c *computerChange) guard(ctx context.Context, write computerWrite) error {
	return c.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.computer-authority", ReadOnly: write == nil}, func(tx *platformstate.Store) error {
		op, e := tx.Journal.GetOperation(ctx, c.op.ID)
		if e != nil {
			return e
		}
		if op == nil || op.Revision != c.op.Revision || op.Kind != "gateway-vm" || op.Status != "running" || op.CancellationRequestedAt != nil {
			return errComputerChanged
		}
		root, e := tx.Gateways.GetRoot(ctx, c.id)
		if e != nil {
			return e
		}
		if root == nil && !c.force || root != nil && (root.GatewayClass != "isolated" || value(root.OwnerUID) != c.uid || root.DesiredStatus != "paused" && root.DesiredStatus != "retired" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil && !c.force) {
			return errComputerChanged
		}
		rt, e := tx.FleetRegistry.Get(ctx, c.id)
		if e != nil {
			return e
		}
		u, e := tx.Users.Get(ctx, c.uid)
		if e != nil {
			return e
		}
		if u == nil || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" || len(u.Home.HomeErasure) > 0 || u.Fences.Migration != nil || u.Fences.RuntimeResetPending() || u.Fences.RestoreFence != nil {
			return errComputerChanged
		}
		if !adminapi.ValidRebuildDisk(u.Home.HomeDisk) || u.Home.HomeDisk["projectId"] != c.d.env["GATEWAY_COMPUTE_PROJECT_ID"] {
			return errComputerChanged
		}
		record := u.Home.Computer
		// A forced request without a detached record names a computer that
		// is still bound to its stopped gateway while Shared serves the owner.
		c.parked = c.force && record == nil
		if root != nil && root.RetirementClaim != nil && !c.parked {
			if e := adminapi.DetachedComputer(ctx, tx, u); e != nil {
				return e
			}
		}
		spec, recovery := nestedMap(record, "vmSpec"), nestedMap(record, "bootRecovery")
		if rt != nil && (value(rt.Runtime) != "gce-vm" || rt.VMInstance["ownerUid"] != nil && rt.VMInstance["ownerUid"] != c.uid) {
			return errComputerChanged
		}
		if c.bound || c.archive && rt != nil || c.parked {
			if rt == nil || rt.VM == nil {
				return errComputerChanged
			}
			record, spec, recovery = rt.VM, rt.VMSpec, rt.VMBootRecovery
		} else if record["gatewayId"] != c.id || rt != nil && rt.VM != nil {
			return errComputerChanged
		}
		if c.parked {
			empty, e := tx.Gateways.IsEmpty(ctx, c.id)
			if e != nil {
				return e
			}
			if root == nil || !empty {
				return errComputerChanged
			}
		}
		if c.bound && (u.Gateway == nil || u.Gateway.GatewayID != c.id || root == nil || root.DesiredStatus != "paused" || root.BuilderSlug == nil || *root.BuilderSlug != value(u.Slug)) {
			return errComputerChanged
		}
		if c.instance == "" {
			c.name, c.zone, c.instance = textField(record, "instanceName"), textField(record, "zone"), textField(record, "instanceId")
			if !imageName.MatchString(c.name) || !imageName.MatchString(c.zone) || !guestID.MatchString(c.instance) || u.Home.HomeDisk["zone"] != c.zone {
				return errComputerChanged
			}
			c.spec, c.home, c.record, c.recovery, c.plan = spec, u.Home.HomeDisk, record, recovery, u.Home.HomeArchive
		} else if record["instanceId"] != c.instance || record["instanceName"] != c.name || record["zone"] != c.zone || !reflect.DeepEqual(c.spec, spec) || !reflect.DeepEqual(c.home, u.Home.HomeDisk) || !reflect.DeepEqual(c.plan, u.Home.HomeArchive) || !reflect.DeepEqual(c.recovery, recovery) {
			return errComputerChanged
		}
		holder, e := tx.FleetRegistry.FindByVMInstanceID(ctx, c.instance)
		if e != nil {
			return e
		}
		if holder != nil && holder.GatewayID != c.id {
			return errComputerChanged
		}
		f := u.Fences.ComputerRecovery
		if c.archive || c.force {
			if c.op.Input["expectedGatewayId"] != c.id || c.op.Input["expectedInstanceId"] != c.instance || f["operationId"] != c.op.ID || f["instanceId"] != c.instance || f["gatewayId"] != c.id || u.Gateway == nil || f["sharedGatewayId"] != u.Gateway.GatewayID || f["assignmentEpoch"] == nil {
				return errComputerChanged
			}
			waiting := c.parked && u.ActivationLease["status"] == "requested" && u.ActivationLease["targetGatewayId"] == nil
			if l := u.ActivationLease; l != nil && l["status"] != "parked" && l["status"] != "failed" && !waiting {
				return errComputerChanged
			}
			s, e := tx.Gateways.GetRoot(ctx, u.Gateway.GatewayID)
			if e != nil {
				return e
			}
			a, e := tx.Gateways.GetAssignment(ctx, u.Gateway.GatewayID, u.UID)
			if e != nil {
				return e
			}
			if s == nil || s.GatewayClass != "shared" || a == nil || a.State != "serving" || int64(a.Epoch) != number(f["assignmentEpoch"]) {
				return errComputerChanged
			}
			if c.archive {
				source := nestedMap(c.plan, "source")
				if source["instanceName"] != c.name || source["zone"] != c.zone || source["homeDiskId"] != c.home["id"] || spec["desktop"] != c.plan["desktop"] || !reflect.DeepEqual(c.plan["nativeSchedulerRetirement"], anyOrNil(u.Fences.PendingNativeSchedulerRetirement)) {
					return errComputerChanged
				}
				if e = adminapi.RecheckArchiveGrant(ctx, tx, c.d.releaseEnvironment, c.d.env["GATEWAY_TEST_HOME_ARCHIVE_GRANT"], u, root, a, op.ID); e != nil {
					return e
				}
			}
		} else if f != nil || u.Gateway != nil && u.Gateway.GatewayID != c.id || u.Home.ProjectStorageNativeBoot != nil && *u.Home.ProjectStorageNativeBoot {
			return errComputerChanged
		}
		if !c.bound && !c.parked && !c.archive {
			if !c.force && nestedMap(record, "checkpoint")["outcome"] != "fresh" {
				return errComputerChanged
			}
			// A detached replacement must still own the checkpoint at
			// publication, even if the VM has already been deleted.
			if cp := u.Home.HomeCheckpoint; cp != nil && !adminapi.ValidHomeCheckpoint(cp, c.instance) {
				return errComputerChanged
			}
		}
		if !c.archive && u.Home.HomeArchive != nil {
			return errComputerChanged
		}
		if write != nil {
			return write(tx, u, rt)
		}
		return nil
	})
}
func anyOrNil(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}

func (c *computerChange) observe(ctx context.Context) (*compute.VmDescription, compute.GuestDisks, error) {
	var empty compute.GuestDisks
	vm, e := c.d.vm.Get(ctx, c.zone, c.name)
	if e != nil || vm == nil {
		return vm, empty, e
	}
	// A promoted computer keeps its candidate label. A candidate still being
	// prepared has another home disk, which the disk check below refuses.
	env := c.d.releaseEnvironment
	if env != "test" && env != "prod" || vm.Name != c.name || vm.Zone != c.zone || vm.ID != c.instance || vm.Metadata["gateway-id"] != c.id || vm.Metadata["octogee-owner-uid"] != c.uid || vm.Labels["octogee-owner-uid"] != strings.ToLower(c.uid) || vm.Labels["octogee-environment"] != env || vm.Labels["purpose"] != "octogee-computer" && !(c.force && vm.Labels["purpose"] == "octogee-rebuild-candidate") {
		return nil, empty, errComputerChanged
	}
	// An update that never finished can leave a parked computer powered on.
	if !slices.Contains([]string{"STOPPED", "TERMINATED", "SUSPENDED", "STOPPING"}, vm.Status) && !(c.parked && slices.Contains([]string{"RUNNING", "SUSPENDING", "PROVISIONING", "STAGING"}, vm.Status)) {
		return nil, empty, errComputerChanged
	}
	if !c.archive && !c.force {
		r := c.recovery
		observed := number(r["observedAt"])
		count := number(r["retainedPoints"])
		updated := max(number(c.record["updatedAt"]), number(c.record["parkedAt"]))
		started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
		if r["ready"] != true || r["instanceId"] != c.instance || number(r["freeBytes"]) < 2<<30 || r["retainedPoints"] == nil || count < 0 || count > 1 || (count == 0) != (r["currentPointId"] == nil) || observed <= 0 || updated <= 0 || observed < updated-600000 || vm.LastStartTimestamp != "" && (err != nil || observed < started.UnixMilli()) {
			return nil, empty, errors.New("missing or stale native recovery receipt, retaining original boot and home")
		}
	}
	proof, ok := c.d.vm.(diskVerifier)
	if !ok {
		return nil, empty, errComputerChanged
	}
	disk, e := proof.VerifiedGuestDisks(ctx, *vm, c.uid, c.id)
	if e != nil {
		return nil, empty, e
	}
	if disk.Home["source"] != c.home["source"] || disk.Home["id"] != c.home["id"] || number(disk.Home["sizeGb"]) != number(c.home["sizeGb"]) || disk.Home["diskType"] != c.home["diskType"] || !guestID.MatchString(disk.BootDiskID) || !guestID.MatchString(disk.BootImageID) {
		return nil, empty, errComputerChanged
	}
	return vm, disk, nil
}
func (c *computerChange) advance(ctx context.Context) (map[string]any, error) {
	vm, disk, e := c.observe(ctx)
	if e != nil {
		return nil, e
	}
	check := func() error { return c.guard(ctx, nil) }
	if vm != nil {
		if slices.Contains([]string{"STOPPING", "SUSPENDING", "PROVISIONING", "STAGING"}, vm.Status) {
			return nil, nil
		}
		if vm.Status == "SUSPENDED" || vm.Status == "RUNNING" {
			if e = check(); e != nil {
				return nil, e
			}
			return nil, c.d.vm.Stop(ctx, c.zone, c.name)
		}
	}
	if c.archive {
		return c.archiveHome(ctx, vm, disk, check)
	}
	return c.replaceBoot(ctx, vm, disk, check)
}
func (c *computerChange) dispose(ctx context.Context, bootID string, check func() error) error {
	vm, disk, e := c.observe(ctx)
	if e != nil {
		return e
	}
	if vm == nil || vm.Status != "TERMINATED" && vm.Status != "STOPPED" || disk.BootDiskID != bootID || len(vm.Disks) != 2 {
		return errComputerChanged
	}
	for _, d := range vm.Disks {
		if d.AutoDelete != d.Boot {
			return errComputerChanged
		}
	}
	if e = check(); e != nil {
		return e
	}
	return c.d.vm.Delete(ctx, c.zone, c.name)
}

// Record terminal success and release custody together. A leader can safely
// resume at any prior step without losing the source identity.
func (c *computerChange) publish(ctx context.Context, home, output map[string]any) error {
	return c.guard(ctx, func(tx *platformstate.Store, u *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord) error {
		now := c.d.now().UnixMilli()
		// A new computer starts from the kept disk, never from a backup
		// that names the computer this request deleted.
		if saved := u.Home.HomeCheckpoint; !c.archive && saved["instanceId"] == c.instance {
			home["homeCheckpoint"] = platformstate.Clear
			output["homeCheckpoint"] = saved
		}
		if c.parked {
			retire, e := c.retireRebuilt(ctx, tx, now)
			if e != nil {
				return e
			}
			output["retireOperationId"] = retire
		}
		if rt != nil {
			patch := map[string]any{"vm": platformstate.Clear, "vmInstance": platformstate.Clear, "vmHome": platformstate.Clear, "vmBootRecovery": platformstate.Clear, "vmStopOnPark": platformstate.Clear, "vmImages": platformstate.Clear}
			if e := tx.FleetRegistry.Patch(ctx, c.id, patch, &platformstate.FleetRegistryFence{Revision: rt.Revision}); e != nil {
				return e
			}
		}
		if u.Home.Computer["instanceId"] == c.instance && u.Home.Computer["gatewayId"] == c.id {
			home["computer"] = platformstate.Clear
		}
		if len(home) > 0 {
			if e := tx.Users.Patch(ctx, u.UID, map[string]any{"home": home}, &platformstate.UserFence{Revision: u.Revision}); e != nil {
				return e
			}
		}
		if c.force || c.archive {
			if e := tx.Users.SetFence(ctx, u.UID, "computerRecovery", platformstate.Clear, u.Fences.ComputerRecovery); e != nil {
				return e
			}
		}
		step := map[string]any{"name": "vm-" + textField(c.op.Input, "action"), "status": "done", "startedAt": c.op.StartedAt, "completedAt": now}
		return tx.Journal.PatchOperation(ctx, c.op.ID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "waitingOn": platformstate.Clear, "steps": append(c.op.Steps, step), "output": output}, opFence(c.op))
	})
}

// A gateway without its computer cannot serve or be reused. Retire it with the
// release of that computer, so the owner's next request starts a new one. A
// retirement that failed on this computer runs again, also when the journal
// has already expired it. Reads come first: the
// store refuses any read after a write.
func (c *computerChange) retireRebuilt(ctx context.Context, tx *platformstate.Store, now int64) (string, error) {
	root, e := tx.Gateways.GetRoot(ctx, c.id)
	if e != nil {
		return "", e
	}
	if root == nil {
		return "", errComputerChanged
	}
	if root.RetirementClaim == nil {
		id := "retire-rebuilt-" + c.op.ID
		return id, adminapi.ClaimRebuiltRetirement(ctx, tx, root, id, value(c.op.CreatedBy), now, c.op.ID)
	}
	id := textField(root.RetirementClaim, "operationId")
	op, e := tx.Journal.GetOperation(ctx, id)
	if e != nil {
		return "", e
	}
	if op == nil {
		if id == "" {
			return "", errComputerChanged
		}
		return id, tx.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "retire-gateway", "status": "pending", "origin": "operator", "createdBy": value(c.op.CreatedBy), "createdAt": now, "gatewayId": c.id, "steps": []any{},
			"input": map[string]any{"gatewayId": c.id, "retirementClaimVersion": root.RetirementClaim["version"], "reason": "computer-rebuilt", "rebuildOperationId": c.op.ID}})
	}
	if op.Status != "failed" {
		return id, nil
	}
	return id, tx.Journal.PatchOperation(ctx, id, map[string]any{"status": "pending", "completedAt": platformstate.Clear, "error": platformstate.Clear}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"failed"}})
}

func (c *computerChange) archiveHome(ctx context.Context, vm *compute.VmDescription, disk compute.GuestDisks, check func() error) (map[string]any, error) {
	provider, ok := c.d.vm.(archiveProvider)
	if !ok {
		return nil, errors.New("verified archive storage is unavailable")
	}
	if c.plan["phase"] == "preparing" {
		if vm == nil {
			return nil, errComputerChanged
		}
		boot := ""
		for _, d := range vm.Disks {
			if d.Boot && d.AutoDelete {
				boot = path.Base(d.Source)
			}
		}
		if !imageName.MatchString(boot) {
			return nil, errComputerChanged
		}
		if receipt := nestedMap(c.plan, "nativeSchedulerRetirement"); receipt != nil && receipt["instanceId"] != c.instance {
			pin := nestedMap(c.home, "bootImage")
			image, e := c.d.vm.ReadImage(ctx, textField(pin, "project"), textField(pin, "name"))
			if e != nil {
				return nil, e
			}
			if image == nil || !image.HomeAdmission || image.ID != disk.BootImageID || image.ID != pin["id"] || image.Image != pin["name"] {
				return nil, errComputerChanged
			}
		}
		snap, e := provider.ArchiveStoppedHome(ctx, c.uid, *vm, c.home, "home-archive-"+c.op.ID, check)
		if e != nil || snap == nil {
			return nil, e
		}
		ready := maps.Clone(c.plan)
		ready["phase"] = "snapshot-ready"
		ready["snapshot"] = snap
		ready["bootDisk"] = map[string]any{"id": disk.BootDiskID, "source": path.Dir(textField(c.home, "source")) + "/" + boot}
		return nil, c.guard(ctx, func(tx *platformstate.Store, u *platformstate.PlatformUserRecord, _ *platformstate.FleetRegistryRecord) error {
			return tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeArchive": ready}}, &platformstate.UserFence{Revision: u.Revision})
		})
	}
	if c.plan["phase"] != "snapshot-ready" {
		return nil, errComputerChanged
	}
	snap, boot := nestedMap(c.plan, "snapshot"), nestedMap(c.plan, "bootDisk")
	bootName := path.Base(textField(boot, "source"))
	if !imageName.MatchString(bootName) || !guestID.MatchString(textField(boot, "id")) || bootName == c.home["name"] || snap["sourceDiskId"] != c.home["id"] || snap["sourceDisk"] != c.home["source"] || snap["name"] != "home-archive-"+c.op.ID || boot["source"] != path.Dir(textField(c.home, "source"))+"/"+bootName {
		return nil, errComputerChanged
	}
	verify := func() error {
		if e := provider.VerifyOwnedSnapshot(ctx, c.uid, snap); e != nil {
			return e
		}
		return check()
	}
	if e := verify(); e != nil {
		return nil, e
	}
	if vm != nil {
		return nil, c.dispose(ctx, textField(boot, "id"), verify)
	}
	if e := provider.EraseDetachedOwnerHome(ctx, c.home, c.uid, verify); e != nil {
		return nil, e
	}
	absent, e := provider.ArchiveDisksAbsent(ctx, c.zone, []string{textField(c.home, "name"), bootName})
	if e != nil || !absent {
		return nil, e
	}
	if e = verify(); e != nil {
		return nil, e
	}
	archived := maps.Clone(c.plan)
	archived["phase"] = "archived"
	out := map[string]any{"snapshot": snap, "zeroProvisionedDisks": true}
	if e = c.publish(ctx, map[string]any{"homeArchive": archived}, out); e != nil {
		return nil, e
	}
	return out, nil
}
