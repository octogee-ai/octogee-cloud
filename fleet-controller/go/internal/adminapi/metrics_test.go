package adminapi

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestMigrationHistogramsAndAttemptsRenderConformingPrometheusExposition(t *testing.T) {
	m := NewMetricsRegistry()
	pause1 := int64(250)
	pause2 := int64(1500)
	m.RecordMigrationCompleted(MigrationCompletedSample{
		Flow:           "activate_isolated",
		Engine:         "shared_move",
		Outcome:        "succeeded",
		TotalMs:        1500,
		QueueWaitMs:    500,
		ExecutionMs:    1000,
		CutoverPauseMs: &pause1,
	})
	m.RecordMigrationCompleted(MigrationCompletedSample{
		Flow:           "activate_isolated",
		Engine:         "shared_move",
		Outcome:        "succeeded",
		TotalMs:        1250000,
		QueueWaitMs:    1200,
		ExecutionMs:    1248800,
		CutoverPauseMs: &pause2,
	})
	m.RecordMigrationCompleted(MigrationCompletedSample{
		Flow:           "spot_recovery",
		Engine:         "diskless_return",
		Outcome:        "failed",
		TotalMs:        -50,
		QueueWaitMs:    0,
		ExecutionMs:    0,
		CutoverPauseMs: nil,
	})
	m.RecordMigrationPhase(MigrationPhaseSample{
		Flow:       "activate_isolated",
		Phase:      "final",
		DurationMs: 250,
	})
	m.RecordMigrationPhase(MigrationPhaseSample{
		Flow:       "activate_isolated",
		Phase:      "keys",
		DurationMs: 100,
	})
	m.RecordMigrationAttempt("activate_isolated", "shared_move", "ok")
	m.RecordMigrationAttempt("activate_isolated", "shared_move", "ok")
	m.RecordMigrationAttempt("spot_recovery", "diskless_return", "error")
	m.RecordMigrationAttempt("deploy_shared", "shared_move", "busy")

	out := m.Render()

	for _, want := range []string{
		"# TYPE glm_migration_duration_seconds histogram",
		`glm_migration_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="1"} 0`,
		`glm_migration_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="2"} 1`,
		`glm_migration_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="1200"} 1`,
		`glm_migration_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="+Inf"} 2`,
		`glm_migration_duration_seconds_sum{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 1251.500`,
		`glm_migration_duration_seconds_count{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 2`,
		`glm_migration_duration_seconds_bucket{flow="spot_recovery",engine="diskless_return",outcome="failed",le="1"} 1`,
		`glm_migration_duration_seconds_sum{flow="spot_recovery",engine="diskless_return",outcome="failed"} 0.000`,
		"# TYPE glm_migration_queue_wait_seconds histogram",
		`glm_migration_queue_wait_seconds_bucket{flow="activate_isolated",engine="shared_move",le="0.5"} 1`,
		`glm_migration_queue_wait_seconds_bucket{flow="activate_isolated",engine="shared_move",le="1"} 1`,
		`glm_migration_queue_wait_seconds_bucket{flow="activate_isolated",engine="shared_move",le="2"} 2`,
		`glm_migration_queue_wait_seconds_sum{flow="activate_isolated",engine="shared_move"} 1.700`,
		`glm_migration_queue_wait_seconds_count{flow="activate_isolated",engine="shared_move"} 2`,
		"# TYPE glm_migration_execution_duration_seconds histogram",
		`glm_migration_execution_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="1"} 1`,
		`glm_migration_execution_duration_seconds_bucket{flow="activate_isolated",engine="shared_move",outcome="succeeded",le="+Inf"} 2`,
		`glm_migration_execution_duration_seconds_sum{flow="activate_isolated",engine="shared_move",outcome="succeeded"} 1249.800`,
		"# TYPE glm_migration_cutover_pause_seconds histogram",
		`glm_migration_cutover_pause_seconds_bucket{flow="activate_isolated",engine="shared_move",le="0.25"} 1`,
		`glm_migration_cutover_pause_seconds_bucket{flow="activate_isolated",engine="shared_move",le="1"} 1`,
		`glm_migration_cutover_pause_seconds_bucket{flow="activate_isolated",engine="shared_move",le="2"} 2`,
		`glm_migration_cutover_pause_seconds_sum{flow="activate_isolated",engine="shared_move"} 1.750`,
		`glm_migration_cutover_pause_seconds_count{flow="activate_isolated",engine="shared_move"} 2`,
		"# TYPE glm_migration_phase_duration_seconds histogram",
		`glm_migration_phase_duration_seconds_bucket{flow="activate_isolated",phase="final",le="0.1"} 0`,
		`glm_migration_phase_duration_seconds_bucket{flow="activate_isolated",phase="final",le="0.25"} 1`,
		`glm_migration_phase_duration_seconds_bucket{flow="activate_isolated",phase="keys",le="0.1"} 1`,
		"# TYPE glm_migration_attempts_total counter",
		`glm_migration_attempts_total{flow="activate_isolated",engine="shared_move",result="ok"} 2`,
		`glm_migration_attempts_total{flow="deploy_shared",engine="shared_move",result="busy"} 1`,
		`glm_migration_attempts_total{flow="spot_recovery",engine="diskless_return",result="error"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in rendered metrics:\n%s", want, out)
		}
	}

	if strings.Contains(out, `glm_migration_cutover_pause_seconds_bucket{flow="spot_recovery"`) {
		t.Errorf("unexpected cutover pause series when CutoverPauseMs is nil:\n%s", out)
	}

	finalIdx := strings.Index(out, `glm_migration_phase_duration_seconds_count{flow="activate_isolated",phase="final"}`)
	keysIdx := strings.Index(out, `glm_migration_phase_duration_seconds_count{flow="activate_isolated",phase="keys"}`)
	if finalIdx < 0 || keysIdx < 0 || finalIdx > keysIdx {
		t.Errorf("phase histogram series not deterministically sorted: finalIdx=%d keysIdx=%d", finalIdx, keysIdx)
	}

	if out != m.Render() {
		t.Error("Render output is not deterministic across consecutive calls")
	}
}

func TestClearLeaderGaugesPreservesMigrationMetricsAndResetClearsThem(t *testing.T) {
	m := NewMetricsRegistry()
	pause := int64(400)
	m.RecordReconcile(true, 5000)
	m.RecordGatewayHealth([]GatewayHealthSample{{GatewayID: "shared-a", AvailableReplicas: 1}})
	m.RecordMigrationCompleted(MigrationCompletedSample{
		Flow:           "sleep_return",
		Engine:         "native_return",
		Outcome:        "succeeded",
		TotalMs:        12000,
		QueueWaitMs:    2000,
		ExecutionMs:    10000,
		CutoverPauseMs: &pause,
	})
	m.RecordMigrationPhase(MigrationPhaseSample{
		Flow:       "sleep_return",
		Phase:      "park",
		DurationMs: 3000,
	})
	m.RecordMigrationAttempt("sleep_return", "native_return", "ok")

	m.ClearLeaderGauges()
	afterClear := m.Render()
	if strings.Contains(afterClear, `gateway_id="shared-a"`) {
		t.Error("ClearLeaderGauges did not clear gateway health gauge")
	}
	for _, want := range []string{
		`glm_migration_duration_seconds_count{flow="sleep_return",engine="native_return",outcome="succeeded"} 1`,
		`glm_migration_queue_wait_seconds_count{flow="sleep_return",engine="native_return"} 1`,
		`glm_migration_execution_duration_seconds_count{flow="sleep_return",engine="native_return",outcome="succeeded"} 1`,
		`glm_migration_cutover_pause_seconds_count{flow="sleep_return",engine="native_return"} 1`,
		`glm_migration_phase_duration_seconds_count{flow="sleep_return",phase="park"} 1`,
		`glm_migration_attempts_total{flow="sleep_return",engine="native_return",result="ok"} 1`,
	} {
		if !strings.Contains(afterClear, want) {
			t.Errorf("ClearLeaderGauges cleared cumulative migration metric %q", want)
		}
	}

	m.Reset()
	afterReset := m.Render()
	for _, unwanted := range []string{
		`glm_migration_duration_seconds_count{`,
		`glm_migration_queue_wait_seconds_count{`,
		`glm_migration_execution_duration_seconds_count{`,
		`glm_migration_cutover_pause_seconds_count{`,
		`glm_migration_phase_duration_seconds_count{`,
		`glm_migration_attempts_total{`,
	} {
		if strings.Contains(afterReset, unwanted) {
			t.Errorf("Reset retained migration metric series %q", unwanted)
		}
	}
	if !strings.Contains(afterReset, "# TYPE glm_migration_duration_seconds histogram") {
		t.Error("Reset dropped metric TYPE header")
	}
}

func TestMigrationMetricsConcurrentUpdatesAndRenderAreRaceFree(t *testing.T) {
	m := NewMetricsRegistry()
	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pause := int64(300)
			for j := range perWorker {
				m.RecordMigrationAttempt("deploy_shared", "shared_move", "ok")
				m.RecordMigrationPhase(MigrationPhaseSample{
					Flow:       "deploy_shared",
					Phase:      "final",
					DurationMs: int64((id + j + 1) * 10),
				})
				m.RecordMigrationCompleted(MigrationCompletedSample{
					Flow:           "deploy_shared",
					Engine:         "shared_move",
					Outcome:        "succeeded",
					TotalMs:        2500,
					QueueWaitMs:    500,
					ExecutionMs:    2000,
					CutoverPauseMs: &pause,
				})
				if j%5 == 0 {
					_ = m.Render()
				}
			}
		}(i)
	}
	wg.Wait()

	out := m.Render()
	total := workers * perWorker
	for _, want := range []string{
		fmt.Sprintf(`glm_migration_duration_seconds_count{flow="deploy_shared",engine="shared_move",outcome="succeeded"} %d`, total),
		fmt.Sprintf(`glm_migration_phase_duration_seconds_count{flow="deploy_shared",phase="final"} %d`, total),
		fmt.Sprintf(`glm_migration_attempts_total{flow="deploy_shared",engine="shared_move",result="ok"} %d`, total),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q after concurrent updates", want)
		}
	}
}

func TestMigrationMetricsNilAndZeroValueRegistryAreSafe(t *testing.T) {
	var nilReg *MetricsRegistry
	nilReg.RecordMigrationAttempt("deploy_shared", "shared_move", "ok")
	nilReg.RecordMigrationPhase(MigrationPhaseSample{Flow: "deploy_shared", Phase: "keys", DurationMs: 50})
	nilReg.RecordMigrationCompleted(MigrationCompletedSample{Flow: "deploy_shared", Engine: "shared_move", Outcome: "succeeded", TotalMs: 100})

	zero := &MetricsRegistry{}
	zero.RecordMigrationAttempt("", "", "")
	zero.RecordMigrationPhase(MigrationPhaseSample{Flow: "other", Phase: "keys\"quoted\n", DurationMs: 100})
	out := zero.Render()
	if !strings.Contains(out, `glm_migration_attempts_total{flow="unknown",engine="unknown",result="unknown"} 1`) {
		t.Errorf("zero-value registry failed to normalize empty labels:\n%s", out)
	}
	if !strings.Contains(out, `glm_migration_phase_duration_seconds_count{flow="other",phase="keys\"quoted\n"} 1`) {
		t.Errorf("phase label was not properly escaped:\n%s", out)
	}
}
