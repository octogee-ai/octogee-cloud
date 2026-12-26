package adminapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const retryMutation = "retry-rolled-back-shared-rebuild"
const rollbackComplete = "automatic Shared rebuild restored its original source"

func SharedRetryID(id string) string {
	sum := sha256.Sum256([]byte("shared-rebuild-retry\x00" + id))
	return fmt.Sprintf("placement-%x", sum[:16])
}

func retryStep(steps []any, name, status string) int64 {
	at := int64(-1)
	for _, raw := range steps {
		step := rebuildMap(raw)
		if step["name"] != name {
			continue
		}
		if step["status"] != status || at != -1 {
			return -1
		}
		at = rollbackNumber(step["completedAt"])
		if at < 0 {
			return -1
		}
	}
	return at
}

func validRetryParent(op platformstate.OperationRecord) bool {
	if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || ptrStringValue(op.Error) != rollbackComplete || op.StartedAt == nil || op.CompletedAt == nil || op.Attempts == nil || len(op.AttemptHistory) == 0 {
		return false
	}
	if op.RestoreAttempt != nil || op.RestoreRuntimeRecovery != nil || op.CutoverCommittedAt != nil || op.SchedulerHandoff != nil || op.SchedulerHandoffReleased != nil || op.SchedulerHandoffLost != nil || op.UserMigrationV2 != nil || op.SourceTransferExecution != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil || len(op.Progress) != 0 {
		return false
	}
	i, rec := op.Input, op.SourceRuntimeRecovery
	if op.Kind != "migrate-user" || ptrStringValue(op.Origin) != "automatic" || ptrStringValue(op.CreatedBy) != placementActor || i["source"] != placementSource || i["durableRebuild"] != true || i["durableRecovery"] != nil || rec["sharedSourceRollback"] != "complete" || rec["sharedSourceExclusionStarted"] != nil || rec["sharedSourceExclusionConfirmed"] != nil {
		return false
	}
	last := rebuildMap(op.AttemptHistory[len(op.AttemptHistory)-1])
	if last["classification"] != "terminal" || last["error"] != rollbackComplete || rollbackNumber(last["startedAt"]) != *op.StartedAt || rollbackNumber(last["completedAt"]) != *op.CompletedAt || rollbackNumber(last["attempt"]) != int64(*op.Attempts) {
		return false
	}
	steps, _ := last["steps"].([]any)
	for _, raw := range steps {
		name := rebuildMap(raw)["name"]
		if name == "exclude-source" || name == "restore-target" {
			return false
		}
	}
	scheduler, ingress := retryStep(steps, "resume-source-scheduler", "done"), retryStep(steps, "resume-source-ingress", "done")
	if *op.StartedAt <= 0 || scheduler < *op.StartedAt || ingress < scheduler || ingress > *op.CompletedAt {
		return false
	}
	a := platformstate.GatewayAssignment{UID: asString(i["uid"]), Slug: asString(i["userSlug"]), GatewayID: asString(i["fromGatewayId"]), Epoch: int(rollbackNumber(i["expectedSourceEpoch"]))}
	to := asString(i["toGatewayId"])
	target := rebuildMap(i["plannedSharedRestore"])
	if a.UID == "" || a.Slug == "" || a.GatewayID == "" || a.Epoch < 0 || to == "" || to == a.GatewayID || ptrStringValue(op.InputUID) != a.UID || ptrStringValue(op.GatewayID) != to || asString(i["sourcePodUid"]) == "" || asString(target["targetPodUid"]) == "" || target["targetPodUid"] == i["sourcePodUid"] {
		return false
	}
	if i["sharedRebuildRetryOf"] != nil {
		prior := asString(i["sharedRebuildRetryOf"])
		return prior != "" && op.ID == SharedRetryID(prior)
	}
	return op.ID == SharedDrainMove(a, to, 0).ID
}

func rollbackSchedule(op platformstate.OperationRecord, t *platformstate.ScheduleTransfer) bool {
	saved, i := op.SourceRuntimeRecovery, op.Input
	if t == nil {
		return len(saved) == 1 && saved["sharedSourceRollback"] == "complete"
	}
	if t.MigrationID != "mig-"+op.ID || t.Slug != i["userSlug"] || t.SourceGatewayID != i["fromGatewayId"] || t.TargetGatewayID != i["toGatewayId"] || t.Records == nil || t.Skipped == nil || len(t.Records)+len(t.Skipped) > 0 || t.RestoreAttemptedTo != "" || t.RestoredTo != "" || t.RestoreAttemptedAt != 0 || t.RestoredAt != 0 || t.RestoreFailures != nil {
		return false
	}
	p := RebuildPlan{Snapshot: rebuildMap(t.NativeExport["snapshot"])}
	if p.Snapshot["operationId"] != t.MigrationID || !reflect.DeepEqual(t.NativeExport["agentIds"], p.Snapshot["agentIds"]) || !p.parseSchedule(t.Slug, "", "") {
		return false
	}
	if saved["kind"] != "durable-rebuild" || rollbackNumber(saved["sourceEpoch"]) != rollbackNumber(i["expectedSourceEpoch"]) || !configRevisionPattern.MatchString(asString(saved["expectedSystemConfigCommit"])) || !validWorkspace(rebuildMap(saved["workspaceCommits"])) {
		return false
	}
	steps, _ := rebuildMap(op.AttemptHistory[len(op.AttemptHistory)-1])["steps"].([]any)
	first, flush, second := retryStep(steps, "save-schedules", "done"), rollbackNumber(saved["flushStartedAt"]), retryStep(steps, "save-source", "done")
	at, failed := rollbackNumber(saved["savedAt"]), retryStep(steps, "preflight-target", "failed")
	if saved["targetPreflight"] != nil {
		preflight, target := rebuildMap(saved["targetPreflight"]), rebuildMap(i["plannedSharedRestore"])
		pod, done := asString(preflight["targetPodUid"]), retryStep(steps, "preflight-target", "done")
		failed = retryStep(steps, "prepare-source-exclusion", "failed")
		if pod == "" || pod != target["targetPodUid"] || preflight["configRevision"] != saved["expectedSystemConfigCommit"] || done < at || failed < done {
			return false
		}
	}
	return at == t.SnapshotAt && *op.StartedAt <= first && first <= flush && flush <= second && second <= at && at <= failed && failed <= retryStep(steps, "resume-source-scheduler", "done")
}

func IsSharedRetryParent(ctx context.Context, tx *platformstate.Store, child, parent platformstate.OperationRecord) (bool, error) {
	i := child.Input
	id := asString(i["sharedRebuildRetryAuditId"])
	if !validRetryParent(parent) || id == "" || child.Kind != "migrate-user" || ptrStringValue(child.Origin) != "automatic" || ptrStringValue(child.CreatedBy) != placementActor || child.ID != SharedRetryID(parent.ID) || i["sharedRebuildRetryOf"] != parent.ID || ptrStringValue(child.InputUID) != parent.Input["uid"] || ptrStringValue(child.GatewayID) != parent.Input["toGatewayId"] {
		return false, nil
	}
	for _, key := range []string{"source", "uid", "userSlug", "fromGatewayId", "toGatewayId"} {
		if i[key] != parent.Input[key] {
			return false, nil
		}
	}
	audit, err := tx.Journal.GetAudit(ctx, id)
	if err != nil {
		return false, err
	}
	target := rebuildMap(audit["target"])
	if i["sharedSourceRepairId"] != nil && asString(i["sharedSourceRepairId"]) == "" || !reflect.DeepEqual(target["sharedSourceRepairId"], i["sharedSourceRepairId"]) {
		return false, nil
	}
	ok := rebuildMap(audit["mutation"])["kind"] == retryMutation && target["operationId"] == parent.ID && target["retryOperationId"] == child.ID && asString(audit["actor"]) != "" && audit["forced"] == false && asString(audit["action_claim_id"]) != ""
	return ok && (audit["status"] == "in-progress" && audit["lifecycle_stage"] == "action-started" || audit["status"] == "completed" && audit["outcome"] == "completed"), nil
}

// Re-read both writers and the restored source immediately before arming the new migration.
func VerifySharedRetry(ctx context.Context, tx *platformstate.Store, child platformstate.OperationRecord, now int64) error {
	op, e := tx.Journal.GetOperation(ctx, asString(child.Input["sharedRebuildRetryOf"]))
	if e != nil {
		return e
	}
	if op == nil {
		return rebuildConflict("missing retry parent")
	}
	ok, e := IsSharedRetryParent(ctx, tx, child, *op)
	if e != nil {
		return e
	}
	if !ok {
		return rebuildConflict("retry does not match the audited original")
	}
	return sharedRetryAuthority(ctx, tx, *op, child, asString(child.Input["sharedSourceRepairId"]), now)
}

func sharedRetryAuthority(ctx context.Context, tx *platformstate.Store, op, child platformstate.OperationRecord, repairID string, now int64) error {
	conflict := rebuildConflict("Shared rollback no longer has its original sole source and empty destination")
	i := op.Input
	uid, slug, from, to := asString(i["uid"]), asString(i["userSlug"]), asString(i["fromGatewayId"]), asString(i["toGatewayId"])
	u, e := tx.Users.Get(ctx, uid)
	if e != nil {
		return e
	}
	if u == nil || !u.Admitted || !AccountAllowsInteractiveAccess(u) || ptrStringValue(u.Slug) != slug || u.Gateway == nil || u.Gateway.GatewayID != from || u.OpenClaw.ManagedBy == "operator" || u.OpenClaw.Status != "complete" || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
		return conflict
	}
	// The live handoff after a source repair keeps a receipt only for a parked
	// lease. A durable retry moves it under the same proof as the first drain.
	if u.Fences.PendingNativeSchedulerRetirement != nil && repairID != "" && (u.ActivationLease["status"] != "parked" || u.ActivationLease["pendingDemand"] != nil) {
		return conflict
	}
	ok, e := ConfirmedSchedulerRetirement(ctx, tx, *u)
	if e != nil {
		return e
	}
	if !ok {
		return conflict
	}
	rows, e := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if e != nil {
		return e
	}
	if len(rows) != 1 {
		return conflict
	}
	a := rows[0]
	if a.GatewayID != from || a.Slug != slug || a.State != "serving" || int64(a.Epoch) != rollbackNumber(i["expectedSourceEpoch"]) || ptrStringValue(a.UpdatedByOperationID) != op.ID || a.SharedSurgeForwardRecovery != nil {
		return conflict
	}
	if u.ActivationLease["status"] == "failed" {
		if i["builderLease"] != nil || i["returnLease"] != nil {
			return conflict
		}
		src, err := tx.Gateways.GetRoot(ctx, from)
		if err != nil {
			return err
		}
		dst, err := tx.Gateways.GetRoot(ctx, to)
		if err != nil {
			return err
		}
		if src == nil || dst == nil {
			return conflict
		}
		ok, err := migration.ConfirmedFailedDrain(ctx, tx, *src, *dst, *u, a, child)
		if err != nil {
			return err
		}
		if !ok {
			return conflict
		}
	} else if !migration.SharedLeaseAllowsSharedMove(u.ActivationLease, from, a.Epoch) {
		// Match the automatic drain and recheck the request at execution.
		// A claimed Builder or demand for a different assignment blocks retry.
		return conflict
	}
	active, e := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	if e != nil {
		return e
	}
	for _, other := range active {
		if other.ID != child.ID {
			return conflict
		}
	}
	t, e := tx.ScheduleTransfers.Get(ctx, uid, "mig-"+op.ID)
	if e != nil {
		return e
	}
	if !rollbackSchedule(op, t) {
		return conflict
	}
	sourcePin := rebuildMap(i["sourceRelease"])
	if repairID != "" {
		if t != nil {
			return conflict
		}
		sourcePin, e = repairedSharedPin(ctx, tx, op, a, repairID, now)
		if e != nil {
			return e
		}
	}
	plan := rebuildMap(i["plannedSharedRestore"])
	for _, source := range []bool{true, false} {
		id, pod, name, pin := to, plan["targetPodUid"], plan["targetPodName"], i["targetRelease"]
		if source {
			id, pod, name, pin = from, i["sourcePodUid"], i["sourcePodName"], sourcePin
		}
		root, rt, _, e := ReadSharedWriter(ctx, tx, id, asString(pod), asString(name), rebuildMap(pin), source, now)
		if e != nil {
			return e
		}
		h := rt.Heartbeat
		mounted, ok := h["mountedCustomers"].([]any)
		incoming, valid := h["migratingIn"].([]any)
		seen := rollbackNumber(h["lastHeartbeatAt"])
		if root.DesiredRelease != rt.Release || !ok || seen <= 0 || seen > now+15000 || now-seen > 180000 || slices.Contains(mounted, any(slug)) != source || !source && (h["migratingIn"] != nil && !valid || slices.Contains(incoming, any(slug))) {
			return conflict
		}
	}
	return nil
}

func handleRetrySharedRebuild(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, id := r.Context(), r.PathValue("id")
		body, e := decodeJSONObjectBody(r)
		reason := strings.TrimSpace(asString(body["reason"]))
		if e != nil || reason == "" {
			writeJSON(w, 400, map[string]any{"error": "a reason is required to retry a Shared rebuild"})
			return
		}
		if actor, ok := ActorFromRequest(r); !ok || actor.UID == "" {
			writeJSON(w, 403, map[string]any{"error": "operator identity required"})
			return
		}
		next := SharedRetryID(id)
		plan := map[string]any{"operationId": id, "retryOperationId": next}
		existing := false
		run := func(audit string) error {
			return deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.retry-shared-rebuild", ReadOnly: audit == ""}, func(tx *platformstate.Store) error {
				op, e := tx.Journal.GetOperation(ctx, id)
				if e != nil {
					return e
				}
				if op == nil {
					return rebuildRefusal(404, "operation does not exist")
				}
				if !validRetryParent(*op) {
					return rebuildConflict("operation has no verified completed Shared source rollback")
				}
				prior, e := tx.Journal.GetOperation(ctx, next)
				if e != nil {
					return e
				}
				if prior != nil {
					ok, e := IsSharedRetryParent(ctx, tx, *prior, *op)
					if e != nil {
						return e
					}
					if !ok {
						return rebuildConflict("Shared retry identity is already in use")
					}
					if repairID := prior.Input["sharedSourceRepairId"]; repairID != nil {
						plan["sharedSourceRepairId"] = repairID
					}
					existing = true
					return nil
				}
				now := deps.Now().UnixMilli()
				makeChild := func(childID, auditID string) platformstate.OperationRecord {
					i := map[string]any{"sharedRebuildRetryOf": id, "sharedRebuildRetryAuditId": auditID}
					if plan["sharedSourceRepairId"] != nil {
						i["sharedSourceRepairId"] = plan["sharedSourceRepairId"]
					}
					for _, k := range []string{"uid", "userSlug", "fromGatewayId", "toGatewayId", "source"} {
						i[k] = op.Input[k]
					}
					actor, origin := placementActor, "automatic"
					return platformstate.OperationRecord{ID: childID, Kind: "migrate-user", CreatedBy: &actor, Origin: &origin, CreatedAt: now, Input: i, GatewayID: op.GatewayID, InputUID: op.InputUID}
				}
				if audit == "" {
					repairID, err := retrySourceRepair(ctx, tx, *op)
					if err != nil {
						return err
					}
					if repairID != "" {
						plan["sharedSourceRepairId"] = repairID
					}
					return sharedRetryAuthority(ctx, tx, *op, makeChild("", ""), repairID, now)
				}
				child := makeChild(next, audit)
				if err := VerifySharedRetry(ctx, tx, child, now); err != nil {
					return err
				}
				return tx.Journal.CreateOperation(ctx, map[string]any{"id": next, "kind": child.Kind, "origin": *child.Origin, "createdBy": *child.CreatedBy, "inputUid": child.Input["uid"], "gatewayId": child.Input["toGatewayId"], "createdAt": now, "status": "pending", "steps": []any{}, "input": child.Input})
			})
		}
		if e = run(""); e != nil {
			if !RespondAuditOrRefusalError(w, e) {
				writeJSON(w, 500, map[string]any{"error": errInternalError})
			}
			return
		}
		if existing && !IsDryRunRequest(r) {
			writeJSON(w, 202, plan)
			return
		}
		input := MutationInput{Req: r, What: "retry a rolled back automatic Shared rebuild", Why: reason, Target: plan, PreActionStatus: map[string]any{"sourceRollback": "complete"}, Mutation: map[string]any{"kind": retryMutation, "operationId": id, "retryOperationId": next}, IdempotencyScope: retryMutation + ":" + id}
		respondMutationOutcome(w, r, deps.Auditor, input, 202, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			return plan, MutationClassification{}, run(claim.AuditID)
		})
	}
}
