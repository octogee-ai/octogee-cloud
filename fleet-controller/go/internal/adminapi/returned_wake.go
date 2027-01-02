package adminapi

import (
	"context"
	"fmt"
	"strconv"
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

// FrozenPrewarmReturn checks the same custody as a wake. Only a paired
// operator prewarm can supply the original operator return ID.
func FrozenPrewarmReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64, operatorReturn string) (bool, error) {
	if root == nil || rt == nil || owner == nil || owner.Gateway == nil || owner.UID == "" || ptrStringValue(owner.Slug) == "" ||
		root.GatewayID != rt.GatewayID || root.GatewayClass != "isolated" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil ||
		root.LiveRelease == nil || *root.LiveRelease != rt.Release || root.Allocation == nil ||
		ptrStringValue(root.OwnerUID) != owner.UID || ptrStringValue(root.BuilderSlug) != *owner.Slug ||
		!rt.VMOwnedBy(owner.UID, *owner.Slug) ||
		rt.VMStopOnPark != nil || !CurrentBuilderHome(root, rt, owner) ||
		rt.VMImages["instanceId"] != rt.VM["instanceId"] {
		return false, nil
	}
	ok, err := frozenReturnMatch(ctx, tx, root, rt, owner, now, operatorReturn)
	if err != nil || ok || operatorReturn != "" || rt.VM["status"] != "SUSPENDED" {
		return ok, err
	}
	return rolledBackActivationPark(ctx, tx, root, rt, owner, now)
}

func frozenReturnMatch(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64, operatorReturn string) (bool, error) {
	stopped := rt.VM["status"] == "TERMINATED"
	prewarmed := false
	if stopped {
		if owner.Fences.PendingNativeSchedulerRetirement == nil || owner.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
			return false, nil
		}
		valid, err := ConfirmedSchedulerRetirement(ctx, tx, *owner)
		if err != nil || !valid {
			return false, err
		}
	} else if rt.VMBootRecovery["ready"] != false {
		return false, nil
	} else if vmhealth.SuspendedCheckpointBlocked(rt) {
		if !suspendedPrewarmCandidate(root, rt, owner, now) {
			return false, nil
		}
		prewarmed = true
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
	} else if prewarmed && (ack <= 0 || last["instanceId"] != rt.VM["instanceId"] || done < ack) {
		return false, nil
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
			freshSuspension := !stopped && !prewarmed
			if legacy {
				return false, nil
			}
			valid, err := movedAfterReturn(ctx, tx, root, owner, op, ops, freshSuspension, operatorReturn)
			if err != nil || !valid {
				return false, err
			}
		}
		if missed && !vmhealth.ReturnCheckpointMissed(rt, op) {
			return false, nil
		}
		parkMatches := vmhealth.ReturnParkMatches(rt, op, owner)
		if !parkMatches && prewarmed && !legacy {
			var err error
			parkMatches, err = prewarmedStoppedReturn(ctx, tx, rt, op, owner)
			if err != nil {
				return false, err
			}
		}
		if found || op.StartedAt == nil || *op.StartedAt > ack || op.CompletedAt == nil || *op.CompletedAt > now || !legacy && (op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased) || !parkMatches {
			return false, nil
		}
		// A suspended guest can publish a later checkpoint during a verified
		// prewarm. Its acknowledgement must still identify this exact return.
		if done > *op.CompletedAt && (!prewarmed || legacy || *op.CompletedAt < ack || rebuildMap(op.Output["nativeSourcePark"])["parked"] != "suspended") {
			return false, nil
		}
		if legacy {
			valid, err := legacySuspendedReturn(ctx, tx, root, rt, owner, op, ack, done, now)
			if err != nil || !valid {
				return false, err
			}
			if prewarmed {
				valid, err = prewarmedSuspendedReturn(ctx, tx, root, rt, owner, release.Payload, op, true, now)
				if err != nil || !valid {
					return false, err
				}
			}
		} else if prewarmed {
			valid, err := prewarmedSuspendedReturn(ctx, tx, root, rt, owner, release.Payload, op, false, now)
			if err != nil || !valid {
				return false, err
			}
		} else if vmhealth.ReturnCheckpointBlocked(rt, op) {
			return false, nil
		}
		found = true
	}
	return found, nil
}

// A Shared rollout can move the owner before the first guest update. Bind
// the suspended return to its own allocation, then prove every later drain.
// ReturnCheckpointBlocked also checks the VM, owner and checkpoint.
func suspendedDrainOrigin(root *platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, op *platformstate.OperationRecord, assignment *platformstate.GatewayAssignment, operatorReturn string) bool {
	a := root.Allocation
	if op.SupersededBy != nil || owner.Fences.PendingNativeSchedulerRetirement != nil {
		return false
	}
	if operatorReturn != "" {
		return op.ID == operatorReturn && ptrStringValue(op.Origin) == "operator" && op.Input["source"] == nil &&
			owner.OpenClaw.ManagedBy == "operator" && a.Generation >= 2 && strings.HasPrefix(a.LeaseID, "operator-")
	}
	if owner.OpenClaw.ManagedBy == "operator" || a.LeaseID == "" || strings.HasPrefix(a.LeaseID, "operator-") ||
		a.ClaimedByUID != owner.UID || a.EphemeralHomeGiB != nil || ptrStringValue(op.Origin) != "automatic" ||
		ptrStringValue(op.CreatedBy) != placementActor || ptrStringValue(op.InputUID) != owner.UID ||
		op.Input["source"] != leaseSource || ptrStringValue(op.GatewayID) == "" || op.Input["toGatewayId"] != *op.GatewayID ||
		op.Error != nil || op.RolledBack != nil && *op.RolledBack {
		return false
	}
	// Prewarm keeps the parked generation. Wake rechecks after allocation;
	// unused leases may have advanced the generation more than once.
	gen, err := strconv.ParseInt(strings.TrimPrefix(op.ID, "builder-return-"+root.GatewayID+"-g"), 10, 64)
	if err != nil || gen < 1 || op.ID != fmt.Sprintf("builder-return-%s-g%d", root.GatewayID, gen) {
		return false
	}
	l := owner.ActivationLease
	if l["status"] != "provisioning" {
		return gen == int64(a.Generation)
	}
	return gen < int64(a.Generation) && root.DesiredStatus == "running" &&
		l["targetGatewayId"] == root.GatewayID && l["leaseId"] == a.LeaseID &&
		rollbackNumber(l["generation"]) == int64(a.Generation) && l["sourceGatewayId"] == assignment.GatewayID &&
		rollbackNumber(l["sourceAssignmentEpoch"]) == int64(assignment.Epoch)
}

// Shared drains may have moved the owner since the return. The current serving
// assignment must name a completed relocation from the return destination, or
// end an unbroken chain of drains with one recorded move for every epoch.
func movedAfterReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, prior *platformstate.OperationRecord, ops []platformstate.OperationRecord, freshSuspension bool, operatorReturn string) (bool, error) {
	row, err := tx.Gateways.StableAssignment(ctx, u.Gateway.GatewayID, u.UID, ptrStringValue(u.Slug))
	if err != nil || row == nil || row.Source != "migrate-user" || row.UpdatedByOperationID == nil {
		return false, err
	}
	if freshSuspension {
		return suspendedDrainOrigin(root, u, prior, row, operatorReturn) && drainedAfterReturn(prior, ops, *row), nil
	}
	move, err := tx.Journal.GetOperation(ctx, *row.UpdatedByOperationID)
	if err != nil || move == nil {
		return false, err
	}
	if move.Input["fromGatewayId"] == prior.Input["toGatewayId"] {
		return relocatedAfter(prior, move, *row), nil
	}
	return drainedAfterReturn(prior, ops, *row), nil
}

func relocatedAfter(prior, move *platformstate.OperationRecord, a platformstate.GatewayAssignment) bool {
	return move.Kind == "migrate-user" && move.Status == "succeeded" && move.Input["source"] == placementSource &&
		ptrStringValue(move.InputUID) == a.UID && move.Input["uid"] == a.UID && move.Input["userSlug"] == a.Slug &&
		move.Input["fromGatewayId"] == prior.Input["toGatewayId"] && move.Input["toGatewayId"] == a.GatewayID &&
		prior.CompletedAt != nil && move.CutoverCommittedAt != nil && *move.CutoverCommittedAt >= *prior.CompletedAt &&
		move.SchedulerHandoffReleased != nil && *move.SchedulerHandoffReleased
}

// The return took the assignment from sourceEpoch to the next epoch. Every later
// epoch must have exactly one drain that starts where the previous move ended.
func drainedAfterReturn(prior *platformstate.OperationRecord, ops []platformstate.OperationRecord, a platformstate.GatewayAssignment) bool {
	returned := rebuildMap(prior.SchedulerHandoff["forwardRecovery"])
	source, ok := parseJSONNumberInt64(returned["sourceEpoch"])
	if !ok || source < 0 || returned["phase"] != "source-flushed" || source+1 >= int64(a.Epoch) {
		return false
	}
	last := prior
	for epoch := source + 1; epoch < int64(a.Epoch); epoch++ {
		var next *platformstate.OperationRecord
		for i := range ops {
			if from, drained := sharedDrainEpoch(&ops[i]); drained && from == epoch {
				if next != nil {
					return false
				}
				next = &ops[i]
			}
		}
		if next == nil {
			return false
		}
		step := a
		step.GatewayID = asString(next.Input["toGatewayId"])
		if !relocatedAfter(last, next, step) {
			return false
		}
		last = next
	}
	return last.ID == *a.UpdatedByOperationID && last.Input["toGatewayId"] == a.GatewayID && *last.CutoverCommittedAt == a.UpdatedAt
}

func sharedDrainEpoch(move *platformstate.OperationRecord) (int64, bool) {
	to := ptrStringValue(move.GatewayID)
	if ptrStringValue(move.Origin) != "automatic" || ptrStringValue(move.CreatedBy) != placementActor || to == "" || move.Input["toGatewayId"] != to ||
		move.SupersededBy != nil || move.CancellationRequestedAt != nil || move.CompletedAt == nil {
		return 0, false
	}
	switch {
	case move.Output["sharedMoveVersion"] == "1" && move.Input["durableRebuild"] == nil:
		f := rebuildMap(move.SchedulerHandoff["forwardRecovery"])
		if f["phase"] != "source-flushed" {
			return 0, false
		}
		return parseJSONNumberInt64(f["sourceEpoch"])
	case move.Output["sharedRebuildVersion"] == "1" && move.Input["durableRebuild"] == true:
		if move.Output["phase"] != "complete" || move.Input["plannedSharedRestore"] == nil {
			return 0, false
		}
		return parseJSONNumberInt64(move.Input["expectedSourceEpoch"])
	}
	return 0, false
}

func suspendedPrewarmCandidate(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64) bool {
	return rt.VM["status"] == "SUSPENDED" && rt.VM["stopReason"] == nil && rollbackNumber(rt.VMInstance["replicas"]) == 0 &&
		rt.VMHome["checkpointRequestedAt"] == nil && rt.VMHome["parkRequestedAt"] == nil && rt.VMHome["returnOperationId"] == nil &&
		owner.OpenClaw.ManagedBy != "operator" && !strings.HasPrefix(root.Allocation.LeaseID, "operator-") &&
		vmhealth.UnavailableBootSample(rt, now)
}

func prewarmedStoppedReturn(ctx context.Context, tx *platformstate.Store, rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord, owner *platformstate.PlatformUserRecord) (bool, error) {
	receipt := owner.Fences.PendingNativeSchedulerRetirement
	park, _ := op.Output["nativeSourcePark"].(map[string]any)
	disk := owner.Home.HomeDisk
	if receipt == nil || park["parked"] != "stopped" || !vmhealth.ReleasedReturnCheckpoint(rt, op) ||
		!positiveIdentity.MatchString(asString(park["bootDiskId"])) || !positiveIdentity.MatchString(asString(park["bootImageId"])) ||
		receipt["returnOperationId"] != op.ID || receipt["instanceId"] != rt.VM["instanceId"] ||
		receipt["instanceName"] != rt.VM["instanceName"] || receipt["zone"] != rt.VM["zone"] ||
		park["instanceName"] != rt.VM["instanceName"] || park["zone"] != rt.VM["zone"] ||
		disk["id"] == nil || disk["source"] == nil || park["homeDiskId"] != disk["id"] || park["homeDiskSource"] != disk["source"] {
		return false, nil
	}
	return ConfirmedSchedulerRetirement(ctx, tx, *owner)
}

// A succeeded guest-release prewarm boots the guest in held prelaunch, where
// boot recovery legitimately reports bundleVersion="unavailable", and suspends
// the verified VM with stopReason cleared. Require the latest completed
// prewarm after the return to match the live guest, images, disks and boot.
func prewarmedSuspendedReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, payload map[string]any, returnOp *platformstate.OperationRecord, legacy bool, now int64) (bool, error) {
	if returnOp == nil || returnOp.CompletedAt == nil || returnOp.CutoverCommittedAt == nil || *returnOp.CutoverCommittedAt <= 0 ||
		returnOp.CancellationRequestedAt != nil || returnOp.SupersededBy != nil {
		return false, nil
	}
	if !legacy {
		ack, ok := parseJSONNumberInt64(rt.VMHome["checkpointAcknowledgedAt"])
		if !ok || ack != *returnOp.CutoverCommittedAt || returnOp.Output["returnInstance"] != rt.VM["instanceId"] ||
			returnOp.Input["fromGatewayId"] != rt.GatewayID || returnOp.Input["uid"] != rt.VMInstance["ownerUid"] ||
			returnOp.Input["userSlug"] != rt.VMInstance["builderSlug"] || returnOp.Input["source"] != leaseSource {
			return false, nil
		}
	}
	park, _ := returnOp.Output["nativeSourcePark"].(map[string]any)
	return verifyPrewarmedSuspended(ctx, tx, root, rt, owner, payload, *returnOp.CompletedAt, park, now)
}

// Match a post-return checkpoint to exactly one successful update of the
// same retained guest. A later release can have superseded that update.
func checkpointDuringPrewarm(ops []platformstate.OperationRecord, latest *platformstate.OperationRecord, floor, done, generation int64) bool {
	var match *platformstate.OperationRecord
	for i := range ops {
		op := &ops[i]
		if ptrStringValue(op.GatewayID) != ptrStringValue(latest.GatewayID) || op.StartedAt == nil ||
			*op.StartedAt > done || op.CompletedAt != nil && *op.CompletedAt < done {
			continue
		}
		if match != nil {
			return false
		}
		match = op
	}
	if match == nil || match.CompletedAt == nil || *match.StartedAt < floor || *match.CompletedAt > *latest.CompletedAt ||
		match.Status != "succeeded" || match.Output["prewarmState"] != "parked" ||
		match.RolledBack != nil && *match.RolledBack || match.Error != nil || match.CancellationRequestedAt != nil || match.SupersededBy != nil ||
		ptrStringValue(match.InputUID) != ptrStringValue(latest.InputUID) || match.Input["uid"] != latest.Input["uid"] ||
		match.Input["gatewayId"] != latest.Input["gatewayId"] || match.Input["mode"] != "guest-release" || match.Input["operatorMove"] != nil ||
		rollbackNumber(match.Input["generation"]) != generation {
		return false
	}
	for _, key := range []string{"retainedVersion", "instanceId", "previousInstanceId", "homeDiskId", "bootDiskId", "bootImageId"} {
		if match.Output[key] != latest.Output[key] {
			return false
		}
	}
	verified, ok := parseJSONNumberInt64(match.Output["guestVerifiedAt"])
	return ok && done <= verified && verified <= *match.CompletedAt
}

func verifyPrewarmedSuspended(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, payload map[string]any, floorCompletedAt int64, park map[string]any, now int64) (bool, error) {
	instance := asString(rt.VM["instanceId"])
	started, hasStart := parseJSONNumberInt64(rt.VM["startedAt"])
	imagesAt, hasImages := parseJSONNumberInt64(rt.VMImages["observedAt"])
	bootAt, hasBoot := parseJSONNumberInt64(rt.VMBootRecovery["observedAt"])
	if !positiveIdentity.MatchString(instance) || !hasStart || !hasImages || !hasBoot ||
		started <= 0 || bootAt < started || bootAt > now || imagesAt < started || imagesAt > now ||
		!guestImageProof(rt, payload) {
		return false, nil
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, owner.UID, "prewarm-gateway", nil)
	if err != nil {
		return false, err
	}
	var latest *platformstate.OperationRecord
	var activeBoot *platformstate.OperationRecord
	for i := range ops {
		op := &ops[i]
		if (ptrStringValue(op.GatewayID) != root.GatewayID && op.Input["gatewayId"] != root.GatewayID) || op.StartedAt == nil {
			continue
		}
		if op.Status == "succeeded" && (op.Output["prewarmState"] == "parked" || op.Output["prewarmState"] == "demand-won") {
			if op.CompletedAt == nil {
				return false, nil
			}
			if latest == nil || *op.CompletedAt > *latest.CompletedAt || (*op.CompletedAt == *latest.CompletedAt && op.CreatedAt > latest.CreatedAt) {
				latest = op
			}
			continue
		}
		if op.Status == "running" && op.Output["prewarmState"] == "booting" && root.UpdatedBy == op.ID && activeBoot == nil {
			activeBoot = op
		}
	}
	if latest == nil {
		return false, nil
	}
	for i := range ops {
		other := &ops[i]
		if other.ID == latest.ID || other.StartedAt == nil || (ptrStringValue(other.GatewayID) != root.GatewayID && other.Input["gatewayId"] != root.GatewayID) {
			continue
		}
		touch := *other.StartedAt
		if other.CompletedAt != nil && *other.CompletedAt > touch {
			touch = *other.CompletedAt
		}
		if touch < *latest.StartedAt {
			continue
		}
		if activeBoot != nil && other.ID == activeBoot.ID && *other.StartedAt >= *latest.CompletedAt {
			continue
		}
		return false, nil
	}
	pwPayload, _ := latest.Input["payload"].(map[string]any)
	pwGen, hasGen := parseJSONNumberInt64(latest.Input["generation"])
	pwRel, hasRel := parseJSONNumberInt64(latest.Output["release"])
	verified, hasVerified := parseJSONNumberInt64(latest.Output["guestVerifiedAt"])
	if (latest.RolledBack != nil && *latest.RolledBack) || latest.Error != nil ||
		latest.CancellationRequestedAt != nil || latest.SupersededBy != nil ||
		ptrStringValue(latest.InputUID) != owner.UID || ptrStringValue(latest.GatewayID) != root.GatewayID ||
		latest.Input["uid"] != owner.UID || latest.Input["gatewayId"] != root.GatewayID ||
		latest.Input["mode"] != "guest-release" || latest.Input["operatorMove"] != nil ||
		*latest.StartedAt < floorCompletedAt || *latest.CompletedAt < *latest.StartedAt || *latest.CompletedAt > now ||
		latest.Output["retainedVersion"] != "1" ||
		latest.Output["instanceId"] != instance || latest.Output["previousInstanceId"] != instance ||
		latest.Output["homeDiskId"] != owner.Home.HomeDisk["id"] ||
		!positiveIdentity.MatchString(asString(latest.Output["bootDiskId"])) ||
		!positiveIdentity.MatchString(asString(latest.Output["bootImageId"])) ||
		!hasGen || !hasRel || !hasVerified ||
		pwRel != int64(*root.LiveRelease) || pwRel != int64(rt.Release) ||
		!SameGuestImages(pwPayload, payload) ||
		started < *latest.StartedAt || verified < started || verified > *latest.CompletedAt || imagesAt < verified {
		return false, nil
	}
	if park["parked"] == "stopped" && (latest.Output["bootDiskId"] != park["bootDiskId"] || latest.Output["bootImageId"] != park["bootImageId"]) {
		return false, nil
	}
	if park["parked"] == "suspended" {
		done := rollbackNumber(rebuildMap(rt.VMHome["lastCheckpoint"])["completedAt"])
		if done > floorCompletedAt && !checkpointDuringPrewarm(ops, latest, floorCompletedAt, done, pwGen) {
			return false, nil
		}
	}
	allocGen := int64(root.Allocation.Generation)
	sameGen := pwGen == allocGen && (root.DesiredStatus == "paused" || (activeBoot != nil && root.DesiredStatus == "running" && root.UpdatedBy == activeBoot.ID))
	leaseGen, hasLeaseGen := parseJSONNumberInt64(owner.ActivationLease["generation"])
	wakingGen := activeBoot == nil && pwGen+1 == allocGen && hasLeaseGen && leaseGen == allocGen && root.DesiredStatus == "running" &&
		owner.ActivationLease["status"] == "provisioning" && owner.ActivationLease["targetGatewayId"] == root.GatewayID &&
		owner.ActivationLease["leaseId"] == root.Allocation.LeaseID
	return sameGen || wakingGen, nil
}

// A held activation rolled back and parked by FinishRollbackPark suspends the
// guest with UnavailableBootSample and stopReason="idle". Accept that parked
// VM—and any subsequent guest-release prewarm on it—when the exact
// activation-failed receipt, rolled-back activation op, and guest image proof match.
func rolledBackActivationPark(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, now int64) (bool, error) {
	if rt.VM["status"] != "SUSPENDED" || rollbackNumber(rt.VMInstance["replicas"]) != 0 ||
		rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMHome["returnOperationId"] != nil ||
		rt.VMHome["restoreCheckpoint"] != nil || rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil ||
		owner.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
		!vmhealth.UnavailableBootSample(rt, now) {
		return false, nil
	}
	release, err := tx.Gateways.GetRelease(ctx, root.GatewayID, *root.LiveRelease)
	if err != nil || release == nil || release.PayloadHash != helm.CanonicalFingerprint(release.Payload) ||
		!sourceSHAPattern.MatchString(asString(release.Payload["openclawSourceSha"])) ||
		!guestImageProof(rt, release.Payload) {
		return false, err
	}
	allocGen := root.Allocation.Generation
	receiptGen := allocGen
	receipt, err := tx.Users.GetPlacementReceipt(ctx, owner.UID, root.Allocation.LeaseID, allocGen, "activation-failed")
	if err != nil {
		return false, err
	}
	waking := false
	if receipt == nil && allocGen > 1 && root.DesiredStatus == "running" &&
		owner.ActivationLease["status"] == "provisioning" && owner.ActivationLease["targetGatewayId"] == root.GatewayID &&
		owner.ActivationLease["leaseId"] == root.Allocation.LeaseID && rollbackNumber(owner.ActivationLease["generation"]) == int64(allocGen) {
		rows, more, err := tx.Users.ListPlacementReceipts(ctx, owner.UID, 200)
		if err != nil || more {
			return false, err
		}
		for _, row := range rows {
			if row["kind"] == "activation-failed" && row["gatewayId"] == root.GatewayID &&
				rollbackNumber(row["generation"]) == int64(allocGen-1) && row["retirementOperationId"] == nil {
				if receipt != nil {
					return false, nil
				}
				receipt = row
			}
		}
		receiptGen = allocGen - 1
		waking = receipt != nil
	}
	opID := fmt.Sprintf("builder-activate-%s-g%d", root.GatewayID, receiptGen)
	if receipt == nil || receipt["gatewayId"] != root.GatewayID || receipt["retirementOperationId"] != nil || asString(receipt["operationId"]) != opID {
		return false, nil
	}
	op, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil || op == nil || op.Kind != "migrate-user" || op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack ||
		ptrStringValue(op.InputUID) != owner.UID || op.Input["toGatewayId"] != root.GatewayID || op.Input["source"] != leaseSource ||
		op.StartedAt == nil || op.CompletedAt == nil || *op.StartedAt <= 0 || *op.CompletedAt < *op.StartedAt || *op.CompletedAt > now {
		return false, err
	}
	if rt.VM["stopReason"] == nil {
		return verifyPrewarmedSuspended(ctx, tx, root, rt, owner, release.Payload, *op.CompletedAt, nil, now)
	}
	if rt.VM["stopReason"] != "idle" {
		return false, nil
	}
	started, hasStart := parseJSONNumberInt64(rt.VM["startedAt"])
	imagesAt, hasImages := parseJSONNumberInt64(rt.VMImages["observedAt"])
	parkedAt, hasParked := parseJSONNumberInt64(rt.VM["updatedAt"])
	if !hasStart || !hasImages || !hasParked || started <= 0 || started > *op.StartedAt ||
		imagesAt < *op.CompletedAt || imagesAt > now || parkedAt < *op.CompletedAt || parkedAt > now {
		return false, nil
	}
	if waking {
		return true, nil
	}
	if root.DesiredStatus == "paused" {
		return true, nil
	}
	if root.DesiredStatus == "running" && root.UpdatedBy != "" {
		pw, err := tx.Journal.GetOperation(ctx, root.UpdatedBy)
		if err != nil || pw == nil {
			return false, err
		}
		return pw.Kind == "prewarm-gateway" && pw.Status == "running" && pw.Output["prewarmState"] == "booting" &&
			ptrStringValue(pw.GatewayID) == root.GatewayID && ptrStringValue(pw.InputUID) == owner.UID &&
			pw.StartedAt != nil && *pw.StartedAt >= *op.CompletedAt, nil
	}
	return false, nil
}
