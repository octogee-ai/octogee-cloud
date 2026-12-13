package sysconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
)

type State string

const (
	StateClean       State = "clean"
	StateDirty       State = "dirty"
	StateSyncing     State = "syncing"
	StateError       State = "error"
	StateUnavailable State = "unavailable"
)

var validStates = []State{
	StateClean,
	StateDirty,
	StateSyncing,
	StateError,
	StateUnavailable,
}

type ObservedStatus struct {
	State         State
	DirtySince    *string
	LastErrorCode *string
	RejectedCount *float64
	RecoveryCount *float64
	RuntimeReady  *bool
}

func OpenClawDir(lookup func(string) string) string {
	if configured := strings.TrimSpace(lookup("OPENCLAW_DIR")); configured != "" {
		return configured
	}
	if home := strings.TrimSpace(lookup("HOME")); home != "" {
		return filepath.Join(home, ".openclaw")
	}
	return "/home/node/.openclaw"
}

func StatusPath(openclawDir string) string {
	return filepath.Join(openclawDir, "system_config.status.json")
}

func isValidState(s string) bool {
	for _, candidate := range validStates {
		if string(candidate) == s {
			return true
		}
	}
	return false
}

func ReadStatus(openclawDir string) ObservedStatus {
	raw, err := os.ReadFile(StatusPath(openclawDir))
	if err != nil {
		return ObservedStatus{State: StateUnavailable}
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil || record == nil {
		return ObservedStatus{State: StateUnavailable}
	}
	stateVal, ok := record["state"].(string)
	if !ok || !isValidState(stateVal) {
		return ObservedStatus{State: StateUnavailable}
	}
	status := ObservedStatus{State: State(stateVal)}
	if v, ok := record["dirtySince"].(string); ok {
		status.DirtySince = &v
	}
	if v, ok := record["lastErrorCode"].(string); ok {
		status.LastErrorCode = &v
	}
	if v, ok := record["rejectedCount"].(float64); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
		status.RejectedCount = &v
	}
	if v, ok := record["recoveryCount"].(float64); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
		status.RecoveryCount = &v
	}
	if v, ok := record["runtimeReady"].(bool); ok {
		status.RuntimeReady = &v
	}
	return status
}

func formatMetricCounter(v *float64) string {
	if v == nil {
		return "0"
	}
	return fmt.Sprintf("%g", *v)
}

func RenderMetrics(status ObservedStatus, nowMs int64) string {
	dirtyAge := 0.0
	if status.DirtySince != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *status.DirtySince); err == nil {
			diff := float64(nowMs-parsed.UnixMilli()) / 1000.0
			if diff > 0 {
				dirtyAge = diff
			}
		}
	}

	var b strings.Builder
	b.WriteString("# HELP octogee_system_config_state Current durable config synchronization state.\n")
	b.WriteString("# TYPE octogee_system_config_state gauge\n")
	for _, state := range validStates {
		val := 0
		if status.State == state {
			val = 1
		}
		fmt.Fprintf(&b, "octogee_system_config_state{state=\"%s\"} %d\n", state, val)
	}
	b.WriteString("# HELP octogee_system_config_dirty_age_seconds Seconds since durable config first became dirty.\n")
	b.WriteString("# TYPE octogee_system_config_dirty_age_seconds gauge\n")
	fmt.Fprintf(&b, "octogee_system_config_dirty_age_seconds %.3f\n", dirtyAge)
	b.WriteString("# HELP octogee_system_config_rejected_total Rejected config edits observed by this revision.\n")
	b.WriteString("# TYPE octogee_system_config_rejected_total counter\n")
	fmt.Fprintf(&b, "octogee_system_config_rejected_total %s\n", formatMetricCounter(status.RejectedCount))
	b.WriteString("# HELP octogee_system_config_recovery_total Recovery commits created by this revision.\n")
	b.WriteString("# TYPE octogee_system_config_recovery_total counter\n")
	fmt.Fprintf(&b, "octogee_system_config_recovery_total %s\n", formatMetricCounter(status.RecoveryCount))
	b.WriteString("# HELP octogee_openclaw_runtime_ready Whether accepted OpenClaw is passing deep health.\n")
	b.WriteString("# TYPE octogee_openclaw_runtime_ready gauge\n")
	ready := 0
	if status.RuntimeReady != nil && *status.RuntimeReady {
		ready = 1
	}
	fmt.Fprintf(&b, "octogee_openclaw_runtime_ready %d\n", ready)

	if status.LastErrorCode != nil && *status.LastErrorCode != "" {
		b.WriteString("# HELP octogee_system_config_last_error Last typed durable config error.\n")
		b.WriteString("# TYPE octogee_system_config_last_error gauge\n")
		fmt.Fprintf(&b, "octogee_system_config_last_error{code=\"%s\"} 1\n", heartbeat.EscapeLabel(*status.LastErrorCode))
	}
	return b.String()
}
