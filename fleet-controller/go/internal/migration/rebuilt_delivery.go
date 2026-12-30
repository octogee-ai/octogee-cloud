package migration

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

// RebuildPredecessor is a lookup hint only. Verify the retained home's
// operation against this same assignment before using the former gateway.
func (s MoveState) RebuildPredecessor() string {
	if !s.CanStopReturn() || s.Request.ReturnInstance == "" || s.sourceRuntime == nil ||
		!quiescedBy(s.Assignment, s.Operation.ID) || s.Operation.CutoverCommittedAt != nil {
		return ""
	}
	candidate := retirementObject(s.sourceRuntime.VMHome, "durableRebuildCandidate")
	epoch, ok := jsonNonNegativeInt64(candidate["sourceAssignmentEpoch"])
	if candidate["phase"] != "promoted" || !ok || epoch != int64(s.Assignment.Epoch-1) {
		return ""
	}
	return retirementText(candidate, "sourceGatewayId")
}

func (s MoveState) VerifyRebuiltReturn(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord) error {
	from := s.RebuildPredecessor()
	if from == "" || op == nil || op.Input["fromGatewayId"] != from || op.Input["durableRebuild"] != true ||
		op.Input["sourceInstanceId"] == nil || op.CompletedAt == nil || *op.CompletedAt > s.Request.ClaimStartedAt {
		return errMoveScope
	}
	pod := compute.GatewayVMPodName(s.Request.From, s.Request.ReturnInstance)
	return verifyBuilderAssignment(ctx, tx, s, op, pod, "mig-"+op.ID)
}

// An isolated rebuild creates the migrating assignment at restore dispatch,
// then promotes that same row at cutover. A later declined rebuild can change
// the row's last writer, and an in-place deploy can advance the live release.
// Bind the original promotion to the immutable assignment and current guest.
func rebuiltBuilderDelivery(s MoveState, op *platformstate.OperationRecord, pod, from, terminal string) bool {
	a, lease, rt := s.Assignment, s.Source.Allocation, s.sourceRuntime
	instance, cutover := s.Request.ReturnInstance, *op.CutoverCommittedAt
	in, out, attempt := op.Input, op.Output, op.RestoreAttempt
	digest, ok := strings.CutPrefix(op.ID, "rebuild-")
	epoch, validEpoch := jsonNonNegativeInt64(in["expectedSourceEpoch"])
	if !ok || !fingerprint.MatchString(digest) || terminal != "mig-"+op.ID || in["source"] != "operator-durable-rebuild" ||
		op.InputUID == nil || *op.InputUID != a.UID || op.GatewayID == nil || *op.GatewayID != a.GatewayID ||
		out["rebuildVersion"] != "1" || out["phase"] != "complete" || op.RolledBack != nil ||
		!validEpoch || epoch != int64(a.Epoch-1) || rt == nil || !instanceNumber.MatchString(instance) || in["targetInstanceId"] != instance ||
		rt.VM["instanceId"] != instance || pod != compute.GatewayVMPodName(a.GatewayID, instance) {
		return false
	}
	if attempt["operationId"] != op.ID || attempt["phase"] != "acknowledged" || attempt["uid"] != a.UID || attempt["slug"] != a.Slug ||
		attempt["gatewayId"] != a.GatewayID || attempt["fromGatewayId"] != from || retirementTime(attempt, "assignmentEpoch") != int64(a.Epoch) ||
		retirementTime(attempt, "claimStartedAt") != *op.StartedAt || retirementTime(attempt, "dispatchClaimStartedAt") != *op.StartedAt ||
		attempt["attemptId"] != fmt.Sprintf("%s-%d", op.ID, *op.StartedAt) || retirementTime(attempt, "dispatchedAt") != a.CreatedAt ||
		retirementTime(attempt, "acknowledgedAt") != cutover || attempt["freshRuntimeStores"] != true {
		return false
	}
	receipt := retirementObject(attempt, "freshRuntimeStoreReceipt")
	roster, _ := receipt["roster"].([]any)
	reserved, bound := retirementTime(receipt, "reservedAt"), retirementTime(receipt, "boundAt")
	if receipt["podUid"] != instance || reserved < a.CreatedAt || bound < reserved || bound > cutover || !slices.Contains(roster, any("octogee-"+a.Slug+"-coach")) {
		return false
	}
	candidate := retirementObject(rt.VMHome, "durableRebuildCandidate")
	promotion := retirementObject(attempt, "durableRebuildHomePromotion")
	home, release := retirementObject(promotion, "targetHome"), retirementObject(in, "targetRelease")
	recovery := op.SourceRuntimeRecovery
	if candidate["phase"] != "promoted" || candidate["uid"] != a.UID || candidate["instanceId"] != instance ||
		candidate["sourceGatewayId"] != from || candidate["sourceAssignmentEpoch"] != in["expectedSourceEpoch"] ||
		promotion["targetInstanceId"] != instance || retirementText(home, "id") == "" || retirementObject(recovery, "disks")["targetHomeDiskId"] != home["id"] ||
		!reflect.DeepEqual(home, candidate["home"]) || !reflect.DeepEqual(home, s.User.Home.HomeDisk) ||
		retirementTime(release, "release") == 0 || !reflect.DeepEqual(release, candidate["targetRelease"]) ||
		!reflect.DeepEqual(release, attempt["targetRelease"]) || !reflect.DeepEqual(release, out["targetRelease"]) {
		return false
	}
	scope := retirementObject(attempt, "rebuildActivationScope")
	if scope["leaseId"] != lease.LeaseID || retirementTime(scope, "generation") != int64(lease.Generation) || !rebuildSourceMatches(in, attempt, recovery, scope, promotion, from) {
		return false
	}
	scheduler := op.SchedulerHandoff
	activated, serving := retirementTime(recovery, "targetSchedulerActivatedAt"), retirementTime(recovery, "targetServingAt")
	return recovery["kind"] == "durable-rebuild" && retirementObject(recovery, "target")["instanceId"] == instance &&
		recovery["targetSchedulerMigrationId"] == terminal+"-declarations" && activated >= cutover && serving >= activated && serving <= *op.CompletedAt &&
		scheduler["uid"] == a.UID && scheduler["slug"] == a.Slug && scheduler["migrationId"] == terminal && scheduler["stageAfterCutover"] == true &&
		scheduler["fromGatewayId"] == from && scheduler["toGatewayId"] == a.GatewayID
}

func rebuildSourceMatches(in, attempt, recovery, scope, promotion map[string]any, from string) bool {
	source := retirementObject(recovery, "source")
	if id := retirementText(in, "sourceInstanceId"); id != "" {
		return instanceNumber.MatchString(id) && id != in["targetInstanceId"] && in["sourcePodUid"] == nil && in["wakeLease"] == nil &&
			scope["status"] == "active" && scope["targetGatewayId"] == from && source["instanceId"] == id && promotion["sourceInstanceId"] == id && promotion["sourcePodUid"] == nil
	}
	pod, wake := retirementText(in, "sourcePodUid"), retirementObject(in, "wakeLease")
	return pod != "" && in["sourceInstanceId"] == nil && scope["status"] == "requested" && scope["targetGatewayId"] == nil &&
		wake["generation"] == scope["generation"] && wake["leaseId"] == scope["leaseId"] && source["podUid"] == pod &&
		promotion["sourcePodUid"] == pod && promotion["sourceInstanceId"] == nil && retirementObject(attempt, "sharedSourceExclusion")["podUid"] == pod
}
