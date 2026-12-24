package controller

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var errRebuildDrain = errors.New("original Shared gateway still has active sessions")

const sharedSourceRestored = "automatic Shared rebuild restored its original source"

func (r *rebuildRun) compensationCustody(ctx context.Context, tx *platformstate.Store) error {
	op := r.op
	if op.SourceRuntimeRecovery["sharedSourceExclusionStarted"] != nil || op.SourceRuntimeRecovery["sharedSourceExclusionConfirmed"] != nil || op.RestoreAttempt != nil || op.SchedulerHandoff != nil || op.UserMigrationV2 != nil || op.SourceTransferExecution != nil || op.CutoverCommittedAt != nil || op.SupersededBy != nil || op.RestoreRuntimeRecovery != nil || r.prior == nil || r.next != nil || len(op.Progress) > 0 {
		return errRebuildOwner
	}
	stores, err := tx.AgentStores.List(ctx, r.uid)
	if err != nil {
		return err
	}
	found := false
	for _, store := range stores {
		if store.Kind != "agent" || store.AgentID == "octogee-unmatched-route" {
			continue
		}
		if !migration.AgentForSlug(store.AgentID, r.slug) || value(store.GatewayID) != r.from || store.AssignmentEpoch == nil || *store.AssignmentEpoch != r.epoch || store.Schema == "" || store.StoreID == "" {
			return errRebuildOwner
		}
		found = found || store.AgentID == "octogee-"+r.slug+"-coach"
	}
	if !found {
		return errRebuildOwner
	}
	return nil
}
func (r *rebuildRun) mountedOriginal(ctx context.Context) error {
	if err := r.rebindAutomaticPods(ctx); err != nil {
		return err
	}
	if err := r.tx(ctx, nil); err != nil {
		return err
	}
	if err := r.observeSource(ctx); err != nil {
		return err
	}
	roster, err := r.d.surge.ErasureRoster(ctx, r.pod, r.from)
	if err != nil {
		return err
	}
	if !slices.Contains(roster.Customers, r.slug) || slices.Contains(roster.MigratingIn, r.slug) {
		return errRebuildOwner
	}
	return nil
}
func (d *deploymentReconciler) canCompensateAutomatic(op platformstate.OperationRecord) bool {
	return op.Output["sharedRebuildVersion"] == "1" &&
		slices.Contains([]string{"quiescing", "saved", "prepared"}, textField(op.Output, "phase")) &&
		op.SourceRuntimeRecovery["sharedSourceExclusionStarted"] == nil &&
		op.CutoverCommittedAt == nil &&
		op.RestoreAttempt == nil &&
		d.surge != nil
}
func (d *deploymentReconciler) compensateAutomatic(ctx context.Context, op platformstate.OperationRecord) error {
	if !d.canCompensateAutomatic(op) {
		return nil
	}
	r := d.rebuildRun(op)
	r.compensating = true
	if err := r.mountedOriginal(ctx); err != nil {
		return err
	}
	expectedRev := r.op.Revision
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if expectedRev != r.op.Revision || r.op.SourceRuntimeRecovery["sharedSourceRollback"] != nil {
			return errRebuildOwner
		}
		saved := map[string]any{}
		maps.Copy(saved, r.op.SourceRuntimeRecovery)
		saved["sharedSourceRollback"] = "started"
		now := d.now().UnixMilli()
		out := maps.Clone(r.op.Output)
		out["phase"], out["rollbackStartedAt"] = "resume-source-scheduler", now
		patch := map[string]any{"sourceRuntimeRecovery": saved, "output": out, "lastProgressAt": now}
		if steps := rebuildTransitionSteps(r.op, textField(r.op.Output, "phase"), "resume-source-scheduler", true, now); steps != nil {
			patch["steps"] = steps
		}
		return tx.Journal.PatchOperation(ctx, r.op.ID, patch, opFence(*r.op))
	})
}
func (r *rebuildRun) resumeAutomaticSource(ctx context.Context) error {
	if err := r.mountedOriginal(ctx); err != nil {
		return err
	}
	if r.phase == "resume-source-scheduler" {
		if _, err := r.call(ctx, true, "scheduler", map[string]any{"phase": "resume"}); err != nil {
			return err
		}
		return r.tx(ctx, func(tx *platformstate.Store) error {
			at := r.d.now().UnixMilli()
			out := maps.Clone(r.op.Output)
			out["phase"], out["schedulerResumedAt"] = "resume-source-ingress", at
			patch := map[string]any{"lastProgressAt": at, "output": out}
			if steps := rebuildTransitionSteps(r.op, r.phase, "resume-source-ingress", true, at); steps != nil {
				patch["steps"] = steps
			}
			return tx.Journal.PatchOperation(ctx, r.id, patch, opFence(*r.op))
		})
	}
	if r.phase != "resume-source-ingress" {
		return errRebuildOwner
	}
	ack, err := r.call(ctx, true, "resume", map[string]any{})
	if err != nil {
		return err
	}
	if ack["resumed"] != true {
		return rebuildAck("source resume")
	}
	if err = r.mountedOriginal(ctx); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		now := r.d.now().UnixMilli()
		op := r.op
		rollbackAt, schedulerAt := number(op.Output["rollbackStartedAt"]), number(op.Output["schedulerResumedAt"])
		if rollbackAt < r.claim || schedulerAt < rollbackAt || now < schedulerAt {
			return errRebuildOwner
		}
		saved := maps.Clone(op.SourceRuntimeRecovery)
		saved["sharedSourceRollback"] = "complete"
		steps := automaticRollbackSteps(op.Steps, saved, r.claim, rollbackAt, schedulerAt, now)
		attempt := 1
		if op.Attempts != nil {
			attempt = *op.Attempts + 1
		}
		history := append(slices.Clone(op.AttemptHistory), map[string]any{"attempt": attempt, "startedAt": r.claim, "completedAt": now, "classification": "terminal", "error": sharedSourceRestored, "steps": steps})
		if err := tx.Gateways.PatchAssignment(ctx, r.from, r.uid, map[string]any{"state": "serving", "updatedByOperationId": r.id, "updatedAt": now}, &platformstate.GatewayAssignmentFence{Revision: r.prior.Revision, Epoch: &r.epoch, States: []string{"quiescing"}}); err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, r.uid, "migration", platformstate.Clear, r.u.Fences.Migration); err != nil {
			return err
		}
		return tx.Journal.PatchOperation(ctx, r.id, map[string]any{"sourceRuntimeRecovery": saved, "status": "failed", "error": sharedSourceRestored, "rolledBack": true, "attempts": attempt, "steps": steps, "attemptHistory": history, "output": map[string]any{"sourceRecoveryReason": "The Shared destination could not be verified before source exclusion"}, "completedAt": now, "lastProgressAt": now}, opFence(*op))
	})
}

func automaticRollbackSteps(existing []any, saved map[string]any, claimAt, rollbackAt, schedulerAt, completedAt int64) []any {
	var steps []any
	step := func(name, status string, startedAt, finishedAt int64) {
		steps = append(steps, map[string]any{"name": name, "status": status, "startedAt": startedAt, "completedAt": finishedAt})
	}
	if saved["savedAt"] != nil {
		flushStarted := number(saved["flushStartedAt"])
		savedAt := number(saved["savedAt"])
		step("save-schedules", "done", claimAt, flushStarted)
		step("save-source", "done", flushStarted, savedAt)
		if saved["targetPreflight"] == nil {
			step("preflight-target", "failed", savedAt, rollbackAt)
		} else {
			preflightStart, preflightEnd := stepWindow(existing, "preflight-target", savedAt, rollbackAt)
			step("preflight-target", "done", preflightStart, preflightEnd)
			step("prepare-source-exclusion", "failed", preflightEnd, rollbackAt)
		}
	}
	step("resume-source-scheduler", "done", rollbackAt, schedulerAt)
	step("resume-source-ingress", "done", schedulerAt, completedAt)
	return steps
}

func stepWindow(steps []any, name string, earliest, latest int64) (int64, int64) {
	for _, raw := range slices.Backward(steps) {
		step, _ := raw.(map[string]any)
		if step == nil || textField(step, "name") != name {
			continue
		}
		start, end := number(step["startedAt"]), number(step["completedAt"])
		if start < earliest || start > latest {
			start = earliest
		}
		if end < start || end > latest {
			end = latest
		}
		return start, end
	}
	return earliest, latest
}
