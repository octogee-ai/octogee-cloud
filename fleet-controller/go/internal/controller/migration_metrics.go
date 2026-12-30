package controller

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

type migrationTimings struct {
	totalMs        int64
	queueWaitMs    int64
	executionMs    int64
	cutoverPauseMs *int64
}

func migrationGatewayID(input map[string]any, primary, fallback string) string {
	if v := textField(input, primary); v != "" {
		return v
	}
	return textField(input, fallback)
}

func hasNativeReturnStep(steps []any) bool {
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		switch textField(step, "name") {
		case "retire-source-scheduler", "park-native-computer", "retry-native-cleanup", "stop-native-computer":
			return true
		}
	}
	return false
}

func classifyMigration(op platformstate.OperationRecord) (string, string) {
	from := migrationGatewayID(op.Input, "fromGatewayId", "sourceGatewayId")
	to := migrationGatewayID(op.Input, "toGatewayId", "targetGatewayId")

	flow := "other"
	switch {
	case op.Input["durableRecovery"] == true:
		flow = "spot_recovery"
	case strings.HasPrefix(op.ID, "builder-activate-") || (strings.HasPrefix(from, "shared-") && to != "" && !strings.HasPrefix(to, "shared-")):
		flow = "activate_isolated"
	case strings.HasPrefix(op.ID, "builder-return-") || (from != "" && !strings.HasPrefix(from, "shared-") && strings.HasPrefix(to, "shared-")):
		flow = "sleep_return"
	case strings.HasPrefix(from, "shared-") && strings.HasPrefix(to, "shared-"):
		flow = "deploy_shared"
	}

	engine := "shared_move"
	switch {
	case op.Input["durableRecovery"] == true || op.Output["disklessReturnVersion"] != nil:
		engine = "diskless_return"
	case op.Input["durableRebuild"] == true || op.Output["sharedRebuildVersion"] != nil || op.Output["rebuildVersion"] != nil:
		engine = "durable_rebuild"
	case op.Input["nativeReturn"] == true || op.Output["nativeReturn"] == true || op.Output["returnInstance"] != nil || (flow == "sleep_return" && hasNativeReturnStep(op.Steps)):
		engine = "native_return"
	}

	return flow, engine
}

func isTerminalOperationStatus(status string) bool {
	switch status {
	case "succeeded", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func computeCutoverPauseMs(op platformstate.OperationRecord) *int64 {
	if op.CutoverCommittedAt == nil {
		return nil
	}
	var quiesceStarted, drainStarted int64
	for _, raw := range op.Steps {
		step, _ := raw.(map[string]any)
		if step == nil || textField(step, "status") == "skipped" {
			continue
		}
		at := number(step["startedAt"])
		if at <= 0 {
			continue
		}
		name := strings.ToLower(textField(step, "name"))
		switch {
		case name == "quiesce-source" || strings.Contains(name, "quiesce"):
			quiesceStarted = at
		case name == "wait-for-active-work" || strings.Contains(name, "drain"):
			drainStarted = at
		}
	}
	start := quiesceStarted
	if start == 0 {
		start = drainStarted
	}
	if start == 0 {
		return nil
	}
	pause := max(int64(0), *op.CutoverCommittedAt-start)
	return &pause
}

func computeMigrationTimings(op platformstate.OperationRecord, fallbackNowMs int64) migrationTimings {
	completedAt := fallbackNowMs
	if op.CompletedAt != nil {
		completedAt = *op.CompletedAt
	}
	startedAt := completedAt
	if op.FirstStartedAt != nil {
		startedAt = *op.FirstStartedAt
	} else if op.StartedAt != nil {
		startedAt = *op.StartedAt
	}
	createdAt := op.CreatedAt
	if createdAt <= 0 {
		createdAt = startedAt
	}
	return migrationTimings{
		totalMs:        max(int64(0), completedAt-createdAt),
		queueWaitMs:    max(int64(0), startedAt-createdAt),
		executionMs:    max(int64(0), completedAt-startedAt),
		cutoverPauseMs: computeCutoverPauseMs(op),
	}
}

func migrationAttemptCount(op platformstate.OperationRecord) int {
	if op.Status == "succeeded" {
		if op.Attempts != nil && *op.Attempts > 0 {
			return *op.Attempts + 1
		}
		return 1
	}
	if op.Attempts != nil && *op.Attempts > 0 {
		return *op.Attempts
	}
	return 1
}

func normalizeSharedMovePhase(raw string) string {
	switch raw {
	case "", "claim":
		return "claim"
	case "keys-sync-state", "keys":
		return "keys"
	case "pre-sync-state", "pre":
		return "pre"
	case "wait-for-active-work", "drain":
		return "drain"
	case "resume-busy-source", "resume":
		return "resume"
	case "quiesce-source", "stop":
		return "stop"
	case "remove-schedules", "remove":
		return "remove"
	case "flush-source", "flush":
		return "flush"
	case "final-sync-state", "final":
		return "final"
	case "verify-target", "verify":
		return "verify"
	case "cutover-firestore", "cutover":
		return "cutover"
	case "checkpoint":
		return "checkpoint"
	case "retire-prior-native-scheduler", "retire-source-scheduler", "retire":
		return "retire"
	case "park-native-computer", "stop-native-computer", "park":
		return "park"
	case "retry-native-cleanup", "retry_cleanup":
		return "retry_cleanup"
	case "restore-schedules", "restore":
		return "restore"
	case "unmount-source", "unmount":
		return "unmount"
	case "rollback:unmount-target", "rollback":
		return "rollback"
	case "rebind":
		return "rebind"
	default:
		return "other"
	}
}

func normalizeRebuildPhase(raw string) string {
	switch raw {
	case "":
		return "rebuild_begin"
	case resumeAfterFlushRefusal:
		return "rebuild_resume_after_flush_refusal"
	case "reserving", "quiescing", "saved", "prepared", "excluding", "excluded", "declined", "releasing", "dispatched", "holding", "restored", "staged", "acknowledged", "activated", "serving":
		return "rebuild_" + raw
	default:
		return "rebuild_other"
	}
}

func normalizeDisklessPhase(raw string) string {
	switch raw {
	case "":
		return "diskless_claim"
	case "claimed", "dispatched", "restored", "staged", "verified", "acknowledged", "resumed", "activated":
		return "diskless_" + raw
	default:
		return "diskless_other"
	}
}

func (d *deploymentReconciler) recordMigrationPhase(op platformstate.OperationRecord, phase, status string, durationMs int64) {
	if d == nil || (d.metrics == nil && d.logger == nil) {
		return
	}
	if durationMs < 0 {
		durationMs = 0
	}
	flow, engine := classifyMigration(op)
	if d.metrics != nil {
		d.metrics.RecordMigrationPhase(adminapi.MigrationPhaseSample{
			Flow:       flow,
			Phase:      phase,
			DurationMs: durationMs,
		})
	}
	if d.logger != nil {
		d.logger.Info("migration phase", servicelogger.Fields{
			"recordType":  "migration_phase",
			"operationId": op.ID,
			"flow":        flow,
			"engine":      engine,
			"phase":       phase,
			"status":      status,
			"durationMs":  durationMs,
		})
	}
}

func (d *deploymentReconciler) recordMigrationCompleted(op platformstate.OperationRecord) {
	if d == nil || (d.metrics == nil && d.logger == nil) {
		return
	}
	nowMs := int64(0)
	if d.now != nil {
		nowMs = d.now().UnixMilli()
	}
	flow, engine := classifyMigration(op)
	timings := computeMigrationTimings(op, nowMs)
	if d.metrics != nil {
		d.metrics.RecordMigrationCompleted(adminapi.MigrationCompletedSample{
			Flow:           flow,
			Engine:         engine,
			Outcome:        op.Status,
			TotalMs:        timings.totalMs,
			QueueWaitMs:    timings.queueWaitMs,
			ExecutionMs:    timings.executionMs,
			CutoverPauseMs: timings.cutoverPauseMs,
		})
	}
	if d.logger != nil {
		fields := servicelogger.Fields{
			"recordType":    "migration_completed",
			"operationId":   op.ID,
			"flow":          flow,
			"engine":        engine,
			"outcome":       op.Status,
			"totalMs":       timings.totalMs,
			"queueWaitMs":   timings.queueWaitMs,
			"executionMs":   timings.executionMs,
			"attempts":      migrationAttemptCount(op),
			"fromGatewayId": migrationGatewayID(op.Input, "fromGatewayId", "sourceGatewayId"),
			"toGatewayId":   migrationGatewayID(op.Input, "toGatewayId", "targetGatewayId"),
		}
		if timings.cutoverPauseMs != nil {
			fields["cutoverPauseMs"] = *timings.cutoverPauseMs
		}
		d.logger.Info("migration completed", fields)
	}
}

func (d *deploymentReconciler) observeMigrationAttempt(ctx context.Context, op platformstate.OperationRecord, wasTerminal bool, result string) {
	if d == nil || op.Kind != "migrate-user" || (d.metrics == nil && d.logger == nil) {
		return
	}
	latest := op
	if result != "busy" && d.store != nil && d.store.Journal != nil {
		if reloaded, err := d.store.Journal.GetOperation(ctx, op.ID); err == nil && reloaded != nil {
			latest = *reloaded
		}
	}
	flow, engine := classifyMigration(latest)
	if d.metrics != nil {
		d.metrics.RecordMigrationAttempt(flow, engine, result)
	}
	if result != "busy" && !wasTerminal && isTerminalOperationStatus(latest.Status) {
		d.recordMigrationCompleted(latest)
	}
}
