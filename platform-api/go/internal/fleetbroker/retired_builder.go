package fleetbroker

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const builderLeaseSource = "builder-activation-lease"

var rebuildTerminal = regexp.MustCompile(`^mig-rebuild-[0-9a-f]{64}$`)

var schedulerClaim = regexp.MustCompile(`^[1-9][0-9]*:claim:[1-9][0-9]*$`)

// The allocation generation, not the image release, selects the only two
// operations that can retire a previous activation on this retained computer.
// Called inside builderIdentity's transaction, after the normal prelaunch
// checks proved the empty destination and the live Shared reservation.
func retiredBuilderTarget(ctx context.Context, tx FleetBrokerStore, b middleware.BoundTenant, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, terminal string, rolledBack bool) (bool, error) {
	a := root.Allocation
	if a == nil || a.Generation < 2 || a.EphemeralHomeGiB != nil || a.LeaseID == "" || strings.HasPrefix(a.LeaseID, "operator-") ||
		root.RuntimeRestartFence != nil || root.EphemeralWriter != nil || b.OwnerUID == "" || b.OwnerUID != a.ClaimedByUID ||
		rt == nil || rt.GatewayID != root.GatewayID || str(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != b.PodUID ||
		rt.VMInstance["ownerUid"] != b.OwnerUID || rt.VMInstance["builderSlug"] != str(root.BuilderSlug) {
		return false, nil
	}
	suffix := fmt.Sprintf("%s-g%d", root.GatewayID, a.Generation-1)
	// A retained VM may have held its process for the return, replacing
	// the activation marker. Both receipts require the same committed pair,
	// except a pre-cutover rollback which only retires its activation marker.
	activationID, returnID := "builder-activate-"+suffix, "builder-return-"+suffix
	rebuilt := !rolledBack && rebuildTerminal.MatchString(terminal)
	if rebuilt {
		activationID = strings.TrimPrefix(terminal, "mig-")
	} else if rolledBack {
		if terminal != "mig-"+activationID {
			return false, nil
		}
	} else if terminal != "mig-"+activationID && terminal != "mig-"+returnID {
		return false, nil
	}
	u, err := tx.GetUser(ctx, b.OwnerUID)
	if err != nil || u == nil || u.UID != b.OwnerUID || u.Gateway == nil || u.OpenClaw.ManagedBy == "operator" {
		return false, err
	}
	current, err := tx.GetAssignment(ctx, u.Gateway.GatewayID, u.UID)
	if err != nil || current == nil || current.SharedSurgeForwardRecovery != nil || current.State != "serving" ||
		(current.Source != "migrate-user" && (!rolledBack || current.Source != "provisioning")) {
		return false, err
	}
	ops, err := tx.ListOperationsForUID(ctx, u.UID, "migrate-user", nil)
	if err != nil {
		return false, err
	}
	var activation, returned *platformstate.OperationRecord
	pending := false
	for i := range ops {
		op := &ops[i]
		switch op.ID {
		case activationID:
			activation = op
		case returnID:
			returned = op
		}
		if op.Status == "pending" || op.Status == "running" {
			if pending || op.Status != "pending" || op.ID != fmt.Sprintf("builder-activate-%s-g%d", root.GatewayID, a.Generation) ||
				op.Input["uid"] != u.UID || op.Input["userSlug"] != str(u.Slug) || op.Input["source"] != builderLeaseSource ||
				op.Input["fromGatewayId"] != current.GatewayID || op.Input["toGatewayId"] != root.GatewayID ||
				u.ActivationLease["activationOperationId"] != op.ID || op.StartedAt != nil || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil {
				return false, nil
			}
			pending = true
		}
	}
	if !pending && !provisioningLease(u, a, root, current) {
		prewarms, err := tx.ListOperationsForUID(ctx, u.UID, "prewarm-gateway", []string{"running"})
		if err != nil || len(prewarms) != 1 {
			return false, err
		}
		warm := prewarms[0]
		if str(warm.GatewayID) != root.GatewayID || warm.Input["uid"] != u.UID || !sameInt(warm.Input["generation"], int64(a.Generation)) ||
			warm.Output["prewarmState"] != "booting" || warm.Output["previousInstanceId"] != b.PodUID ||
			!sameInt(warm.Output["release"], int64(root.DesiredRelease)) || warm.Output["sourceGatewayId"] != current.GatewayID ||
			!sameInt(warm.Output["sourceAssignmentEpoch"], int64(current.Epoch)) {
			return false, nil
		}
	}
	if rebuilt {
		return completedRebuildReturn(activation, ops, current, u, root, rt, b), nil
	}
	if rolledBack {
		return rolledBackBuilderActivation(activation, returned, u, root, b) && sharedPathAfterRollback(ops, activation, current), nil
	}
	if !completedBuilderMove(activation, u) || !completedBuilderMove(returned, u) || *activation.CompletedAt > *returned.StartedAt ||
		activation.Input["toGatewayId"] != root.GatewayID || returned.Input["fromGatewayId"] != root.GatewayID ||
		asObject(returned.Output["nativeSourcePark"])["parked"] != "suspended" {
		return false, nil
	}
	ack := asObject(activation.SchedulerHandoff["builderAcknowledgment"])
	epoch, ok := integer(ack["sourceEpoch"])
	if !ok || epoch < 0 || ack["migrationId"] != "mig-"+activation.ID || ack["uid"] != u.UID || ack["slug"] != str(u.Slug) || ack["targetPodUid"] != b.PodName ||
		ack["sourceGatewayId"] != activation.Input["fromGatewayId"] || ack["gatewayId"] != root.GatewayID ||
		!sameInt(ack["claimStartedAt"], *activation.StartedAt) || stringField(ack, "transferAttemptId") == "" || !commitSHA.MatchString(stringField(ack, "systemConfigCommit")) ||
		!flushedEpoch(returned, epoch+1) {
		return false, nil
	}
	return sameReturnedComputer(u, rt, b, activation, returned) && sharedPath(ops, returned, current, epoch+2), nil
}

func rolledBackBuilderActivation(activation, returned *platformstate.OperationRecord, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, b middleware.BoundTenant) bool {
	if returned != nil || activation == nil || activation.Kind != "migrate-user" || activation.Status != "failed" ||
		activation.RolledBack == nil || !*activation.RolledBack || activation.CutoverCommittedAt != nil ||
		activation.StartedAt == nil || *activation.StartedAt <= 0 || activation.CompletedAt == nil || *activation.CompletedAt < *activation.StartedAt ||
		str(activation.InputUID) != u.UID || activation.Input["uid"] != u.UID || activation.Input["userSlug"] != str(u.Slug) ||
		activation.Input["source"] != builderLeaseSource || activation.Input["toGatewayId"] != root.GatewayID ||
		!strings.HasPrefix(stringField(activation.Input, "fromGatewayId"), "shared-") ||
		activation.SchedulerHandoffLost != nil || activation.SchedulerHandoffReleased == nil || !*activation.SchedulerHandoffReleased ||
		activation.Output["sharedMoveVersion"] != "1" || activation.Output["targetPodUid"] != b.PodName {
		return false
	}
	return slices.ContainsFunc(activation.Steps, func(v any) bool {
		step := asObject(v)
		return step["name"] == "rollback:unmount-target" && step["status"] == "done"
	})
}

func sharedPathAfterRollback(ops []platformstate.OperationRecord, activation *platformstate.OperationRecord, current *platformstate.GatewayAssignment) bool {
	moves := map[int64]*platformstate.OperationRecord{}
	for i := range ops {
		op := &ops[i]
		if op.CutoverCommittedAt == nil {
			continue
		}
		if *op.CutoverCommittedAt >= *activation.StartedAt && *op.CutoverCommittedAt < *activation.CompletedAt {
			return false
		}
		if *op.CutoverCommittedAt < *activation.CompletedAt {
			continue
		}
		if !successfulMove(op, current.UID, current.Slug) {
			return false
		}
		n, ok := integer(asObject(op.SchedulerHandoff["forwardRecovery"])["sourceEpoch"])
		if plannedSharedRestore(op) {
			n, ok = integer(op.Input["expectedSourceEpoch"])
		} else if !flushedEpoch(op, n) {
			return false
		}
		if !ok || n < 0 || n >= int64(current.Epoch) || moves[n] != nil {
			return false
		}
		moves[n] = op
	}
	fromGateway := stringField(activation.Input, "fromGatewayId")
	if len(moves) == 0 {
		return current.GatewayID == fromGateway && current.CreatedAt <= *activation.StartedAt
	}
	startEpoch := int64(current.Epoch) - int64(len(moves))
	if startEpoch < 0 {
		return false
	}
	prevGateway := fromGateway
	prevCompleted := *activation.CompletedAt
	var last *platformstate.OperationRecord
	for epoch := startEpoch; epoch < int64(current.Epoch); epoch++ {
		op := moves[epoch]
		if op == nil || *op.StartedAt < prevCompleted || stringField(op.Input, "fromGatewayId") != prevGateway || !strings.HasPrefix(stringField(op.Input, "toGatewayId"), "shared-") {
			return false
		}
		prevGateway, prevCompleted, last = stringField(op.Input, "toGatewayId"), *op.CompletedAt, op
	}
	return last != nil && last.Input["toGatewayId"] == current.GatewayID && assignmentMatchesFinalMove(last, current)
}

func successfulMove(op *platformstate.OperationRecord, uid, slug string) bool {
	return op != nil && stringField(op.Input, "fromGatewayId") != "" && stringField(op.Input, "toGatewayId") != "" && op.Input["fromGatewayId"] != op.Input["toGatewayId"] &&
		op.Kind == "migrate-user" && op.Status == "succeeded" && str(op.InputUID) == uid && op.Input["uid"] == uid && op.Input["userSlug"] == slug &&
		op.CancellationRequestedAt == nil && op.SupersededBy == nil && op.Error == nil && (op.RolledBack == nil || !*op.RolledBack) &&
		op.StartedAt != nil && *op.StartedAt > 0 && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt >= *op.StartedAt && op.CompletedAt != nil && *op.CompletedAt >= *op.CutoverCommittedAt
}

func completedBuilderMove(op *platformstate.OperationRecord, u *platformstate.PlatformUserRecord) bool {
	if !successfulMove(op, u.UID, str(u.Slug)) || op.Input["source"] != builderLeaseSource || op.SchedulerHandoffLost != nil || op.SchedulerHandoffReleased == nil {
		return false
	}
	h := op.SchedulerHandoff
	tail, ok := strings.CutPrefix(stringField(h, "migrationId"), "mig-"+op.ID+":scheduler:")
	return ok && schedulerClaim.MatchString(tail) && strings.HasSuffix(tail, fmt.Sprintf(":claim:%d", *op.StartedAt)) && h["uid"] == u.UID && h["slug"] == str(u.Slug) &&
		h["fromGatewayId"] == op.Input["fromGatewayId"] && h["toGatewayId"] == op.Input["toGatewayId"]
}

func sameReturnedComputer(u *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord, b middleware.BoundTenant, activation, returned *platformstate.OperationRecord) bool {
	// Go records the VM endpoint in both operations and closes both handoffs.
	if *activation.SchedulerHandoffReleased || *returned.SchedulerHandoffReleased {
		return *activation.SchedulerHandoffReleased && *returned.SchedulerHandoffReleased &&
			activation.Output["sharedMoveVersion"] == "1" && returned.Output["sharedMoveVersion"] == "1" &&
			activation.Output["targetPodUid"] == b.PodName && returned.Output["sourcePodUid"] == b.PodName
	}
	// TypeScript kept both handoffs unreleased and recorded VM and disk
	// custody on the retirement fence. This proof does not clear that fence.
	r, disk := u.Fences.PendingNativeSchedulerRetirement, u.Home.HomeDisk
	completed, ok := integer(r["completedAt"])
	return ok && completed >= *returned.CutoverCommittedAt && completed <= *returned.CompletedAt && len(activation.Output) == 0 && len(returned.Output) == 1 && len(asObject(returned.Output["nativeSourcePark"])) == 1 &&
		r["uid"] == u.UID && r["slug"] == str(u.Slug) && r["sourceGatewayId"] == b.GatewayID && r["sharedGatewayId"] == returned.Input["toGatewayId"] &&
		r["returnOperationId"] == returned.ID && r["migrationId"] == returned.SchedulerHandoff["migrationId"] && sameInt(r["cutoverCommittedAt"], *returned.CutoverCommittedAt) &&
		r["instanceId"] == b.PodUID && stringField(r, "zone") != "" && r["zone"] == rt.VM["zone"] && stringField(r, "instanceName") != "" && r["instanceName"] == rt.VM["instanceName"] &&
		stringField(r, "homeDiskId") != "" && r["homeDiskId"] == disk["id"] && stringField(r, "homeDiskSource") != "" && r["homeDiskSource"] == disk["source"]
}

func flushedEpoch(op *platformstate.OperationRecord, epoch int64) bool {
	f := asObject(op.SchedulerHandoff["forwardRecovery"])
	return f["phase"] == "source-flushed" && sameInt(f["sourceEpoch"], epoch)
}

func provisioningLease(u *platformstate.PlatformUserRecord, a *platformstate.IsolatedGatewayAllocation, root *platformstate.GatewayRoot, current *platformstate.GatewayAssignment) bool {
	l := u.ActivationLease
	return l["leaseId"] == a.LeaseID && sameInt(l["generation"], int64(a.Generation)) &&
		l["targetGatewayId"] == root.GatewayID && l["sourceGatewayId"] == current.GatewayID &&
		sameInt(l["sourceAssignmentEpoch"], int64(current.Epoch)) &&
		(l["builderSlug"] == str(u.Slug) || l["builderSlug"] == nil) &&
		l["status"] == "provisioning" && l["activatingAt"] == nil && l["activationOperationId"] == nil && l["activeAt"] == nil
}

func plannedSharedRestore(op *platformstate.OperationRecord) bool {
	return op.Input["durableRebuild"] == true && asObject(op.Input["plannedSharedRestore"]) != nil
}

func assignmentMatchesFinalMove(last *platformstate.OperationRecord, current *platformstate.GatewayAssignment) bool {
	if !plannedSharedRestore(last) {
		return *last.CutoverCommittedAt == current.CreatedAt
	}
	attempt := last.RestoreAttempt
	dispatchedAt, ok := integer(attempt["dispatchedAt"])
	return ok && dispatchedAt > 0 && dispatchedAt <= *last.CutoverCommittedAt &&
		current.CreatedAt == dispatchedAt &&
		attempt["phase"] == "acknowledged" &&
		sameInt(attempt["acknowledgedAt"], *last.CutoverCommittedAt) &&
		attempt["operationId"] == last.ID &&
		attempt["uid"] == current.UID &&
		attempt["slug"] == current.Slug &&
		attempt["gatewayId"] == current.GatewayID &&
		attempt["fromGatewayId"] == last.Input["fromGatewayId"] &&
		sameInt(attempt["assignmentEpoch"], int64(current.Epoch)) &&
		attempt["freshRuntimeStores"] == true
}

// Reject forks and gaps between the returned assignment and the current
// one. A planned Shared restore pins its epoch in the operation input.
func sharedPath(ops []platformstate.OperationRecord, returned *platformstate.OperationRecord, current *platformstate.GatewayAssignment, epoch int64) bool {
	moves := map[int64]*platformstate.OperationRecord{}
	for i := range ops {
		op := &ops[i]
		if op.ID == returned.ID || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt < *returned.CutoverCommittedAt {
			continue
		}
		if !successfulMove(op, current.UID, current.Slug) {
			return false
		}
		n, ok := integer(asObject(op.SchedulerHandoff["forwardRecovery"])["sourceEpoch"])
		if plannedSharedRestore(op) {
			n, ok = integer(op.Input["expectedSourceEpoch"])
		} else if !flushedEpoch(op, n) {
			return false
		}
		if !ok || n < epoch || n >= int64(current.Epoch) || moves[n] != nil {
			return false
		}
		moves[n] = op
	}
	last := returned
	for ; epoch < int64(current.Epoch); epoch++ {
		op := moves[epoch]
		if op == nil || *op.StartedAt < *last.CompletedAt || op.Input["fromGatewayId"] != last.Input["toGatewayId"] || !strings.HasPrefix(stringField(op.Input, "toGatewayId"), "shared-") {
			return false
		}
		last = op
	}
	return epoch == int64(current.Epoch) && last.Input["toGatewayId"] == current.GatewayID && assignmentMatchesFinalMove(last, current)
}

// A rebuild replaces the guest within an existing allocation. Cancelled
// requests can consume generations after the return. Follow the promoted
// assignment through its exact return and every intervening Shared move.
func completedRebuildReturn(op *platformstate.OperationRecord, ops []platformstate.OperationRecord, current *platformstate.GatewayAssignment, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, b middleware.BoundTenant) bool {
	if !successfulMove(op, u.UID, current.Slug) || op.Input["source"] != "operator-durable-rebuild" || op.Input["durableRebuild"] != true ||
		str(op.GatewayID) != root.GatewayID || op.Input["toGatewayId"] != root.GatewayID || op.Input["targetInstanceId"] != b.PodUID ||
		op.Output["rebuildVersion"] != "1" || op.Output["phase"] != "complete" || !releasedAtCompletion(op) ||
		rt.VMHome["durableRebuildRetiredHome"] != nil || u.Fences.PendingNativeSchedulerRetirement != nil {
		return false
	}
	from, source := stringField(op.Input, "fromGatewayId"), stringField(op.Input, "sourceInstanceId")
	c, attempt, h := asObject(rt.VMHome["durableRebuildCandidate"]), op.RestoreAttempt, op.SchedulerHandoff
	epoch, ok := integer(op.Input["expectedSourceEpoch"])
	if !ok || epoch < 0 || epoch >= int64(current.Epoch)-1 || !numericID.MatchString(source) || source == b.PodUID || op.Input["sourcePodUid"] != nil ||
		h["migrationId"] != "mig-"+op.ID || h["uid"] != u.UID || h["slug"] != current.Slug || h["fromGatewayId"] != from || h["toGatewayId"] != root.GatewayID || h["stageAfterCutover"] != true ||
		c["phase"] != "promoted" || c["uid"] != u.UID || c["instanceId"] != b.PodUID || c["sourceGatewayId"] != from || !sameInt(c["sourceAssignmentEpoch"], epoch) {
		return false
	}
	scope, promotion := asObject(attempt["rebuildActivationScope"]), asObject(attempt["durableRebuildHomePromotion"])
	gen, ok := integer(scope["generation"])
	dispatched, valid := integer(attempt["dispatchedAt"])
	disk := u.Home.HomeDisk
	if !ok || gen < 1 || gen >= int64(root.Allocation.Generation) || scope["status"] != "active" || scope["targetGatewayId"] != from || stringField(scope, "leaseId") == "" || scope["leaseId"] == root.Allocation.LeaseID ||
		!valid || dispatched < *op.StartedAt || dispatched > *op.CutoverCommittedAt || attempt["operationId"] != op.ID || attempt["phase"] != "acknowledged" ||
		attempt["uid"] != u.UID || attempt["slug"] != current.Slug || attempt["gatewayId"] != root.GatewayID || attempt["fromGatewayId"] != from ||
		!sameInt(attempt["assignmentEpoch"], epoch+1) || !sameInt(attempt["acknowledgedAt"], *op.CutoverCommittedAt) ||
		attempt["freshRuntimeStores"] != true || asObject(attempt["freshRuntimeStoreReceipt"])["podUid"] != b.PodUID ||
		promotion["sourceInstanceId"] != source || promotion["targetInstanceId"] != b.PodUID || stringField(disk, "id") == "" || stringField(disk, "source") == "" ||
		!sameRecoveryValue(promotion["targetHome"], disk) || !sameRecoveryValue(c["home"], disk) {
		return false
	}
	returnID := fmt.Sprintf("builder-return-%s-g%d", root.GatewayID, gen)
	var ret *platformstate.OperationRecord
	for i := range ops {
		if ops[i].ID == returnID {
			ret = &ops[i]
		}
	}
	if !completedBuilderMove(ret, u) || !releasedAtCompletion(ret) || *ret.StartedAt < *op.CompletedAt ||
		ret.Input["fromGatewayId"] != root.GatewayID || !strings.HasPrefix(stringField(ret.Input, "toGatewayId"), "shared-") ||
		ret.Output["sharedMoveVersion"] != "1" || ret.Output["sourcePodUid"] != b.PodName || ret.Output["returnInstance"] != b.PodUID ||
		asObject(ret.Output["nativeSourcePark"])["parked"] != "suspended" || !flushedEpoch(ret, epoch+1) ||
		!sameInt(rt.VMHome["checkpointAcknowledgedAt"], *ret.CutoverCommittedAt) || asObject(rt.VMHome["lastCheckpoint"])["instanceId"] != b.PodUID {
		return false
	}
	for _, other := range ops {
		if other.ID != op.ID && other.CutoverCommittedAt != nil && *other.CutoverCommittedAt >= *op.CutoverCommittedAt && *other.CutoverCommittedAt < *ret.CutoverCommittedAt {
			return false
		}
	}
	return sharedPath(ops, ret, current, epoch+2)
}

func releasedAtCompletion(op *platformstate.OperationRecord) bool {
	return op.SchedulerHandoffLost == nil && op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased &&
		op.SchedulerHandoffReleasedAt != nil && *op.SchedulerHandoffReleasedAt == *op.CompletedAt
}
