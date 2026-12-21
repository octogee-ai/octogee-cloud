package adminapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type recoverMissingSchedulesPlan struct {
	Op                   platformstate.OperationRecord
	Transfer             platformstate.ScheduleTransfer
	UID                  string
	Slug                 string
	MigrationID          string
	SchedulerMigrationID string
	AgentIDs             []string
	AlreadyPresent       bool
}

func parseOwnedAgentIDs(raw any, slug string) ([]string, bool) {
	var out []string
	switch items := raw.(type) {
	case []string:
		out = make([]string, 0, len(items))
		out = append(out, items...)
	case []any:
		out = make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
	default:
		return nil, false
	}
	if len(out) == 0 {
		return nil, false
	}
	coach := "octogee-" + slug + "-coach"
	seen := make(map[string]bool, len(out))
	for _, id := range out {
		if id == "" || seen[id] || !migration.AgentForSlug(id, slug) {
			return nil, false
		}
		seen[id] = true
	}
	if !seen[coach] {
		return nil, false
	}
	return out, true
}

func planRecoverMissingSchedules(ctx context.Context, tx *platformstate.Store, opID string) (recoverMissingSchedulesPlan, error) {
	var plan recoverMissingSchedulesPlan
	op, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil {
		return plan, err
	}
	if op == nil {
		return plan, sharedRefusal("operation-changed", "operation no longer exists")
	}
	plan.Op = *op
	if op.Kind != "migrate-user" {
		return plan, sharedRefusal("not-a-move", "operation is not a migrate-user operation")
	}
	if op.Status != "running" || op.CompletedAt != nil {
		return plan, sharedRefusal("operation-not-running", "operation must be running and not completed")
	}
	if op.CutoverCommittedAt == nil {
		return plan, sharedRefusal("move-not-committed", "operation cutover has not committed")
	}
	if len(op.Steps) == 0 {
		return plan, sharedRefusal("wrong-step", "operation has no steps")
	}
	lastStep, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	if asString(lastStep["name"]) != "restore-schedules" || asString(lastStep["status"]) != "running" {
		return plan, sharedRefusal("wrong-step", "current step must be a running restore-schedules step")
	}
	if strings.TrimSpace(asString(op.Output["replacedPodUid"])) == "" {
		return plan, sharedRefusal("target-pod-not-replaced", "operation has no replacedPodUid; target Shared pod was not replaced")
	}
	if strings.TrimSpace(asString(op.Output["returnInstance"])) == "" {
		return plan, sharedRefusal("not-a-native-return", "operation has no returnInstance; only native returns can recover missing schedules")
	}
	schedulerMigrationID := strings.TrimSpace(asString(op.SchedulerHandoff["migrationId"]))
	if schedulerMigrationID == "" {
		return plan, sharedRefusal("scheduler-migration-missing", "operation has no scheduler handoff migrationId")
	}
	uid := strings.TrimSpace(asString(op.Input["uid"]))
	slug := strings.TrimSpace(asString(op.Input["userSlug"]))
	if uid == "" || slug == "" || (op.InputUID != nil && *op.InputUID != uid) {
		return plan, sharedRefusal("operation-scope-invalid", "operation input is missing a valid uid or userSlug")
	}
	migrationID := "mig-" + op.ID
	tr, err := tx.ScheduleTransfers.Get(ctx, uid, migrationID)
	if err != nil {
		return plan, err
	}
	if tr == nil {
		return plan, sharedRefusal("schedule-transfer-missing", "schedule transfer does not exist for "+migrationID)
	}
	plan.Transfer = *tr
	plan.UID = uid
	plan.Slug = slug
	plan.MigrationID = migrationID
	plan.SchedulerMigrationID = schedulerMigrationID
	if tr.RestoredTo != "" {
		return plan, sharedRefusal("schedule-already-restored", "schedule transfer has already been restored")
	}
	if tr.NativeExport == nil {
		return plan, sharedRefusal("native-export-missing", "schedule transfer has no nativeExport")
	}
	if asString(tr.NativeExport["operationId"]) != schedulerMigrationID {
		return plan, sharedRefusal("native-export-mismatch", "schedule transfer nativeExport operationId does not match scheduler handoff migrationId")
	}
	agentIDs, ok := parseOwnedAgentIDs(tr.NativeExport["agentIds"], slug)
	if !ok {
		return plan, sharedRefusal("native-export-agents-invalid", "nativeExport agentIds must be a non-empty list of agents owned by "+slug+" including octogee-"+slug+"-coach")
	}
	plan.AgentIDs = agentIDs
	if rawSnap, present := tr.NativeExport["snapshot"]; present && rawSnap != nil {
		if tr.NativeExport["operatorRecoveredAt"] != nil {
			plan.AlreadyPresent = true
			return plan, nil
		}
		return plan, sharedRefusal("snapshot-already-present", "schedule transfer nativeExport already contains a snapshot")
	}
	return plan, nil
}

func handleRecoverMissingSchedules(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		reason, _ := body["reason"].(string)
		reason = strings.TrimSpace(reason)
		if reason == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a reason is required to recover missing schedules"})
			return
		}
		confirm, ok := body["confirmEmptySchedules"].(bool)
		if !ok || !confirm {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "confirmEmptySchedules must be true"})
			return
		}
		op, err := deps.Store.Journal.GetOperation(ctx, id)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if op == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "operation does not exist"})
			return
		}

		var plan recoverMissingSchedulesPlan
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.recover-missing-schedules.plan", ReadOnly: true}, func(tx *platformstate.Store) error {
			var e error
			plan, e = planRecoverMissingSchedules(ctx, tx, id)
			return e
		})
		if RespondAuditOrRefusalError(w, err) {
			return
		}
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if plan.AlreadyPresent {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"operationId":    id,
				"recovered":      false,
				"alreadyPresent": true,
			})
			return
		}

		actorUID := "unknown"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		input := MutationInput{
			Req:  r,
			What: "recover missing portable schedules for a committed native return",
			Why:  reason,
			Target: map[string]any{
				"operationId": id,
				"uid":         plan.UID,
				"migrationId": plan.MigrationID,
			},
			PreActionStatus: map[string]any{
				"status":           plan.Op.Status,
				"steps":            plan.Op.Steps,
				"transferRevision": plan.Transfer.Revision,
			},
			Mutation: map[string]any{
				"kind":                  "recover-missing-schedules",
				"operationId":           id,
				"migrationId":           plan.MigrationID,
				"revision":              plan.Op.Revision,
				"transferRevision":      plan.Transfer.Revision,
				"agentIds":              plan.AgentIDs,
				"confirmEmptySchedules": true,
			},
			Forced:           true,
			IdempotencyScope: "recover-missing-schedules:" + id + ":" + plan.Op.Revision + ":" + plan.Transfer.Revision,
		}
		respondMutationOutcome(w, r, deps.Auditor, input, http.StatusAccepted, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			now := deps.Now().UnixMilli()
			txErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.recover-missing-schedules"}, func(tx *platformstate.Store) error {
				fresh, e := planRecoverMissingSchedules(ctx, tx, id)
				if e != nil {
					return e
				}
				if fresh.AlreadyPresent || fresh.Op.Revision != plan.Op.Revision || fresh.Transfer.Revision != plan.Transfer.Revision {
					return sharedRefusal("operation-changed", "the operation or schedule transfer changed before recovery was recorded; read it again")
				}
				export := maps.Clone(fresh.Transfer.NativeExport)
				export["snapshot"] = map[string]any{
					"version":     1,
					"operationId": fresh.SchedulerMigrationID,
					"agentIds":    slices.Clone(fresh.AgentIDs),
					"jobs":        []any{},
					"scratch":     []any{},
				}
				export["operatorRecoveredAt"] = now
				export["operatorRecoveredBy"] = actorUID
				export["operatorRecoveredReason"] = reason
				export["operatorRecoveredAuditId"] = claim.AuditID
				if e := tx.ScheduleTransfers.Patch(ctx, fresh.UID, fresh.MigrationID, map[string]any{"nativeExport": export}, fresh.Transfer.Revision); e != nil {
					return e
				}
				return tx.Journal.PatchOperation(ctx, fresh.Op.ID, map[string]any{
					"nextAttemptAt":  platformstate.Clear,
					"lastProgressAt": now,
				}, &platformstate.OperationFence{
					Revision:     fresh.Op.Revision,
					Statuses:     []string{"running"},
					HasStartedAt: true,
					StartedAt:    fresh.Op.StartedAt,
				})
			})
			if txErr != nil {
				var stale *platformstate.FenceMismatchError
				if errors.As(txErr, &stale) {
					txErr = sharedRefusal("operation-changed", "the operation or schedule transfer changed before recovery was recorded; read it again")
				}
				return nil, MutationClassification{Outcome: "failed", Error: txErr.Error()}, txErr
			}
			return map[string]any{"operationId": id, "recovered": true}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
