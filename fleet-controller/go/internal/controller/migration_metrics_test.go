package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func TestClassifyMigration(t *testing.T) {
	cases := []struct {
		name       string
		op         platformstate.OperationRecord
		wantFlow   string
		wantEngine string
	}{
		{
			name: "spot recovery takes precedence over builder-return prefix",
			op: platformstate.OperationRecord{
				ID:     "builder-return-gw-alice-g2",
				Kind:   "migrate-user",
				Input:  map[string]any{"fromGatewayId": "gw-alice", "toGatewayId": "shared-a", "durableRecovery": true},
				Output: map[string]any{"disklessReturnVersion": "1"},
			},
			wantFlow:   "spot_recovery",
			wantEngine: "diskless_return",
		},
		{
			name: "activate isolated by id prefix",
			op: platformstate.OperationRecord{
				ID:    "builder-activate-u1-1",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "gw-alice"},
			},
			wantFlow:   "activate_isolated",
			wantEngine: "shared_move",
		},
		{
			name: "activate isolated by gateway pair",
			op: platformstate.OperationRecord{
				ID:    "op-123",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "gw-bob"},
			},
			wantFlow:   "activate_isolated",
			wantEngine: "shared_move",
		},
		{
			name: "sleep return pod backed",
			op: platformstate.OperationRecord{
				ID:    "builder-return-gw-bob-g1",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "gw-bob", "toGatewayId": "shared-a"},
			},
			wantFlow:   "sleep_return",
			wantEngine: "shared_move",
		},
		{
			name: "sleep return native by output returnInstance",
			op: platformstate.OperationRecord{
				ID:     "builder-return-gw-bob-g2",
				Kind:   "migrate-user",
				Input:  map[string]any{"fromGatewayId": "gw-bob", "toGatewayId": "shared-a"},
				Output: map[string]any{"returnInstance": "12345"},
			},
			wantFlow:   "sleep_return",
			wantEngine: "native_return",
		},
		{
			name: "sleep return native by native steps",
			op: platformstate.OperationRecord{
				ID:    "op-return-native",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "gw-bob", "toGatewayId": "shared-a"},
				Steps: []any{map[string]any{"name": "park-native-computer", "status": "done"}},
			},
			wantFlow:   "sleep_return",
			wantEngine: "native_return",
		},
		{
			name: "sleep return native by input flag",
			op: platformstate.OperationRecord{
				ID:    "op-return-flag",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "gw-bob", "toGatewayId": "shared-a", "nativeReturn": true},
			},
			wantFlow:   "sleep_return",
			wantEngine: "native_return",
		},
		{
			name: "deploy shared move",
			op: platformstate.OperationRecord{
				ID:    "op-shared-1",
				Kind:  "migrate-user",
				Input: map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "shared-b"},
			},
			wantFlow:   "deploy_shared",
			wantEngine: "shared_move",
		},
		{
			name: "deploy shared automatic durable rebuild",
			op: platformstate.OperationRecord{
				ID:     "op-shared-rebuild",
				Kind:   "migrate-user",
				Input:  map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "shared-b", "durableRebuild": true},
				Output: map[string]any{"sharedRebuildVersion": "1"},
			},
			wantFlow:   "deploy_shared",
			wantEngine: "durable_rebuild",
		},
		{
			name: "operator isolated to isolated durable rebuild",
			op: platformstate.OperationRecord{
				ID:     "rebuild-gw-1",
				Kind:   "migrate-user",
				Input:  map[string]any{"fromGatewayId": "gw-1", "toGatewayId": "gw-2", "durableRebuild": true},
				Output: map[string]any{"rebuildVersion": "1"},
			},
			wantFlow:   "other",
			wantEngine: "durable_rebuild",
		},
		{
			name: "fallback other flow and shared_move engine",
			op: platformstate.OperationRecord{
				ID:    "op-unknown",
				Kind:  "migrate-user",
				Input: map[string]any{},
			},
			wantFlow:   "other",
			wantEngine: "shared_move",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotFlow, gotEngine := classifyMigration(tc.op)
			if gotFlow != tc.wantFlow || gotEngine != tc.wantEngine {
				t.Fatalf("classifyMigration() = (%q, %q), want (%q, %q)", gotFlow, gotEngine, tc.wantFlow, tc.wantEngine)
			}
		})
	}
}

func TestComputeMigrationTimingsAndCutoverPause(t *testing.T) {
	firstStarted := int64(12_000)
	restarted := int64(15_000)
	cutover := int64(20_500)
	completed := int64(25_000)

	op := platformstate.OperationRecord{
		ID:                 "builder-activate-1",
		Kind:               "migrate-user",
		Status:             "succeeded",
		CreatedAt:          10_000,
		FirstStartedAt:     &firstStarted,
		StartedAt:          &restarted,
		CutoverCommittedAt: &cutover,
		CompletedAt:        &completed,
		Steps: []any{
			map[string]any{"name": "wait-for-active-work", "status": "skipped", "startedAt": float64(13_000)},
			map[string]any{"name": "resume-busy-source", "status": "done", "startedAt": float64(13_500)},
			map[string]any{"name": "wait-for-active-work", "status": "done", "startedAt": float64(17_000)},
			map[string]any{"name": "quiesce-source", "status": "done", "startedAt": float64(18_000)},
		},
	}

	got := computeMigrationTimings(op, 30_000)
	if got.totalMs != 15_000 || got.queueWaitMs != 2_000 || got.executionMs != 13_000 {
		t.Fatalf("unexpected timings: %+v", got)
	}
	if got.cutoverPauseMs == nil || *got.cutoverPauseMs != 2_500 {
		t.Fatalf("cutoverPauseMs = %v, want 2500", got.cutoverPauseMs)
	}

	op.FirstStartedAt = nil
	op.Steps = []any{map[string]any{"name": "wait-for-active-work", "status": "done", "startedAt": float64(19_000)}}
	gotFallback := computeMigrationTimings(op, 30_000)
	if gotFallback.queueWaitMs != 5_000 || gotFallback.executionMs != 10_000 {
		t.Fatalf("fallback startedAt timings = %+v", gotFallback)
	}
	if gotFallback.cutoverPauseMs == nil || *gotFallback.cutoverPauseMs != 1_500 {
		t.Fatalf("drain fallback cutoverPauseMs = %v, want 1500", gotFallback.cutoverPauseMs)
	}

	earlyCutover := int64(18_500)
	op.CutoverCommittedAt = &earlyCutover
	gotClamped := computeMigrationTimings(op, 30_000)
	if gotClamped.cutoverPauseMs == nil || *gotClamped.cutoverPauseMs != 0 {
		t.Fatalf("negative cutover pause not clamped to 0: %v", gotClamped.cutoverPauseMs)
	}

	op.CutoverCommittedAt = nil
	if computeMigrationTimings(op, 30_000).cutoverPauseMs != nil {
		t.Fatal("expected nil cutoverPauseMs without CutoverCommittedAt")
	}
}

func TestPhaseNormalizationEnforcesLowCardinality(t *testing.T) {
	for raw, want := range map[string]string{
		"":                              "claim",
		"keys-sync-state":               "keys",
		"pre-sync-state":                "pre",
		"wait-for-active-work":          "drain",
		"quiesce-source":                "stop",
		"remove-schedules":              "remove",
		"flush-source":                  "flush",
		"final-sync-state":              "final",
		"verify-target":                 "verify",
		"cutover-firestore":             "cutover",
		"checkpoint":                    "checkpoint",
		"park-native-computer":          "park",
		"restore-schedules":             "restore",
		"unmount-source":                "unmount",
		"rollback:unmount-target":       "rollback",
		"user-specific-unbounded-phase": "other",
	} {
		if got := normalizeSharedMovePhase(raw); got != want {
			t.Errorf("normalizeSharedMovePhase(%q) = %q, want %q", raw, got, want)
		}
	}

	for raw, want := range map[string]string{
		"":            "rebuild_begin",
		"reserving":   "rebuild_reserving",
		"quiescing":   "rebuild_quiescing",
		"holding":     "rebuild_holding",
		"serving":     "rebuild_serving",
		"unbounded-x": "rebuild_other",
	} {
		if got := normalizeRebuildPhase(raw); got != want {
			t.Errorf("normalizeRebuildPhase(%q) = %q, want %q", raw, got, want)
		}
	}

	for raw, want := range map[string]string{
		"":            "diskless_claim",
		"claimed":     "diskless_claimed",
		"dispatched":  "diskless_dispatched",
		"verified":    "diskless_verified",
		"activated":   "diskless_activated",
		"unbounded-y": "diskless_other",
	} {
		if got := normalizeDisklessPhase(raw); got != want {
			t.Errorf("normalizeDisklessPhase(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestBoundedPhasesReportsRebuildAndDisklessPhaseMetricsAndLogs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	metrics := adminapi.NewMetricsRegistry()
	logger := servicelogger.New("glm-controller", servicelogger.WithWriters(&stdout, &stderr), servicelogger.WithLevel(servicelogger.LevelInfo))
	clockMs := int64(1_000_000)
	now := func() time.Time { return time.UnixMilli(clockMs) }
	d := &deploymentReconciler{metrics: metrics, logger: logger, now: now}

	t.Run("diskless return phases record metrics and logs", func(t *testing.T) {
		op := platformstate.OperationRecord{
			ID:       "builder-return-gw-alice-g2",
			Kind:     "migrate-user",
			Status:   "pending",
			Revision: "r1",
			Input:    map[string]any{"fromGatewayId": "gw-alice", "toGatewayId": "shared-a", "durableRecovery": true},
			Output:   map[string]any{},
		}
		stored := op
		nextPhases := []string{"claimed", "dispatched", "complete"}
		stepIndex := 0
		err := runBoundedPhases(
			t.Context(),
			op,
			now,
			maxDisklessReturnPhases,
			func(_ context.Context, cur platformstate.OperationRecord) error {
				clockMs += int64((stepIndex + 1) * 150)
				next := nextPhases[stepIndex]
				stepIndex++
				stored = cur
				stored.Revision = fmt.Sprintf("r%d", stepIndex+1)
				stored.Output = map[string]any{"disklessReturnVersion": "1", "phase": next}
				if next == "complete" {
					stored.Status = "succeeded"
				} else {
					stored.Status = "running"
				}
				return nil
			},
			func(_ context.Context, _ string) (*platformstate.OperationRecord, error) {
				cp := stored
				return &cp, nil
			},
			errDiskless,
			errors.New("limit"),
			func(platformstate.OperationRecord) bool { return false },
			func(cur platformstate.OperationRecord, status string, durationMs int64) {
				d.recordMigrationPhase(cur, normalizeDisklessPhase(textField(cur.Output, "phase")), status, durationMs)
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		rendered := metrics.Render()
		for _, want := range []string{
			`glm_migration_phase_duration_seconds_sum{flow="spot_recovery",phase="diskless_claim"} 0.150`,
			`glm_migration_phase_duration_seconds_sum{flow="spot_recovery",phase="diskless_claimed"} 0.300`,
			`glm_migration_phase_duration_seconds_sum{flow="spot_recovery",phase="diskless_dispatched"} 0.450`,
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("missing %q in metrics:\n%s", want, rendered)
			}
		}

		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("expected 3 phase logs, got %d:\n%s", len(lines), stdout.String())
		}
		var first map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
			t.Fatal(err)
		}
		if first["recordType"] != "migration_phase" || first["message"] != "migration phase" || first["flow"] != "spot_recovery" || first["engine"] != "diskless_return" || first["phase"] != "diskless_claim" || first["status"] != "done" || first["durationMs"] != float64(150) {
			t.Fatalf("unexpected phase log: %+v", first)
		}
	})

	t.Run("durable rebuild reports failed phase duration", func(t *testing.T) {
		stdout.Reset()
		op := platformstate.OperationRecord{
			ID:       "op-rebuild-1",
			Kind:     "migrate-user",
			Status:   "running",
			Revision: "r1",
			Input:    map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "shared-b", "durableRebuild": true},
			Output:   map[string]any{"sharedRebuildVersion": "1", "phase": "quiescing"},
		}
		boom := errors.New("quiesce failed")
		err := runBoundedPhases(
			t.Context(),
			op,
			now,
			maxRebuildPhases,
			func(_ context.Context, _ platformstate.OperationRecord) error {
				clockMs += 400
				return boom
			},
			func(_ context.Context, _ string) (*platformstate.OperationRecord, error) { return &op, nil },
			errRebuildOwner,
			errors.New("limit"),
			func(platformstate.OperationRecord) bool { return false },
			func(cur platformstate.OperationRecord, status string, durationMs int64) {
				d.recordMigrationPhase(cur, normalizeRebuildPhase(textField(cur.Output, "phase")), status, durationMs)
			},
		)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if !strings.Contains(metrics.Render(), `glm_migration_phase_duration_seconds_sum{flow="deploy_shared",phase="rebuild_quiescing"} 0.400`) {
			t.Errorf("missing rebuild_quiescing duration metric:\n%s", metrics.Render())
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &row); err != nil {
			t.Fatal(err)
		}
		if row["recordType"] != "migration_phase" || row["flow"] != "deploy_shared" || row["engine"] != "durable_rebuild" || row["phase"] != "rebuild_quiescing" || row["status"] != "failed" || row["durationMs"] != float64(400) {
			t.Fatalf("unexpected failed phase log: %+v", row)
		}
	})
}

func TestRecordMigrationCompletedAndObserveMigrationAttempt(t *testing.T) {
	var stdout, stderr bytes.Buffer
	metrics := adminapi.NewMetricsRegistry()
	logger := servicelogger.New("glm-controller", servicelogger.WithWriters(&stdout, &stderr), servicelogger.WithLevel(servicelogger.LevelInfo))
	now := func() time.Time { return time.UnixMilli(50_000) }
	d := &deploymentReconciler{metrics: metrics, logger: logger, now: now}

	firstStarted := int64(12_000)
	cutover := int64(18_500)
	completed := int64(22_000)
	priorRetries := 1
	succeededOp := platformstate.OperationRecord{
		ID:                 "builder-activate-u1-g1",
		Kind:               "migrate-user",
		Status:             "succeeded",
		CreatedAt:          10_000,
		FirstStartedAt:     &firstStarted,
		CutoverCommittedAt: &cutover,
		CompletedAt:        &completed,
		Attempts:           &priorRetries,
		Input:              map[string]any{"fromGatewayId": "shared-a", "toGatewayId": "gw-alice"},
		Steps: []any{
			map[string]any{"name": "quiesce-source", "status": "done", "startedAt": float64(17_000)},
		},
	}

	d.observeMigrationAttempt(t.Context(), succeededOp, false, "busy")
	d.observeMigrationAttempt(t.Context(), succeededOp, false, "ok")
	d.observeMigrationAttempt(t.Context(), succeededOp, true, "ok")

	failedCompleted := int64(30_000)
	failedStarted := int64(26_000)
	failedAttempts := 2
	failedOp := platformstate.OperationRecord{
		ID:          "builder-return-gw-alice-g2",
		Kind:        "migrate-user",
		Status:      "failed",
		CreatedAt:   25_000,
		StartedAt:   &failedStarted,
		CompletedAt: &failedCompleted,
		Attempts:    &failedAttempts,
		Input:       map[string]any{"fromGatewayId": "gw-alice", "toGatewayId": "shared-a", "durableRecovery": true},
	}
	d.observeMigrationAttempt(t.Context(), failedOp, false, "error")

	nonMigration := platformstate.OperationRecord{ID: "rollout-1", Kind: "rollout", Status: "succeeded"}
	d.observeMigrationAttempt(t.Context(), nonMigration, false, "ok")

	rendered := metrics.Render()
	for _, want := range []string{
		`glm_migration_attempts_total{flow="activate_isolated",engine="shared_move",result="busy"} 1`,
		`glm_migration_attempts_total{flow="activate_isolated",engine="shared_move",result="ok"} 2`,
		`glm_migration_attempts_total{flow="spot_recovery",engine="diskless_return",result="error"} 1`,
		`glm_migration_duration_seconds_count{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 1`,
		`glm_migration_duration_seconds_sum{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 12.000`,
		`glm_migration_queue_wait_seconds_sum{flow="activate_isolated",engine="shared_move"} 2.000`,
		`glm_migration_execution_duration_seconds_sum{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 10.000`,
		`glm_migration_cutover_pause_seconds_sum{flow="activate_isolated",engine="shared_move"} 1.500`,
		`glm_migration_duration_seconds_count{flow="spot_recovery",engine="diskless_return",outcome="failed"} 1`,
		`glm_migration_duration_seconds_sum{flow="spot_recovery",engine="diskless_return",outcome="failed"} 5.000`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("missing %q in metrics:\n%s", want, rendered)
		}
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 completion logs (busy and already-terminal must not emit), got %d:\n%s", len(lines), stdout.String())
	}

	var firstLog map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &firstLog); err != nil {
		t.Fatal(err)
	}
	if firstLog["message"] != "migration completed" ||
		firstLog["recordType"] != "migration_completed" ||
		firstLog["operationId"] != "builder-activate-u1-g1" ||
		firstLog["flow"] != "activate_isolated" ||
		firstLog["engine"] != "shared_move" ||
		firstLog["outcome"] != "succeeded" ||
		firstLog["totalMs"] != float64(12_000) ||
		firstLog["queueWaitMs"] != float64(2_000) ||
		firstLog["executionMs"] != float64(10_000) ||
		firstLog["cutoverPauseMs"] != float64(1_500) ||
		firstLog["attempts"] != float64(2) ||
		firstLog["fromGatewayId"] != "shared-a" ||
		firstLog["toGatewayId"] != "gw-alice" {
		t.Fatalf("unexpected succeeded completion log: %+v", firstLog)
	}

	var secondLog map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &secondLog); err != nil {
		t.Fatal(err)
	}
	if secondLog["recordType"] != "migration_completed" ||
		secondLog["outcome"] != "failed" ||
		secondLog["attempts"] != float64(2) ||
		secondLog["fromGatewayId"] != "gw-alice" ||
		secondLog["toGatewayId"] != "shared-a" {
		t.Fatalf("unexpected failed completion log: %+v", secondLog)
	}
	if _, present := secondLog["cutoverPauseMs"]; present {
		t.Fatalf("expected cutoverPauseMs omitted when no cutover occurred: %+v", secondLog)
	}
}
