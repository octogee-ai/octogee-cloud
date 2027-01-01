package adminapi

import (
	"context"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// A newer lease may still await a target or return to parked without one.
// Only the old allocation, never the missing lease target, can identify the
// stalled background work. The caller has already checked the serving owner,
// migration fences and Shared replacement pair in this transaction.
func staleDrainPrewarm(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, op platformstate.OperationRecord, source platformstate.GatewayAssignment, paired bool) (bool, error) {
	id := ptrStringValue(op.GatewayID)
	l := u.ActivationLease
	gen, ok := parseJSONNumberInt64(op.Input["generation"])
	current, valid := parseJSONNumberInt64(l["generation"])
	if id == "" || !UntouchedBackgroundPrewarm(op, id) || op.Input["gatewayId"] != id ||
		op.Input["environmentRollout"] != true || op.Input["uid"] != u.UID || ptrStringValue(op.InputUID) != u.UID ||
		!ok || gen < 1 || !valid || current <= gen ||
		l["targetGatewayId"] != nil || l["pendingDemand"] != nil || asString(l["leaseId"]) == "" ||
		!resumablePark(op) || rollbackNumber(op.StallPark["parkedAt"]) < op.CreatedAt || op.StallPark["reason"] != "repeated-failure" ||
		!attemptHistoryNeverRanSteps(op.AttemptHistory) || op.LastResumedAt != nil {
		return false, nil
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil || !ParkedCandidate(root, u, u.UID) || root.DesiredStatus != "paused" || root.LiveRelease == nil ||
		root.DesiredRelease < *root.LiveRelease ||
		ptrStringValue(root.BuilderSlug) != ptrStringValue(u.Slug) || root.Allocation.EphemeralHomeGiB != nil ||
		int64(root.Allocation.Generation) != gen || strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
		asString(u.Home.HomeDisk["id"]) == "" || len(u.Home.HomeErasure) != 0 {
		return false, err
	}
	requested := l["status"] == "requested"
	switch {
	case requested:
		// Preserve the wake request. Normal Shared cutover rebinds it to the
		// new source. Legacy unbound requests cannot establish this authority.
		if !paired || source.SharedSurgeForwardRecovery != nil || l["sourceGatewayId"] != source.GatewayID ||
			rollbackNumber(l["sourceAssignmentEpoch"]) != int64(source.Epoch) || root.DesiredRelease != *root.LiveRelease ||
			root.LatestRelease < root.DesiredRelease || root.UpdatedBy == "" || op.Attempts == nil || *op.Attempts < 1 ||
			len(op.AttemptHistory) != *op.Attempts || op.LastProgressAt != nil || op.ResumeCount != nil ||
			!sourceSHAPattern.MatchString(asString(op.Input["sourceSha"])) {
			return false, nil
		}
	case l["status"] != "parked" || root.LatestRelease != root.DesiredRelease:
		return false, nil
	}
	occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil || len(occupants) != 0 {
		return false, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil || !CurrentBuilderHome(root, rt, u) || ptrStringValue(rt.Runtime) != "gce-vm" ||
		rt.VM["status"] != "SUSPENDED" || asString(rt.VM["instanceId"]) == "" || rt.Release != *root.LiveRelease ||
		rt.VMStopOnPark != nil || !rt.VMOwnedBy(u.UID, *u.Slug) {
		return false, err
	}

	// At a settled release the untouched update has no rollback receipt. Require
	// the same idle VM custody as for a rolled-back retry in either case.
	if requested && (rollbackNumber(rt.VMInstance["replicas"]) != 0 || rt.VMHome["checkpointRequestedAt"] != nil ||
		rt.VMHome["parkRequestedAt"] != nil || rt.VMHome["returnOperationId"] != nil) {
		return false, nil
	}

	// Separately queued deployments or rollbacks may have advanced desiredRelease.
	// Leave them pending and never claim the suspended guest installed a newer release.
	ops, err := tx.Journal.ListOperationsByGateway(ctx, id, 0)
	if err != nil {
		return false, err
	}
	needsRollbackProof := requested && root.LatestRelease > root.DesiredRelease
	rollbackConfirmed := false
	needsRoll := root.DesiredRelease != *root.LiveRelease
	for _, other := range ops {
		if needsRollbackProof && other.ID == root.UpdatedBy {
			rollbackConfirmed = rolledBackDrainRetry(other, op, root, rt, u, source)
		}
		if other.ID == op.ID || other.Status != "pending" && other.Status != "running" {
			continue
		}
		targetRel := rollbackNumber(other.Input["targetRelease"])
		if root.DesiredRelease == *root.LiveRelease || other.Kind != "rollout" || other.Status != "pending" || other.Input["gatewayId"] != id ||
			targetRel <= int64(*root.LiveRelease) || targetRel > int64(root.DesiredRelease) || other.StartedAt != nil ||
			other.FirstStartedAt != nil || other.CompletedAt != nil || other.CancellationRequestedAt != nil ||
			other.Attempts != nil || other.LastProgressAt != nil || len(other.AttemptHistory) != 0 || other.Error != nil ||
			other.SupersededBy != nil || other.StallPark != nil || len(other.Steps)+len(other.Output)+len(other.Progress) != 0 {
			return false, nil
		}
		if targetRel == int64(root.DesiredRelease) {
			needsRoll = false
		}
	}
	return !needsRoll && (!needsRollbackProof || rollbackConfirmed), nil
}

// A higher latest release can be history rather than a queued rollout. Accept
// only an identical, unstarted retry of the update that parked this exact VM
// back at its live release. This is not evidence that the guest is healthy.
func rolledBackDrainRetry(prior, retry platformstate.OperationRecord, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, source platformstate.GatewayAssignment) bool {
	out := prior.Output
	disks := rebuildMap(out["guestDisks"])
	return prior.Kind == "prewarm-gateway" && prior.Status == "failed" && prior.RolledBack != nil && *prior.RolledBack &&
		prior.CompletedAt != nil && *prior.CompletedAt <= retry.CreatedAt && prior.StartedAt != nil && *prior.StartedAt <= *prior.CompletedAt &&
		ptrStringValue(prior.GatewayID) == root.GatewayID && ptrStringValue(prior.InputUID) == owner.UID &&
		reflect.DeepEqual(prior.Input, retry.Input) &&
		out["retainedVersion"] == "1" && out["prewarmState"] == "parked" && out["sourceGatewayId"] == source.GatewayID &&
		rollbackNumber(out["sourceAssignmentEpoch"]) == int64(source.Epoch) && rollbackNumber(out["release"]) == int64(root.LatestRelease) &&
		rollbackNumber(out["previousRelease"]) == int64(rt.Release) && out["previousInstanceId"] == rt.VM["instanceId"] &&
		out["instanceId"] == rt.VM["instanceId"] &&
		disks["homeDiskId"] == owner.Home.HomeDisk["id"] && positiveIdentity.MatchString(asString(disks["bootDiskId"])) &&
		disks["bootDiskId"] != disks["homeDiskId"]
}
