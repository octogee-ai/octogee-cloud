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
func (d *deploymentReconciler) compensateAutomatic(ctx context.Context, op platformstate.OperationRecord) error {
	if op.Output["sharedRebuildVersion"] != "1" || !slices.Contains([]string{"quiescing", "saved", "prepared"}, textField(op.Output, "phase")) || op.SourceRuntimeRecovery["sharedSourceExclusionStarted"] != nil || op.CutoverCommittedAt != nil || op.RestoreAttempt != nil || d.surge == nil {
		return nil
	}
	r := d.rebuildRun(op)
	r.compensating = true
	if err := r.mountedOriginal(ctx); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if op.Revision != r.op.Revision || op.SourceRuntimeRecovery["sharedSourceRollback"] != nil {
			return errRebuildOwner
		}
		saved := map[string]any{}
		maps.Copy(saved, op.SourceRuntimeRecovery)
		saved["sharedSourceRollback"] = "started"
		now := d.now().UnixMilli()
		out := maps.Clone(op.Output)
		out["phase"], out["rollbackStartedAt"] = "resume-source-scheduler", now
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"sourceRuntimeRecovery": saved, "output": out, "lastProgressAt": now}, opFence(op))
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
			return tx.Journal.PatchOperation(ctx, r.id, map[string]any{"lastProgressAt": at, "output": out}, opFence(*r.op))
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
		return errRebuildAck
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
		var steps []any
		step := func(name, status string, at int64) {
			steps = append(steps, map[string]any{"name": name, "status": status, "completedAt": at})
		}
		if saved["savedAt"] != nil {
			step("save-schedules", "done", number(saved["flushStartedAt"]))
			step("save-source", "done", number(saved["savedAt"]))
			if saved["targetPreflight"] == nil {
				step("preflight-target", "failed", rollbackAt)
			}
		}
		step("resume-source-scheduler", "done", schedulerAt)
		step("resume-source-ingress", "done", now)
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
