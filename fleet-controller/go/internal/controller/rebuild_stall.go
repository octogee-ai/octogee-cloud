package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"maps"
	"time"
)

func (d *deploymentReconciler) trackRebuildStall(ctx context.Context, op platformstate.OperationRecord, cause error) error {
	if op.Status != "running" || op.Output["rebuildVersion"] != "1" || op.Output["phase"] != "holding" || op.Input["sourceInstanceId"] == nil || op.SourceRuntimeRecovery["parkedRollback"] != nil || op.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || op.RestoreAttempt["phase"] != "dispatched" || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || value(op.Origin) != "operator" {
		return nil
	}
	now := d.now().UnixMilli()
	out := maps.Clone(op.Output)
	key := helm.CanonicalFingerprint(cause.Error())
	if out["stallCause"] != key {
		out["stallCause"], out["failures"], out["stuckSince"], out["stalledSince"] = key, 0, now, nil
	}
	count := number(out["failures"]) + 1
	out["failures"] = count
	if count == 3 {
		out["stalledSince"] = now
	}
	patch := map[string]any{"output": out}
	if count < 3 || number(out["stalledSince"]) > now-int64(30*time.Minute/time.Millisecond) {
		return d.store.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.stall-park"}, func(tx *platformstate.Store) error {
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != op.Revision {
			return errRebuildOwner
		}
		key := fmt.Sprintf("operation-parked:%s:%d", op.ID, number(out["stalledSince"]))
		auditID := fmt.Sprintf("audit-%x", sha256.Sum256([]byte(key)))
		mutation := map[string]any{"operationId": op.ID, "kind": "park-operation", "reason": "repeated-failure", "stalledSince": out["stalledSince"]}
		message := "Durable rebuild is awaiting a verified target restore"
		if err := tx.Journal.CreateAudit(ctx, map[string]any{"id": auditID, "idempotencyKey": key, "recordType": "audit", "lifecycleStage": "action-completed", "schemaVersion": 1, "actor": "fleet-controller", "forced": false, "what": "park a stalled durable rebuild", "why": message, "target": map[string]any{"operationId": op.ID}, "preActionStatus": map[string]any{"status": op.Status}, "mutation": mutation, "mutationFingerprint": helm.CanonicalFingerprint(mutation), "status": "completed", "outcome": "completed", "aliasPlan": []any{}, "createdAt": now, "completedAt": now}); err != nil {
			return err
		}
		patch["stallPark"] = map[string]any{"parkedAt": now, "reason": "repeated-failure", "repeatedError": message, "lastError": message, "attempts": count, "consecutiveFailures": count, "stuckSince": out["stuckSince"], "stalledSince": out["stalledSince"], "auditId": auditID, "queuedBehind": []any{}}
		patch["status"], patch["startedAt"], patch["waitingOn"], patch["nextAttemptAt"] = "pending", platformstate.Clear, "parked; an operator resumes it", platformstate.Clear
		return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
	})
}
func (d *deploymentReconciler) resumeRebuild(ctx context.Context, op platformstate.OperationRecord) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.resume"}, func(tx *platformstate.Store) error {
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != op.Revision || op.StartedAt != nil || op.StallPark["resumedAt"] == nil || op.Output["phase"] != "holding" || op.Output["rebuildVersion"] != "1" || op.CutoverCommittedAt != nil || op.RestoreAttempt["phase"] != "dispatched" || op.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || op.CancellationRequestedAt != nil {
			return errRebuildOwner
		}
		u, err := tx.Users.Get(ctx, textField(op.Input, "uid"))
		if err != nil {
			return err
		}
		if u == nil || u.Fences.Migration["operationId"] != op.ID || !sameDispatch(op.RestoreAttempt, u.Fences.RestoreFence) {
			return errRebuildOwner
		}
		now := d.now().UnixMilli()
		attempt := maps.Clone(op.RestoreAttempt)
		attempt["claimStartedAt"] = now
		if err := tx.Users.SetFence(ctx, u.UID, "restoreFence", attempt, u.Fences.RestoreFence); err != nil {
			return err
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "running", "startedAt": now, "lastResumedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear, "restoreAttempt": attempt, "output": map[string]any{"phase": "holding", "rebuildVersion": "1"}}, opFence(op))
	})
}
