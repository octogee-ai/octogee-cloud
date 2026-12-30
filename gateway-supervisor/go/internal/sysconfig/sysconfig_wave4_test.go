package sysconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type stubRoundTripper struct {
	fn func(*http.Request) (*http.Response, error)
}

func (s stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return s.fn(r)
}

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

func initSystemConfigBareAndLocal(t *testing.T, rootDir, openclawDir, slug string, lookup func(string) string) (string, string) {
	t.Helper()
	bareDir := filepath.Join(rootDir, "remote.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, bareDir, "init", "--bare", "--initial-branch=main")

	workDir := filepath.Join(rootDir, "seed")
	runRealGit(t, rootDir, "clone", bareDir, workDir)
	runRealGit(t, workDir, "config", "user.email", slug+"@octogee.com")
	runRealGit(t, workDir, "config", "user.name", "Octo ("+slug+")")

	cfg := map[string]any{
		"channels": map[string]any{
			"mattermost": map[string]any{
				"enabled": true,
				"accounts": map[string]any{
					slug + "-coach": map[string]any{
						"botToken": map[string]any{
							"source":   "file",
							"provider": "octogee-mattermost",
							"id":       "/" + slug + "-coach",
						},
					},
				},
			},
		},
	}
	EnsureUserRosterLeadsWithDefaultAgent(cfg, slug, lookup)
	EnableIsolatedBrowser(cfg)
	if _, err := ReconcilePlatformInvariants(cfg, lookup); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := marshalCleanIndentedJSON(cfg)
	metaBytes, _ := marshalCleanIndentedJSON(map[string]any{
		"schemaVersion": CurrentSystemConfigSchemaVersion,
		"lastMigration": "initial",
	})
	if err := os.WriteFile(filepath.Join(workDir, OpenClawConfigFilename), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, SystemConfigMetadataFilename), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, SystemConfigGitignoreFilename), []byte(SystemConfigGitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, workDir, "add", OpenClawConfigFilename, SystemConfigMetadataFilename, SystemConfigGitignoreFilename)
	runRealGit(t, workDir, "commit", "-m", "initial")
	head := runRealGit(t, workDir, "rev-parse", "HEAD")
	runRealGit(t, workDir, "push", "-u", "origin", "main")

	repoDir := SystemConfigDir(openclawDir)
	runRealGit(t, openclawDir, "clone", bareDir, "system_config")
	runRealGit(t, repoDir, "config", "user.email", slug+"@octogee.com")
	runRealGit(t, repoDir, "config", "user.name", "Octo ("+slug+")")
	return repoDir, head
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

func TestReconcileTrackedAndSyncAuditCheckpoint(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lookup := writeValidIsolatedEnv(t, openclawDir, "alice")
	repoDir, head := initSystemConfigBareAndLocal(t, root, openclawDir, "alice", lookup)

	audit, err := AuditSystemConfigForSlug("alice", AuditOptions{
		OpenClawDir: openclawDir,
		LookupEnv:   lookup,
		GitExec:     localTestGitRunner(),
	})
	if err != nil || audit.State != StateClean || audit.NeedsSync || audit.Head != head {
		t.Fatalf("unexpected clean audit: %+v err=%v", audit, err)
	}

	configPath := SystemConfigPath(openclawDir)
	raw, _ := os.ReadFile(configPath)
	var cfg map[string]any
	_ = json.Unmarshal(raw, &cfg)
	cfg["logging"] = map[string]any{"consoleStyle": "json", "level": "debug"}
	nextBytes, _ := marshalCleanIndentedJSON(cfg)
	if err := os.WriteFile(configPath, nextBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cpRes, err := CheckpointDurableSystemConfigForSlug("alice", SyncOptions{
		OpenClawDir:       openclawDir,
		LookupEnv:         lookup,
		GitExec:           localTestGitRunner(),
		SetRepoSshCommand: func(string, string) error { return nil },
		Now:               func() time.Time { return time.Date(2026, 7, 15, 13, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("checkpoint failed: %v", err)
	}
	if !cpRes.Committed || !cpRes.Pushed || cpRes.AcceptedCommit == "" || cpRes.AcceptedCommit == head {
		t.Fatalf("unexpected checkpoint result: %+v", cpRes)
	}

	var invalidCfg map[string]any
	_ = json.Unmarshal(nextBytes, &invalidCfg)
	invalidCfg["gateway"] = map[string]any{"bind": "0.0.0.0"}
	badBytes, _ := marshalCleanIndentedJSON(invalidCfg)
	if err := os.WriteFile(configPath, badBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	rejRes, err := SyncSystemConfigForSlug("alice", SyncOptions{
		OpenClawDir:       openclawDir,
		LookupEnv:         lookup,
		GitExec:           localTestGitRunner(),
		SetRepoSshCommand: func(string, string) error { return nil },
		DurablePolicy:     true,
		Now:               func() time.Time { return time.Date(2026, 7, 15, 14, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rejRes.Rejected || rejRes.ErrorCode != "platform-invariant-violation" {
		t.Fatalf("expected invariant rejection, got %+v", rejRes)
	}
	restoredBytes, _ := os.ReadFile(configPath)
	if !bytes.Equal(restoredBytes, nextBytes) {
		t.Fatal("expected rejected edit to restore accepted config")
	}

	_ = os.Remove(configPath)
	delRes, err := SyncSystemConfigForSlug("alice", SyncOptions{
		OpenClawDir:       openclawDir,
		LookupEnv:         lookup,
		GitExec:           localTestGitRunner(),
		SetRepoSshCommand: func(string, string) error { return nil },
		DurablePolicy:     true,
	})
	if err != nil || !delRes.Rejected || delRes.ErrorCode != "openclaw-json-missing" {
		t.Fatalf("expected deletion rejection, got %+v err=%v", delRes, err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, OpenClawConfigFilename)); err != nil {
		t.Fatalf("expected deleted openclaw.json restored: %v", err)
	}
}

func TestAdoptionPreviewApplyAndRollback(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lookup := writeValidIsolatedEnv(t, openclawDir, "alice")
	_, head := initSystemConfigBareAndLocal(t, root, openclawDir, "alice", lookup)

	_, err := UpdateStatus(openclawDir, map[string]any{
		"state":          string(StateClean),
		"acceptedCommit": head,
	}, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	sourcePath := filepath.Join(root, "candidate.json")
	sourceCfg := map[string]any{
		"logging": map[string]any{"level": "warn"},
		"channels": map[string]any{
			"mattermost": map[string]any{
				"enabled": true,
				"accounts": map[string]any{
					"alice-coach": map[string]any{
						"botToken": "mm-secret-token-123",
					},
				},
			},
		},
	}
	srcBytes, _ := marshalCleanIndentedJSON(sourceCfg)
	if err := os.WriteFile(sourcePath, srcBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := AdoptSystemConfig(AdoptionOptions{
		Slug:        "alice",
		SourcePath:  sourcePath,
		OpenClawDir: openclawDir,
		LookupEnv:   lookup,
		GitExec:     localTestGitRunner(),
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if preview.Applied || !strings.HasPrefix(preview.ApprovalHash, "sha256:") || len(preview.ChangedPaths) == 0 {
		t.Fatalf("unexpected preview: %+v", preview)
	}

	_, err = AdoptSystemConfig(AdoptionOptions{
		Slug:           "alice",
		SourcePath:     sourcePath,
		OpenClawDir:    openclawDir,
		LookupEnv:      lookup,
		ApproveHash:    "sha256:bad",
		HasApproveHash: true,
		GitExec:        localTestGitRunner(),
	})
	var approvalErr *AdoptionApprovalError
	if !errors.As(err, &approvalErr) {
		t.Fatalf("expected AdoptionApprovalError, got %v", err)
	}

	_, err = AdoptSystemConfig(AdoptionOptions{
		Slug:           "alice",
		SourcePath:     sourcePath,
		OpenClawDir:    openclawDir,
		LookupEnv:      lookup,
		ApproveHash:    preview.ApprovalHash,
		HasApproveHash: true,
		GitExec:        localTestGitRunner(),
		Checkpoint: func(string, SyncOptions) (SyncResult, error) {
			return SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{ErrorCode: "validation-failed", Rejected: true}}
		},
	})
	var cpErr *AdoptionCheckpointError
	if !errors.As(err, &cpErr) || cpErr.LocalState != "restored" {
		t.Fatalf("expected restored checkpoint rollback error, got %v", err)
	}
	secretsAfterRollback, _ := mmsecrets.ReadSecrets(openclawDir)
	if len(secretsAfterRollback) != 0 {
		t.Fatalf("expected secrets rolled back, got %+v", secretsAfterRollback)
	}

	applied, err := AdoptSystemConfig(AdoptionOptions{
		Slug:           "alice",
		SourcePath:     sourcePath,
		OpenClawDir:    openclawDir,
		LookupEnv:      lookup,
		ApproveHash:    preview.ApprovalHash,
		HasApproveHash: true,
		GitExec:        localTestGitRunner(),
		Checkpoint: func(slug string, opts SyncOptions) (SyncResult, error) {
			return SyncResult{Committed: true, Pushed: true, AcceptedCommit: strings.Repeat("b", 40)}, nil
		},
	})
	if err != nil || !applied.Applied || applied.AcceptedCommit != strings.Repeat("b", 40) {
		t.Fatalf("unexpected apply result: %+v err=%v", applied, err)
	}
	secretsAfterApply, _ := mmsecrets.ReadSecrets(openclawDir)
	if secretsAfterApply["alice-coach"] != "mm-secret-token-123" {
		t.Fatalf("expected secret stored after adoption, got %+v", secretsAfterApply)
	}
}

func TestSystemConfigWatcherAndCommands(t *testing.T) {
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
	_, _ = sysconfiglease.IsSystemConfigWatchDisabled(dir, "alice")
	_ = giteabroker.SystemConfigRepoName()
}

func TestRecoveryAndConvergenceAndLegacyReconcile(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lookup := writeValidIsolatedEnv(t, openclawDir, "alice")
	repoDir, firstCommit := initSystemConfigBareAndLocal(t, root, openclawDir, "alice", lookup)

	configPath := SystemConfigPath(openclawDir)
	rawCfg, _ := os.ReadFile(configPath)
	var cfg map[string]any
	_ = json.Unmarshal(rawCfg, &cfg)
	cfg["tools"] = map[string]any{
		"deny":     []any{"exec", "process"},
		"elevated": map[string]any{"enabled": false},
		"fs":       map[string]any{"workspaceOnly": true},
	}
	cfg["agents"] = map[string]any{
		"entries": map[string]any{
			"octogee-ops-gw-alice": map[string]any{"workspace": "/home/node/.openclaw/workspace/ops", "identity": map[string]any{"name": "Mac"}},
			"octogee-alice-coach":  map[string]any{"workspace": filepath.Join(openclawDir, "customers", "alice")},
		},
	}
	cfgBytes, _ := marshalCleanIndentedJSON(cfg)
	if err := os.WriteFile(configPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	oldMeta, _ := marshalCleanIndentedJSON(map[string]any{"schemaVersion": 0})
	if err := os.WriteFile(filepath.Join(repoDir, SystemConfigMetadataFilename), oldMeta, 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup)
	if err != nil || !changed {
		t.Fatalf("expected legacy reconcile to succeed cleanly, changed=%v err=%v", changed, err)
	}
	reconciledBytes, _ := os.ReadFile(configPath)
	var reconciled map[string]any
	_ = json.Unmarshal(reconciledBytes, &reconciled)
	entries := reconciled["agents"].(map[string]any)["entries"].(map[string]any)
	if _, hasMac := entries["octogee-ops-gw-alice"]; hasMac {
		t.Fatal("expected legacy mac agent removed")
	}

	if err := os.WriteFile(configPath, []byte("{broken json"), 0o600); err != nil {
		t.Fatal(err)
	}
	acceptFalse := false
	rec := RecoverSystemConfigHead(RecoveryOptions{
		Slug:          "alice",
		OpenClawDir:   openclawDir,
		RepoDir:       repoDir,
		ConfigPath:    configPath,
		LookupEnv:     lookup,
		GitExec:       localTestGitRunner(),
		AcceptCurrent: &acceptFalse,
	})
	if rec.Outcome != RecoveryAccepted || rec.AcceptedCommit != firstCommit {
		t.Fatalf("expected committed head recovery, got %+v", rec)
	}

	conv := ConvergeSystemConfigToRemoteCommit(RemoteConvergenceOptions{
		Slug:           "alice",
		OpenClawDir:    openclawDir,
		RepoDir:        repoDir,
		ConfigPath:     configPath,
		ExpectedCommit: firstCommit,
		LookupEnv:      lookup,
		GitExec:        localTestGitRunner(),
	})
	if conv.Outcome != ConvergenceAdopted || conv.AdoptedCommit != firstCommit {
		t.Fatalf("expected convergence adopted, got %+v", conv)
	}
}
