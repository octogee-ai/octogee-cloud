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
	in, h := moveRequest(&op), op.SchedulerHandoff
	name, _ := h["migrationId"].(string)
	return op.CutoverCommittedAt == nil && op.SourceTransferExecution == nil && op.CancellationRequestedAt == nil && op.UserMigrationV2 == nil && op.SchedulerHandoffLost == nil && op.RestoreAttempt == nil && op.SupersededBy == nil &&
		in.UID != "" && namePattern.MatchString(in.Slug) && namePattern.MatchString(in.From) && namePattern.MatchString(in.To) &&
		name != "" && strings.HasPrefix(in.From, "shared-") && strings.HasPrefix(in.To, "shared-") && in.From != in.To && op.Input["recoverSourceOnly"] == nil && op.Input["sourceTransferMode"] == nil &&
		h["uid"] == in.UID && h["slug"] == in.Slug && h["fromGatewayId"] == in.From && h["toGatewayId"] == in.To && h["stageAfterCutover"] == nil && h["sourceRecovery"] == nil
}

// Both callers have validated an unclaimed pending move in sharedHandoffScope.
func queuedBeforeTransport(op platformstate.OperationRecord, u platformstate.PlatformUserRecord, a platformstate.GatewayAssignment) bool {
	marker, h := u.Fences.Migration, op.SchedulerHandoff
	if op.CompletedAt != nil ||
		op.LastResumedAt != nil || op.ResumeCount != nil && *op.ResumeCount != 0 || op.RolledBack != nil ||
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

func acknowledgeHeld(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, at int64) error {
	h := op.SchedulerHandoff
	uid, _ := h["uid"].(string)
	slug, _ := h["slug"].(string)
	u, err := tx.Users.Get(ctx, uid)
	if err != nil || u == nil || u.Gateway == nil || u.Gateway.GatewayID != h["fromGatewayId"] || u.Slug == nil || *u.Slug != slug || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
		return err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil || len(rows) != 1 {
		return err
	}
	a := rows[0]
	if a.State != "serving" || a.GatewayID != u.Gateway.GatewayID || a.Slug != slug || a.SharedSurgeForwardRecovery != nil {
		return nil
	}
	transfer, err := tx.ScheduleTransfers.Get(ctx, uid, "mig-"+op.ID)
	if err != nil {
		return err
	}
	if op.Status == "pending" {
		if transfer != nil || !unclaimedMove(&op) || u.OpenClaw.Status != "complete" && u.OpenClaw.Status != "provisioning" || !queuedBeforeTransport(op, *u, a) {
			return nil
		}
	} else {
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
	}
	// The only effect is the conditional UPDATE. A changed or deleted hold
	// is a no-op, including after a serializable transaction retry.
	err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": at}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{op.Status}})
	var stale *platformstate.FenceMismatchError
	var gone *platformstate.MissingRecordError
	if errors.As(err, &stale) || errors.As(err, &gone) {
		return nil
	}
	return err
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
		// This query selects only pending or failed migrate-user holds.
		if op.SchedulerHandoffReleasedAt != nil || !sharedHandoffScope(op) {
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
