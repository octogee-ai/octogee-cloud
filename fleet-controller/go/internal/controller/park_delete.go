package controller

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

const suspendedWriterStep = "suspend-checkpointed-guest"

// Scheduling deletion removes the assignment. If a requested park was
// already holding the guest writers, they cannot answer a live unmount.
// Only the matching suspension job may finish that pre-existing hold.
func (d *deploymentReconciler) finishDeletingPark(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) (bool, error) {
	id := value(j.CurrentGatewayID)
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "paused" {
		return false, err
	}
	live, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil || live == nil || value(live.Runtime) != "gce-vm" || live.VMHome["parkRequestedAt"] == nil {
		return false, err
	}
	if value(root.OwnerUID) != value(j.UID) || value(root.BuilderSlug) != value(j.Slug) || op.Kind != "suspend-user" || op.Status != "running" {
		return true, errDeletionChanged
	}
	vm, err := operateVM(ctx, d.vm, *root, *live, "observe", nil)
	if err != nil {
		return true, err
	}
	if vm.Labels["octogee-owner-uid"] != strings.ToLower(value(j.UID)) {
		return true, errDeletionChanged
	}
	return true, d.parkCurrentVM(ctx, *root, live, vm, &op)
}

func checkDeletingPark(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord, ops []platformstate.OperationRecord, requested, now int64) error {
	j, err := checkDeletionClaim(ctx, tx, op, now)
	if err != nil {
		return err
	}
	if !onlyParkOwner(live, value(j.Slug)) {
		return errDeletionChanged
	}
	if op.Kind != "suspend-user" || op.Status != "running" || op.StartedAt == nil || len(op.Steps) != 0 || j.Status != "suspending" || j.CleanupContext == nil ||
		value(j.CurrentGatewayID) != root.GatewayID || value(j.UID) != value(root.OwnerUID) || value(j.Slug) != value(root.BuilderSlug) ||
		requested <= 0 || requested > j.RequestedAt || live.VM["status"] != "RUNNING" || live.VMHome["durableRebuildCandidate"] != nil || live.VMHome["durableRebuildRetiredHome"] != nil ||
		live.VMBootRecovery == nil || live.VMBootRecovery["currentPointId"] == nil || number(live.VM["startedAt"]) <= 0 {
		return errDeletionChanged
	}
	for _, active := range ops {
		if active.ID == op.ID {
			continue
		}
		if active.ID != value(j.ErasureOperationID) || active.Kind != "erase-user" || active.Status != "pending" || active.Input["deletionId"] != j.DeletionID || active.Input["uid"] != value(j.UID) {
			return errDeletionChanged
		}
	}
	return adminapi.RetirementUnoccupied(ctx, tx, root.GatewayID, op.ID)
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
	return step["name"] == suspendedWriterStep && step["status"] == "done" && step["gatewayId"] == id && guestID.MatchString(textField(step, "instanceId")) && number(step["requestedAt"]) > 0
}
