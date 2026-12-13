package agentruntimedirs

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEnsureConfiguredAgentRuntimeDirs(t *testing.T) {
	t.Run("creates runtime dirs for safe configured agents including custom agents", func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "openclaw.json")
		agentsDir := filepath.Join(root, "agents")
		cfg := `{
			"agents": {
				"list": [{"id": "octogee-fixture-test-coach"}, {"id": "discord-helper"}],
				"entries": {
					"octogee-fixture-test-coach": {},
					"discord-helper": {},
					"deploy-bot": {}
				}
			}
		}`
		if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		ids, err := EnsureConfiguredAgentRuntimeDirs(Options{ConfigPath: configPath, AgentsDir: agentsDir})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"deploy-bot", "discord-helper", "octogee-fixture-test-coach"}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("ids=%v want=%v", ids, want)
		}
		for _, id := range want {
			info, err := os.Stat(filepath.Join(agentsDir, id, "agent"))
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("dir %s: err=%v mode=%v", id, err, info)
			}
		}
	})

	t.Run("rejects noncanonical portable agent IDs without creating any dir", func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "openclaw.json")
		agentsDir := filepath.Join(root, "agents")
		cfg := `{
			"agents": {
				"entries": {
					"octogee-fixture-test-coach": {},
					"../../outside": {},
					"has.dot": {},
					"_not-an-id": {}
				},
				"list": [{"id": "legacy-agent"}]
			}
		}`
		if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := EnsureConfiguredAgentRuntimeDirs(Options{ConfigPath: configPath, AgentsDir: agentsDir})
		if err == nil || !strings.Contains(err.Error(), "portable canonical id") {
			t.Fatalf("expected portable canonical id error, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(agentsDir, "octogee-fixture-test-coach", "agent")); !os.IsNotExist(err) {
			t.Fatal("must not create dir on invalid roster")
		}
	})

	t.Run("creates custom in-root agentDir", func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "openclaw.json")
		agentsDir := filepath.Join(root, "agents")
		customAgentDir := filepath.Join(root, "agents", "discord-helper", "runtime")
		cfg := `{
			"agents": {
				"list": [{
					"id": "discord-helper",
					"agentDir": "` + customAgentDir + `",
					"workspace": "` + filepath.Join(root, "workspaces", "discord-helper") + `"
				}]
			},
			"session": {"store": "` + filepath.Join(root, "agents", "{agentId}", "sessions", "sessions.json") + `"}
		}`
		if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		ids, err := EnsureConfiguredAgentRuntimeDirs(Options{ConfigPath: configPath, AgentsDir: agentsDir, StateDir: root})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(ids, []string{"discord-helper"}) {
			t.Fatalf("ids=%v", ids)
		}
		info, err := os.Stat(customAgentDir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("customAgentDir err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(agentsDir, "discord-helper", "agent")); !os.IsNotExist(err) {
			t.Fatal("should not create default agent dir when custom agentDir specified")
		}
	})

	t.Run("fails loudly on malformed JSON and logs count on success", func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "openclaw.json")
		if err := os.WriteFile(configPath, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		code := RunWithIO(func(k string) string {
			if k == "OPENCLAW_DIR" {
				return root
			}
			return ""
		}, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "invalid JSON") {
			t.Fatalf("code=%d stderr=%q", code, stderr.String())
		}

		stderr.Reset()
		if err := os.WriteFile(configPath, []byte(`{"agents":{"entries":{"main":{}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		code = RunWithIO(func(k string) string {
			if k == "OPENCLAW_DIR" {
				return root
			}
			return ""
		}, &stderr)
		if code != 0 || stderr.String() != "[agent-runtime] ensured 1 configured agent runtime dir(s)\n" {
			t.Fatalf("code=%d stderr=%q", code, stderr.String())
		}
	})
}
