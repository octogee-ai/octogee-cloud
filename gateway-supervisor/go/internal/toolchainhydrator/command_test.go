package toolchainhydrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveToolchainCommandStates(t *testing.T) {
	root := t.TempDir()

	res := ResolveToolchainCommand(root, "git", "")
	if res.Kind != "unavailable" || res.ExitCode != 69 || !strings.Contains(res.Message, "unsupported-command") {
		t.Fatalf("unsupported: %+v", res)
	}

	res = ResolveToolchainCommand(root, "claude", "")
	if res.Kind != "unavailable" || res.ExitCode != 69 || !strings.Contains(res.Message, "toolchain-not-configured") {
		t.Fatalf("unconfigured: %+v", res)
	}

	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := WriteToolchainStatus(context.Background(), root, StatusArtifact{
		SchemaVersion: 1, Status: "downloading", UpdatedAt: now,
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	res = ResolveToolchainCommand(root, "codex", "")
	if res.Kind != "loading" || res.ExitCode != 75 || !strings.Contains(res.Message, "is loading") {
		t.Fatalf("loading: %+v", res)
	}

	if err := writeAtomicJSON(root, detailFile, ToolchainDetail{
		SchemaVersion: 1, Status: "failed", ReasonCode: "npm-install-failed",
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteToolchainStatus(context.Background(), root, StatusArtifact{
		SchemaVersion: 1, Status: "failed", UpdatedAt: now,
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	res = ResolveToolchainCommand(root, "codex", "")
	if res.Kind != "unavailable" || res.ExitCode != 69 || !strings.Contains(res.Message, "npm-install-failed") {
		t.Fatalf("failed: %+v", res)
	}
}

func TestRunIsolatedToolchainCommandReadyAndExec(t *testing.T) {
	root := t.TempDir()
	objDir := filepath.Join(root, "objects", "sha256-abc")
	binDir := filepath.Join(objDir, "node_modules", ".bin")
	chromeDir := filepath.Join(objDir, "node_modules", "@sparticuz", "chromium", "build")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(chromeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexBin := filepath.Join(binDir, "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\nprintf 'ok:%s' \"$1\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo \"2.1.123 (fixture)\"; else echo invoked; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chromeDir, "index.js"), []byte("export default {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lockBytes, _ := json.Marshal(InstalledToolchainLock{
		SchemaVersion: 1,
		LockSha256:    "lock-1",
		GroupsSha256:  "grp-1",
		BundleSha256:  "bnd-1",
		Commands:      commandPaths,
	})
	if err := os.WriteFile(filepath.Join(objDir, installedLockFile), lockBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("objects", "sha256-abc"), filepath.Join(root, "active")); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(root, detailFile, ToolchainDetail{
		SchemaVersion: 1, Status: "ready", LockSha256: "lock-1", GroupsSha256: "grp-1", BundleSha256: "bnd-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteToolchainStatus(context.Background(), root, StatusArtifact{
		SchemaVersion: 1, Status: "ready", UpdatedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := RunIsolatedToolchainCommand(context.Background(), []string{"codex", "hello"}, CommandOptions{
		LookupEnv: func(k string) string {
			if k == "OCTOGEE_BUILDER_TOOLCHAIN_ROOT" {
				return root
			}
			return ""
		},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if code != 0 || stdout.String() != "ok:hello" {
		t.Fatalf("codex exec failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	t.Setenv("OCTOGEE_BUILDER_TOOLCHAIN_ROOT", root)
	t.Setenv("OCTOGEE_CLAUDE_FIRST_RUN_STAMPER", "")
	stdout.Reset()
	code = RunIsolatedToolchainCommand(t.Context(), []string{"claude", "hello"}, CommandOptions{Stdout: &stdout, Stderr: &stderr})
	cfg, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if code != 0 || stdout.String() != "invoked\n" || err != nil || !strings.Contains(string(cfg), `"lastOnboardingVersion": "2.1.123"`) {
		t.Fatalf("resolved Claude command did not stamp its own version: code=%d, err=%v", code, err)
	}

	stderr.Reset()
	code = RunIsolatedToolchainCommand(context.Background(), []string{"chromium"}, CommandOptions{
		LookupEnv: func(k string) string {
			if k == "OCTOGEE_BUILDER_TOOLCHAIN_ROOT" {
				return root
			}
			return ""
		},
		ResolveChromium: func(context.Context, string) (string, error) {
			return "", errors.New("missing browser")
		},
		Stderr: &stderr,
	})
	if code != 69 || !strings.Contains(stderr.String(), "browser-start-failed") {
		t.Fatalf("chromium fail: code=%d stderr=%q", code, stderr.String())
	}
}
