package controller

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// closingCheckpointWait bounds how long a closing account's computer keeps
// running for a checkpoint its guest does not take.
const closingCheckpointWait = int64(15 * time.Minute / time.Millisecond)

var errClosingGuestNotReady = errors.New("closing account computer cannot take a checkpoint yet")

type closingComputer struct {
	root platformstate.GatewayRoot
	live *platformstate.FleetRegistryRecord
	home map[string]any
}

func (c closingComputer) unclaimed() platformstate.GatewayRoot {
	root := c.root
	if root.DesiredStatus == "retired" {
		root.DesiredStatus, root.RetirementClaim = "paused", nil
	}
	return root
}

// closingComputer returns the computer of an isolated gateway, or nil when the
// gateway never runs on one.
func (d *deploymentReconciler) closingComputer(ctx context.Context, id string) (*closingComputer, error) {
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" {
		return nil, err
	}
	live, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil || !ownComputer(live) {
		return nil, err
	}
	return &closingComputer{root: *root, live: live}, nil
}

// An isolated pod refuses a migration unmount while its owner is mounted.
// Suspension waits for retirement to stop the writer, including when a Hobby
// pod keeps its home on a volume instead of an ephemeral allocation.
func (d *deploymentReconciler) closingPod(ctx context.Context, id, uid string) (bool, error) {
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != uid {
		return false, err
	}
	if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
		return true, nil
	}
	if value(root.SizingProfile) != "hobby" {
		return false, nil
	}
	live, err := d.store.FleetRegistry.Get(ctx, id)
	return live != nil && value(live.Runtime) == "cluster" && live.VM == nil && live.VMInstance == nil, err
}

func ownComputer(live *platformstate.FleetRegistryRecord) bool {
	return live != nil && value(live.Runtime) == "gce-vm" &&
		(live.VMHome["durableRebuildCandidate"] == nil || nestedMap(live.VMHome, "durableRebuildCandidate")["phase"] == "promoted")
}

func poweredOff(status any) bool {
	return status == "SUSPENDED" || status == "TERMINATED" || status == "STOPPED"
}

// stopClosingComputer excludes the writers of a computer whose owner is closing
// their account, one durable step per call, and reports when nothing is left to
// do. The current owner, instance and home disk authorize the stop, not how the
// owner got there. Every disk stays for the erasure to verify and delete.
func (d *deploymentReconciler) stopClosingComputer(ctx context.Context, op platformstate.OperationRecord, c closingComputer) (bool, error) {
	uid := textField(op.Input, "uid")
	if op.StartedAt == nil {
		return false, errDeletionChanged
	}
	if value(c.root.OwnerUID) != uid {
		return false, errDeletionChanged
	}
	if c.live.VM == nil {
		return d.recordClosingComputer(ctx, op, c)
	}
	root := c.unclaimed()
	vm, err := operateVM(ctx, d.vm, root, *c.live, "observe", nil)
	if err != nil {
		return false, err
	}
	if vm.Labels["octogee-owner-uid"] != strings.ToLower(uid) {
		return false, errDeletionChanged
	}
	requested, now := number(c.live.VMHome["parkRequestedAt"]), d.now().UnixMilli()
	if poweredOff(vm.Status) {
		if root.DesiredStatus == "paused" && c.live.VM["status"] == vm.Status && requested == 0 && c.live.VMHome["checkpointRequestedAt"] == nil {
			return true, nil
		}
		return false, d.changeClosingComputer(ctx, op, c, func(live *platformstate.FleetRegistryRecord, now int64) map[string]any {
			return poweredOffPatch(live, vm.Status, now)
		})
	}
	if vm.Status != "RUNNING" {
		return false, errWaitingForVMStop
	}
	request := requested == 0 && canCheckpoint(c, now)
	if !request && !checkpointSettled(c.live, vm, op, now) {
		if requested == 0 {
			return false, errClosingGuestNotReady
		}
		return false, nil
	}
	if c.home, err = d.attachedHome(ctx, *vm, uid, root.GatewayID); err != nil {
		return false, err
	}
	if request {
		return false, d.changeClosingComputer(ctx, op, c, func(live *platformstate.FleetRegistryRecord, now int64) map[string]any {
			home := map[string]any{}
			maps.Copy(home, live.VMHome)
			home["checkpointRequestedAt"], home["parkRequestedAt"] = now, now
			return map[string]any{"vmHome": home}
		})
	}
	if c.root.DesiredStatus != "paused" {
		return false, d.changeClosingComputer(ctx, op, c, nil)
	}
	_, err = operateVM(ctx, d.vm, root, *c.live, "stop", func(ctx context.Context) error {
		vm, err := operateVM(ctx, d.vm, root, *c.live, "observe", nil)
		if err != nil {
			return err
		}
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.closing-computer-stop", ReadOnly: true}, func(tx *platformstate.Store) error {
			now := d.now().UnixMilli()
			_, live, err := checkClosingComputer(ctx, tx, op, c, now)
			if err == nil && !checkpointSettled(live, vm, op, now) {
				err = deletionChanged("checkpoint")
			}
			return err
		})
	})
	return false, err
}

func (d *deploymentReconciler) attachedHome(ctx context.Context, vm compute.VmDescription, uid, id string) (map[string]any, error) {
	disks, ok := d.vm.(diskVerifier)
	if !ok {
		return nil, errDeletionChanged
	}
	proof, err := disks.VerifiedGuestDisks(ctx, vm, uid, id)
	if err == nil && (textField(proof.Home, "id") == "" || textField(proof.Home, "source") == "") {
		err = deletionChanged("home disk")
	}
	return proof.Home, err
}

func (d *deploymentReconciler) unrecordedComputer(ctx context.Context, uid, id string) (*compute.VmDescription, error) {
	unproven := errors.New("unrecorded computer cannot be identified")
	if d.vm == nil || d.releaseEnvironment == "" || uid == "" || id == "" {
		return nil, unproven
	}
	found, err := d.vm.List(ctx, "", map[string]string{"octogee-environment": d.releaseEnvironment, "octogee-owner-uid": strings.ToLower(uid), "octogee-gateway-id": strings.ToLower(id)})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	vm := found[0]
	if len(found) != 1 || !guestID.MatchString(vm.ID) || vm.Labels["purpose"] != "octogee-computer" || vm.Metadata["gateway-id"] != id || vm.Metadata["octogee-owner-uid"] != uid {
		return nil, unproven
	}
	return &vm, nil
}

func (d *deploymentReconciler) recordClosingComputer(ctx context.Context, op platformstate.OperationRecord, c closingComputer) (bool, error) {
	uid, id := value(c.root.OwnerUID), c.root.GatewayID
	vm, err := d.unrecordedComputer(ctx, uid, id)
	if err != nil {
		return false, err
	}
	if vm == nil {
		if c.unclaimed().DesiredStatus == "paused" {
			return true, nil
		}
		return false, d.changeClosingComputer(ctx, op, c, nil)
	}
	if vm.Status != "RUNNING" && !poweredOff(vm.Status) {
		return false, errClosingGuestNotReady
	}
	attached, err := d.attachedHome(ctx, *vm, uid, id)
	if err != nil {
		return false, err
	}
	started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
	if err != nil {
		return false, errors.New("VM start time unavailable")
	}
	return false, d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.closing-computer-record"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		owner, live, err := checkClosingComputer(ctx, tx, op, c, now)
		if err != nil {
			return err
		}
		if live.VM != nil || owner.Home.Computer != nil {
			return deletionChanged("computer")
		}
		home := map[string]any{}
		maps.Copy(home, owner.Home.HomeDisk)
		maps.Copy(home, attached)
		if known := owner.Home.HomeDisk; known != nil && (known["id"] != home["id"] || known["source"] != home["source"]) {
			return deletionChanged("home disk")
		}
		if err := tx.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": home}}, &platformstate.UserFence{Revision: owner.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"vm": vmState(*vm, started.UnixMilli(), now)}, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true}); err != nil {
			return err
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": now}, opFence(op))
	})
}

// changeClosingComputer pauses the gateway, so that nothing starts the computer
// again, and records what patch returns in the same transaction.
func (d *deploymentReconciler) changeClosingComputer(ctx context.Context, op platformstate.OperationRecord, c closingComputer, patch func(*platformstate.FleetRegistryRecord, int64) map[string]any) error {
	id := c.root.GatewayID
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.closing-computer"}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		_, live, err := checkClosingComputer(ctx, tx, op, c, now)
		if err != nil {
			return err
		}
		if c.root.DesiredStatus != "paused" {
			if err := pauseClosingGateway(ctx, tx, &c.root, op.ID, now); err != nil {
				return err
			}
		}
		if patch != nil {
			instance := textField(live.VM, "instanceId")
			if err := tx.FleetRegistry.Patch(ctx, id, patch(live, now), &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &instance}); err != nil {
				return err
			}
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": now}, opFence(op))
	})
}

func pauseClosingGateway(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, actor string, now int64) error {
	return tx.Gateways.PatchRoot(ctx, root.GatewayID, map[string]any{"desiredStatus": "paused", "retirementClaim": platformstate.Clear, "updatedAt": now, "updatedBy": actor}, &platformstate.GatewayRootFence{Revision: root.Revision})
}

func poweredOffPatch(live *platformstate.FleetRegistryRecord, status string, now int64) map[string]any {
	state, home := maps.Clone(live.VM), map[string]any{}
	state["status"], state["updatedAt"], state["stopReason"] = status, now, "operator"
	if status == "SUSPENDED" {
		state["stopReason"] = "idle"
	}
	maps.Copy(home, live.VMHome)
	delete(home, "checkpointRequestedAt")
	delete(home, "parkRequestedAt")
	patch := map[string]any{"vm": state, "vmHome": home}
	if live.VMInstance != nil {
		instance := maps.Clone(live.VMInstance)
		instance["replicas"] = 0
		patch["vmInstance"] = instance
	}
	return patch
}

// canCheckpoint needs a live guest agent that reports only the owner. A
// checkpoint freezes the reporter, so this holds before the request only.
func canCheckpoint(c closingComputer, now int64) bool {
	root, live := c.root, c.live
	at := number(live.Heartbeat["lastHeartbeatAt"])
	return root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && live.Release == root.DesiredRelease && !vmhealth.BootRecoveryBlocked(live) &&
		onlyParkOwner(live, value(root.BuilderSlug)) && at >= number(live.VM["startedAt"]) && at <= now+15000 && now-at <= 180000
}

func checkpointed(live *platformstate.FleetRegistryRecord, vm *compute.VmDescription, requested int64) bool {
	started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
	last := nestedMap(live.VMHome, "lastCheckpoint")
	return err == nil && started.UnixMilli() <= requested && requested > 0 && number(live.VMHome["checkpointAcknowledgedAt"]) == requested && last["instanceId"] == live.VM["instanceId"] &&
		number(last["completedAt"]) >= requested && number(live.VM["startedAt"]) <= requested
}

func checkpointSettled(live *platformstate.FleetRegistryRecord, vm *compute.VmDescription, op platformstate.OperationRecord, now int64) bool {
	requested := number(live.VMHome["parkRequestedAt"])
	return checkpointed(live, vm, requested) || now-max(*op.StartedAt, requested) >= closingCheckpointWait
}

// checkClosingComputer confirms that the account is still closing, that the
// computer is the same one, and that nobody else uses it.
func checkClosingComputer(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, c closingComputer, now int64) (*platformstate.PlatformUserRecord, *platformstate.FleetRegistryRecord, error) {
	claim, err := readDeletionClaim(ctx, tx, op, now)
	if err != nil {
		return nil, nil, err
	}
	j, owner, id := claim.job, claim.owner, c.root.GatewayID
	if op.Kind != "suspend-user" || op.Status != "running" || j.Status != "suspending" || j.CleanupContext == nil {
		return nil, nil, deletionChanged("suspension state")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	live, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if root == nil || root.Revision != c.root.Revision || root.RuntimeRestartFence != nil ||
		value(root.OwnerUID) != owner.UID || value(root.BuilderSlug) != value(j.Slug) ||
		!ownComputer(live) || live.VM["instanceId"] != c.live.VM["instanceId"] || live.VMHome["parkRequestedAt"] != c.live.VMHome["parkRequestedAt"] || live.VMInstance != nil && (live.VMInstance["ownerUid"] != owner.UID || live.VMInstance["builderSlug"] != value(j.Slug)) ||
		live.VMHome["returnOperationId"] != nil || live.VMStopOnPark != nil || live.VMHome["durableRebuildRetiredHome"] != nil {
		return nil, nil, deletionChanged("computer")
	}
	if c.home != nil && (owner.Home.HomeDisk == nil || c.home["id"] != owner.Home.HomeDisk["id"] || c.home["source"] != owner.Home.HomeDisk["source"]) {
		return nil, nil, deletionChanged("home disk")
	}
	if home := owner.Home.Computer; home != nil && live.VM != nil && (home["gatewayId"] != id || home["instanceId"] != live.VM["instanceId"]) {
		return nil, nil, deletionChanged("computer")
	}
	mounts, _ := live.Heartbeat["mountedCustomers"].([]any)
	incoming, _ := live.Heartbeat["migratingIn"].([]any)
	if len(mounts)+len(incoming) > 0 && !onlyParkOwner(live, value(j.Slug)) {
		return nil, nil, deletionChanged("mounted users")
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, owner.UID, "", []string{"pending", "running"})
	if err != nil {
		return nil, nil, err
	}
	for _, active := range ops {
		if active.ID != op.ID && active.ID != value(j.ErasureOperationID) {
			return nil, nil, deletionChanged("other operations")
		}
	}
	return owner, live, adminapi.RetirementUnoccupied(ctx, tx, id, op.ID)
}

func onlyParkOwner(live *platformstate.FleetRegistryRecord, slug string) bool {
	mounts, ok := live.Heartbeat["mountedCustomers"].([]any)
	incoming, valid := live.Heartbeat["migratingIn"].([]any)
	return slug != "" && ok && (len(mounts) == 0 || len(mounts) == 1 && mounts[0] == slug) && valid && len(incoming) == 0
}

func hasSuspendedWriter(steps []any, id string) bool {
	if len(steps) != 1 || id == "" {
		return false
	}
	step, _ := steps[0].(map[string]any)
	return step["name"] == loops.SuspendedWriterStep && step["status"] == "done" && step["gatewayId"] == id && guestID.MatchString(textField(step, "instanceId")) && number(step["requestedAt"]) > 0
}
