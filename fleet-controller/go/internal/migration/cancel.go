package migration

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	cancelledStep = "cancelled by an operator"
	// CancelledBeforeStart is recorded when an operator cancels a migration
	// before any step starts; ApplyCancel also sets rolledBack=true even though
	// no migration work ran.
	CancelledBeforeStart      = "migration cancelled by an operator before it started"
	cancelledBeforeStart      = CancelledBeforeStart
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

func Cancelled(op platformstate.OperationRecord) bool {
	if op.Kind != "migrate-user" {
		return false
	}
	if op.Status == "failed" && op.Error != nil {
		return *op.Error == cancelledBeforeStart ||
			strings.HasPrefix(*op.Error, cancelledRolledBack) ||
			strings.HasPrefix(*op.Error, cancelledUncommittedFinal)
	}
	return op.Status == "running" && cancelledRevert(op.Steps)
}

func RollingBack(op platformstate.OperationRecord) bool {
	if op.Kind != "migrate-user" || op.Status != "running" || op.CutoverCommittedAt != nil || op.SchedulerHandoff["forwardRecovery"] != nil || len(op.Steps) == 0 {
		return false
	}
	last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	return last["name"] == revertStep && last["status"] == "running"
}

func cancelledRevert(steps []any) bool {
	n := len(steps)
	if n < 2 {
		return false
	}
	prior, _ := steps[n-2].(map[string]any)
	last, _ := steps[n-1].(map[string]any)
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
	if op.CutoverCommittedAt != nil || op.SchedulerHandoff["forwardRecovery"] != nil || op.SchedulerHandoff["builderAcknowledgment"] != nil {
		return refuseCancel("move-committed", "the move has committed its cutover or recorded forward recovery; it can only finish forward")
	}
	if op.Input["durableRebuild"] != nil || op.SupersededBy != nil || op.CancellationRequestedAt != nil || op.SourceTransferExecution != nil || op.RestoreAttempt != nil ||
		op.UserMigrationV2 != nil || op.SchedulerHandoffLost != nil || op.SourceRuntimeRecovery != nil {
		return refuseCancel("move-not-cancellable", "this move is recovered through its own routes")
	}
	plan := CancelPlan{}
	plan.From, _ = op.Input["fromGatewayId"].(string)
	plan.To, _ = op.Input["toGatewayId"].(string)
	uid, _ := op.Input["uid"].(string)
	if op.Status == "pending" {
		if op.StartedAt != nil || len(op.Steps) != 0 || op.Output != nil {
			return refuseCancel("move-not-cancellable", "the pending move carries a claim")
		}
		return plan, nil
	}
	plan.Started = true
	if op.Output["sharedMoveVersion"] != "1" || op.StartedAt == nil || len(op.Steps) == 0 {
		return refuseCancel("move-not-cancellable", "the move was not started by this controller")
	}
	source, err := tx.Gateways.GetRoot(ctx, plan.From)
	if err != nil {
		return plan, err
	}
	target, err := tx.Gateways.GetRoot(ctx, plan.To)
	if err != nil {
		return plan, err
	}
	if source == nil || target == nil {
		return refuseCancel("move-not-cancellable", "a gateway of the move no longer exists")
	}
	if source.GatewayClass != "shared" {
		return refuseCancel("return-in-flight", "a started return from an isolated gateway only finishes forward; the isolated gateway may hold the only complete copy of the home")
	}
	last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	if last["status"] != "running" {
		return refuseCancel("move-not-cancellable", "the move's checkpoint is not running")
	}
	switch last["name"] {
	case keysStep, preStep, drainStep, stopStep, removeStep, flushStep:
	case finalStep:
		if !opts.AllowUncommittedFinal || target.GatewayClass != "isolated" || target.Allocation == nil || target.Allocation.LeaseID == "" {
			return refuseCancel("final-copy-started", "the final copy has started; the target may hold the only complete copy of the home")
		}
		plan.FinalUncommitted = true
	case revertStep:
		return refuseCancel("rollback-in-progress", "the move is already rolling back to its source")
	case resumeStep:
		return refuseCancel("source-resume-pending", "the move is resuming its busy source; cancel once it waits for active work again")
	default:
		return refuseCancel("final-copy-started", "the final copy has started; the target may hold the only complete copy of the home")
	}
	migrationID := "mig-" + op.ID
	for _, mode := range []string{"keys", "pre", "final"} {
		task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(migrationID, mode))
		if err != nil {
			return plan, err
		}
		if task != nil && task.Status == "running" {
			return refuseCancel("transfer-in-flight", "a copy to the target is running; cancel after it ends")
		}
		if task != nil && mode == "final" {
			if !plan.FinalUncommitted {
				return refuseCancel("final-copy-started", "the final copy has started; the target may hold the only complete copy of the home")
			}
			if task.Status != "failed" || task.Error == nil {
				return refuseCancel("move-committed", "the final copy has completed on the target; the move can only finish forward")
			}
			plan.FinalAttemptID = task.AttemptID
		}
	}
	a, err := tx.Gateways.GetAssignment(ctx, plan.From, uid)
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
		plan.MigrationID = migrationID
		plan.Slug, _ = op.Input["userSlug"].(string)
		plan.TargetPodUID, _ = op.Output["targetPodUid"].(string)
		if plan.Slug == "" || plan.TargetPodUID == "" {
			return refuseCancel("move-not-cancellable", "the move recorded no target endpoint")
		}
	}
	return plan, nil
}

func ApplyCancel(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, plan CancelPlan, now int64, note map[string]any) error {
	var err error
	if !plan.Started {
		uid, _ := op.Input["uid"].(string)
		var u *platformstate.PlatformUserRecord
		if u, err = tx.Users.Get(ctx, uid); err != nil {
			return err
		}
		err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "error": cancelledBeforeStart, "completedAt": now, "rolledBack": true, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear},
			&platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"pending"}, HasStartedAt: true})
		if err == nil && u != nil && u.Fences.Migration["operationId"] == op.ID {
			err = tx.Users.SetFence(ctx, uid, "migration", platformstate.Clear, u.Fences.Migration)
		}
	} else {
		// Re-verify transfer tasks inside the write transaction because claiming
		// a transfer task writes to migration_tasks before patching op.Revision.
		migrationID := "mig-" + op.ID
		for _, mode := range []string{"keys", "pre", "final"} {
			task, tErr := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(migrationID, mode))
			if tErr != nil {
				return tErr
			}
			if task != nil && task.Status == "running" {
				return &CancelRefusal{Code: "operation-changed", Reason: "the operation changed before the cancel was recorded; read it again"}
			}
			if task != nil && mode == "final" {
				if !plan.FinalUncommitted || task.Status != "failed" || task.Error == nil || task.AttemptID != plan.FinalAttemptID {
					return &CancelRefusal{Code: "operation-changed", Reason: "the operation changed before the cancel was recorded; read it again"}
				}
			} else if mode == "final" && plan.FinalAttemptID != "" {
				return &CancelRefusal{Code: "operation-changed", Reason: "the operation changed before the cancel was recorded; read it again"}
			}
		}
		steps := slices.Clone(op.Steps)
		last, _ := steps[len(steps)-1].(map[string]any)
		failed := maps.Clone(note)
		failed["name"], failed["status"], failed["startedAt"], failed["completedAt"], failed["error"] = last["name"], "failed", last["startedAt"], now, cancelledStep
		steps[len(steps)-1] = failed
		steps = append(steps, map[string]any{"name": revertStep, "status": "running", "startedAt": now})
		fields := map[string]any{"steps": steps, "lastProgressAt": now, "nextAttemptAt": now, "waitingOn": platformstate.Clear}
		if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			park := maps.Clone(op.StallPark)
			park["resumedAt"], park["resumedBy"], park["resumeReason"], park["resumeAuditId"] = now, note["cancelledBy"], cancelledStep, note["cancelAuditId"]
			fields["stallPark"] = park
		}
		err = tx.Journal.PatchOperation(ctx, op.ID, fields, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	}
	var stale *platformstate.FenceMismatchError
	if errors.As(err, &stale) {
		return &CancelRefusal{Code: "operation-changed", Reason: "the operation changed before the cancel was recorded; read it again"}
	}
	return err
}
