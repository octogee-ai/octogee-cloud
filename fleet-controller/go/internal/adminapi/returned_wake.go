package adminapi

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// FrozenReturn permits wake checks only. The VM agent reports both paused
// containers as not running. The last frozen sample never attests readiness.
func FrozenReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64) (bool, error) {
	return FrozenPrewarmReturn(ctx, tx, root, rt, owner, now, "")
}

// FrozenPrewarmReturn also accepts one proven Shared drain after a suspended
// operator return. Only the paired prewarm carries the original return ID.
func FrozenPrewarmReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64, operatorReturn string) (bool, error) {
	if root == nil || rt == nil || owner == nil || owner.Gateway == nil || owner.UID == "" || ptrStringValue(owner.Slug) == "" ||
		root.GatewayID != rt.GatewayID || root.GatewayClass != "isolated" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
		root.LiveRelease == nil || *root.LiveRelease != rt.Release || root.Allocation == nil || root.Allocation.ClaimedByUID != owner.UID ||
		ptrStringValue(root.OwnerUID) != owner.UID || ptrStringValue(root.BuilderSlug) != *owner.Slug ||
		rt.VMInstance["ownerUid"] != owner.UID || rt.VMInstance["builderSlug"] != *owner.Slug ||
		rt.VMStopOnPark != nil || !CurrentBuilderHome(root, rt, owner) ||
		rt.VMImages["instanceId"] != rt.VM["instanceId"] {
		return false, nil
	}
	stopped := rt.VM["status"] == "TERMINATED"
	if stopped {
		if owner.Fences.PendingNativeSchedulerRetirement == nil || owner.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
			return false, nil
		}
		valid, err := ConfirmedSchedulerRetirement(ctx, tx, *owner)
		if err != nil || !valid {
			return false, err
		}
	} else if rt.VMBootRecovery["ready"] != false || vmhealth.SuspendedCheckpointBlocked(rt) {
		return false, nil
	}
	ack, ok := parseJSONNumberInt64(rt.VMHome["checkpointAcknowledgedAt"])
	at, valid := parseJSONNumberInt64(rt.VMImages["observedAt"])
	boot, observed := parseJSONNumberInt64(rt.VMBootRecovery["observedAt"])
	last, _ := rt.VMHome["lastCheckpoint"].(map[string]any)
	done, completed := parseJSONNumberInt64(last["completedAt"])
	floor, missed := ack, false
	if stopped {
		cutover, set := parseJSONNumberInt64(owner.Fences.PendingNativeSchedulerRetirement["cutoverCommittedAt"])
		missed = set && (!ok || cutover != ack)
		ok, ack, floor, completed = set, cutover, cutover, completed || missed
		if missed {
			var started bool
			floor, started = parseJSONNumberInt64(rt.VM["startedAt"])
			ok = ok && started
		}
	}
	if !ok || !valid || !observed || !completed || done > now || boot > now || at < floor || at > now {
		return false, nil
	}
	release, err := tx.Gateways.GetRelease(ctx, root.GatewayID, *root.LiveRelease)
	if err != nil || release == nil || release.PayloadHash != helm.CanonicalFingerprint(release.Payload) ||
		!sourceSHAPattern.MatchString(asString(release.Payload["openclawSourceSha"])) ||
		!guestImageState(rt, release.Payload, false) && !guestImageProof(rt, release.Payload) {
		return false, err
	}
	// Reallocation replaces root.updatedBy, so resolve the receipt by the
	// original owner's cutover time and require a single matching migration.
	ops, err := tx.Journal.ListOperationsForUID(ctx, owner.UID, "migrate-user", []string{"succeeded"})
	if err != nil {
		return false, err
	}
	found := false
	for i := range ops {
		op := &ops[i]
		if op.CutoverCommittedAt == nil || op.Input["fromGatewayId"] != root.GatewayID {
			continue
		}
		legacy := !stopped && *op.CutoverCommittedAt > ack && owner.Fences.PendingNativeSchedulerRetirement["returnOperationId"] == op.ID
		if *op.CutoverCommittedAt != ack && !legacy {
			continue
		}
		if stopped {
			receipt := owner.Fences.PendingNativeSchedulerRetirement
			park, _ := op.Output["nativeSourcePark"].(map[string]any)
			if !positiveIdentity.MatchString(asString(park["bootDiskId"])) || !positiveIdentity.MatchString(asString(park["bootImageId"])) {
				return false, nil
			}
			if receipt["returnOperationId"] != op.ID || receipt["instanceId"] != rt.VM["instanceId"] || receipt["instanceName"] != rt.VM["instanceName"] || receipt["zone"] != rt.VM["zone"] {
				return false, nil
			}
		}
		if op.Input["toGatewayId"] != owner.Gateway.GatewayID {
			if !stopped && (legacy || operatorReturn == "" || op.ID != operatorReturn || ptrStringValue(op.Origin) != "operator" ||
				op.Input["source"] != nil || op.SupersededBy != nil || owner.OpenClaw.ManagedBy != "operator" ||
				owner.Fences.PendingNativeSchedulerRetirement != nil || root.Allocation.Generation < 2 || !strings.HasPrefix(root.Allocation.LeaseID, "operator-")) {
				return false, nil
			}
			valid, err := movedAfterReturn(ctx, tx, owner, op, !stopped)
			if err != nil || !valid {
				return false, err
			}
		}
		if missed && !vmhealth.ReturnCheckpointMissed(rt, op) {
			return false, nil
		}
		if found || op.StartedAt == nil || *op.StartedAt > ack || op.CompletedAt == nil || *op.CompletedAt < done || *op.CompletedAt > now || !legacy && (op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased) || !vmhealth.ReturnParkMatches(rt, op, owner) {
			return false, nil
		}
		if legacy {
			valid, err := legacySuspendedReturn(ctx, tx, root, rt, owner, op, ack, done, now)
			if err != nil || !valid {
				return false, err
			}
		} else if vmhealth.ReturnCheckpointBlocked(rt, op) {
			if !stopped {
				return false, nil
			}
			valid, err := rolledBackColdStart(ctx, tx, owner, root, rt)
			if err != nil || !valid {
				return false, err
			}
		}
		found = true
	}
	return found, nil
}

// A paired Shared drain may have moved the owner since the return. Require
// the current serving assignment to name that completed, direct relocation.
func movedAfterReturn(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, prior *platformstate.OperationRecord, operatorPrewarm bool) (bool, error) {
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, u.UID)
	if err != nil || len(rows) != 1 {
		return false, err
	}
	a := rows[0]
	if a.State != "serving" || a.Slug != ptrStringValue(u.Slug) || a.GatewayID != u.Gateway.GatewayID || a.Source != "migrate-user" || a.UpdatedByOperationID == nil || a.SharedSurgeForwardRecovery != nil {
		return false, nil
	}
	move, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
	if err != nil || move == nil {
		return false, err
	}
	if operatorPrewarm {
		// The return and the drain must account for exactly two epochs.
		previous := rebuildMap(prior.SchedulerHandoff["forwardRecovery"])
		if a.Epoch < 2 || previous["phase"] != "source-flushed" || previous["sourceEpoch"] != float64(a.Epoch-2) ||
			ptrStringValue(move.Origin) != "automatic" || ptrStringValue(move.CreatedBy) != placementActor || ptrStringValue(move.GatewayID) != a.GatewayID ||
			move.SupersededBy != nil || move.CancellationRequestedAt != nil || move.CompletedAt == nil || move.CutoverCommittedAt == nil || *move.CutoverCommittedAt != a.UpdatedAt {
			return false, nil
		}
		switch {
		case move.Output["sharedMoveVersion"] == "1" && move.Input["durableRebuild"] == nil:
			f := rebuildMap(move.SchedulerHandoff["forwardRecovery"])
			if f["phase"] != "source-flushed" || f["sourceEpoch"] != float64(a.Epoch-1) {
				return false, nil
			}
		case move.Output["sharedRebuildVersion"] == "1" && move.Input["durableRebuild"] == true:
			if move.Output["phase"] != "complete" || move.Input["plannedSharedRestore"] == nil || move.Input["expectedSourceEpoch"] != float64(a.Epoch-1) {
				return false, nil
			}
		default:
			return false, nil
		}
	}
	return move.Kind == "migrate-user" && move.Status == "succeeded" && move.Input["source"] == placementSource &&
		ptrStringValue(move.InputUID) == u.UID && move.Input["uid"] == u.UID && move.Input["userSlug"] == a.Slug &&
		move.Input["fromGatewayId"] == prior.Input["toGatewayId"] && move.Input["toGatewayId"] == a.GatewayID &&
		prior.CompletedAt != nil && move.CutoverCommittedAt != nil && *move.CutoverCommittedAt >= *prior.CompletedAt &&
		move.SchedulerHandoffReleased != nil && *move.SchedulerHandoffReleased, nil
}

// A failed cold start may leave the last legitimate held sample older than
// the boot. Only retry the exact prior guest, unchanged sample and disks.
func rolledBackColdStart(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) (bool, error) {
	op, err := tx.Journal.GetOperation(ctx, root.UpdatedBy)
	if err != nil || op == nil {
		return false, err
	}
	out := op.Output
	return op.Kind == "prewarm-gateway" && op.Status == "failed" && op.RolledBack != nil && *op.RolledBack &&
		ptrStringValue(op.InputUID) == u.UID && ptrStringValue(op.GatewayID) == root.GatewayID &&
		out["prewarmState"] == "parked" && out["previousInstanceId"] == rt.VM["instanceId"] &&
		out["stoppedReturn"] == helm.CanonicalFingerprint(u.Fences.PendingNativeSchedulerRetirement) &&
		out["priorBootSample"] == helm.CanonicalFingerprint(rt.VMBootRecovery) &&
		out["priorImages"] == helm.CanonicalFingerprint(rt.VMImages) &&
		rollbackNumber(out["previousRelease"]) == int64(rt.Release) &&
		rollbackNumber(out["rollbackBootAt"]) == rollbackNumber(rt.VM["startedAt"]), nil
}
