package migration

import (
	"context"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func validRollbackEnvelope(op *platformstate.OperationRecord, in HandoffRequest, instance, source string) bool {
	return releasedRollback(op, in, source) && op.Output["targetPodUid"] == compute.GatewayVMPodName(in.To, instance)
}

func releasedRollback(op *platformstate.OperationRecord, in HandoffRequest, source string) bool {
	if op == nil || op.ID != in.OperationID || op.Kind != "migrate-user" || op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.StartedAt == nil ||
		*op.StartedAt <= 0 || op.CompletedAt == nil || op.CutoverCommittedAt != nil || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased ||
		op.SchedulerHandoffReleasedAt == nil || op.SchedulerHandoffLost != nil || op.SupersededBy != nil || op.UserMigrationV2 != nil || op.SourceTransferExecution != nil ||
		op.CancellationRequestedAt != nil || op.SourceRuntimeRecovery != nil || op.RestoreAttempt != nil || op.InputUID == nil || *op.InputUID != in.UID ||
		op.GatewayID == nil || *op.GatewayID != in.To || len(op.Input) != 5 || op.Input["source"] != source || op.Input["userSlug"] != in.Slug ||
		op.Output["sharedMoveVersion"] != "1" {
		return false
	}
	h := op.SchedulerHandoff
	attempt := 1
	if op.Attempts != nil {
		attempt += *op.Attempts
	}
	if attempt <= 0 || h["migrationId"] != fmt.Sprintf("%s:scheduler:%d:claim:%d", in.MigrationID, attempt, *op.StartedAt) || h["slug"] != in.Slug || h["scheduleTransfer"] != true || len(h) != 6 {
		return false
	}
	for _, v := range []map[string]any{h, op.Input} {
		if v["uid"] != in.UID || v["fromGatewayId"] != in.From || v["toGatewayId"] != in.To {
			return false
		}
	}
	return true
}

// Only accept the two known rollbacks before a source flush. The second
// sequence also needs a schedule restoration and a resumed Shared writer.
func earlyRollback(op *platformstate.OperationRecord, in HandoffRequest, instance, source string) bool {
	return validRollbackEnvelope(op, in, instance, source) && earlyRollbackSteps(op)
}

func earlyRollbackSteps(op *platformstate.OperationRecord) bool {
	at := *op.StartedAt
	type checkpoint struct{ name, status string }
	expected := []checkpoint{{keysStep, "done"}, {preStep, "failed"}, {revertStep, "done"}}
	if len(op.Steps) == 6 {
		expected = []checkpoint{{keysStep, "done"}, {preStep, "done"}, {drainStep, "done"}, {stopStep, "done"}, {removeStep, "failed"}, {revertStep, "done"}}
	}
	if len(op.Steps) != len(expected) {
		return false
	}
	for i, want := range expected {
		step, _ := op.Steps[i].(map[string]any)
		end := retirementTime(step, "completedAt")
		if step["name"] != want.name || step["status"] != want.status || retirementTime(step, "startedAt") != at || end < at {
			return false
		}
		at = end
	}
	return at == *op.CompletedAt && at == *op.SchedulerHandoffReleasedAt
}

func cancelledActivationRollback(op *platformstate.OperationRecord, in HandoffRequest, instance string) bool {
	if !validRollbackEnvelope(op, in, instance, "builder-activation-lease") || !cancelledRevert(op.Steps) {
		return false
	}
	n := len(op.Steps)
	at := *op.StartedAt
	for i := 0; i < n; i++ {
		step, _ := op.Steps[i].(map[string]any)
		start := retirementTime(step, "startedAt")
		end := retirementTime(step, "completedAt")
		if start < at || end < start {
			return false
		}
		at = end
	}
	if at != *op.CompletedAt || at != *op.SchedulerHandoffReleasedAt {
		return false
	}
	last, _ := op.Steps[n-1].(map[string]any)
	cancelled, _ := op.Steps[n-2].(map[string]any)
	if last["name"] != revertStep || last["status"] != "done" || cancelled["status"] != "failed" || cancelled["error"] != cancelledStep {
		return false
	}
	switch cancelled["name"] {
	case keysStep, preStep, drainStep, stopStep, removeStep, flushStep, finalStep:
	default:
		return false
	}
	for i := 0; i < n-2; i++ {
		step, _ := op.Steps[i].(map[string]any)
		st, _ := step["status"].(string)
		switch step["name"] {
		case keysStep, preStep, stopStep, removeStep:
			if st != "done" {
				return false
			}
		case drainStep:
			if st != "done" && st != "skipped" {
				return false
			}
		case resumeStep:
			if st != "done" {
				return false
			}
		case flushStep:
			if st != "done" && st != "failed" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// VerifyRolledBackActivation checks the original return witness. Never consume it
// here. Only a successful cutover may retire the prior native scheduler.
func VerifyRolledBackActivation(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, target, instance string, now int64) error {
	l := u.ActivationLease
	id := fmt.Sprintf("builder-activate-%s-g%d", target, retirementTime(l, "generation"))
	in := HandoffRequest{OperationID: id, MigrationID: "mig-" + id, UID: u.UID, Slug: retirementText(l, "builderSlug"), From: retirementText(l, "sourceGatewayId"), To: target}
	op, err := tx.Journal.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	isEarly := earlyRollback(op, in, instance, "builder-activation-lease")
	isCancelled := !isEarly && cancelledActivationRollback(op, in, instance)
	if (!isEarly && !isCancelled) || *op.CompletedAt > now || l["activationOperationId"] != id {
		return errRetirement
	}
	in.ClaimStartedAt = *op.StartedAt
	p, err := ReadSchedulerRetirement(ctx, tx, u, target, now)
	if err != nil {
		return err
	}
	if isCancelled && u.Fences.PendingNativeSchedulerRetirement == nil {
		if p != nil || op.Output["priorSchedulerDigest"] != nil {
			return errRetirement
		}
	} else if p == nil || p.Instance != instance || p.Receipt["instanceId"] != instance || p.Receipt["sourceGatewayId"] != target || p.Receipt["homeDiskId"] != p.HomeID || p.Receipt["homeDiskSource"] != p.HomeSource || op.Output["priorSchedulerDigest"] != p.digest() {
		return errRetirement
	}
	if isCancelled {
		return verifyCancelledRollbackTransfers(ctx, tx, op, in)
	}
	return verifyRollbackTransfers(ctx, tx, op, in)
}

// VerifyOperatorRebindRollback accepts only the original failed pre-copy.
// Reconstruct its retirement digest and check the saved generation, operator
// move, Shared epoch, VM and transfer tasks before moving the preparation.
func VerifyOperatorRebindRollback(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, source, target platformstate.GatewayRoot, epoch int, op *platformstate.OperationRecord, now int64) error {
	prepared := retirementObject(u.Home.HomeMigration, "preparedFor")
	id := retirementText(prepared, "operatorMoveId")
	if id == "" || op == nil || op.ID != id || op.CreatedBy == nil || *op.CreatedBy != target.CreatedBy || op.CreatedAt != target.CreatedAt ||
		op.Origin != nil || len(op.Steps) != 3 || target.Allocation == nil || u.Slug == nil || !instanceNumber.MatchString(retirementText(prepared, "bootDiskId")) {
		return errRetirement
	}
	in := HandoffRequest{OperationID: id, MigrationID: "mig-" + id, UID: u.UID, Slug: *u.Slug, From: source.GatewayID, To: target.GatewayID, Epoch: epoch, BuilderLease: target.Allocation.LeaseID}
	p, err := ReadSchedulerRetirement(ctx, tx, u, in.To, now)
	if err != nil {
		return err
	}
	if p == nil || op.Output["priorSchedulerDigest"] != p.digest() || !validMoveOwner(in, source, target, u, *op, p) ||
		!earlyRollback(op, in, p.Instance, "operator-isolated-gateway") || *op.CompletedAt > now || *op.StartedAt < op.CreatedAt {
		return errRetirement
	}
	in.ClaimStartedAt = *op.StartedAt
	return verifyRollbackTransfers(ctx, tx, op, in)
}

// VerifyFirstOperatorRollback proves a first, unused operator destination.
// Deletion may only park it after a failed pre-copy and target unmount,
// never after the source was quiesced or a final transfer was created.
func VerifyFirstOperatorRollback(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, in HandoffRequest, instance string, booted, deletion int64) error {
	if op == nil || op.ID == "" || op.Origin != nil || op.CancelledByDeletionID != nil ||
		op.RetryRequestedAt != nil || op.StallPark != nil || op.LastResumedAt != nil || len(op.AttemptHistory) != 0 ||
		op.Output["priorSchedulerDigest"] != nil || op.CreatedAt <= 0 || booted < op.CreatedAt || len(op.Steps) != 3 ||
		!earlyRollback(op, in, instance, "operator-isolated-gateway") || *op.StartedAt < booted ||
		op.FirstStartedAt == nil || *op.FirstStartedAt != *op.StartedAt || *op.CompletedAt > deletion {
		return errRetirement
	}
	in.ClaimStartedAt = *op.StartedAt
	return verifyRollbackTransfers(ctx, tx, op, in)
}

func verifyRollbackTransfers(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, in HandoffRequest) error {
	transfer, err := tx.ScheduleTransfers.Get(ctx, in.UID, in.MigrationID)
	if err != nil {
		return err
	}
	if len(op.Steps) == 6 {
		// advance marks the serving assignment, restoration and completion
		// together, only after Resume and RestoreJobs both returned success.
		stop := op.Steps[3].(map[string]any)
		done := *op.CompletedAt
		if transfer == nil || transfer.UID != in.UID || transfer.MigrationID != in.MigrationID || transfer.Slug != in.Slug ||
			transfer.SourceGatewayID != in.From || transfer.TargetGatewayID != in.To || transfer.NativeExport != nil ||
			transfer.SnapshotAt < retirementTime(stop, "startedAt") || transfer.SnapshotAt > retirementTime(stop, "completedAt") ||
			transfer.Records == nil || transfer.Skipped == nil || transfer.RestoreFailures == nil || len(transfer.RestoreFailures) != 0 ||
			transfer.RestoreAttemptedTo != in.From || transfer.RestoredTo != in.From || transfer.RestoreAttemptedAt != done || transfer.RestoredAt != done {
			return errRetirement
		}
	} else if transfer != nil {
		return errRetirement
	}
	for i, mode := range []string{"keys", "pre", "final"} {
		task, e := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
		if e != nil {
			return e
		}
		if mode == "final" {
			if task != nil {
				return errRetirement
			}
			continue
		}
		step := op.Steps[i].(map[string]any)
		if task == nil || task.Kind != "gateway-rsync-transfer" || task.Slug != in.Slug || task.MigrationID != in.MigrationID || task.Mode != mode ||
			task.SourceGatewayID != in.From || task.TargetGatewayID != in.To || task.StartedAt < retirementTime(step, "startedAt") || task.CompletedAt == nil ||
			*task.CompletedAt < task.StartedAt || *task.CompletedAt > retirementTime(step, "completedAt") || task.AttemptID == "" || task.Attempt != 1 || task.LeaseOwner != nil || task.LeaseExpiresAt != nil || task.LeasePod != nil || task.LeaseRestartCount != nil ||
			step["status"] == "done" && !completedTask(task, in) || step["status"] == "failed" && (task.Status != "failed" || task.Error == nil) {
			return errRetirement
		}
	}
	return verifyIdleOperatorTransfers(ctx, tx, in)
}

func verifyCancelledRollbackTransfers(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, in HandoffRequest) error {
	transfer, err := tx.ScheduleTransfers.Get(ctx, in.UID, in.MigrationID)
	if err != nil {
		return err
	}
	var stop map[string]any
	stepByMode := map[string]map[string]any{}
	for _, raw := range op.Steps {
		s, _ := raw.(map[string]any)
		switch s["name"] {
		case keysStep:
			stepByMode["keys"] = s
		case preStep:
			stepByMode["pre"] = s
		case finalStep:
			stepByMode["final"] = s
		case stopStep:
			if s["status"] == "done" {
				stop = s
			}
		}
	}
	done := *op.CompletedAt
	if stop != nil {
		if transfer == nil || transfer.UID != in.UID || transfer.MigrationID != in.MigrationID || transfer.Slug != in.Slug ||
			transfer.SourceGatewayID != in.From || transfer.TargetGatewayID != in.To || transfer.NativeExport != nil ||
			transfer.SnapshotAt < retirementTime(stop, "startedAt") || transfer.SnapshotAt > retirementTime(stop, "completedAt") ||
			transfer.Records == nil || transfer.Skipped == nil || transfer.RestoreFailures == nil || len(transfer.RestoreFailures) != 0 ||
			transfer.RestoreAttemptedTo != in.From || transfer.RestoredTo != in.From || transfer.RestoreAttemptedAt != done || transfer.RestoredAt != done {
			return errRetirement
		}
	} else if transfer != nil {
		return errRetirement
	}
	for _, mode := range []string{"keys", "pre", "final"} {
		task, e := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
		if e != nil {
			return e
		}
		step := stepByMode[mode]
		if step == nil {
			if task != nil {
				return errRetirement
			}
			continue
		}
		if step["status"] == "failed" && task == nil {
			continue
		}
		if task == nil || task.Kind != "gateway-rsync-transfer" || task.Slug != in.Slug || task.MigrationID != in.MigrationID || task.Mode != mode ||
			task.SourceGatewayID != in.From || task.TargetGatewayID != in.To || task.StartedAt < in.ClaimStartedAt || task.CompletedAt == nil ||
			*task.CompletedAt < task.StartedAt || *task.CompletedAt > retirementTime(step, "completedAt") || task.AttemptID == "" || task.Attempt < 1 ||
			task.LeaseOwner != nil || task.LeaseExpiresAt != nil || task.LeasePod != nil || task.LeaseRestartCount != nil {
			return errRetirement
		}
		if step["status"] == "done" && !completedTask(task, in) {
			return errRetirement
		}
		if step["status"] == "failed" && (task.Status != "failed" || task.Error == nil) {
			return errRetirement
		}
	}
	return verifyIdleOperatorTransfers(ctx, tx, in)
}

func verifyIdleOperatorTransfers(ctx context.Context, tx *platformstate.Store, in HandoffRequest) error {
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(tasks, func(t platformstate.MigrationTransferTask) bool {
		return t.Slug == in.Slug || t.TargetGatewayID == in.To || t.SourceGatewayID == in.To
	}) {
		return errRetirement
	}
	return nil
}
