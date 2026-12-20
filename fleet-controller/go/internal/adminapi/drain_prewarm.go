package adminapi

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// A later lease can return to parked without ever allocating a computer.
// Only the old allocation, never the missing lease target, can identify the
// stalled background work. The caller has already checked the serving owner,
// migration fences and Shared replacement pair in this transaction.
func staleDrainPrewarm(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, op platformstate.OperationRecord) (bool, error) {
	id := ptrStringValue(op.GatewayID)
	l := u.ActivationLease
	gen, ok := parseJSONNumberInt64(op.Input["generation"])
	current, valid := parseJSONNumberInt64(l["generation"])
	if id == "" || !UntouchedBackgroundPrewarm(op, id) || op.Input["gatewayId"] != id ||
		op.Input["environmentRollout"] != true || op.Input["uid"] != u.UID || ptrStringValue(op.InputUID) != u.UID ||
		!ok || gen < 1 || !valid || current <= gen || l["status"] != "parked" ||
		l["targetGatewayId"] != nil || l["pendingDemand"] != nil || asString(l["leaseId"]) == "" ||
		!resumablePark(op) || rollbackNumber(op.StallPark["parkedAt"]) < op.CreatedAt || op.StallPark["reason"] != "repeated-failure" ||
		!attemptHistoryNeverRanSteps(op.AttemptHistory) || op.LastResumedAt != nil {
		return false, nil
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil || !ParkedCandidate(root, u, u.UID) || root.DesiredStatus != "paused" || root.LiveRelease == nil ||
		root.LatestRelease != root.DesiredRelease || root.DesiredRelease < *root.LiveRelease ||
		ptrStringValue(root.BuilderSlug) != ptrStringValue(u.Slug) || root.Allocation.EphemeralHomeGiB != nil ||
		int64(root.Allocation.Generation) != gen || root.Allocation.LeaseID == "" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
		asString(u.Home.HomeDisk["id"]) == "" || len(u.Home.HomeErasure) != 0 {
		return false, err
	}
	occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil || len(occupants) != 0 {
		return false, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil || !CurrentBuilderHome(root, rt, u) || ptrStringValue(rt.Runtime) != "gce-vm" ||
		rt.VM["status"] != "SUSPENDED" || asString(rt.VM["instanceId"]) == "" || rt.Release != *root.LiveRelease ||
		rt.VMStopOnPark != nil || rt.VMInstance["ownerUid"] != u.UID || rt.VMInstance["builderSlug"] != *u.Slug {
		return false, err
	}

	// Separately queued deployments or rollbacks may have advanced desiredRelease.
	// Leave them pending and never claim the suspended guest installed a newer release.
	ops, err := tx.Journal.ListOperationsByGateway(ctx, id, 0)
	if err != nil {
		return false, err
	}
	needsRoll := root.DesiredRelease != *root.LiveRelease
	for _, other := range ops {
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
	return !needsRoll, nil
}
