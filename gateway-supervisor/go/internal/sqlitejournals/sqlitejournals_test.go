package sqlitejournals

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func makeTempRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return dir
}

func createWalStore(t *testing.T, root, relative string) string {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sql := "PRAGMA journal_mode = WAL; CREATE TABLE durable_state(value TEXT); INSERT INTO durable_state VALUES ('keep-me');"
	cmd := exec.Command("sqlite3", "-bail", "-batch", "-noheader", "-init", "/dev/null", "--", filename, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 createWalStore: %v: %s", err, string(out))
	}
	return filename
}

func readStoreModeAndValues(t *testing.T, filename string) (string, []string) {
	t.Helper()
	cmd := exec.Command("sqlite3", "-bail", "-batch", "-noheader", "-init", "/dev/null", "-readonly", "--", filename, "PRAGMA journal_mode; SELECT value FROM durable_state;")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3 readStore: %v: %s", err, string(out))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		t.Fatalf("empty output reading %s", filename)
	}
	return lines[0], lines[1:]
}

func nineP(_ string) (int64, error) {
	return v9fsSuperMagic, nil
}

func TestPrepareConfiguredAgents(t *testing.T) {
	for _, format := range []string{"list", "entries"} {
		t.Run(format, func(t *testing.T) {
			root := makeTempRoot(t)
			filename := createWalStore(t, root, "agents/octogee-unmatched-route/agent/openclaw-agent.sqlite")
			custom := createWalStore(t, root, "agents/coach/runtime/openclaw-agent.sqlite")
			safeAgent := map[string]any{"id": "octogee-unmatched-route"}
			coach := map[string]any{"id": "coach", "agentDir": filepath.Dir(custom)}
			var agents map[string]any
			if format == "list" {
				agents = map[string]any{"list": []any{safeAgent, coach}}
			} else {
				agents = map[string]any{"entries": map[string]any{"octogee-unmatched-route": safeAgent, "coach": coach}}
			}
			cfgBytes, _ := json.Marshal(map[string]any{"agents": agents})
			if err := os.WriteFile(filepath.Join(root, "openclaw.json"), cfgBytes, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			res, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			want := []string{filename, custom}
			if !reflect.DeepEqual(res.Converted, want) {
				t.Fatalf("converted = %v, want %v", res.Converted, want)
			}
			for _, storePath := range want {
				mode, vals := readStoreModeAndValues(t, storePath)
				if mode != "delete" || !reflect.DeepEqual(vals, []string{"keep-me"}) {
					t.Fatalf("store %s got mode=%q vals=%v", storePath, mode, vals)
				}
			}
		})
	}
}

func TestPrepareMalformedAgentDirStrict(t *testing.T) {
	for _, bad := range []any{"", nil, 12} {
		root := makeTempRoot(t)
		filename := createWalStore(t, root, "agents/coach/agent/openclaw-agent.sqlite")
		cfgBytes, _ := json.Marshal(map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "coach", "agentDir": bad}}}})
		if err := os.WriteFile(filepath.Join(root, "openclaw.json"), cfgBytes, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
		if err == nil || !strings.Contains(err.Error(), "agentDir must be a non-empty string") {
			t.Fatalf("expected agentDir error for %v, got %v", bad, err)
		}
		mode, _ := readStoreModeAndValues(t, filename)
		if mode != "wal" {
			t.Fatalf("expected wal mode preserved, got %s", mode)
		}
	}
}

func TestPrepareGlobalAndAgentStoresIdempotent(t *testing.T) {
	root := makeTempRoot(t)
	global := createWalStore(t, root, "state/openclaw.sqlite")
	quarantine := createWalStore(t, root, "state/openclaw-quarantine.sqlite")
	agent := createWalStore(t, root, "agents/octogee-unmatched-route/agent/openclaw-agent.sqlite")
	codex := filepath.Join(root, "agents/octogee-unmatched-route/agent/codex-home/state_5.sqlite")
	if err := os.MkdirAll(filepath.Dir(codex), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(codex, []byte("non-Octogee database"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	want := []string{global, quarantine, agent}
	if !reflect.DeepEqual(res.Converted, want) {
		t.Fatalf("converted = %v, want %v", res.Converted, want)
	}
	for _, storePath := range want {
		mode, vals := readStoreModeAndValues(t, storePath)
		if mode != "delete" || !reflect.DeepEqual(vals, []string{"keep-me"}) {
			t.Fatalf("store %s got mode=%q vals=%v", storePath, mode, vals)
		}
	}
	rawCodex, _ := os.ReadFile(codex)
	if string(rawCodex) != "non-Octogee database" {
		t.Fatalf("codex db modified")
	}
	res2, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
	if err != nil {
		t.Fatalf("Prepare second run: %v", err)
	}
	if len(res2.Converted) != 0 {
		t.Fatalf("expected idempotent empty second run, got %v", res2.Converted)
	}
}

func TestPrepareViaStateRootAlias(t *testing.T) {
	root := makeTempRoot(t)
	aliasRoot := makeTempRoot(t)
	alias := filepath.Join(aliasRoot, "state-link")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	filename := createWalStore(t, root, "agents/operator/runtime/openclaw-agent.sqlite")
	cfgBytes, _ := json.Marshal(map[string]any{
		"agents": map[string]any{
			"list": []any{
				map[string]any{
					"id":        "operator",
					"agentDir":  filepath.Join(alias, "agents/operator/runtime"),
					"workspace": "/work/materialized/project",
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(root, "openclaw.json"), cfgBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err := Prepare(Options{StateDir: alias, FilesystemType: nineP})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !reflect.DeepEqual(res.Converted, []string{filename}) {
		t.Fatalf("converted = %v, want [%s]", res.Converted, filename)
	}
}

func TestPrepareLeavesNativeFilesystemInWal(t *testing.T) {
	root := makeTempRoot(t)
	filename := createWalStore(t, root, "agents/octogee-coach/agent/openclaw-agent.sqlite")
	res, err := Prepare(Options{
		StateDir:       root,
		FilesystemType: func(string) (int64, error) { return 0xef53, nil },
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(res.Converted) != 0 {
		t.Fatalf("expected no conversions on ext4, got %v", res.Converted)
	}
	mode, _ := readStoreModeAndValues(t, filename)
	if mode != "wal" {
		t.Fatalf("expected wal mode preserved, got %s", mode)
	}
}

func TestPrepareRejectsCorruptAndSymlinks(t *testing.T) {
	t.Run("corrupt", func(t *testing.T) {
		root := makeTempRoot(t)
		filename := filepath.Join(root, "state/openclaw.sqlite")
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		corrupt := []byte("not a sqlite database")
		if err := os.WriteFile(filename, corrupt, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
		if err == nil || !strings.Contains(err.Error(), "not a database") {
			t.Fatalf("expected not a database error, got %v", err)
		}
		got, _ := os.ReadFile(filename)
		if !bytes.Equal(got, corrupt) {
			t.Fatalf("corrupt bytes altered")
		}
	})

	t.Run("symlink-store", func(t *testing.T) {
		root := makeTempRoot(t)
		other := makeTempRoot(t)
		outside := createWalStore(t, other, "openclaw.sqlite")
		if err := os.MkdirAll(filepath.Join(root, "state"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "state/openclaw.sqlite")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		_, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
		if err == nil || !strings.Contains(err.Error(), "canonical regular") {
			t.Fatalf("expected canonical regular error, got %v", err)
		}
		mode, _ := readStoreModeAndValues(t, outside)
		if mode != "wal" {
			t.Fatalf("outside store mode changed to %s", mode)
		}
	})

	t.Run("symlink-sidecar", func(t *testing.T) {
		root := makeTempRoot(t)
		other := makeTempRoot(t)
		filename := createWalStore(t, root, "state/openclaw.sqlite")
		outside := filepath.Join(other, "wal")
		if err := os.WriteFile(outside, []byte("outside-state"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_ = os.Remove(filename + "-wal")
		if err := os.Symlink(outside, filename+"-wal"); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		_, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
		if err == nil || !strings.Contains(err.Error(), "canonical regular sidecar") {
			t.Fatalf("expected canonical regular sidecar error, got %v", err)
		}
		raw, _ := os.ReadFile(outside)
		if string(raw) != "outside-state" {
			t.Fatalf("outside sidecar modified")
		}
	})

	t.Run("disappeared-before-open", func(t *testing.T) {
		root := makeTempRoot(t)
		filename := createWalStore(t, root, "state/openclaw.sqlite")
		_, err := Prepare(Options{
			StateDir: root,
			FilesystemType: func(string) (int64, error) {
				_ = os.Remove(filename)
				return v9fsSuperMagic, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "unable to open") {
			t.Fatalf("expected unable to open error, got %v", err)
		}
		if _, statErr := os.Stat(filename); !os.IsNotExist(statErr) {
			t.Fatalf("store was recreated after disappearing")
		}
	})
}

func TestPrepareEmptyRootAndRunWithIO(t *testing.T) {
	root := makeTempRoot(t)
	res, err := Prepare(Options{StateDir: root, FilesystemType: nineP})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(res.Converted) != 0 {
		t.Fatalf("expected 0 converted, got %v", res.Converted)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("expected empty root, got %v", entries)
	}

	var stderr bytes.Buffer
	code := RunWithIO(func(key string) string {
		if key == "OPENCLAW_STATE_DIR" {
			return root
		}
		return ""
	}, &stderr)
	if code != 0 {
		t.Fatalf("RunWithIO exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "[openclaw-journal] prepared 0 existing WAL store(s) for 9p storage") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}
