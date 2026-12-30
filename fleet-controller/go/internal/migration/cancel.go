package migration

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	cancelledStep = "cancelled by an operator"
	// CancelledBeforeStart is recorded when an operator cancels a migration
	// before any step starts; ApplyCancel also sets rolledBack=true even though
	// no migration work ran.
	CancelledBeforeStart      = "migration cancelled by an operator before it started"
	cancelledRolledBack       = "migration cancelled by an operator before the final copy"
	cancelledUncommittedFinal = "migration cancelled by an operator before cutover"
)

type CancelRefusal struct{ Code, Reason string }

func (r *CancelRefusal) Error() string { return r.Reason }

type CancelOptions struct {
	AllowUncommittedFinal bool
}

type CancelPlan struct {
	From, To         string
	Started          bool
	Quiesced         bool
	FinalUncommitted bool
	SourcePodUID     string
	TargetPodUID     string
	Slug             string
	MigrationID      string
	FinalAttemptID   string
}

func refuseCancel(code, reason string) (CancelPlan, error) {
	return CancelPlan{}, &CancelRefusal{Code: code, Reason: reason}
}

func finalCopyStarted() (CancelPlan, error) {
	return refuseCancel("final-copy-started", "the final copy has started; the target may hold the only complete copy of the home")
}

func Cancelled(op platformstate.OperationRecord) bool {
	if op.Kind != "migrate-user" {
		return false
	}
	if op.Status == "failed" && op.Error != nil {
		return *op.Error == CancelledBeforeStart ||
			strings.HasPrefix(*op.Error, cancelledRolledBack) ||
			strings.HasPrefix(*op.Error, cancelledUncommittedFinal)
	}
	return op.Status == "running" && cancelledRevert(op.Steps)
}

func forwardOnly(op platformstate.OperationRecord) bool {
	return op.CutoverCommittedAt != nil || op.SchedulerHandoff["forwardRecovery"] != nil
}

func RollingBack(op platformstate.OperationRecord) bool {
	last := currentStep(op)
	return last["name"] == revertStep && last["status"] == "running" && op.Kind == "migrate-user" &&
		op.Status == "running" && !forwardOnly(op)
}

func cancelledRevert(steps []any) bool {
	last, prior := stepFromEnd(steps, 1), stepFromEnd(steps, 2)
	return last["name"] == revertStep && prior["status"] == "failed" && prior["error"] == cancelledStep
}

func PlanCancel(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) (CancelPlan, error) {
	return PlanCancelWithOptions(ctx, tx, op, CancelOptions{})
}

func PlanCancelWithOptions(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, opts CancelOptions) (CancelPlan, error) {
	if op.Kind != "migrate-user" {
		return refuseCancel("not-a-move", "only a migrate-user operation can be cancelled")
	}
	if op.Status != "pending" && op.Status != "running" {
		return refuseCancel("operation-finished", "the operation has already ended")
	}
	if forwardOnly(op) || op.SchedulerHandoff["builderAcknowledgment"] != nil {
		return refuseCancel("move-committed", "the move has committed its cutover or recorded forward recovery; it can only finish forward")
	}
	if op.Input["durableRebuild"] != nil || separateRecovery(&op) {
		return refuseCancel("move-not-cancellable", "this move is recovered through its own routes")
	}
	in := moveRequest(&op)
	plan := CancelPlan{From: in.From, To: in.To}
	if op.Status == "pending" {
		if !unclaimedMove(&op) {
			return refuseCancel("move-not-cancellable", "the pending move carries a claim")
		}
		return plan, nil
	}
	plan.Started = true
	if op.Output["sharedMoveVersion"] != "1" || op.StartedAt == nil || len(op.Steps) == 0 {
		return refuseCancel("move-not-cancellable", "the move was not started by this controller")
	}
	source, target, err := in.readGateways(ctx, tx)
	if err != nil {
		return plan, err
	}
	if source.GatewayID == "" || target.GatewayID == "" {
		return refuseCancel("move-not-cancellable", "a gateway of the move no longer exists")
	}
	if source.GatewayClass != "shared" {
		return refuseCancel("return-in-flight", "a started return from an isolated gateway only finishes forward; the isolated gateway may hold the only complete copy of the home")
	}
	last := currentStep(op)
	if last["status"] != "running" {
		return refuseCancel("move-not-cancellable", "the move's checkpoint is not running")
	}
	switch last["name"] {
	case keysStep, preStep, drainStep, stopStep, removeStep, flushStep:
	case finalStep:
		if !opts.AllowUncommittedFinal || target.GatewayClass != "isolated" || target.Allocation == nil || target.Allocation.LeaseID == "" {
			return finalCopyStarted()
		}
		plan.FinalUncommitted = true
	case revertStep:
		return refuseCancel("rollback-in-progress", "the move is already rolling back to its source")
	case resumeStep:
		return refuseCancel("source-resume-pending", "the move is resuming its busy source; cancel once it waits for active work again")
	default:
		return finalCopyStarted()
	}
	in.ClaimStartedAt = *op.StartedAt
	plan, err = plan.checkTransfers(ctx, tx, in)
	if err != nil {
		return plan, err
	}
	a, err := tx.Gateways.GetAssignment(ctx, in.From, in.UID)
	if err != nil {
		return plan, err
	}
	if a == nil || a.State != "serving" && a.State != "quiescing" {
		return refuseCancel("move-not-cancellable", "the user's source assignment changed")
	}
	plan.Quiesced = a.State == "quiescing"
	plan.SourcePodUID, _ = op.Output["sourcePodUid"].(string)
	if plan.SourcePodUID == "" {
		return refuseCancel("move-not-cancellable", "the move recorded no source pod")
	}
	if plan.FinalUncommitted {
		plan.MigrationID, plan.Slug = in.MigrationID, in.Slug
		plan.TargetPodUID, _ = op.Output["targetPodUid"].(string)
		if plan.Slug == "" || plan.TargetPodUID == "" {
			return refuseCancel("move-not-cancellable", "the move recorded no target endpoint")
		}
	}
	return plan, nil
}

// Task keys normalize punctuation. Check every returned row against the
// original claim before authorizing cancellation or discarding any import.
func (in HandoffRequest) rollbackTasks(ctx context.Context, tx *platformstate.Store) (map[string]*platformstate.MigrationTransferTask, error) {
	tasks, err := tx.MigrationTasks.GetModes(ctx, in.MigrationID, in.transferModes())
	for _, task := range tasks {
		if !in.matchesTransfer(task) {
			return nil, &CancelRefusal{Code: "move-not-cancellable", Reason: "the copy does not belong to this move claim"}
		}
	}
	return tasks, err
}

// Task claims can change without bumping the operation revision. Apply
// repeats the same check under the write transaction and pins the attempt.
func (plan CancelPlan) checkTransfers(ctx context.Context, tx *platformstate.Store, in HandoffRequest) (CancelPlan, error) {
	plan.FinalAttemptID = ""
	tasks, err := in.rollbackTasks(ctx, tx)
	if err != nil {
		return plan, err
	}
	for _, task := range tasks {
		if task.Status == "running" {
			return refuseCancel("transfer-in-flight", "a copy to the target is running; cancel after it ends")
		}
	}
	if task := tasks["final"]; task != nil {
		if !plan.FinalUncommitted {
			return finalCopyStarted()
		}
		if task.Status != "failed" {
			return refuseCancel("move-committed", "the final copy has completed on the target; the move can only finish forward")
		}
		plan.FinalAttemptID = task.AttemptID
	}
	return plan, nil
}

func ApplyCancel(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, plan CancelPlan, now int64, note map[string]any) error {
	changed := &CancelRefusal{Code: "operation-changed", Reason: "the operation changed before the cancel was recorded; read it again"}
	var err error
	if !plan.Started {
		uid, _ := op.Input["uid"].(string)
		var u *platformstate.PlatformUserRecord
		if u, err = tx.Users.Get(ctx, uid); err != nil {
			return err
		}
		err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "error": CancelledBeforeStart, "completedAt": now, "rolledBack": true, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear},
			&platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"pending"}, HasStartedAt: true})
		if err == nil && u != nil && u.Fences.Migration["operationId"] == op.ID {
			err = tx.Users.SetFence(ctx, uid, "migration", platformstate.Clear, u.Fences.Migration)
		}
	} else if op.StartedAt == nil {
		return changed
	} else {
		in := moveRequest(&op)
		in.ClaimStartedAt = *op.StartedAt
		current, checkErr := plan.checkTransfers(ctx, tx, in)
		var refused *CancelRefusal
		if errors.As(checkErr, &refused) || current.FinalAttemptID != plan.FinalAttemptID && checkErr == nil {
			return changed
		}
		if checkErr != nil {
			return checkErr
		}
		failed := maps.Clone(note)
		failed["error"] = cancelledStep
		steps := moveSteps(op, revertStep, now, failed)
		fields := map[string]any{"steps": steps, "lastProgressAt": now, "nextAttemptAt": now, "waitingOn": platformstate.Clear}
		if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			park := maps.Clone(op.StallPark)
			park["resumedAt"], park["resumedBy"], park["resumeReason"], park["resumeAuditId"] = now, note["cancelledBy"], cancelledStep, note["cancelAuditId"]
			fields["stallPark"] = park
		}
		err = tx.Journal.PatchOperation(ctx, op.ID, fields, runningMoveFence(op))
	}
	var stale *platformstate.FenceMismatchError
	if errors.As(err, &stale) {
		return changed
	}
	return err
}

func runningMoveFence(op platformstate.OperationRecord) *platformstate.OperationFence {
	return &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}
}
