package adminapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type StrandedRPC func(context.Context, string, string, string, string, map[string]any) (map[string]any, error)

type sourceKey struct {
	uid, slug, from, to, op string
	epoch                   int
	start, updated          int64
}

type sourceRecovery struct {
	sourceKey
	deps                                  *ServerDeps
	user                                  *platformstate.PlatformUserRecord
	root                                  *platformstate.GatewayRoot
	assignment                            platformstate.GatewayAssignment
	move                                  *platformstate.OperationRecord
	transfer                              *platformstate.ScheduleTransfer
	finalCopy, unconfirmed, failedQuiesce bool
}

const retryFenceKind = "schedule-restore-retry"

func sourceConflict(uid, code, reason string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"uid": uid, "reasonCode": code, "code": "precondition-failed", "error": reason}}
}
func sourceChanged(uid, reason string) error {
	return sourceConflict(uid, "fleet-state-changed", reason)
}

func (s *sourceRecovery) load(ctx context.Context, tx *platformstate.Store, uid, mode string) error {
	s.uid = uid
	user, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return err
	}
	if user == nil {
		return &HTTPRefusalError{Status: 404, Body: map[string]any{"uid": uid, "error": "user not found"}}
	}
	s.user = user
	if mode == "release" {
		return nil
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return err
	}
	stranded := mode == "restore"
	if stranded && !slices.ContainsFunc(rows, func(a platformstate.GatewayAssignment) bool { return a.State == "quiescing" }) {
		return sourceConflict(uid, "source-not-stranded", "user has no quiescing assignment")
	}
	if len(rows) != 1 || !stranded && rows[0].State != "serving" {
		return sourceChanged(uid, "expected exactly one source assignment")
	}
	a := rows[0]
	s.assignment = a
	s.from, s.slug, s.op, s.epoch, s.updated = a.GatewayID, a.Slug, ptrStringValue(a.UpdatedByOperationID), a.Epoch, a.UpdatedAt
	if s.op == "" && stranded {
		return sourceConflict(uid, "source-not-stranded", "quiescing assignment names no operation")
	}
	if user.Gateway == nil || user.Gateway.GatewayID != s.from || ptrStringValue(user.Slug) != s.slug {
		return sourceChanged(uid, "user no longer matches source assignment")
	}
	op, err := tx.Journal.GetOperation(ctx, s.op)
	if err != nil {
		return err
	}
	failCode := "fleet-state-changed"
	if stranded {
		failCode = "rollback-not-proven"
	}
	if op == nil {
		return sourceConflict(uid, failCode, "source assignment does not name a journal operation")
	}
	s.move = op
	s.to = asString(op.Input["toGatewayId"])
	if op.Kind != "migrate-user" || op.Input["uid"] != uid || op.Input["fromGatewayId"] != s.from || op.Input["userSlug"] != nil && op.Input["userSlug"] != s.slug || !isValidGatewayID(s.to) || s.to == s.from {
		if stranded {
			failCode = "source-not-stranded"
		}
		return sourceConflict(uid, failCode, "operation does not move this user from the source")
	}
	_, s.finalCopy = op.SchedulerHandoff["forwardRecovery"]
	endable := stranded && s.finalCopy && op.Status == "pending" && op.StartedAt == nil
	if !endable && (op.Status == "pending" || op.Status == "running") {
		return sourceConflict(uid, "migration-in-flight", "migration is active")
	}
	s.start = -1
	if op.StartedAt != nil {
		s.start = *op.StartedAt
	} else if n := len(op.AttemptHistory); n > 0 {
		last, _ := op.AttemptHistory[n-1].(map[string]any)
		s.start = rollbackNumber(last["startedAt"])
	}
	if !endable && op.Status != "failed" || s.start < 0 {
		return sourceConflict(uid, failCode, "failed move attempt not proven")
	}
	s.transfer, err = tx.ScheduleTransfers.Get(ctx, uid, "mig-"+s.op)
	if err != nil {
		return err
	}
	if t := s.transfer; t != nil && t.RestoredTo != "" && t.RestoredAt > 0 && t.RestoredAt < s.start {
		s.transfer = nil
	}
	if mode == "read" {
		return nil
	}
	s.root, err = tx.Gateways.GetRoot(ctx, s.from)
	if err != nil {
		return err
	}
	if stranded {
		if err := s.proveRollback(ctx, tx); err != nil {
			return err
		}
	}
	if s.root == nil || s.root.DesiredStatus == "retired" {
		return sourceConflict(uid, "source-gateway-retired", "source gateway is retired or absent")
	}
	if s.root.DesiredStatus == "paused" {
		return sourceConflict(uid, "source-gateway-paused", "source gateway is paused")
	}
	if user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		return sourceConflict(uid, "account-not-active", "account inactive")
	}
	f := user.Fences
	if f.RestoreFence != nil || f.SourceTransferFence != nil || f.Migration != nil && (!stranded || f.Migration["operationId"] != s.op) {
		return sourceChanged(uid, "source has an unresolved restore, transfer or migration fence")
	}
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return err
	}
	for _, other := range active {
		if other.ID != s.op && (ptrStringValue(other.InputUID) == uid || other.Input["uid"] == uid || other.Input["gatewayId"] == s.from) {
			return sourceConflict(uid, "migration-in-flight", "another operation is active on this user or gateway")
		}
	}
	if mode == "retry" && s.transfer == nil {
		return sourceConflict(uid, "schedule-transfer-missing", "no schedule transfer for the latest attempt")
	}
	return nil
}

func (s *sourceRecovery) retryFence() map[string]any {
	f := s.user.Fences.RestoreFence
	if f["kind"] != retryFenceKind || asString(f["auditId"]) == "" || rollbackNumber(f["takenAt"]) < 0 {
		return nil
	}
	return f
}
func (s *sourceRecovery) scheduleView() map[string]any {
	view := map[string]any{"uid": s.uid, "slug": s.slug, "gatewayId": s.from, "epoch": s.epoch, "failedMoveId": s.op, "migrationId": "mig-" + s.op, "attemptStartedAt": s.start,
		"transfer": "none", "schedules": 0, "restoreAttemptedAt": nil, "restoreFailures": []any{}, "retryFence": nil}
	if t := s.transfer; t != nil {
		view["transfer"], view["schedules"] = "unresolved", len(t.Records)
		if t.RestoredTo != "" {
			view["transfer"] = "restored"
		}
		if t.RestoreAttemptedAt > 0 {
			view["restoreAttemptedAt"] = t.RestoreAttemptedAt
		}
		if t.RestoreFailures != nil {
			view["restoreFailures"] = t.RestoreFailures
		}
	}
	if f := s.retryFence(); f != nil {
		view["retryFence"] = fields(f, "auditId", "takenAt", "outcome")
	}
	return view
}

func (s *sourceRecovery) invoke(ctx context.Context, id, action string, body map[string]any) (map[string]any, error) {
	if s.deps.StrandedSourceRPC == nil {
		return nil, errors.New("gateway runtime unavailable")
	}
	reply, err := s.deps.StrandedSourceRPC(ctx, id, "mig-"+s.op, s.slug, action, body)
	if err != nil {
		return nil, err
	}
	if action != "resume" && (reply["migrationId"] != "mig-"+s.op || reply["slug"] != s.slug) {
		return nil, errors.New("gateway response scope changed")
	}
	return reply, nil
}

// Keep the fence if a schedule write may still be running on the gateway.
func (s *sourceRecovery) restoreSchedules(ctx context.Context, noHome bool) any {
	t, err := s.deps.Store.ScheduleTransfers.Get(ctx, s.uid, "mig-"+s.op)
	if err != nil {
		return false
	}
	if t == nil || t.RestoredTo != "" && t.RestoredAt > 0 && t.RestoredAt < s.start {
		return "none"
	}
	if t.RestoredTo != "" {
		return true
	}
	if noHome && len(t.Records) > 0 || t.Slug != s.slug || t.SourceGatewayID != s.from {
		return false
	}
	failed := []any{}
	unknown := false
	if !noHome && (t.RestoreAttemptedTo == "" || len(t.RestoreFailures) > 0) {
		ack, err := s.invoke(ctx, s.from, "schedules", map[string]any{"op": "restore", "records": t.Records})
		rows, ok := ack["failed"].([]any)
		created, existing := rollbackNumber(ack["created"]), rollbackNumber(ack["existing"])
		if err != nil || !ok || ack["op"] != "restore" || created < 0 || existing < 0 || created+existing+int64(len(rows)) != int64(len(t.Records)) {
			var answer *surge.SchedulerError
			unknown = !errors.As(err, &answer)
			for _, raw := range t.Records {
				record, _ := raw.(map[string]any)
				job, _ := record["job"].(map[string]any)
				failed = append(failed, map[string]any{"agentId": record["agentId"], "sourceJobId": record["sourceJobId"], "name": job["name"], "error": "schedule restore did not return a valid acknowledgement"})
			}
			if len(failed) == 0 {
				failed = append(failed, map[string]any{"name": "schedule transfer", "error": "gateway did not acknowledge schedule restore"})
			}
		} else {
			for _, raw := range rows {
				f, _ := raw.(map[string]any)
				item := fields(f, "name", "error")
				for _, rec := range t.Records {
					record, _ := rec.(map[string]any)
					if f["agentId"] == record["agentId"] && f["sourceJobId"] == record["sourceJobId"] {
						item["agentId"], item["sourceJobId"] = f["agentId"], f["sourceJobId"]
						break
					}
				}
				failed = append(failed, item)
			}
		}
	}
	now := s.deps.Now().UnixMilli()
	patch := map[string]any{"restoreAttemptedTo": s.from, "restoreAttemptedAt": now, "restoreFailures": failed}
	if len(failed) == 0 {
		patch["restoredTo"], patch["restoredAt"] = s.from, now
	}
	err = s.deps.Store.ScheduleTransfers.Patch(ctx, s.uid, t.MigrationID, patch, t.Revision)
	if unknown {
		return "unknown"
	}
	return err == nil && len(failed) == 0
}

func (s *sourceRecovery) retry(ctx context.Context, id string) (map[string]any, MutationClassification, error) {
	var fence map[string]any
	var result map[string]any
	var class MutationClassification
	err := s.deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "schedule-restore.take-fence"}, func(tx *platformstate.Store) error {
		current := sourceRecovery{deps: s.deps}
		if err := current.load(ctx, tx, s.uid, "retry"); err != nil {
			return err
		}
		if current.sourceKey != s.sourceKey {
			return sourceChanged(s.uid, "serving assignment changed")
		}
		fence = nil
		if current.transfer.RestoredTo != "" {
			return nil
		}
		fence = map[string]any{"kind": retryFenceKind, "auditId": id, "uid": s.uid, "gatewayId": s.from, "failedMoveId": s.op, "takenAt": s.deps.Now().UnixMilli(), "outcome": "pending"}
		return tx.Users.SetFence(ctx, s.uid, "restoreFence", fence, "absent")
	})
	if err != nil {
		return nil, class, err
	}
	result = map[string]any{"uid": s.uid, "slug": s.slug, "gatewayId": s.from, "failedMoveId": s.op, "operationId": id, "alreadyRestored": fence == nil, "schedulesRestored": true, "fence": "none"}
	if fence == nil {
		return result, class, nil
	}
	status := s.restoreSchedules(ctx, false)
	result["schedulesRestored"], result["fence"] = status, "released"
	var next map[string]any
	if status == "unknown" {
		next = maps.Clone(fence)
		next["outcome"] = "unknown"
		result["fence"] = "held-outcome-unknown"
	}
	var update any
	if next != nil {
		update = next
	}
	if err := s.deps.Store.Users.SetFence(ctx, s.uid, "restoreFence", update, fence); err != nil {
		return nil, class, err
	}
	if status != true {
		class = MutationClassification{Outcome: "partial", Partial: map[string]any{"summary": "schedule restore remains unresolved", "details": fields(result, "schedulesRestored", "fence")}}
	}
	return result, class, nil
}

func handleStrandedSource(deps *ServerDeps, mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, ctx := r.PathValue("uid"), r.Context()
		var expected string
		if mode == "release" {
			body, err := decodeJSONObjectBody(r)
			expected = asString(body["expectedAuditId"])
			if err != nil || strings.TrimSpace(expected) == "" {
				writeJSON(w, 400, map[string]any{"uid": uid, "error": "expectedAuditId is required"})
				return
			}
		}
		s := sourceRecovery{deps: deps}
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "stranded-source.read", ReadOnly: true}, func(tx *platformstate.Store) error { return s.load(ctx, tx, uid, mode) })
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, "source inspection failed")
			}
		}
		if err != nil {
			fail(err)
			return
		}
		if mode == "read" {
			writeJSON(w, 200, s.scheduleView())
			return
		}
		in := MutationInput{Req: r}
		var action func(AuditClaim) (map[string]any, MutationClassification, error)
		var kind string
		switch mode {
		case "release":
			fence := s.retryFence()
			if fence == nil || fence["auditId"] != expected || fence["uid"] != uid {
				fail(sourceChanged(uid, "schedule restore retry fence does not match expectedAuditId"))
				return
			}
			s.from, s.op = asString(fence["gatewayId"]), asString(fence["failedMoveId"])
			kind, in.What, in.Why = "release-schedule-restore-fence", "release schedule restore retry fence", "operator confirmed gateway finished the restore"
			in.PreActionStatus = fields(fence, "gatewayId", "failedMoveId", "auditId", "takenAt", "outcome")
			action = func(c AuditClaim) (map[string]any, MutationClassification, error) {
				err := deps.Store.Users.SetFence(ctx, uid, "restoreFence", nil, fence)
				if err != nil {
					return nil, MutationClassification{}, sourceChanged(uid, "schedule restore retry fence changed")
				}
				return map[string]any{"uid": uid, "releasedAuditId": expected, "takenAt": fence["takenAt"], "outcome": fence["outcome"], "operationId": c.AuditID}, MutationClassification{}, nil
			}
		case "retry":
			kind, in.What, in.Why = "retry-schedule-restore", "retry the schedule restore of a failed move", "source schedules remain unrestored"
			in.PreActionStatus = fields(s.scheduleView(), "gatewayId", "failedMoveId", "transfer", "restoreAttemptedAt")
			action = func(c AuditClaim) (map[string]any, MutationClassification, error) { return s.retry(ctx, c.AuditID) }
		case "restore":
			kind, in.What, in.Why = "restore-source-serving", "restore stranded source to serving", "a failed move left the source closed"
			in.PreActionStatus = map[string]any{"gatewayId": s.from, "assignmentState": "quiescing", "failedMoveId": s.op}
			action = func(c AuditClaim) (map[string]any, MutationClassification, error) { return s.restore(ctx, c.AuditID) }
		}
		in.Target = map[string]any{"uid": uid, "gatewayId": s.from}
		in.Mutation = map[string]any{"kind": kind, "uid": uid, "gatewayId": s.from, "failedMoveId": s.op}
		if mode == "release" {
			delete(in.Mutation, "failedMoveId")
			in.Mutation["expectedAuditId"] = expected
		}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, nil, action)
	}
}
