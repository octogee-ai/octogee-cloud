package platformstate

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

func safeSchedulerInteger(value any) (int64, bool) {
	var n int64
	switch v := value.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if math.Trunc(v) != v {
			return 0, false
		}
		n = int64(v)
	case json.Number:
		var err error
		n, err = v.Int64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, n >= 0 && n < 1<<53
}

func schedulerClaim(operationID string, id any) bool {
	raw, ok := id.(string)
	if !ok || operationID == "" {
		return false
	}
	tail, ok := strings.CutPrefix(raw, "mig-"+operationID+":scheduler:")
	if !ok {
		return false
	}
	parts := strings.Split(tail, ":")
	if len(parts) != 3 || parts[1] != "claim" {
		return false
	}
	for _, part := range []string{parts[0], parts[2]} {
		n, err := strconv.ParseUint(part, 10, 53)
		if err != nil || n < 1 || strconv.FormatUint(n, 10) != part {
			return false
		}
	}
	return true
}

func (op OperationRecord) MigrationBlocksDeletion() bool {
	return op.Kind == "migrate-user" && op.Status == "running" || op.MigrationCancellationDeferred()
}

func (op OperationRecord) MigrationCancellationDeferred() bool {
	if op.Kind != "migrate-user" {
		return false
	}
	in, state := op.Input, op.UserMigrationV2
	if state["operationId"] == op.ID && state["uid"] == in["uid"] && state["sourceGatewayId"] == in["fromGatewayId"] && state["targetGatewayId"] == in["toGatewayId"] {
		switch state["phase"] {
		case "sourceQuiesced", "finalSynced", "targetVerified", "cutover", "sourceRetired", "complete":
			return true
		}
	}
	if op.CutoverCommittedAt != nil && (in["durableRebuild"] == true || in["durableRecovery"] == true) {
		return true
	}
	if _, ok := safeSchedulerInteger(op.SourceRuntimeRecovery["savedAt"]); ok && in["durableRebuild"] == true && op.SourceRuntimeRecovery["kind"] == "durable-rebuild" {
		return true
	}
	h := op.SchedulerHandoff
	rec, _ := h["forwardRecovery"].(map[string]any)
	version, _ := safeSchedulerInteger(rec["schemaVersion"])
	_, epoch := safeSchedulerInteger(rec["sourceEpoch"])
	return version == 1 && epoch && rec["phase"] == "source-flushed" && schedulerClaim(op.ID, h["migrationId"]) && h["uid"] == in["uid"] && h["fromGatewayId"] == in["fromGatewayId"] && h["toGatewayId"] == in["toGatewayId"]
}
