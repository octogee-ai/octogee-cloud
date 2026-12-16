package controller

import (
	"context"
	"maps"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const suspendedWriterStep = "suspend-checkpointed-guest"
const firstDeliveryPark = "firstDeliveryPark"

// Scheduling deletion removes the assignment. If a requested park was
// already holding the guest writers, they cannot answer a live unmount.
// A first operator guest that completed delivery can also request its own
// checkpoint. The migration source unmount cannot retire a serving target.
func (d *deploymentReconciler) finishDeletingPark(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob) (bool, error) {
	id := value(j.CurrentGatewayID)
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "paused" && root.DesiredStatus != "running" {
		return false, err
	}
	live, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil || live == nil || value(live.Runtime) != "gce-vm" {
		return false, err
	}
	if op.Output[firstDeliveryPark] == nil && (root.DesiredStatus == "paused" && live.VMHome["parkRequestedAt"] == nil || root.DesiredStatus == "running" && live.VMInstance["firstOperatorHome"] == nil) {
		return false, nil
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

func checkDeletingPark(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord, ops []platformstate.OperationRecord, requested, now int64, delivery bool, proof compute.GuestDisks) error {
	claim, err := readDeletionClaim(ctx, tx, op, now)
	if err != nil {
		return err
	}
	j := claim.job
	if !onlyParkOwner(live, value(j.Slug)) {
		return errDeletionChanged
	}
	if op.Kind != "suspend-user" || op.Status != "running" || op.StartedAt == nil || j.Status != "suspending" || j.CleanupContext == nil ||
		value(j.UID) != value(root.OwnerUID) || value(j.Slug) != value(root.BuilderSlug) ||
		live.VM["status"] != "RUNNING" || live.VMHome["durableRebuildCandidate"] != nil || live.VMHome["durableRebuildRetiredHome"] != nil ||
		live.VMBootRecovery == nil || live.VMBootRecovery["currentPointId"] == nil || number(live.VM["startedAt"]) <= 0 {
		return errDeletionChanged
	}
	if hasUnmount(op.Steps) {
		if err := checkCancelledTarget(ctx, tx, op, j, root, live, requested, now); err != nil {
			return err
		}
	} else if delivery {
		if err := checkDeliveryPark(ctx, tx, op, claim, root, live, requested, now, proof); err != nil {
			return err
		}
	} else if len(op.Steps) != 0 || value(j.CurrentGatewayID) != root.GatewayID || requested <= 0 || requested > j.RequestedAt || root.DesiredStatus != "paused" {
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

// A queued operator move can be cancelled after its target has booted.
// The source unmount is already complete. Park the unused guest with the
// normal checkpoint protocol before claiming its retirement.
func (d *deploymentReconciler) parkCancelledTarget(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob, root platformstate.GatewayRoot) (bool, error) {
	if op.Kind != "suspend-user" || !hasUnmount(op.Steps) || !strings.HasPrefix(value(j.CurrentGatewayID), "shared-") ||
		root.GatewayClass != "isolated" || root.LiveRelease == nil || *root.LiveRelease != 1 || root.DesiredStatus != "running" && (root.DesiredStatus != "paused" || root.UpdatedBy != op.ID) {
		return false, nil
	}
	live, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil || live == nil || value(live.Runtime) != "gce-vm" || live.VM["status"] != "RUNNING" {
		return false, err
	}
	vm, err := operateVM(ctx, d.vm, root, *live, "observe", nil)
	if err != nil {
		return true, err
	}
	if vm.Labels["octogee-owner-uid"] != strings.ToLower(value(j.UID)) {
		return true, errDeletionChanged
	}
	return true, d.parkCurrentVM(ctx, root, live, vm, &op)
}

func checkCancelledTarget(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, j *platformstate.UserDeletionJob, root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord, requested, now int64) error {
	if len(op.Steps) != 1 || live.Lifecycle != "serving" || value(live.Runtime) != "gce-vm" || root.LiveRelease == nil || *root.LiveRelease != 1 ||
		live.VMInstance["gatewayId"] != root.GatewayID || live.VM["instanceId"] != live.VMBootRecovery["instanceId"] ||
		number(live.VM["startedAt"]) < root.CreatedAt || number(live.VM["startedAt"]) > j.RequestedAt {
		return errDeletionChanged
	}
	if requested == 0 {
		if op.Output["cancelledTargetPark"] != nil {
			return errDeletionChanged
		}
		if root.DesiredStatus != "running" || live.VMHome["parkRequestedAt"] != nil || live.VMHome["checkpointAcknowledgedAt"] != nil {
			return errDeletionChanged
		}
	} else if root.DesiredStatus != "paused" || root.UpdatedBy != op.ID || root.UpdatedAt != requested || requested < j.RequestedAt {
		return errDeletionChanged
	}
	// A checkpoint freezes the heartbeat writer. The initial request must
	// have fresh empty telemetry. Recheck emptiness after the exact ACK.
	if requested > 0 && number(live.VMHome["checkpointAcknowledgedAt"]) == requested {
		now = 0
	}
	if _, err := adminapi.RetirementHeartbeat(live, 1, now); err != nil {
		return err
	}
	moves, err := tx.Journal.ListOperationsForUID(ctx, *j.UID, "migrate-user", nil)
	if err != nil {
		return err
	}
	found := false
	for _, m := range moves {
		if m.Input["toGatewayId"] != root.GatewayID && m.Input["fromGatewayId"] != root.GatewayID && value(m.GatewayID) != root.GatewayID {
			continue
		}
		if found || m.Status != "failed" || !originalOperatorTarget(root, m) ||
			m.Input["userSlug"] != value(j.Slug) || m.Input["fromGatewayId"] != value(j.CurrentGatewayID) {
			return errDeletionChanged
		}
		if m.CancelledByDeletionID != nil {
			if *m.CancelledByDeletionID != j.DeletionID || m.CompletedAt == nil || *m.CompletedAt != j.RequestedAt ||
				value(m.Error) != "cancelled for account deletion" || !unstartedOperatorMove(m) {
				return errDeletionChanged
			}
		} else {
			// The deletion did not cancel this move. Require the original operator
			// destination to be the owner's only guest, with an intact rollback.
			roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: *j.UID})
			if err != nil {
				return err
			}
			if len(roots) != 1 || roots[0].GatewayID != root.GatewayID {
				return errDeletionChanged
			}
			in := migration.HandoffRequest{OperationID: m.ID, MigrationID: "mig-" + m.ID, UID: *j.UID, Slug: value(j.Slug),
				From: value(j.CurrentGatewayID), To: root.GatewayID}
			if err := migration.VerifyFirstOperatorRollback(ctx, tx, &m, in, textField(live.VM, "instanceId"), number(live.VM["startedAt"]), j.RequestedAt); err != nil {
				return err
			}
		}
		found = true
	}
	if !found {
		return errDeletionChanged
	}
	return nil
}

func checkDeliveryPark(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, claim *deletionClaim, root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord, requested, now int64, proof compute.GuestDisks) error {
	j := claim.job
	if len(op.Steps) != 0 || value(j.CurrentGatewayID) != root.GatewayID || op.Output["cancelledTargetPark"] != nil ||
		root.GatewayClass != "isolated" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil || root.LatestRelease != 1 ||
		live.Lifecycle != "serving" || live.VM["instanceId"] != live.VMBootRecovery["instanceId"] || textField(live.VMBootRecovery, "currentPointId") == "" ||
		number(live.VM["startedAt"]) < root.CreatedAt || number(live.VM["startedAt"]) > j.RequestedAt {
		return errDeletionChanged
	}
	if requested == 0 {
		// A checkpoint freezes the reporter. Require fresh owner-only telemetry
		// before the request and recheck the mounts after the exact ACK.
		at := number(live.Heartbeat["lastHeartbeatAt"])
		if root.DesiredStatus != "running" || op.Output[firstDeliveryPark] != nil || live.VMHome["parkRequestedAt"] != nil ||
			live.VMHome["checkpointAcknowledgedAt"] != nil || at < number(live.VM["startedAt"]) || at > now+15000 || now-at > 180000 {
			return errDeletionChanged
		}
	} else if root.DesiredStatus != "paused" || root.UpdatedBy != op.ID || root.UpdatedAt != requested || requested < j.RequestedAt {
		return errDeletionChanged
	}
	return migration.VerifyFirstOperatorDelivery(ctx, tx, live, root, *claim.owner, proof, j.RequestedAt)
}

func deletionParkKey(op platformstate.OperationRecord) string {
	if hasUnmount(op.Steps) {
		return "cancelledTargetPark"
	}
	return firstDeliveryPark
}

// A later reconcile must see the same physical guest and recovery point
// that received this deletion's checkpoint request.
func matchesDeletionPark(op platformstate.OperationRecord, id, instance string, proof compute.GuestDisks, live *platformstate.FleetRegistryRecord, requested int64) bool {
	pin := nestedMap(op.Output, deletionParkKey(op))
	return pin["gatewayId"] == id && pin["instanceId"] == instance && pin["bootDiskId"] == proof.BootDiskID && pin["homeDiskId"] == proof.Home["id"] &&
		pin["point"] == live.VMBootRecovery["currentPointId"] && pin["startedAt"] == live.VM["startedAt"] && number(pin["requestedAt"]) == requested && pin["suspendedAt"] == nil
}

func recordDeletionPark(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, id, instance string, proof compute.GuestDisks, live *platformstate.FleetRegistryRecord, requested, now int64) error {
	out := map[string]any{}
	maps.Copy(out, op.Output)
	if requested == 0 {
		out[deletionParkKey(op)] = map[string]any{"gatewayId": id, "instanceId": instance, "bootDiskId": proof.BootDiskID, "homeDiskId": proof.Home["id"], "point": live.VMBootRecovery["currentPointId"], "startedAt": live.VM["startedAt"], "requestedAt": now}
	} else {
		pin := maps.Clone(nestedMap(out, deletionParkKey(op)))
		pin["suspendedAt"] = now
		out[deletionParkKey(op)] = pin
	}
	patch := map[string]any{"output": out, "lastProgressAt": now}
	if requested != 0 && !hasUnmount(op.Steps) {
		patch["steps"] = []any{map[string]any{"name": suspendedWriterStep, "status": "done", "gatewayId": id, "instanceId": instance, "requestedAt": requested}}
	}
	return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
}
