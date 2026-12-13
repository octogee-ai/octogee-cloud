package heartbeat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadWriteAndRenderPrometheus(t *testing.T) {
	dir := t.TempDir()
	sibling := filepath.Join(dir, "provisioner.json.tmp")
	if err := os.WriteFile(sibling, []byte("existing data"), 0o600); err != nil {
		t.Fatal(err)
	}

	hb := RunnerHeartbeat{
		Name:      "provisioner",
		Running:   true,
		StartedAt: 1_700_000_000_000,
		Restarts:  2,
		Ts:        1_700_000_000_000,
	}
	if err := WriteHeartbeat(dir, hb); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignore me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{ half-written"), 0o600); err != nil {
		t.Fatal(err)
	}

	all := ReadHeartbeats(dir)
	if len(all) != 1 || all[0].Name != "provisioner" || all[0].Restarts != 2 || !all[0].Running {
		t.Fatalf("unexpected read result: %+v", all)
	}
	if sib, err := os.ReadFile(sibling); err != nil || string(sib) != "existing data" {
		t.Fatalf("sibling modified: %q %v", string(sib), err)
	}

	if missing := ReadHeartbeats(filepath.Join(dir, "nope")); len(missing) != 0 {
		t.Fatalf("expected empty slice for missing dir, got %+v", missing)
	}

	now := int64(1_700_000_010_000)
	out := RenderPrometheus([]RunnerHeartbeat{{
		Name:      "provisioner",
		Running:   true,
		StartedAt: 1_700_000_000_000,
		Restarts:  5,
		Ts:        now - 1000,
	}}, now, DefaultStaleMs)
	if !strings.Contains(out, `octogee_runner_up{runner="provisioner"} 1`) {
		t.Fatalf("missing up=1: %s", out)
	}
	if !strings.Contains(out, `octogee_runner_restart_total{runner="provisioner"} 5`) {
		t.Fatalf("missing restart_total: %s", out)
	}
	if !strings.Contains(out, `octogee_runner_last_start_timestamp_seconds{runner="provisioner"} 1700000000.000`) {
		t.Fatalf("missing last_start: %s", out)
	}

	staleOut := RenderPrometheus([]RunnerHeartbeat{{
		Name:    "provisioner",
		Running: true,
		Ts:      now - (DefaultStaleMs + 1),
	}}, now, DefaultStaleMs)
	if !strings.Contains(staleOut, `octogee_runner_up{runner="provisioner"} 0`) {
		t.Fatalf("expected up=0 for stale heartbeat: %s", staleOut)
	}

	escaped := RenderPrometheus([]RunnerHeartbeat{{Name: `we"ird`, Running: false, Ts: now}}, now, DefaultStaleMs)
	if !strings.Contains(escaped, `runner="we\"ird"`) {
		t.Fatalf("expected escaped label: %s", escaped)
	}
}
