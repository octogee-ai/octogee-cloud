package sysconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	dashboardBridgeProtocol        = "octogee-openclaw-dashboard-bridge"
	dashboardBridgeProtocolVersion = 1
	statusLockName                 = "system_config.status.lock"
	statusLockMaxAttempts          = 200
	statusLockRetryDelay           = 5 * time.Millisecond
)

var (
	statusStringFields = []string{
		"acceptedCommit",
		"restoredCommit",
		"configHash",
		"lastSyncedAt",
		"openclawVersion",
		"openclawForkSha",
		"dashboardControlObservedAt",
		"runtimeHealthCheckedAt",
		"updatedAt",
	}
	statusNullableStringFields = []string{"dirtySince", "lastErrorCode", "lastErrorAt"}
	statusNumberFields         = []string{"schemaVersion", "rejectedCount", "recoveryCount"}
)

func ReadFullStatus(openclawDir string) map[string]any {
	raw, err := os.ReadFile(StatusPath(openclawDir))
	if err != nil {
		return map[string]any{"state": string(StateUnavailable)}
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return map[string]any{"state": string(StateUnavailable)}
	}
	rec, ok := parsed.(map[string]any)
	if !ok || rec == nil {
		return map[string]any{"state": string(StateUnavailable)}
	}
	stateVal, ok := rec["state"].(string)
	if !ok || !isValidState(stateVal) {
		return map[string]any{"state": string(StateUnavailable)}
	}
	out := map[string]any{"state": stateVal}
	for _, k := range statusStringFields {
		if v, ok := rec[k].(string); ok {
			out[k] = v
		}
	}
	for _, k := range statusNullableStringFields {
		if v, exists := rec[k]; exists {
			if v == nil {
				out[k] = nil
			} else if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	for _, k := range statusNumberFields {
		if v, ok := rec[k].(float64); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			out[k] = v
		}
	}
	if v, ok := rec["runtimeReady"].(bool); ok {
		out["runtimeReady"] = v
	}
	if v, ok := rec["doctorResult"].(string); ok && (v == "ok" || v == "error") {
		out["doctorResult"] = v
	}
	if v, ok := rec["bootRecovery"].(string); ok && (v == "none" || v == "recovered" || v == "unavailable") {
		out["bootRecovery"] = v
	}
	if v, ok := rec["watcherState"].(string); ok && (v == "running" || v == "stopped") {
		out["watcherState"] = v
	}
	if v, ok := rec["runtimeHealth"].(string); ok && (v == "repair" || v == "healthy" || v == "unhealthy") {
		out["runtimeHealth"] = v
	}
	if v, ok := rec["dashboardControlState"].(string); ok && (v == "ready" || v == "missing" || v == "stale" || v == "invalid") {
		out["dashboardControlState"] = v
	}
	if proto, ok := rec["dashboardControlProtocol"].(map[string]any); ok && proto != nil {
		pName, _ := proto["protocol"].(string)
		pVer, okVer := proto["version"].(float64)
		if pName == dashboardBridgeProtocol && okVer && pVer == dashboardBridgeProtocolVersion {
			out["dashboardControlProtocol"] = map[string]any{
				"protocol": dashboardBridgeProtocol,
				"version":  dashboardBridgeProtocolVersion,
			}
		}
	}
	return out
}

func acquireStatusWriterLock(ctx context.Context, openclawDir string) (*sysconfiglease.SyncLease, error) {
	for attempt := 0; attempt < statusLockMaxAttempts; attempt++ {
		lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{
			OpenClawDir: openclawDir,
			LockName:    statusLockName,
		})
		if err != nil {
			return nil, err
		}
		if lease != nil {
			return lease, nil
		}
		t := time.NewTimer(statusLockRetryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	return nil, fmt.Errorf("[system_config] timed out acquiring status writer lock %s", sysconfiglease.SystemConfigSyncLockPath(openclawDir, statusLockName))
}

func UpdateStatus(openclawDir string, patch map[string]any, now func() time.Time) (map[string]any, error) {
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		return nil, err
	}
	lease, err := acquireStatusWriterLock(context.Background(), openclawDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lease.Release() }()

	status := ReadFullStatus(openclawDir)
	for k, v := range patch {
		status[k] = v
	}
	status["updatedAt"] = now().UTC().Format("2006-01-02T15:04:05.000Z")
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if err := atomicfile.WriteFileStrictAtomically(StatusPath(openclawDir), data, 0o600); err != nil {
		return nil, err
	}
	return status, nil
}
