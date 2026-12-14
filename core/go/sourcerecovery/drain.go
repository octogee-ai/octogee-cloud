package sourcerecovery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"strings"
)

const capabilityFailure = "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support"

func placementID(row platformstate.GatewayAssignment, target string) string {
	bytes, _ := json.Marshal([]any{row.UID, row.Slug, row.GatewayID, target, row.Epoch})
	digest := sha256.Sum256(bytes)
	return fmt.Sprintf("placement-%x", digest[:16])
}

func PairedTarget(ctx context.Context, tx *platformstate.Store, r *platformstate.GatewayRoot) (string, error) {
	if r.DesiredStatus != "draining" || !strings.HasPrefix(r.GatewayID, "shared-") {
		return "", ErrConflict
	}
	state, e := tx.ControllerState.GetSharedPoolScaler(ctx)
	if e != nil {
		return "", e
	}
	if state == nil {
		return "", ErrConflict
	}
	var id string
	for _, p := range state.Replacements {
		if p["sourceGatewayId"] != r.GatewayID {
			continue
		}
		target, _ := p["targetGatewayId"].(string)
		if id != "" || !strings.HasPrefix(target, "shared-") || target == r.GatewayID {
			return "", ErrConflict
		}
		id = target
	}
	if id == "" {
		return "", ErrConflict
	}
	return id, nil
}

func noEffects(op platformstate.OperationRecord) bool {
	return op.UserMigrationV2 == nil && op.SourceTransferExecution == nil && op.SchedulerHandoff == nil && op.CutoverCommittedAt == nil &&
		op.SchedulerHandoffLost == nil && op.SchedulerHandoffReleased == nil && op.SchedulerHandoffReleasedAt == nil && op.RestoreAttempt == nil &&
		op.RestoreRuntimeRecovery == nil && op.SourceRuntimeRecovery == nil && op.SourceRecoveryRequestedAt == nil && op.SourceRecoverySupersededBy == nil &&
		op.SourceRecoveryRequestedBy == nil && op.CancellationRequestedAt == nil && op.CancelledByDeletionID == nil && op.LastResumedAt == nil &&
		op.RetryRequestedAt == nil && op.RetryRequestedBy == nil && op.SupersededBy == nil && op.ForceDrainRequest == nil && op.NativeReturnSourceRecoveryReceipts == nil &&
		len(op.Progress) == 0 && value(op.ResumeCount) == 0 && !value(op.RolledBack)
}

func recoverable(op platformstate.OperationRecord, row platformstate.GatewayAssignment, target string) bool {
	if op.Kind != "migrate-user" || op.Status != "pending" || value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" ||
		op.StartedAt != nil || op.CompletedAt != nil || len(op.Steps) != 0 || !noEffects(op) || op.ID != placementID(row, target) ||
		len(op.Input) != 5 || op.Input["source"] != "continuous-placement-policy" || op.Input["fromGatewayId"] != row.GatewayID ||
		op.Input["toGatewayId"] != target || op.Input["userSlug"] != row.Slug || op.Input["uid"] != row.UID {
		return false
	}
	if pristine(op, row.GatewayID, true) {
		return true
	}
	n := len(op.AttemptHistory)
	if n == 0 || value(op.Attempts) != n || op.Output != nil || !strings.HasPrefix(value(op.Error), fmt.Sprintf("attempt %d failed (transient): %s", n, capabilityFailure)) {
		return false
	}
	var end int64 = 1
	for i, v := range op.AttemptHistory {
		h := object(v)
		start := millis(h["startedAt"])
		steps, ok := h["steps"].([]any)
		if !ok || len(steps) != 0 || millis(h["attempt"]) != int64(i+1) || h["classification"] != "transient" || h["error"] != capabilityFailure ||
			start < end || millis(h["completedAt"]) < start || i == 0 && value(op.FirstStartedAt) != start || i == n-1 && value(op.LastProgressAt) != start {
			return false
		}
		end = millis(h["completedAt"])
	}
	return true
}
