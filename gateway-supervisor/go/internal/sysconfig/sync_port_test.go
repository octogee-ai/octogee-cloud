package sysconfig

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type acceptedCheckout struct {
	gitea       *fakeGitea
	openclawDir string
	repoDir     string
	configPath  string
	lookup      func(string) string
	accepted    string
}

func newAcceptedCheckout(t *testing.T) *acceptedCheckout {
	t.Helper()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	lookup := gitea.env(openclawDir, map[string]string{"GATEWAY_ID": "shared-a", "OPENCLAW_VERSION": "2026.7.2"})
	config := map[string]any{"agents": map[string]any{"list": []any{}}}
	if _, err := ReconcilePlatformInvariants(config, lookup); err != nil {
		t.Fatal(err)
	}
	accepted := gitea.publish("acme", trackedFiles(config, CurrentSystemConfigSchemaVersion), "accepted")
	repoDir := gitea.checkout(openclawDir, "acme")
	return &acceptedCheckout{gitea: gitea, openclawDir: openclawDir, repoDir: repoDir, configPath: SystemConfigPath(openclawDir), lookup: lookup, accepted: accepted}
}

func (c *acceptedCheckout) edit(t *testing.T, key string, value any) {
	t.Helper()
	config := readJSONFile(t, c.configPath)
	config[key] = value
	writeJSONFile(t, c.configPath, config)
}

func (c *acceptedCheckout) opts() SyncOptions {
	return SyncOptions{OpenClawDir: c.openclawDir, LookupEnv: c.lookup, Now: func() time.Time { return time.Date(2026, 7, 14, 17, 0, 0, 0, time.UTC) }}
}

func (c *acceptedCheckout) runner() GitExecFn {
	broker := giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: c.lookup})
	return systemConfigGitRunner("acme", broker, c.lookup, nil, nil)
}

func (c *acceptedCheckout) head(t *testing.T) string {
	return runRealGit(t, c.repoDir, "rev-parse", "HEAD")
}

func TestSystemConfigSyncPublishesOnlyAChangedTrackedConfig(t *testing.T) {
	t.Parallel()
	c := newAcceptedCheckout(t)
	if err := os.WriteFile(filepath.Join(c.repoDir, "notes.txt"), []byte("untracked"), 0o600); err != nil {
		t.Fatal(err)
	}
	clean, err := PushDirtySystemConfigForSlug("acme", c.opts())
	if err != nil || clean.Committed || clean.Pushed || clean.Skipped != "" {
		t.Fatalf("clean=%+v err=%v", clean, err)
	}
	if c.gitea.pushRequests() != 0 || c.head(t) != c.accepted {
		t.Fatalf("clean checkout published: %v", c.gitea.gitLog())
	}

	c.edit(t, "logging", map[string]any{"consoleStyle": "json", "level": "debug"})
	dirty, err := PushDirtySystemConfigForSlug("acme", c.opts())
	if err != nil || !dirty.Committed || !dirty.Pushed || dirty.AcceptedCommit != c.head(t) {
		t.Fatalf("dirty=%+v err=%v", dirty, err)
	}
	if c.gitea.remoteHead("acme") != dirty.AcceptedCommit {
		t.Fatal("accepted commit not on the remote")
	}
	if msg := runRealGit(t, c.repoDir, "log", "-1", "--format=%B"); !strings.Contains(msg, "Octogee-Config-Source: auto-watch") || !strings.Contains(msg, "Octogee-Gateway: shared-a") {
		t.Fatalf("commit=%q", msg)
	}
	if files := runRealGit(t, c.repoDir, "show", "--name-only", "--format=", "HEAD"); files != OpenClawConfigFilename {
		t.Fatalf("committed %q", files)
	}

	c.edit(t, "logging", map[string]any{"consoleStyle": "json", "level": "warn"})
	if err := os.WriteFile(filepath.Join(c.repoDir, ".git", "index"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	failed, err := PushDirtySystemConfigForSlug("acme", c.opts())
	if err != nil || failed.Skipped != "status-failed" || failed.Committed || failed.Pushed {
		t.Fatalf("status failure=%+v err=%v", failed, err)
	}
	if c.gitea.remoteHead("acme") != dirty.AcceptedCommit {
		t.Fatal("status failure published")
	}
}

func TestSystemConfigSyncKeepsAnUnpushedCommitPendingUntilItIsPublished(t *testing.T) {
	t.Parallel()
	c := newAcceptedCheckout(t)
	c.edit(t, "logging", map[string]any{"consoleStyle": "json", "level": "debug"})
	c.gitea.mu.Lock()
	c.gitea.refusePushes = 100
	c.gitea.mu.Unlock()
	first, err := SyncSystemConfigForSlug("acme", c.opts())
	c.gitea.mu.Lock()
	c.gitea.refusePushes = 0
	c.gitea.mu.Unlock()
	if err != nil || !first.Committed || first.Pushed || !first.Pending {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	local := c.head(t)
	if local == c.accepted || c.gitea.remoteHead("acme") != c.accepted {
		t.Fatal("unpushed commit reached the remote or was not kept")
	}
	if status := runRealGit(t, c.repoDir, "status", "--porcelain", "--", OpenClawConfigFilename); status != "" {
		t.Fatalf("worktree not clean: %q", status)
	}
	retry, err := SyncSystemConfigForSlug("acme", c.opts())
	if err != nil || retry.Committed || !retry.Pushed || retry.Pending || retry.AcceptedCommit != local {
		t.Fatalf("retry=%+v err=%v", retry, err)
	}
	if c.gitea.remoteHead("acme") != local {
		t.Fatal("pending commit not published")
	}
}

func TestSystemConfigSyncReportsWhatItStagedAndBacksOffAStagingFailure(t *testing.T) {
	t.Parallel()
	t.Run("edit racing the commit", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		c.edit(t, "version", 1)
		staged := SystemConfigFingerprint(c.configPath)
		opts := c.opts()
		run := c.runner()
		opts.GitExec = func(cwd string, argv []string, key string) (string, bool) {
			if argv[0] == "commit" {
				c.edit(t, "version", 2)
			}
			return run(cwd, argv, key)
		}
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || !result.Pushed || result.ProcessedFingerprint != staged {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if SystemConfigFingerprint(c.configPath) == result.ProcessedFingerprint {
			t.Fatal("racing edit reported as processed")
		}
	})
	t.Run("transient staging failure", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		c.edit(t, "version", 1)
		opts := c.opts()
		run := c.runner()
		opts.GitExec = func(cwd string, argv []string, key string) (string, bool) {
			if argv[0] == "add" {
				return "", false
			}
			return run(cwd, argv, key)
		}
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || result.Skipped != "stage-failed" || !result.Pending || result.ProcessedFingerprint != SystemConfigFingerprint(c.configPath) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.head(t) != c.accepted || c.gitea.pushRequests() != 0 {
			t.Fatal("staging failure committed or pushed")
		}
	})
}

func TestSystemConfigSyncHonorsTheGatewayWriterLock(t *testing.T) {
	t.Parallel()
	c := newAcceptedCheckout(t)
	c.edit(t, "version", 1)
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: c.openclawDir})
	if err != nil || lease == nil {
		t.Fatalf("lease=%v err=%v", lease, err)
	}
	locked, err := SyncSystemConfigForSlug("acme", c.opts())
	if err != nil || locked.Skipped != "sync-locked" || !locked.Pending || locked.ProcessedFingerprint != SystemConfigFingerprint(c.configPath) {
		t.Fatalf("locked=%+v err=%v", locked, err)
	}
	if len(c.gitea.gitLog()) != 0 || c.head(t) != c.accepted {
		t.Fatal("a second writer touched git while the lock was held")
	}
	opts := c.opts()
	opts.LockHeld = true
	held, err := SyncSystemConfigForSlug("acme", opts)
	if err != nil || !held.Pushed || held.AcceptedCommit != c.gitea.remoteHead("acme") {
		t.Fatalf("held=%+v err=%v", held, err)
	}
	if _, err := os.Stat(sysconfiglease.SystemConfigSyncLockPath(c.openclawDir, "")); err != nil {
		t.Fatalf("holder's lock released by the sync: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestSystemConfigCheckpointAdoptsOnlyThePinnedRemoteCommitUnderTheLock(t *testing.T) {
	t.Parallel()
	t.Run("adopted and attributed", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		c.edit(t, "version", 1)
		lockPath := sysconfiglease.SystemConfigSyncLockPath(c.openclawDir, "")
		opts := c.opts()
		opts.Source = CommitSourceMigrationCheckpoint
		opts.ExpectedRemoteCommit = c.accepted
		opts.ConvergeRemoteCommit = func(o RemoteConvergenceOptions) RemoteConvergenceResult {
			if _, err := os.Stat(lockPath); err != nil {
				t.Errorf("converged without the writer lock: %v", err)
			}
			return ConvergeSystemConfigToRemoteCommit(o)
		}
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || !result.Pushed || result.AcceptedCommit != c.gitea.remoteHead("acme") || result.AcceptedCommit == c.accepted {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		msg := runRealGit(t, c.repoDir, "log", "-1", "--format=%B")
		if !strings.Contains(msg, "Octogee-Config-Source: migration-checkpoint") || !strings.Contains(msg, "Octogee-Migration-Source: "+c.accepted) {
			t.Fatalf("commit=%q", msg)
		}
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lock left behind: %v", err)
		}
	})
	t.Run("remote moved past the pin", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		c.edit(t, "version", 1)
		moved := c.gitea.publish("acme", map[string]string{"notes.txt": "elsewhere\n"}, "other writer")
		opts := c.opts()
		opts.ExpectedRemoteCommit = c.accepted
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || result.Committed || result.Pushed || !result.Pending || result.ErrorCode != "remote-commit-mismatch" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.gitea.remoteHead("acme") != moved || c.gitea.pushRequests() != 0 {
			t.Fatal("checkpoint pushed past an unpinned remote")
		}
		if _, err := CheckpointDurableSystemConfigForSlug("acme", opts); err == nil {
			t.Fatal("durable checkpoint accepted a remote that moved past its pin")
		}
	})
}

func TestSystemConfigSyncRejectsAnInvalidEditAndRestoresTheAcceptedBytes(t *testing.T) {
	t.Parallel()
	t.Run("restored from the committed bytes without follow-up churn", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		acceptedBytes, _ := os.ReadFile(c.configPath)
		if err := os.WriteFile(c.configPath, []byte("{ invalid"), 0o644); err != nil {
			t.Fatal(err)
		}
		opts := c.opts()
		opts.ValidateConfig = func(string) error { return errors.New("config invalid") }
		rejected, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || !rejected.Rejected || rejected.ErrorCode != "validation-failed" || rejected.Committed || rejected.Pushed {
			t.Fatalf("rejected=%+v err=%v", rejected, err)
		}
		if got, _ := os.ReadFile(c.configPath); string(got) != string(acceptedBytes) {
			t.Fatalf("config=%q", got)
		}
		kept := filepath.Join(c.openclawDir, "rejected_config", "openclaw.2026-07-14T17-00-00-000Z.json")
		info, err := os.Stat(kept)
		if got, _ := os.ReadFile(kept); err != nil || string(got) != "{ invalid" || info.Mode().Perm() != 0o600 {
			t.Fatalf("rejected copy=%q err=%v", got, err)
		}
		audit, err := AuditSystemConfigForSlug("acme", AuditOptions{OpenClawDir: c.openclawDir, LookupEnv: c.lookup})
		if err != nil || audit.State != StateClean || audit.NeedsSync || audit.WorktreeDirty || audit.Head != c.accepted {
			t.Fatalf("audit=%+v err=%v", audit, err)
		}
		followUp, err := SyncSystemConfigForSlug("acme", c.opts())
		if err != nil || followUp.Committed || c.head(t) != c.accepted || c.gitea.remoteHead("acme") != c.accepted {
			t.Fatalf("followUp=%+v err=%v", followUp, err)
		}
	})
	t.Run("a newer edit during validation survives", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		if err := os.WriteFile(c.configPath, []byte("{\"candidate\":\"invalid\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		candidate := SystemConfigFingerprint(c.configPath)
		newer := "{\"candidate\":\"newer-valid\"}\n"
		opts := c.opts()
		opts.ValidateConfig = func(string) error {
			if err := os.WriteFile(c.configPath, []byte(newer), 0o600); err != nil {
				t.Error(err)
			}
			return errors.New("candidate invalid")
		}
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || !result.Rejected || !result.Pending || result.ErrorCode != "validation-failed" || result.ProcessedFingerprint != candidate {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got, _ := os.ReadFile(c.configPath); string(got) != newer {
			t.Fatalf("newer edit replaced: %q", got)
		}
		kept := filepath.Join(c.openclawDir, "rejected_config", "openclaw.2026-07-14T17-00-00-000Z.json")
		if got, _ := os.ReadFile(kept); string(got) != "{\"candidate\":\"invalid\"}\n" {
			t.Fatalf("rejected copy=%q", got)
		}
	})
}

func TestSystemConfigSyncIgnoresALeftoverFreezeMarkerAndReclaimsAStaleLock(t *testing.T) {
	t.Parallel()
	c := newAcceptedCheckout(t)
	writeJSONFile(t, filepath.Join(c.openclawDir, "system_config.freeze.json"), map[string]any{"migrationId": "migration-1", "slug": "acme", "directoryMode": 0o700, "configMode": 0o600})
	lockPath := sysconfiglease.SystemConfigSyncLockPath(c.openclawDir, "")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lockPath, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	c.edit(t, "version", 1)
	result, err := SyncSystemConfigForSlug("acme", c.opts())
	if err != nil || !result.Pushed || result.Pending || c.gitea.remoteHead("acme") != c.head(t) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lock kept: %v", err)
	}
}

func gitRequestsSince(gitea *fakeGitea, from int, kind string) []string {
	var out []string
	for _, entry := range gitea.gitLog()[from:] {
		if strings.HasPrefix(entry, kind+" ") {
			out = append(out, strings.TrimPrefix(entry, kind+" "))
		}
	}
	return out
}

func TestSystemConfigSyncRefreshesARevokedTokenButNeverRetriesAReadOnlyPush(t *testing.T) {
	t.Parallel()
	c := newAcceptedCheckout(t)
	broker := giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: c.lookup})
	opts := c.opts()
	opts.Broker = broker

	c.edit(t, "version", 1)
	if first, err := SyncSystemConfigForSlug("acme", opts); err != nil || !first.Pushed {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	stale := broker.CachedHTTPToken("acme").AuthorizationHeader
	c.gitea.revokeAll()
	c.edit(t, "version", 2)
	mark := len(c.gitea.gitLog())
	refreshed, err := SyncSystemConfigForSlug("acme", opts)
	if err != nil || !refreshed.Pushed || c.gitea.remoteHead("acme") != c.head(t) {
		t.Fatalf("refreshed=%+v err=%v", refreshed, err)
	}
	pushes := gitRequestsSince(c.gitea, mark, "push")
	if len(pushes) < 2 || pushes[0] != stale || pushes[len(pushes)-1] == stale {
		t.Fatalf("revoked write token not refreshed: %v", pushes)
	}

	c.gitea.setScopes("read:repository")
	c.gitea.revokeAll()
	expected := c.head(t)
	opts.ExpectedRemoteCommit = expected
	c.edit(t, "version", 3)
	run := systemConfigGitRunner("acme", broker, c.lookup, nil, nil)
	pushInvocations := 0
	opts.GitExec = func(cwd string, argv []string, key string) (string, bool) {
		if argv[0] == "push" {
			pushInvocations++
		}
		return run(cwd, argv, key)
	}
	mark = len(c.gitea.gitLog())
	readOnly, err := SyncSystemConfigForSlug("acme", opts)
	if err != nil || readOnly.Pushed || !readOnly.Pending {
		t.Fatalf("readOnly=%+v err=%v", readOnly, err)
	}
	fetches := gitRequestsSince(c.gitea, mark, "fetch")
	if len(fetches) < 2 || fetches[0] == fetches[len(fetches)-1] {
		t.Fatalf("revoked token not refreshed for fetch: %v", fetches)
	}
	if pushes := gitRequestsSince(c.gitea, mark, "push"); pushInvocations == 0 || len(pushes) != pushInvocations {
		t.Fatalf("read-only push retried with a refreshed token: %d invocations, requests %v", pushInvocations, pushes)
	}
	if c.gitea.remoteHead("acme") != expected {
		t.Fatal("read-only token published")
	}
}

func TestSystemConfigMalformedMetadataFailsClosed(t *testing.T) {
	t.Parallel()
	t.Run("restore leaves a malformed accepted head untouched", func(t *testing.T) {
		t.Parallel()
		gitea := newFakeGitea(t)
		openclawDir := filepath.Join(t.TempDir(), ".openclaw")
		files := trackedFiles(map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "octogee-acme-coach"}}}}, 1)
		files[SystemConfigMetadataFilename] = "{ invalid"
		gitea.publish("acme", files, "malformed metadata")
		repoDir := gitea.checkout(openclawDir, "acme")
		config, _ := os.ReadFile(filepath.Join(repoDir, OpenClawConfigFilename))
		result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: gitea.env(openclawDir, nil)})
		if err != nil || result != (RestoreResult{Skipped: acceptedHeadUnavailable}) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got, _ := os.ReadFile(filepath.Join(repoDir, SystemConfigMetadataFilename)); string(got) != "{ invalid" {
			t.Fatalf("metadata=%q", got)
		}
		if got, _ := os.ReadFile(filepath.Join(repoDir, OpenClawConfigFilename)); string(got) != string(config) {
			t.Fatal("config rewritten")
		}
	})
	t.Run("sync rejects malformed dirty metadata and restores the accepted bytes", func(t *testing.T) {
		t.Parallel()
		c := newAcceptedCheckout(t)
		metaPath := filepath.Join(c.repoDir, SystemConfigMetadataFilename)
		accepted, _ := os.ReadFile(metaPath)
		if err := os.WriteFile(metaPath, []byte("{ invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := c.opts()
		opts.DurablePolicy = true
		result, err := SyncSystemConfigForSlug("acme", opts)
		if err != nil || !result.Rejected || result.Committed || result.Pushed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got, _ := os.ReadFile(metaPath); string(got) != string(accepted) {
			t.Fatalf("metadata=%q", got)
		}
		if c.head(t) != c.accepted || c.gitea.remoteHead("acme") != c.accepted {
			t.Fatal("malformed metadata committed")
		}
	})
}
