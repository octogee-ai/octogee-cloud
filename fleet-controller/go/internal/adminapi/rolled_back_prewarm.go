package adminapi

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

// RolledBackPrewarm returns the timed-out update that last touched a suspended
// or stopped computer. The next update may boot that guest again, whichever
// release the timed-out one left installed. It never permits a customer wake.
func RolledBackPrewarm(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64) (*platformstate.OperationRecord, error) {
	return rolledBackPrewarm(ctx, tx, root, rt, owner, now, "")
}

// RolledBackBeforeRetirement returns the timed-out update that last touched a
// computer before its gateway was claimed for retirement. The claim replaces
// the gateway's status and last writer, so it judges the gateway without it.
func RolledBackBeforeRetirement(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord) (*platformstate.OperationRecord, error) {
	claim := root.RetirementClaim
	id := asString(claim["operationId"])
	ops, err := tx.Journal.ListOperationsByGateway(ctx, root.GatewayID, 0)
	if err != nil {
		return nil, err
	}
	var last *platformstate.OperationRecord
	for i, op := range ops {
		if op.ID != id && op.StartedAt != nil && (last == nil || *op.StartedAt > *last.StartedAt) {
			last = &ops[i]
		}
	}
	if last == nil || last.CompletedAt == nil || rollbackNumber(rt.VM["startedAt"]) > *last.CompletedAt {
		return nil, nil
	}
	parked := *root
	parked.DesiredStatus, parked.UpdatedBy, parked.RetirementClaim = asString(claim["previousDesiredStatus"]), last.ID, nil
	return rolledBackPrewarm(ctx, tx, &parked, rt, owner, rollbackNumber(claim["claimedAt"]), id)
}

func rolledBackPrewarm(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64, retirement string) (*platformstate.OperationRecord, error) {
	if rt == nil || !ParkedCandidate(root, owner, owner.UID) || !CurrentBuilderHome(root, rt, owner) ||
		owner.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
		root.DesiredStatus != "paused" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt.Release != root.DesiredRelease ||
		rt.VMInstance["ownerUid"] != owner.UID || rt.VMInstance["builderSlug"] != ptrStringValue(owner.Slug) || rollbackNumber(rt.VMInstance["replicas"]) != 0 ||
		rt.VMStopOnPark != nil ||
		rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil {
		return nil, nil
	}
	var receipt any
	switch rt.VM["status"] {
	case "SUSPENDED":
		if rt.VM["stopReason"] != nil {
			return nil, nil
		}
	case "TERMINATED":
		confirmed, err := ConfirmedSchedulerRetirement(ctx, tx, *owner)
		if err != nil || !confirmed || rt.VM["stopReason"] != "idle" || owner.Fences.PendingNativeSchedulerRetirement == nil {
			return nil, err
		}
		receipt = helm.CanonicalFingerprint(owner.Fences.PendingNativeSchedulerRetirement)
	default:
		return nil, nil
	}
	op, err := tx.Journal.GetOperation(ctx, root.UpdatedBy)
	if err != nil || op == nil {
		return nil, err
	}
	in, out := op.Input, op.Output
	if receipt != nil && rollbackNumber(out["rollbackBootAt"]) != rollbackNumber(rt.VM["startedAt"]) {
		return nil, nil
	}
	disks := rebuildMap(out["guestDisks"])
	instance := asString(rt.VM["instanceId"])
	if op.Kind != "prewarm-gateway" || op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack ||
		op.CancellationRequestedAt != nil || op.SupersededBy != nil || ptrStringValue(op.GatewayID) != root.GatewayID || ptrStringValue(op.InputUID) != owner.UID ||
		in["uid"] != owner.UID || in["gatewayId"] != root.GatewayID || in["mode"] != "guest-release" || in["operatorMove"] != nil ||
		rollbackNumber(in["generation"]) != int64(root.Allocation.Generation) ||
		out["stoppedReturn"] != receipt || out["retainedVersion"] != "1" || out["prewarmState"] != "parked" ||
		!positiveIdentity.MatchString(instance) || out["instanceId"] != instance || out["previousInstanceId"] != instance ||
		rollbackNumber(out["previousRelease"]) != int64(rt.Release) || disks["homeDiskId"] != owner.Home.HomeDisk["id"] ||
		!positiveIdentity.MatchString(asString(disks["homeDiskId"])) || !positiveIdentity.MatchString(asString(disks["bootDiskId"])) || !positiveIdentity.MatchString(asString(disks["bootImageId"])) ||
		op.StartedAt == nil || op.CompletedAt == nil || *op.CompletedAt > now || rollbackNumber(rt.VM["startedAt"]) < *op.StartedAt {
		return nil, nil
	}
	bundle, _, err := tx.Gateways.GetVMRuntime(ctx, root.GatewayID)
	if err != nil || out["rollbackBundleHash"] != helm.CanonicalFingerprint(bundle) {
		return nil, err
	}
	ops, err := tx.Journal.ListOperationsByGateway(ctx, root.GatewayID, 0)
	if err != nil {
		return nil, err
	}
	for _, other := range ops {
		if other.ID != op.ID && other.ID != retirement && other.StartedAt != nil && (other.CompletedAt == nil || *other.CompletedAt > *op.StartedAt) {
			return nil, nil
		}
	}
	return op, nil
}
