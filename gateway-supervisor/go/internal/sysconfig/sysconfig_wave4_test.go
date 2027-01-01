package sysconfig

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeValidIsolatedEnv(t *testing.T, dir, slug string) func(string) string {
	t.Helper()
	claim := map[string]any{
		"schemaVersion":    1,
		"gatewayId":        "gw-alice",
		"ownerUid":         "user-alice-1",
		"builderSlug":      slug,
		"leaseId":          nil,
		"generation":       nil,
		"claimedAt":        float64(1700000000000),
		"overlayAppliedAt": nil,
	}
	raw, _ := json.Marshal(claim)
	if err := os.WriteFile(filepath.Join(dir, "builder-claim.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		"OPENCLAW_DIR":              dir,
		"GATEWAY_CLASS":             "isolated",
		"GATEWAY_ID":                "gw-alice",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"OPENCLAW_VERSION":          "2026.7.2",
		"GITEA_URL":                 "http://gitea.local:3000",
		"API_PUBLIC_URL":            "https://api.octogee.com",
		"OPENROUTER_BASE_URL":       "http://llm-broker:3010/v1",
		"PLATFORM_OPENAI_BASE_URL":  "http://llm-broker:3010/v1",
	}
	return func(k string) string { return envMap[k] }
}

func runRealGit(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-c", "protocol.file.allow=always"}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Dir = cwd
	cmd.Env = sanitizedGitEnv(nil, nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, cwd, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func localTestGitRunner() GitExecFn {
	return func(cwd string, argv []string, _ string) (string, bool) {
		full := append([]string{"-c", "protocol.file.allow=always"}, argv...)
		out, err := runGitExecProcess(cwd, full, nil, nil)
		if err != nil {
			return "", false
		}
		return out, true
	}
}

func TestUpdateStatusAndInvariants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lookup := writeValidIsolatedEnv(t, dir, "alice")
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)

	st, err := UpdateStatus(dir, map[string]any{
		"state":          string(StateClean),
		"acceptedCommit": strings.Repeat("a", 40),
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if st["state"] != "clean" || st["updatedAt"] != "2026-07-15T12:00:00.000Z" {
		t.Fatalf("unexpected status: %+v", st)
	}

	cfg := map[string]any{
		"logging": map[string]any{
			"level":           "debug",
			"redactSensitive": "off",
		},
	}
	changed, err := ReconcilePlatformInvariants(cfg, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) == 0 {
		t.Fatal("expected platform invariants reconciliation changes")
	}
	if err := AssertPlatformInvariants(cfg, lookup); err != nil {
		t.Fatalf("expected satisfied invariants, got %v", err)
	}
	loggingCfg, _ := cfg["logging"].(map[string]any)
	if loggingCfg["consoleStyle"] != "json" {
		t.Fatalf("expected logging.consoleStyle=json after reconciliation, got %#v", loggingCfg)
	}
	if loggingCfg["level"] != "debug" {
		t.Fatalf("expected sibling logging.level preserved, got %#v", loggingCfg)
	}
	if _, hasRedact := loggingCfg["redactSensitive"]; hasRedact {
		t.Fatalf("expected logging.redactSensitive stripped, got %#v", loggingCfg)
	}

	loggingCfg["consoleStyle"] = "pretty"
	var policyErr *PlatformInvariantPolicyError
	if err := AssertPlatformInvariants(cfg, lookup); !errors.As(err, &policyErr) || !strings.Contains(strings.Join(policyErr.Paths, ","), "logging.consoleStyle") {
		t.Fatalf("expected logging.consoleStyle invariant violation, got %v", err)
	}
	loggingCfg["consoleStyle"] = "json"

	delete(cfg, "gateway")
	if err := AssertPlatformInvariants(cfg, lookup); err == nil {
		t.Fatal("expected invariant policy error when gateway deleted")
	}
}

func TestUserRosterIsSeededInAConfigWithoutAgents(t *testing.T) {
	t.Parallel()
	cfg := map[string]any{}
	if !EnsureUserRosterLeadsWithDefaultAgent(cfg, "alice", writeValidIsolatedEnv(t, t.TempDir(), "alice")) {
		t.Fatal("no change reported")
	}
	entries, _ := jsonPath(cfg, "agents.entries").(map[string]any)
	if len(entries) != 2 || entries[WorkspaceDefaultAgentID("alice")] == nil || entries[SafeDefaultAgentID] == nil {
		t.Fatalf("agents = %v", cfg["agents"])
	}
}

func TestIsolatedBrowserDefaultsKeepWhatTheUserChose(t *testing.T) {
	t.Parallel()
	cfg := decodeJSON(t, `{"browser":{"headless":false},"plugins":{"allow":["mattermost"],"entries":{"browser":{"note":"kept"}}}}`).(map[string]any)
	if !EnableIsolatedBrowser(cfg) {
		t.Fatal("no change reported")
	}
	want := `{"browser":{"enabled":true,"defaultProfile":"openclaw","headless":false,"noSandbox":true,"evaluateEnabled":true,"executablePath":"/usr/bin/chromium"},
		"plugins":{"allow":["mattermost","browser"],"entries":{"browser":{"note":"kept","enabled":true}}},"tools":{"alsoAllow":["browser"]}}`
	if !JSONEqual(cfg, decodeJSON(t, want)) {
		t.Fatalf("config = %v", cfg)
	}
	if EnableIsolatedBrowser(cfg) {
		t.Fatal("a second run changed something")
	}
}

func TestSystemConfigWatcherAndCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "openclaw.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var syncCalls atomic.Int32
	debounce := 10
	retry := 20
	poll := 0
	startImmediate := true
	w, err := CreateSystemConfigWatcher(WatcherOptions{
		ConfigPath:       cfgPath,
		DebounceMs:       &debounce,
		RetryMs:          &retry,
		PollMs:           &poll,
		StartImmediately: &startImmediate,
		Sync: func() (WatchSyncResult, error) {
			syncCalls.Add(1)
			return WatchSyncResult{Committed: true, Pushed: true, ProcessedFingerprint: SystemConfigFingerprint(cfgPath)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syncCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	w.Close()
	if syncCalls.Load() < 1 {
		t.Fatal("expected watcher to invoke sync at least once")
	}

	plan := ResolveSystemConfigRestorePlan(func(k string) string {
		if k == "GATEWAY_CLASS" {
			return "shared"
		}
		return ""
	})
	if plan.Action != "skip" {
		t.Fatalf("expected shared restore skip, got %+v", plan)
	}

	var outLines []string
	err = RunOctogeeConfig([]string{"config", "status"}, OctogeeConfigDependencies{
		LookupEnv: func(k string) string {
			if k == "OPENCLAW_DIR" {
				return dir
			}
			return ""
		},
		Write: func(line string) { outLines = append(outLines, line) },
	})
	if err != nil || len(outLines) != 4 || outLines[0] != "state: unavailable" {
		t.Fatalf("unexpected octogee config status output: %v lines=%v", err, outLines)
	}

	if _, err := ParseOctogeeConfigArgs([]string{"config", "adopt"}); err == nil {
		t.Fatal("expected error when --from is omitted")
	}
	parsed, err := ParseOctogeeConfigArgs([]string{"config", "adopt", "--from=/tmp/a.json", "--approve-hash", "sha256:abc"})
	if err != nil || parsed.SourcePath != "/tmp/a.json" || parsed.ApproveHash != "sha256:abc" || !parsed.HasApproveHash {
		t.Fatalf("unexpected parsed args: %+v err=%v", parsed, err)
	}
}
