package controller

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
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
}

// closingComputer returns the gateway's computer, or nil when the gateway has
// none or its retirement already owns it.
func (d *deploymentReconciler) closingComputer(ctx context.Context, id string) (*closingComputer, error) {
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" || root.DesiredStatus == "retired" {
		return nil, err
	}
	live, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil || live == nil || value(live.Runtime) != "gce-vm" || live.VM == nil || live.VMHome["durableRebuildCandidate"] != nil {
		return nil, err
	}
	return &closingComputer{root: *root, live: live}, nil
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
	vm, err := operateVM(ctx, d.vm, c.root, *c.live, "observe", nil)
	if err != nil {
		return false, err
	}
	if value(c.root.OwnerUID) != uid || vm.Labels["octogee-owner-uid"] != strings.ToLower(uid) {
		return false, errDeletionChanged
	}
	requested, now := number(c.live.VMHome["parkRequestedAt"]), d.now().UnixMilli()
	if poweredOff(vm.Status) {
		if c.root.DesiredStatus == "paused" && c.live.VM["status"] == vm.Status && requested == 0 && c.live.VMHome["checkpointRequestedAt"] == nil {
			return true, nil
		}
		return false, d.changeClosingComputer(ctx, op, c, func(live *platformstate.FleetRegistryRecord, now int64) map[string]any {
			return poweredOffPatch(live, vm.Status, now)
		})
	}
	if vm.Status != "RUNNING" {
		return false, errWaitingForVMStop
	}
	if requested == 0 && canCheckpoint(c, now) {
		return false, d.changeClosingComputer(ctx, op, c, func(live *platformstate.FleetRegistryRecord, now int64) map[string]any {
			home := map[string]any{}
			maps.Copy(home, live.VMHome)
			home["checkpointRequestedAt"], home["parkRequestedAt"] = now, now
			return map[string]any{"vmHome": home}
		})
	}
	if !checkpointed(c.live, requested) && now-max(*op.StartedAt, requested) < closingCheckpointWait {
		if requested == 0 {
			return false, errClosingGuestNotReady
		}
		return false, nil
	}
	if c.root.DesiredStatus != "paused" {
		return false, d.changeClosingComputer(ctx, op, c, nil)
	}
	disks, ok := d.vm.(diskVerifier)
	if !ok {
		return false, errDeletionChanged
	}
	proof, err := disks.VerifiedGuestDisks(ctx, *vm, uid, c.root.GatewayID)
	if err != nil {
		return false, err
	}
	_, err = operateVM(ctx, d.vm, c.root, *c.live, "stop", func(ctx context.Context) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.closing-computer-stop", ReadOnly: true}, func(tx *platformstate.Store) error {
			owner, _, err := checkClosingComputer(ctx, tx, op, c, d.now().UnixMilli())
			if err != nil {
				return err
			}
			if owner.Home.HomeDisk == nil || proof.Home["id"] != owner.Home.HomeDisk["id"] || proof.Home["source"] != owner.Home.HomeDisk["source"] {
				return deletionChanged("home disk")
			}
			return nil
		})
	})
	return false, err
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
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: c.root.Revision}); err != nil {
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

func poweredOffPatch(live *platformstate.FleetRegistryRecord, status string, now int64) map[string]any {
	state, instance, home := maps.Clone(live.VM), map[string]any{}, map[string]any{}
	state["status"], state["updatedAt"], state["stopReason"] = status, now, "operator"
	if status == "SUSPENDED" {
		state["stopReason"] = "idle"
	}
	maps.Copy(instance, live.VMInstance)
	instance["replicas"] = 0
	maps.Copy(home, live.VMHome)
	delete(home, "checkpointRequestedAt")
	delete(home, "parkRequestedAt")
	return map[string]any{"vm": state, "vmInstance": instance, "vmHome": home}
}

// canCheckpoint needs a live guest agent that reports only the owner. A
// checkpoint freezes the reporter, so this holds before the request only.
func canCheckpoint(c closingComputer, now int64) bool {
	root, live := c.root, c.live
	at := number(live.Heartbeat["lastHeartbeatAt"])
	return root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && live.Release == root.DesiredRelease && !vmhealth.BootRecoveryBlocked(live) &&
		onlyParkOwner(live, value(root.BuilderSlug)) && at >= number(live.VM["startedAt"]) && at <= now+15000 && now-at <= 180000
}

func checkpointed(live *platformstate.FleetRegistryRecord, requested int64) bool {
	last := nestedMap(live.VMHome, "lastCheckpoint")
	return requested > 0 && number(live.VMHome["checkpointAcknowledgedAt"]) == requested && last["instanceId"] == live.VM["instanceId"] &&
		number(last["completedAt"]) >= requested && number(live.VM["startedAt"]) <= requested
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
	if root == nil || root.Revision != c.root.Revision || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
		value(root.OwnerUID) != owner.UID || value(root.BuilderSlug) != value(j.Slug) ||
		live == nil || live.VM["instanceId"] != c.live.VM["instanceId"] || live.VMHome["parkRequestedAt"] != c.live.VMHome["parkRequestedAt"] || live.VMInstance != nil && (live.VMInstance["ownerUid"] != owner.UID || live.VMInstance["builderSlug"] != value(j.Slug)) ||
		live.VMHome["returnOperationId"] != nil || live.VMStopOnPark != nil || live.VMHome["durableRebuildRetiredHome"] != nil {
		return nil, nil, deletionChanged("computer")
	}
	if home := owner.Home.Computer; home != nil && (home["gatewayId"] != id || home["instanceId"] != live.VM["instanceId"]) {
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
