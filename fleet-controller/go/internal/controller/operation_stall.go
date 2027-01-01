package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

const (
	retryLimit            = 3
	retryHistoryLimit     = 20
	stallInterval         = int64(30 * time.Minute / time.Millisecond)
	closingLimit          = int64(time.Hour / time.Millisecond)
	quickReadinessDelayMs = int64(5_000)
)

var errGatewayConflict = errors.New("conflicting operation gateway IDs")

func retryHistory(op platformstate.OperationRecord) (int, []any) {
	// attempts is part of the scheduler migration ID. A failed poll inside
	// that attempt must not rotate it, or invalidate a signed transfer.
	if op.Kind == "migrate-user" && op.Status == "running" {
		history, _ := op.Output["retryHistory"].([]any)
		return int(number(op.Output["retryCount"])), history
	}
	n := 0
	if op.Attempts != nil {
		n = *op.Attempts
	}
	return n, op.AttemptHistory
}

func observedSince(op platformstate.OperationRecord) int64 {
	since := number(op.StallPark["resumedAt"])
	for _, at := range []*int64{op.FirstStartedAt, op.StartedAt, op.LastProgressAt} {
		if at != nil {
			since = max(since, *at)
		}
	}
	return since
}

type operationStall struct {
	reason, cause    string
	stuck, stalled   int64
	attempts, streak int
	queued           []string
}

func repeatedFailures(op platformstate.OperationRecord) operationStall {
	attempts, h := retryHistory(op)
	s := operationStall{attempts: attempts}
	since := observedSince(op)
	for i := len(h) - 1; i >= 0; i-- {
		a, _ := h[i].(map[string]any)
		start, end := number(a["startedAt"]), number(a["completedAt"])
		cause := textField(a, "error")
		if start < since || start <= 0 || end < start || cause == "" || a["classification"] != "transient" || s.cause != "" && cause != s.cause {
			break
		}
		s.cause, s.stuck = cause, start
		s.streak++
		if s.streak >= retryLimit {
			bound, _ := h[i+retryLimit-1].(map[string]any)
			s.reason, s.stalled = "repeated-failure", number(bound["completedAt"])
		}
	}
	if len(h) == retryHistoryLimit && s.streak == len(h) {
		last, _ := h[len(h)-1].(map[string]any)
		first, third := number(last["stuckSince"]), number(last["stalledSince"])
		if first > 0 && first >= since && first <= s.stuck && third >= first && third <= s.stalled {
			s.stuck, s.stalled = first, third
		}
	}
	return s
}

func failureMessage(kind string, cause error) string {
	if kind == "migrate-user" && errors.Is(cause, errPrivateCoachLegacyTarget) {
		return errPrivateCoachLegacyTarget.Error()
	}
	if kind == "migrate-user" && errors.Is(cause, errPrivateCoachPending) {
		return errPrivateCoachPending.Error()
	}
	var fact *readableFact
	if errors.As(cause, &fact) {
		return fact.Error()
	}
	digest := sha256.Sum256([]byte(cause.Error()))
	return fmt.Sprintf("%s failed (%x)", kind, digest[:8])
}

// Re-evaluate only the automatic backoff produced before the readiness cap.
// This changes a selected copy, never a persisted deadline. A new poll still
// has to pass every migration, ownership, roster and endpoint check.
func legacyReadinessDue(op platformstate.OperationRecord, now int64) bool {
	if op.NextAttemptAt == nil || op.Attempts == nil || *op.Attempts < 2 || len(op.AttemptHistory) != min(*op.Attempts, retryHistoryLimit) ||
		op.Kind != "migrate-user" || op.Status != "pending" || op.StartedAt != nil || op.FirstStartedAt != nil || len(op.Steps) != 0 || op.Output != nil ||
		op.Input["durableRebuild"] != nil || op.StallPark != nil || op.WaitingOn != nil || op.LastProgressAt != nil || op.LastResumedAt != nil ||
		op.SchedulerHandoff != nil || op.SchedulerHandoffReleased != nil || op.CutoverCommittedAt != nil || op.UserMigrationV2 != nil ||
		op.SourceTransferExecution != nil || op.RestoreAttempt != nil || op.SourceRuntimeRecovery != nil || op.CancelledByDeletionID != nil ||
		op.RetryRequestedAt != nil || op.RetryRequestedBy != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.CompletedAt != nil {
		return false
	}
	streak := repeatedFailures(op)
	if streak.streak < 2 || streak.cause != failureMessage(op.Kind, errMovePodNotReady) && streak.cause != failureMessage(op.Kind, errMoveRosterMounting) {
		return false
	}
	var last int64
	for i, raw := range op.AttemptHistory {
		a, _ := raw.(map[string]any)
		steps, ok := a["steps"].([]any)
		start, end := number(a["startedAt"]), number(a["completedAt"])
		if len(a) != 6 || !ok || len(steps) != 0 || a["classification"] != "transient" || number(a["attempt"]) != int64(*op.Attempts-len(op.AttemptHistory)+i+1) || start < op.CreatedAt || start < last || end < start || end > now {
			return false
		}
		last = end
	}
	delay := int64(120000)
	if streak.streak >= 3 {
		delay = 480000
	}
	return now-last >= quickReadinessDelayMs && *op.NextAttemptAt-last == delay
}

func quickReadinessPoll(op platformstate.OperationRecord, cause error, now int64) bool {
	if op.Kind == "prewarm-gateway" {
		return op.Output["prewarmState"] == "booting" || isDependencyWait(cause)
	}
	if accountClosing(op) {
		// These never park, so a wait that outlasts the stall interval must slow
		// down here.
		prior := repeatedFailures(op)
		return isDependencyWait(cause) && (prior.cause != failureMessage(op.Kind, cause) || now-prior.stuck < stallInterval)
	}
	if op.Kind != "migrate-user" || op.Input["durableRebuild"] == true {
		return false
	}
	if isDependencyWait(cause) {
		return true
	}
	return op.Status == "pending" && len(op.Steps) == 0 && op.StartedAt == nil && op.FirstStartedAt == nil &&
		op.SchedulerHandoff == nil && op.CutoverCommittedAt == nil &&
		(errors.Is(cause, errMovePodNotReady) || errors.Is(cause, errMoveRosterMounting) || errors.Is(cause, errPrivateCoachPending))
}

func (d *deploymentReconciler) recordFailure(ctx context.Context, op platformstate.OperationRecord, start int64, cause error) (bool, error) {
	if ctx.Err() != nil || op.CancellationRequestedAt != nil || op.SupersededBy != nil {
		return true, nil
	}
	now := d.now().UnixMilli()
	attempts, h := retryHistory(op)
	attempts++
	// Never persist provider response bodies or customer details in diagnostics.
	message := failureMessage(op.Kind, cause)
	classification := "transient"
	switch {
	case untouchedEnvironmentPrewarm(op) && errors.Is(cause, errControlPlaneSecretForbidden):
		classification = "terminal"
	case errors.Is(cause, errGatewayConflict) && op.Status == "pending":
		classification, message = "terminal", errGatewayConflict.Error()
	case op.Kind == "erase-user" && op.Status == "running" && errors.Is(cause, errOpenShellCleanupScope):
		classification, message = "terminal", errOpenShellCleanupScope.Error()
	}
	a := map[string]any{"attempt": attempts, "startedAt": start, "completedAt": now, "error": message, "classification": classification, "steps": []any{}}
	fast := quickReadinessPoll(op, cause, now)
	history := append(slices.Clone(h), a)
	// A sliding window of 20 loses the first three failures, at 5s per poll
	// before the 30-minute park deadline. Preserve their timestamps on the
	// newest attempt only while the entire window is one streak.
	if len(history) > retryHistoryLimit {
		if prior := repeatedFailures(op); prior.streak == len(h) && prior.cause == message {
			a["stuckSince"], a["stalledSince"] = prior.stuck, prior.stalled
		}
	}
	history = history[max(0, len(history)-retryHistoryLimit):]
	patch := map[string]any{}
	if op.Kind == "migrate-user" && op.Status == "running" {
		out := maps.Clone(op.Output)
		if out == nil {
			return false, nil
		}
		out["retryHistory"], out["retryCount"] = history, attempts
		op.Output, patch["output"] = out, out
	} else {
		op.Attempts, op.AttemptHistory = &attempts, history
		patch["attempts"], patch["attemptHistory"] = attempts, history
	}
	streak := repeatedFailures(op).streak
	failed := classification == "terminal" || streak >= retryLimit && (op.Kind == "add-gateway" || op.Kind == "gateway-vm" && (op.Input["action"] == "start" || op.Input["action"] == "stop"))
	if failed {
		patch["status"], patch["error"], patch["completedAt"], patch["nextAttemptAt"] = "failed", message, now, platformstate.Clear
	} else {
		delay := []int64{30000, 120000, 480000}[min(2, max(0, streak-1))]
		if fast {
			delay = quickReadinessDelayMs
		}
		patch["nextAttemptAt"] = now + delay
	}
	// A worker can commit a step, release or claim before returning an error.
	// Never attach an old failure to a different claim or newer receipt.
	e := d.store.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
	var stale *platformstate.FenceMismatchError
	if errors.As(e, &stale) {
		return true, nil
	}
	return !failed, e
}

func accountClosing(op platformstate.OperationRecord) bool {
	return op.Kind == "suspend-user" || op.Kind == "erase-user"
}

// closingOverdue reports an account closing that runs longer than expected,
// whether or not its attempts fail: the owner's computer may still cost money,
// or their data outlives its deadline.
func (d *deploymentReconciler) closingOverdue(ctx context.Context, op platformstate.OperationRecord, now int64) (bool, error) {
	due := op.CreatedAt
	switch op.Kind {
	case "suspend-user":
	case "erase-user":
		if op.NextAttemptAt != nil && *op.NextAttemptAt > now+closingLimit {
			return false, nil
		}
		job, err := d.store.Jobs.GetDeletion(ctx, textField(op.Input, "deletionId"))
		if err != nil || job == nil {
			return false, err
		}
		due = job.EraseAfter
	default:
		return false, nil
	}
	return now-due >= closingLimit, nil
}

func closingOverdueSample(sample adminapi.StalledOperationSample, op platformstate.OperationRecord, active []platformstate.OperationRecord) adminapi.StalledOperationSample {
	sample.Reason, sample.State = "account-closing", "overdue"
	sample.QueuedOperations = len(queuedBehind(op, active))
	return sample
}

// failedClosings reports the closings that ended as failed while their account
// is not yet suspended or erased. Nothing retries those.
func (d *deploymentReconciler) failedClosings(ctx context.Context) ([]adminapi.StalledOperationSample, error) {
	var samples []adminapi.StalledOperationSample
	for kind, unfinished := range map[string][]string{
		"suspend-user": {"suspension_pending", "suspending"},
		"erase-user":   {"suspension_pending", "suspending", "hibernating"},
	} {
		ops, err := d.store.Journal.ListOperationsByKind(ctx, kind, "failed", "rolled-back")
		if err != nil {
			return samples, err
		}
		for _, op := range ops {
			job, err := d.store.Jobs.GetDeletion(ctx, textField(op.Input, "deletionId"))
			if err != nil {
				return samples, err
			}
			if job != nil && slices.Contains(unfinished, job.Status) {
				samples = append(samples, adminapi.StalledOperationSample{OperationID: op.ID, Kind: op.Kind, Reason: "account-closing-failed", State: "overdue"})
			}
		}
	}
	return samples, nil
}

// heldSharedDrains reports the last failed automatic move of each user still on
// a draining Shared gateway. The placement pass skips those users, and the
// gateway cannot retire until an operator moves them. Every move refuses an
// inactive account, so its state does not page.
func (d *deploymentReconciler) heldSharedDrains(ctx context.Context, active []platformstate.OperationRecord) ([]adminapi.StalledOperationSample, error) {
	roots, err := d.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return nil, err
	}
	roots = slices.DeleteFunc(roots, func(root platformstate.GatewayRoot) bool { return root.DesiredStatus != "draining" })
	if len(roots) == 0 {
		return nil, nil
	}
	scaler, err := d.store.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil {
		return nil, err
	}
	paired := map[string]string{}
	if scaler != nil {
		for _, pair := range scaler.Replacements {
			paired[textField(pair, "sourceGatewayId")] = textField(pair, "targetGatewayId")
		}
	}
	moving := map[string]bool{}
	for _, op := range active {
		if op.Kind == "migrate-user" {
			moving[value(op.InputUID)] = true
		}
	}
	var samples []adminapi.StalledOperationSample
	for _, root := range roots {
		target := paired[root.GatewayID]
		rows, err := d.store.Gateways.ListAssignments(ctx, root.GatewayID, 0)
		if err != nil {
			return samples, err
		}
		for _, a := range rows {
			if moving[a.UID] {
				continue
			}
			ops, err := d.store.Journal.ListOperationsForUID(ctx, a.UID, "migrate-user", []string{"failed", "rolled-back", "cancelled"})
			if err != nil {
				return samples, err
			}
			var last *platformstate.OperationRecord
			for i, op := range ops {
				if value(op.Origin) == "automatic" && op.Input["source"] == "continuous-placement-policy" && op.Input["fromGatewayId"] == root.GatewayID &&
					(target == "" || op.Input["toGatewayId"] == target) && op.CreatedAt >= a.CreatedAt && (last == nil || op.CreatedAt > last.CreatedAt) {
					last = &ops[i]
				}
			}
			if last == nil {
				continue
			}
			owner, err := d.store.Users.Get(ctx, a.UID)
			if err != nil {
				return samples, err
			}
			state := "parked"
			if !adminapi.AccountAllowsInteractiveAccess(owner) {
				state = "account-inactive"
			}
			samples = append(samples, adminapi.StalledOperationSample{OperationID: last.ID, Kind: last.Kind, Reason: "shared-drain-held", State: state})
		}
	}
	return samples, nil
}

func queuedBehind(op platformstate.OperationRecord, active []platformstate.OperationRecord) []string {
	keys := resources(op)
	unstartedParked := parkedUnstartedSharedMove(op)
	ids := []string{}
	for _, other := range active {
		if other.ID == op.ID || other.Status != "pending" {
			continue
		}
		switch value(other.WaitingOn) {
		case "builder-idle", "home-archive-provider", "isolated-gateway-ready", "parked; an operator resumes it":
			continue
		}
		for _, k := range resources(other) {
			if unstartedParked && strings.HasPrefix(k, "g:shared-") && other.Kind != "retire-gateway" {
				continue
			}
			if slices.Contains(keys, k) {
				ids = append(ids, other.ID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func (d *deploymentReconciler) observeStalls(ctx context.Context, metrics *adminapi.MetricsRegistry) error {
	active, e := d.store.Journal.ListOperationsByStatus(ctx, []string{"running", "pending"})
	if e != nil {
		return e
	}
	now := d.now().UnixMilli()
	var samples []adminapi.StalledOperationSample
	var errs []error
	for _, op := range active {
		if op.CancellationRequestedAt != nil || op.SupersededBy != nil {
			continue
		}
		sample := adminapi.StalledOperationSample{OperationID: op.ID, Kind: op.Kind, State: "retrying"}
		overdue, e := d.closingOverdue(ctx, op, now)
		if e != nil {
			errs = append(errs, e)
		}
		if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			sample.Reason, sample.State = textField(op.StallPark, "reason"), "parked"
		} else if (op.Kind == "migrate-user" || op.Kind == "prewarm-gateway") && op.Status == "running" && len(selectOperations([]platformstate.OperationRecord{op}, 1<<62)) == 0 {
			// A legacy receipt cannot safely be converted to the native transfer
			// protocol. Keep its claim intact and make the blocked cutover visible.
			sample.Reason, sample.State = "controller-incompatible", "parked"
		} else if op.Kind == "migrate-user" && op.Status == "running" && op.Input["durableRebuild"] == true &&
			op.Output["sharedRebuildVersion"] == "1" && op.CutoverCommittedAt == nil && number(op.Output["stalledSince"]) > 0 {
			// The rebuild worker owns the failure streak and parking. Keep the
			// alert visible even between retries without claiming the operation.
			sample.Reason = "repeated-failure"
		} else if op.Kind == "migrate-user" && op.Status == "running" && op.Input["durableRebuild"] == true && op.CutoverCommittedAt != nil {
			// The rebuild worker does not park a move after its cutover, but the
			// user's projects cannot change until the move ends.
			if now-*op.CutoverCommittedAt < stallInterval {
				continue
			}
			sample.Reason, sample.State = "unfinished-after-cutover", "parked"
		} else {
			if op.Output["gatewayCompatibilityPending"] == true || op.Input["durableRebuild"] == true {
				continue
			}
			s := repeatedFailures(op)
			since := observedSince(op)
			if s.stalled == 0 && (op.Kind == "rollout" || op.Kind == "migrate-user") && since > 0 && now-since >= stallInterval && op.Status == "running" && value(op.WaitingOn) != "builder-idle" {
				s.queued = queuedBehind(op, active)
				if len(s.queued) > 0 {
					s.reason, s.stuck, s.stalled = "holding-queue", since, since+stallInterval
				}
			}
			if s.stalled <= 0 || s.stalled > now {
				if overdue {
					samples = append(samples, closingOverdueSample(sample, op, active))
				}
				continue
			}
			if s.queued == nil {
				s.queued = queuedBehind(op, active)
			}
			sample.Reason = s.reason
			park := now-s.stalled >= stallInterval && !accountClosing(op)
			if !d.isOperationInFlight(op.ID) {
				if err := d.journalStall(ctx, op, s, now, park); err != nil {
					errs = append(errs, err)
				} else if park {
					sample.State = "parked"
				}
			}
		}
		if overdue {
			samples = append(samples, closingOverdueSample(sample, op, active))
			continue
		}
		sample.QueuedOperations = len(queuedBehind(op, active))
		samples = append(samples, sample)
	}
	// A scan that could not finish keeps its last complete result, so a read
	// error does not end an alert.
	if failed, e := d.failedClosings(ctx); e != nil {
		errs = append(errs, e)
	} else {
		d.failedClosingSamples = failed
	}
	if held, e := d.heldSharedDrains(ctx, active); e != nil {
		errs = append(errs, e)
	} else {
		d.heldDrainSamples = held
	}
	metrics.RecordStalledOperations(slices.Concat(samples, d.failedClosingSamples, d.heldDrainSamples))
	return errors.Join(errs...)
}

func (d *deploymentReconciler) journalStall(ctx context.Context, op platformstate.OperationRecord, s operationStall, now int64, park bool) error {
	kind, verb := "operation-stalled", "report"
	if park {
		kind, verb = "operation-parked", "park"
	}
	key := fmt.Sprintf("%s:%s:%d", kind, op.ID, s.stalled)
	id := fmt.Sprintf("audit-%x", sha256.Sum256([]byte(key)))
	if park {
		kind = "park-operation"
	}
	mutation := map[string]any{"kind": kind, "operationId": op.ID, "stalledSince": s.stalled, "reason": s.reason}
	detail := map[string]any{"attempts": s.attempts, "consecutiveFailures": s.streak, "stuckSince": s.stuck, "stalledSince": s.stalled, "queuedBehind": s.queued, "reason": s.reason, "lastError": s.cause, "repeatedError": s.cause}
	created := false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "operation.stall"}, func(tx *platformstate.Store) error {
		created = false
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != op.Revision {
			return errors.New("stalled operation changed")
		}
		prior, err := tx.Journal.GetAuditByIdempotencyKey(ctx, key)
		if err != nil {
			return err
		}
		if prior != nil {
			if park {
				return errors.New("inconsistent operation park receipt")
			}
			return nil
		}
		audit := map[string]any{
			"id": id, "idempotencyKey": key, "recordType": "audit", "schemaVersion": 1,
			"actor": "fleet-controller", "forced": false, "what": verb + " a stalled fleet operation", "why": s.reason,
			"target": map[string]any{"operationId": op.ID}, "preActionStatus": detail,
			"mutation": mutation, "mutationFingerprint": helm.CanonicalFingerprint(mutation), "aliasPlan": []any{},
			"actionClaimId": id, "actionStartedAt": now, "actionRecoveryCount": 0,
			"status": "completed", "outcome": "completed", "lifecycleStage": "action-completed",
			"createdAt": now, "completedAt": now, "expireAt": now + int64(30*24*time.Hour/time.Millisecond),
		}
		if err := tx.Journal.CreateAudit(ctx, audit); err != nil {
			return err
		}
		created = true
		if !park {
			return nil
		}
		record := maps.Clone(detail)
		record["parkedAt"], record["auditId"] = now, id
		if op.Status == "running" && op.StartedAt != nil {
			record["claimStartedAt"] = *op.StartedAt
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"stallPark": record, "waitingOn": "parked; an operator resumes it", "nextAttemptAt": platformstate.Clear}, opFence(op))
	})
	if err == nil && created && d.emit != nil {
		event := maps.Clone(detail)
		// Older journals may contain unredacted provider error strings.
		delete(event, "lastError")
		delete(event, "repeatedError")
		event["schema"], event["recordType"], event["message"] = "octogee.operation-stall.v1", "operation_stall", "Fleet operation stalled"
		event["operationId"], event["kind"], event["parked"], event["auditId"] = op.ID, op.Kind, park, id
		b, _ := json.Marshal(event)
		d.emit(string(b))
	}
	return err
}
