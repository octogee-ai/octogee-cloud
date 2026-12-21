package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func (d *deploymentReconciler) trackRebuildStall(ctx context.Context, op platformstate.OperationRecord, cause error) error {
	native := op.Output["rebuildVersion"] == "1" && op.Input["sourceInstanceId"] != nil && value(op.Origin) == "operator"
	shared := op.Output["sharedRebuildVersion"] == "1" && op.Input["plannedSharedRestore"] != nil && (value(op.Origin) == "automatic" || isOperatorSharedRebuildOp(op))
	if native {
		if op.Status != "running" || op.Output["phase"] != "holding" || op.SourceRuntimeRecovery["parkedRollback"] != nil || op.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || op.RestoreAttempt["phase"] != "dispatched" || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil {
			return nil
		}
	} else if shared {
		if op.Status != "running" || op.SourceRuntimeRecovery["parkedRollback"] != nil || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil {
			return nil
		}
	} else {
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
	parkAt := number(out["stalledSince"]) + stallInterval
	if count < 3 || now < parkAt {
		// Keep the first three attempts and the park deadline unchanged.
		// Require a direct conflict: a joined transcript cleanup error must retry immediately.
		if e, ok := cause.(*surge.SchedulerError); ok && shared && count >= 3 &&
			op.RestoreAttempt["freshRuntimeStores"] == true && e.Status == http.StatusConflict &&
			e.Code == "fresh target restore not confirmed" && e.Message == "" {
			patch["nextAttemptAt"] = min(now+(15*time.Second).Milliseconds(), parkAt)
		}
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
		if shared && op.Output["phase"] != "holding" {
			message = "Durable rebuild stalled in phase " + textField(op.Output, "phase")
		}
		if err := tx.Journal.CreateAudit(ctx, map[string]any{
			"id": auditID, "idempotencyKey": key, "recordType": "audit", "schemaVersion": 1,
			"actor": "fleet-controller", "forced": false, "what": "park a stalled durable rebuild", "why": message,
			"target": map[string]any{"operationId": op.ID}, "preActionStatus": map[string]any{"status": op.Status},
			"mutation": mutation, "mutationFingerprint": helm.CanonicalFingerprint(mutation), "aliasPlan": []any{},
			"actionClaimId": auditID, "actionStartedAt": now, "actionRecoveryCount": 0,
			"status": "completed", "lifecycleStage": "action-completed", "outcome": "completed",
			"createdAt": now, "completedAt": now, "expireAt": platformstate.JournalExpiry(now),
		}); err != nil {
			return err
		}
		patch["stallPark"] = map[string]any{"parkedAt": now, "reason": "repeated-failure", "repeatedError": message, "lastError": message, "attempts": count, "consecutiveFailures": count, "stuckSince": out["stuckSince"], "stalledSince": out["stalledSince"], "auditId": auditID, "queuedBehind": []any{}}
		if steps := closeRunningRebuildStep(op.Steps, "failed", now); steps != nil {
			patch["steps"] = steps
		}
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
		shared := op.Output["sharedRebuildVersion"] == "1" && (value(op.Origin) == "automatic" || isOperatorSharedRebuildOp(op))
		retargeted := shared && op.Output["phase"] == "saved" && op.RestoreAttempt == nil && validRetarget(op)
		sharedNoDispatch := shared && op.RestoreAttempt == nil
		if current == nil || current.Revision != op.Revision || op.Status != "pending" || op.StartedAt != nil || op.StallPark["resumedAt"] == nil || !shared && op.Output["rebuildVersion"] != "1" || op.CutoverCommittedAt != nil || !retargeted && !sharedNoDispatch && (op.Output["phase"] != "holding" || op.RestoreAttempt["phase"] != "dispatched") || !shared && op.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || op.CancellationRequestedAt != nil {
			return errRebuildOwner
		}
		u, err := tx.Users.Get(ctx, textField(op.Input, "uid"))
		if err != nil {
			return err
		}
		if u == nil || u.Fences.Migration["operationId"] != op.ID || (retargeted || sharedNoDispatch) && u.Fences.RestoreFence != nil || !retargeted && !sharedNoDispatch && !sameDispatch(op.RestoreAttempt, u.Fences.RestoreFence) {
			return errRebuildOwner
		}
		now := d.now().UnixMilli()
		version := "rebuildVersion"
		if shared {
			version = "sharedRebuildVersion"
		}
		patch := map[string]any{"status": "running", "startedAt": now, "lastResumedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear, "output": map[string]any{"phase": op.Output["phase"], version: "1"}}
		if steps := rebuildResumeSteps(op.Steps, rebuildStepName(textField(op.Output, "phase"), shared), now); steps != nil {
			patch["steps"] = steps
		}
		if retargeted || sharedNoDispatch {
			return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
		}
		attempt := maps.Clone(op.RestoreAttempt)
		attempt["claimStartedAt"] = now
		fence := maps.Clone(attempt)
		delete(fence, "freshRuntimeStoreReceipt")
		if err := tx.Users.SetFence(ctx, u.UID, "restoreFence", fence, u.Fences.RestoreFence); err != nil {
			return err
		}
		patch["restoreAttempt"] = attempt
		return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
	})
}
