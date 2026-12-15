package adminapi

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// FrozenReturn permits wake checks only. The VM agent reports both paused
// containers as not running. The last frozen sample never attests readiness.
func FrozenReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64) (bool, error) {
	if root == nil || rt == nil || owner == nil || owner.Gateway == nil || owner.UID == "" || ptrStringValue(owner.Slug) == "" ||
		root.GatewayID != rt.GatewayID || root.GatewayClass != "isolated" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
		root.LiveRelease == nil || *root.LiveRelease != rt.Release || root.Allocation == nil || root.Allocation.ClaimedByUID != owner.UID ||
		ptrStringValue(root.OwnerUID) != owner.UID || ptrStringValue(root.BuilderSlug) != *owner.Slug ||
		rt.VMInstance["ownerUid"] != owner.UID || rt.VMInstance["builderSlug"] != *owner.Slug ||
		rt.VMStopOnPark != nil || rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil ||
		rt.VMImages["instanceId"] != rt.VM["instanceId"] {
		return false, nil
	}
	stopped := rt.VM["status"] == "TERMINATED"
	if stopped {
		if owner.Fences.PendingNativeSchedulerRetirement == nil {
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
	if !ok || !valid || !observed || !completed || done > now || boot > now || at < ack || at > now {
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
		if op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != ack || op.Input["fromGatewayId"] != root.GatewayID {
			continue
		}
		if stopped {
			receipt := owner.Fences.PendingNativeSchedulerRetirement
			if receipt["returnOperationId"] != op.ID || receipt["instanceId"] != rt.VM["instanceId"] || receipt["instanceName"] != rt.VM["instanceName"] || receipt["zone"] != rt.VM["zone"] {
				return false, nil
			}
		}
		if found || op.StartedAt == nil || *op.StartedAt > ack || op.CompletedAt == nil || *op.CompletedAt < done || *op.CompletedAt > now || op.Input["toGatewayId"] != owner.Gateway.GatewayID || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || !vmhealth.ReturnParkMatches(rt, op, owner) || vmhealth.ReturnCheckpointBlocked(rt, op) {
			return false, nil
		}
		found = true
	}
	return found, nil
}
