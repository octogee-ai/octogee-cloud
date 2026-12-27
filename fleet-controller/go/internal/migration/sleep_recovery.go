package migration

import (
	"context"
	"errors"
	"maps"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// RecoverDrainedBuilder restores ingress while an isolated target is unavailable.
// A pre-copy has no serving rights. Retain the rollback and its cleanup obligation
// until the normal worker can unmount it. Never reverse a claimed final transfer.
func RecoverDrainedBuilder(ctx context.Context, w TransferWorker, initial MoveState, src surge.SurgePod, verify func(context.Context, MoveState) error) error {
	op, in := initial.Operation, initial.Request
	if in.BuilderLease == "" || initial.Assignment.State != "quiescing" || initial.Source.GatewayClass != "shared" ||
		op.CutoverCommittedAt != nil || op.SchedulerHandoff["builderAcknowledgment"] != nil || op.SchedulerHandoff["forwardRecovery"] != nil ||
		initial.Transfer == nil || initial.Transfer.RestoredTo != "" || len(op.Steps) < 2 {
		return nil
	}
	last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	prior, _ := op.Steps[len(op.Steps)-2].(map[string]any)
	start := last["name"] == finalStep && last["status"] == "running"
	if !start && !(RollingBack(op) && prior["name"] == finalStep && prior["status"] == "failed") {
		return nil
	}
	if _, err := checkReplayBoundary(ctx, w.DB, in); !errors.Is(err, ErrWakePending) {
		return err
	}
	task, err := w.DB.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
	if err != nil || task != nil {
		return err
	}
	pinned, err := recordedPod(op.Output["sourceEndpoint"])
	if err != nil || pinned.UID != src.UID || pinned.GatewayContainerID != src.GatewayContainerID || pinned.PodIP != src.PodIP {
		return errors.New("drained Shared source changed")
	}
	m := moveSession{SharedMove: SharedMove{Worker: w, Source: src, CheckPair: verify}, MoveState: initial, phase: finalStep}
	if !reflect.DeepEqual(op.SchedulerHandoff, m.handoff()) {
		return errors.New("migration checkpoint mismatch")
	}
	if start {
		// advance fences the operation revision and checks again that no
		// competing worker has claimed the final import.
		if err := m.advance(ctx, revertStep, nil); err != nil {
			return err
		}
		live, err := w.DB.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if live == nil || !RollingBack(*live) {
			return errors.New("migration rollback changed")
		}
		m.Operation = *live
	}
	m.phase = revertStep
	source := surge.MoveEndpoint{Pod: src, GatewayID: in.From, MigrationID: in.MigrationID, Slug: in.Slug}
	if err := m.check(ctx); err != nil {
		return err
	}
	if err := w.Client.Resume(ctx, source, false); err != nil {
		return err
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	// The response can be lost before the transaction below. Retry the
	// original records unchanged: scheduleTransfer.restoreOne recognizes
	// their declaration keys or source job IDs and leaves restored jobs intact.
	if err := w.Client.RestoreJobs(ctx, source, initial.Transfer.Records); err != nil {
		return err
	}
	if err := verify(ctx, initial); err != nil {
		return err
	}
	return w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.restore-shared-during-wake"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		now := w.Now().UnixMilli()
		if err := tx.ScheduleTransfers.Patch(ctx, in.UID, in.MigrationID, map[string]any{"restoreAttemptedTo": in.From, "restoreAttemptedAt": now, "restoreFailures": []any{}, "restoredTo": in.From, "restoredAt": now}, initial.Transfer.Revision); err != nil {
			return err
		}
		marker := maps.Clone(initial.User.Fences.Migration)
		marker["state"], marker["phase"] = "preparing", "waiting"
		if err := tx.Users.SetFence(ctx, in.UID, "migration", marker, initial.User.Fences.Migration); err != nil {
			return err
		}
		a := initial.Assignment
		return tx.Gateways.PatchAssignment(ctx, in.From, in.UID, map[string]any{"state": "serving", "updatedByOperationId": op.ID, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{"quiescing"}})
	})
}
