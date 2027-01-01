package migration

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// ConfirmedSupersededActivation applies only to automatic Shared drains. A legacy
// failed lease can survive either a later successful Shared placement (superseded)
// or a pre-cutover rolled-back activation on the current Shared assignment.
// Preserve the original lease and journal, and require proof that the isolated
// target is gone or retired. Call inside the current move transaction.
//
// A start that failed before any activation move has no journal operation. Its
// immutable failure receipt is the proof instead.
//
// Otherwise require a day of journal retention for queueing, retries and transfer.
// admittedAt is Fleet's admission timestamp in Unix milliseconds. Rechecks
// use this drain's original createdAt so the minimum never slides forward.
func ConfirmedSupersededActivation(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, a platformstate.GatewayAssignment, admittedAt int64) (bool, error) {
	return confirmedFailedActivation(ctx, tx, u, a, admittedAt, false)
}

func confirmedFailedActivation(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, a platformstate.GatewayAssignment, admittedAt int64, allowOperator bool) (bool, error) {
	l := u.ActivationLease
	target, source := retirementText(l, "targetGatewayId"), retirementText(l, "sourceGatewayId")
	gen, failed := retirementTime(l, "generation"), retirementTime(l, "failedAt")
	epoch, ok := l["sourceAssignmentEpoch"].(float64)
	if l["status"] != "failed" || l["pendingDemand"] != nil || l["activeAt"] != nil || l["returnOperationId"] != nil || l["returnRequestedAt"] != nil ||
		!u.Admitted || (!allowOperator && u.OpenClaw.ManagedBy == "operator") ||
		u.UID != a.UID || u.Slug == nil || *u.Slug != a.Slug || u.Gateway == nil || u.Gateway.GatewayID != a.GatewayID ||
		!strings.HasPrefix(source, "shared-") || target == "" || strings.HasPrefix(target, "shared-") || retirementText(l, "leaseId") == "" ||
		!ok || epoch < 0 || float64(int(epoch)) != epoch || failed == 0 || gen == 0 {
		return false, nil
	}
	superseded := epoch < float64(a.Epoch) && failed < a.CreatedAt
	preCutoverRollback := epoch == float64(a.Epoch) && source == a.GatewayID && failed >= a.CreatedAt && failed <= admittedAt
	if !superseded && !preCutoverRollback || admittedAt < a.CreatedAt {
		return false, nil
	}
	id := fmt.Sprintf("builder-activate-%s-g%d", target, gen)
	if l["activationOperationId"] != nil && l["activationOperationId"] != id {
		return false, nil
	}
	if ok, err := ConfirmedSchedulerRetirement(ctx, tx, u); err != nil || !ok {
		return false, err
	}
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return false, err
	}
	if op == nil {
		if ok, err := failedBeforeActivation(ctx, tx, u, target, int(gen), failed); err != nil || !ok {
			return false, err
		}
	} else if !rolledBackActivation(*op, a, source, target, failed, admittedAt) {
		return false, nil
	}
	root, err := tx.Gateways.GetRoot(ctx, target)
	if err != nil || (root != nil && root.DesiredStatus != "retired") {
		return false, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, target)
	if err != nil || rt != nil {
		return false, err
	}
	others, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: u.UID})
	if err != nil {
		return false, err
	}
	for _, r := range others {
		if r.DesiredStatus != "retired" {
			return false, nil
		}
	}
	return true, nil
}

func rolledBackActivation(op platformstate.OperationRecord, a platformstate.GatewayAssignment, source, target string, failed, admittedAt int64) bool {
	return op.ExpireAt != nil && *op.ExpireAt-admittedAt > (24*time.Hour).Milliseconds() &&
		op.Kind == "migrate-user" && op.Status == "failed" && op.CompletedAt != nil && *op.CompletedAt > 0 && *op.CompletedAt <= failed &&
		op.RolledBack != nil && *op.RolledBack && op.CutoverCommittedAt == nil && op.SourceTransferExecution == nil && op.SourceRuntimeRecovery == nil && op.RestoreAttempt == nil &&
		(op.SchedulerHandoff == nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased) &&
		op.InputUID != nil && *op.InputUID == a.UID && op.GatewayID != nil && *op.GatewayID == target &&
		op.Input["uid"] == a.UID && op.Input["userSlug"] == a.Slug && op.Input["source"] == "builder-activation-lease" &&
		op.Input["fromGatewayId"] == source && op.Input["toGatewayId"] == target
}

// A missing operation can also mean an expired one, so the lease must never
// have recorded an activation and the receipts must show that it failed unserved.
func failedBeforeActivation(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, target string, generation int, failed int64) (bool, error) {
	l := u.ActivationLease
	if l["activationOperationId"] != nil {
		return false, nil
	}
	lease := retirementText(l, "leaseId")
	receipt, err := tx.Users.GetPlacementReceipt(ctx, u.UID, lease, generation, "activation-failed")
	if err != nil || receipt["gatewayId"] != target || retirementTime(receipt, "at") != failed {
		return false, err
	}
	activated, err := tx.Users.GetPlacementReceipt(ctx, u.UID, lease, generation, "activated")
	return activated == nil, err
}

// ConfirmedFailedDrain binds the failed activation proof to a live automatic
// Shared drain or an operator-initiated Shared-to-Shared move.
func ConfirmedFailedDrain(ctx context.Context, tx *platformstate.Store, src, dst platformstate.GatewayRoot, u platformstate.PlatformUserRecord, a platformstate.GatewayAssignment, op platformstate.OperationRecord) (bool, error) {
	if src.GatewayClass != "shared" || dst.GatewayClass != "shared" || dst.DesiredStatus != "running" ||
		a.GatewayID != src.GatewayID || op.Input["fromGatewayId"] != src.GatewayID || op.Input["toGatewayId"] != dst.GatewayID ||
		op.Input["builderLease"] != nil || op.Input["returnLease"] != nil {
		return false, nil
	}
	automatic := src.DesiredStatus == "draining" &&
		op.Origin != nil && *op.Origin == "automatic" &&
		op.CreatedBy != nil && *op.CreatedBy == "glm-controller-placement-policy" &&
		op.Input["source"] == "continuous-placement-policy"
	operator := (src.DesiredStatus == "draining" || src.DesiredStatus == "running") &&
		op.Origin != nil && *op.Origin == "operator" &&
		op.CreatedBy != nil && *op.CreatedBy != "" &&
		op.Input["source"] == nil
	if !automatic && !operator {
		return false, nil
	}
	return confirmedFailedActivation(ctx, tx, u, a, op.CreatedAt, operator)
}
