package sysconfig

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestReadStatusAndRenderMetrics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if got := ReadStatus(dir); got.State != StateUnavailable {
		t.Fatalf("expected unavailable, got %+v", got)
	}

	err := os.WriteFile(StatusPath(dir), []byte(`{
		"state": "error",
		"dirtySince": "2026-07-14T20:00:00.000Z",
		"rejectedCount": 2,
		"recoveryCount": 1,
		"lastErrorCode": "non-fast-forward-conflict",
		"runtimeReady": false,
		"secret": "ignored"
	}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	st := ReadStatus(dir)
	if st.State != StateError || st.LastErrorCode == nil || *st.LastErrorCode != "non-fast-forward-conflict" {
		t.Fatalf("unexpected status: %+v", st)
	}

	now, _ := time.Parse(time.RFC3339Nano, "2026-07-14T20:00:09.000Z")
	metrics := RenderMetrics(st, now.UnixMilli())
	for _, want := range []string{
		`octogee_system_config_state{state="error"} 1`,
		`octogee_system_config_dirty_age_seconds 9.000`,
		`octogee_system_config_rejected_total 2`,
		`octogee_system_config_recovery_total 1`,
		`octogee_system_config_last_error{code="non-fast-forward-conflict"} 1`,
		`octogee_openclaw_runtime_ready 0`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("missing %q in:\n%s", want, metrics)
		}
	}
}
