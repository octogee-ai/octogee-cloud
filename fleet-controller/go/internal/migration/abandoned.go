package migration

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func sharedHandoffScope(op platformstate.OperationRecord) bool {
	i, h := op.Input, op.SchedulerHandoff
	from, _ := i["fromGatewayId"].(string)
	to, _ := i["toGatewayId"].(string)
	name, _ := h["migrationId"].(string)
	uid, _ := i["uid"].(string)
	slug, _ := i["userSlug"].(string)
	if uid == "" || !namePattern.MatchString(slug) || !namePattern.MatchString(from) || !namePattern.MatchString(to) {
		return false
	}
	return op.Kind == "migrate-user" && op.CutoverCommittedAt == nil && op.SourceTransferExecution == nil && op.CancellationRequestedAt == nil && op.UserMigrationV2 == nil && op.SchedulerHandoffLost == nil && op.RestoreAttempt == nil && op.SupersededBy == nil &&
		name != "" && strings.HasPrefix(from, "shared-") && strings.HasPrefix(to, "shared-") && from != to && i["recoverSourceOnly"] == nil && i["sourceTransferMode"] == nil &&
		h["uid"] == uid && h["slug"] == slug && h["fromGatewayId"] == from && h["toGatewayId"] == to && h["stageAfterCutover"] == nil && h["sourceRecovery"] == nil
}

func queuedBeforeTransport(op platformstate.OperationRecord, u platformstate.PlatformUserRecord, a platformstate.GatewayAssignment) bool {
	marker, h := u.Fences.Migration, op.SchedulerHandoff
	if !sharedHandoffScope(op) || op.Status != "pending" || op.StartedAt != nil || op.CompletedAt != nil || op.Output != nil ||
		op.LastResumedAt != nil || op.ResumeCount != nil && *op.ResumeCount != 0 || op.RolledBack != nil || len(op.Steps) != 0 ||
		op.Attempts == nil || *op.Attempts < 1 || len(op.AttemptHistory) != min(*op.Attempts, 20) || h["stagedAt"] != nil || h["forwardRecovery"] != nil || op.SourceRuntimeRecovery != nil ||
		marker["operationId"] != op.ID || marker["state"] != "preparing" || marker["phase"] != "preparing" || a.UpdatedByOperationID != nil && (*a.UpdatedByOperationID == "" || *a.UpdatedByOperationID == op.ID) {
		return false
	}
	t, _ := marker["startedAt"].(float64)
	if t <= 0 {
		return false
	}
	prefix := "expected exactly one ready pod for transport=" + a.GatewayID + "; found "
	for index, item := range op.AttemptHistory {
		hist, _ := item.(map[string]any)
		n := *op.Attempts - len(op.AttemptHistory) + 1 + index
		started, _ := hist["startedAt"].(float64)
		finished, _ := hist["completedAt"].(float64)
		steps, _ := hist["steps"].([]any)
		msg, _ := hist["error"].(string)
		count, err := strconv.ParseUint(strings.TrimPrefix(msg, prefix), 10, 53)
		if err != nil || count == 1 || msg != prefix+strconv.FormatUint(count, 10) || hist["attempt"] != float64(n) || hist["classification"] != "transient" || started <= 0 || started >= 1<<53 || started != float64(int64(started)) || finished >= 1<<53 || finished != float64(int64(finished)) || finished < started || len(steps) != 1 {
			return false
		}
		step, _ := steps[0].(map[string]any)
		if step["name"] != "keys-sync-state" || step["status"] != "failed" || step["error"] != msg {
			return false
		}
		if n == *op.Attempts && (count != 0 || h["migrationId"] != fmt.Sprintf("mig-%s:scheduler:%d:claim:%d", op.ID, n, int64(started))) {
			return false
		}
	}
	return true
}

func acknowledgeHeld(ctx context.Context, tx *platformstate.Store, listed platformstate.OperationRecord, at int64) error {
	op, err := tx.Journal.GetOperation(ctx, listed.ID)
	if err != nil || op == nil || op.Revision != listed.Revision || !sharedHandoffScope(*op) || op.SchedulerHandoffReleased == nil || *op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt != nil {
		return err
	}
	h := op.SchedulerHandoff
	uid, _ := h["uid"].(string)
	slug, _ := h["slug"].(string)
	if uid == "" || !namePattern.MatchString(slug) {
		return nil
	}
	u, err := tx.Users.Get(ctx, uid)
	if err != nil || u == nil || u.Gateway == nil || u.Gateway.GatewayID != h["fromGatewayId"] || u.Slug == nil || *u.Slug != slug || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
		return err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil || len(rows) != 1 {
		return err
	}
	a := rows[0]
	if a.State != "serving" || a.GatewayID != u.Gateway.GatewayID || a.Slug != slug || a.Epoch < 0 || a.SharedSurgeForwardRecovery != nil {
		return nil
	}
	transfer, err := tx.ScheduleTransfers.Get(ctx, uid, "mig-"+op.ID)
	if err != nil {
		return err
	}
	switch op.Status {
	case "pending":
		if transfer != nil || u.OpenClaw.Status != "complete" && u.OpenClaw.Status != "provisioning" || !queuedBeforeTransport(*op, *u, a) {
			return nil
		}
	case "failed":
		proof, _ := h["forwardRecovery"].(map[string]any)
		if h["scheduleTransfer"] != true || proof["schemaVersion"] != float64(1) || proof["phase"] != "source-flushed" || proof["sourceEpoch"] != float64(a.Epoch) || proof["sourceReconcile"] != nil || proof["offlineSourceRecovery"] != nil || proof["sharedTargetImportHold"] != nil || proof["targetReleased"] != nil ||
			op.CompletedAt == nil || *op.CompletedAt <= 0 || u.Fences.Migration != nil || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != op.ID || a.UpdatedAt < *op.CompletedAt ||
			transfer == nil || transfer.SourceGatewayID != a.GatewayID || transfer.TargetGatewayID != h["toGatewayId"] || transfer.Slug != slug || transfer.RestoredTo != a.GatewayID || transfer.RestoredAt < *op.CompletedAt {
			return nil
		}
		src, err := tx.Gateways.GetRoot(ctx, a.GatewayID)
		if err != nil || src == nil || src.GatewayClass != "shared" || src.DesiredStatus == "retired" || src.RetirementClaim != nil {
			return err
		}
	default:
		return nil
	}
	return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": at}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}})
}

func ReconcileSchedulerHolds(ctx context.Context, db *platformstate.Store, now func() time.Time) error {
	rows, err := db.Journal.ListUnreleasedSchedulerHandoffs(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, op := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !sharedHandoffScope(op) {
			continue
		}
		if err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "scheduler-handoff.release"}, func(tx *platformstate.Store) error { return acknowledgeHeld(ctx, tx, op, now().UnixMilli()) }); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s MoveState) ExpectedPreparation() any {
	if s.QueuedRetry {
		return s.User.Fences.Migration
	}
	return "absent"
}
