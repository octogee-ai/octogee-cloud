package migration

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"time"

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
		(initial.Transfer != nil && initial.Transfer.RestoredTo != "") || len(op.Steps) < 2 {
		return nil
	}
	last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	prior, _ := op.Steps[len(op.Steps)-2].(map[string]any)
	phase, _ := last["name"].(string)
	start := !RollingBack(op)
	if !start {
		if prior["status"] != "failed" {
			return nil
		}
		phase, _ = prior["name"].(string)
	} else if last["status"] != "running" {
		return nil
	}
	switch phase {
	case stopStep, resumeStep:
		// Before the snapshot is journaled there are no captured schedules
		// to restore. A busy drain already has its own resume checkpoint.
		if initial.Transfer != nil && start {
			return errors.New("unexpected schedule transfer before drain")
		}
	case removeStep, flushStep, finalStep:
		if initial.Transfer == nil {
			return errors.New("missing source schedule transfer")
		}
	default:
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
	m := moveSession{SharedMove: SharedMove{Worker: w, Source: src, CheckPair: verify}, MoveState: initial, phase: phase}
	if !reflect.DeepEqual(op.SchedulerHandoff, m.handoff()) {
		return errors.New("migration checkpoint mismatch")
	}
	source := surge.MoveEndpoint{Pod: src, GatewayID: in.From, MigrationID: in.MigrationID, Slug: in.Slug}
	if start && phase == resumeStep {
		if err := m.check(ctx); err != nil {
			return err
		}
		if err := w.Client.Resume(ctx, source, false); err != nil {
			return err
		}
		return m.advance(ctx, drainStep, nil)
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
	if err := m.check(ctx); err != nil {
		return err
	}
	if err := w.Client.Resume(ctx, source, false); err != nil {
		return err
	}
	if err := m.check(ctx); err != nil {
		return err
	}
	// Reserve this exact transfer revision before restoring any job. A
	// competing worker cannot mark the source serving while this RPC is
	// outstanding. Roll back both the reservation and the serving change
	// on failure. Never automatically retry a transaction with an RPC.
	// Allow the schedule RPC's 330s timeout and a final source check,
	// with the database lock outliving both.
	ctx, cancel := context.WithTimeout(ctx, 345*time.Second)
	defer cancel()
	return w.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.restore-shared-during-wake", MaxAttempts: 1, IdleInTxSessionTimeout: "360s"}, func(tx *platformstate.Store) error {
		if err := m.read(ctx, tx); err != nil {
			return err
		}
		now := w.Now().UnixMilli()
		if initial.Transfer != nil {
			if err := tx.ScheduleTransfers.Patch(ctx, in.UID, in.MigrationID, map[string]any{"restoreAttemptedTo": in.From, "restoreAttemptedAt": now, "restoreFailures": []any{}, "restoredTo": in.From, "restoredAt": now}, initial.Transfer.Revision); err != nil {
				return err
			}
			if err := w.Client.RestoreJobs(ctx, source, initial.Transfer.Records); err != nil {
				return err
			}
		}
		if err := verify(ctx, initial); err != nil {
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
