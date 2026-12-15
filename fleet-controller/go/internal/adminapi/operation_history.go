package adminapi

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// Product treats an omitted recovery flag as an unresolved handoff. Derive it
// from the journal on every read, without persisting a second source of truth.
type operationView struct {
	platformstate.OperationRecord
	SourceRecoveryPending *bool `json:"sourceRecoveryPending,omitempty"`
}

func viewOperation(op platformstate.OperationRecord) operationView {
	v := operationView{OperationRecord: op}
	if op.Kind == "migrate-user" {
		pending := activationRecoveryPending(&op)
		if op.Status == "failed" && op.Input["source"] == "builder-activation-lease" && op.Output["sharedMoveVersion"] == "1" {
			// Go rollback is complete only after the writer and scheduler
			// checks finish. Missing handoff evidence must still hold cleanup.
			pending = pending || op.RolledBack == nil || !*op.RolledBack || op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil || op.CutoverCommittedAt != nil
		}
		v.SourceRecoveryPending = &pending
	}
	return v
}

func viewOperations(ops []platformstate.OperationRecord) []operationView {
	rows := make([]operationView, 0, len(ops))
	for _, op := range ops {
		rows = append(rows, viewOperation(op))
	}
	return rows
}

func validAuditHistory(a map[string]any) bool {
	for _, key := range []string{"idempotencyKey", "mutationFingerprint", "actor", "what", "why"} {
		if strings.TrimSpace(asString(a[key])) == "" {
			return false
		}
	}
	for _, key := range []string{"target", "mutation", "preActionStatus"} {
		if _, ok := a[key].(map[string]any); !ok {
			return false
		}
	}
	clean := a["outcome"] == nil && a["partialOutcome"] == nil && a["error"] == nil && a["completedAt"] == nil
	stage := a["lifecycleStage"]
	if a["status"] == "recorded" {
		return clean && stage == "intent-recorded" && a["actionClaimId"] == nil && a["actionStartedAt"] == nil
	}
	if asString(a["actionClaimId"]) == "" || a["actionStartedAt"] == nil || a["actionRecoveryCount"] == nil {
		return false
	}
	if a["status"] == "in-progress" {
		return clean && stage == "action-started"
	}
	if a["completedAt"] == nil {
		return false
	}
	if a["status"] == "failed" {
		return stage == "action-failed" && a["outcome"] == "failed" && asString(a["error"]) != ""
	}
	if a["status"] != "completed" || a["error"] != nil {
		return false
	}
	if stage == "action-completed" {
		return a["outcome"] == "completed" && a["partialOutcome"] == nil
	}
	partial, _ := a["partialOutcome"].(map[string]any)
	return stage == "action-partial" && a["outcome"] == "partial" && asString(partial["summary"]) != ""
}

func historyAudit(a map[string]any) map[string]any {
	if !validAuditHistory(a) {
		return map[string]any{"id": a["id"], "recordType": "audit", "invalid": true, "schemaVersion": a["schemaVersion"], "status": "invalid", "lifecycleStage": "invalid", "createdAt": a["createdAt"], "completedAt": nil, "error": "Unsupported or malformed operation audit record"}
	}
	delete(a, "expireAt")
	a["createdBy"] = a["actor"]
	a["kind"] = a["mutation"].(map[string]any)["kind"]
	return a
}

func listOperationHistory(ctx context.Context, repo *platformstate.JournalRepo, status string, limit int) (any, error) {
	if status == "unresolved" {
		rows, err := repo.UnresolvedOperations(ctx, limit)
		return viewOperations(rows), err
	}
	ops, audits, err := repo.RecentHistory(ctx, status, limit)
	if err != nil {
		return nil, err
	}
	result := make([]any, 0, min(len(ops)+len(audits), 100))
	for len(result) < limit && (len(ops) > 0 || len(audits) > 0) {
		if len(audits) > 0 {
			at, _ := audits[0]["createdAt"].(int64)
			if len(ops) == 0 || at > ops[0].CreatedAt || (at == ops[0].CreatedAt && asString(audits[0]["id"]) > ops[0].ID) {
				result = append(result, historyAudit(audits[0]))
				audits = audits[1:]
				continue
			}
		}
		result = append(result, viewOperation(ops[0]))
		ops = ops[1:]
	}
	return result, nil
}
