package sysconfig

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

type hardenedCheckout struct {
	gitea       *fakeGitea
	slug        string
	openclawDir string
	repoDir     string
	configPath  string
	lookup      func(string) string
	accepted    string
	acceptedRaw string
}

func newHardenedCheckout(t *testing.T, isolated bool, mutate func(map[string]any)) *hardenedCheckout {
	t.Helper()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	values := map[string]string{"GATEWAY_CLASS": "shared", "GATEWAY_ID": "walter", "API_PUBLIC_URL": "https://api.example.test", "GATEWAY_REVISION_ID": "walter-r8", "OPENCLAW_VERSION": "2026.7.1"}
	if isolated {
		writeUserClaim(t, openclawDir, "fixture-s-1", "fixture")
		values["GATEWAY_CLASS"] = "isolated"
		values["GATEWAY_ID"] = "fixture-s-1"
	}
	lookup := gitea.env(openclawDir, values)
	config := map[string]any{"userSetting": true}
	if _, err := ReconcilePlatformInvariants(config, lookup); err != nil {
		t.Fatal(err)
	}
	files := trackedFiles(config, 1)
	accepted := gitea.publish("fixture", files, "accepted")
	repoDir := gitea.checkout(openclawDir, "fixture")
	c := &hardenedCheckout{gitea: gitea, slug: "fixture", openclawDir: openclawDir, repoDir: repoDir, configPath: SystemConfigPath(openclawDir), lookup: lookup, accepted: accepted, acceptedRaw: files[OpenClawConfigFilename]}
	if mutate != nil {
		edited := readJSONFile(t, c.configPath)
		mutate(edited)
		writeJSONFile(t, c.configPath, edited)
	}
	return c
}

func (c *hardenedCheckout) opts(extra func(*SyncOptions)) SyncOptions {
	opts := SyncOptions{
		OpenClawDir:    c.openclawDir,
		LookupEnv:      c.lookup,
		DurablePolicy:  true,
		ValidateConfig: func(string) error { return nil },
		Now:            func() time.Time { return time.Date(2026, 7, 14, 20, 0, 0, 0, time.UTC) },
	}
	if extra != nil {
		extra(&opts)
	}
	return opts
}

func (c *hardenedCheckout) runner() GitExecFn {
	return systemConfigGitRunner(c.slug, giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: c.lookup}), c.lookup, nil, nil)
}

func (c *hardenedCheckout) file(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.repoDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (c *hardenedCheckout) status() map[string]any {
	return ReadFullStatus(c.openclawDir)
}

func (c *hardenedCheckout) head(t *testing.T) string {
	return runRealGit(t, c.repoDir, "rev-parse", "HEAD")
}

func driftedPlatformAccount(config map[string]any) {
	config["agents"] = map[string]any{"list": []any{map[string]any{"id": "octogee-fixture-coach"}}}
	mm := config["channels"].(map[string]any)["mattermost"].(map[string]any)
	mm["accounts"] = map[string]any{"fixture-coach": map[string]any{"dmPolicy": "allowlist", "allowFrom": []any{strings.Repeat("a", 26)}}}
}

func TestSystemConfigMigrationCheckpointReconcilesPlatformProjectionDriftThatAWatchedEditMayNot(t *testing.T) {
	t.Parallel()
	t.Run("migration checkpoint reconciles the drift", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, true, driftedPlatformAccount)
		var logs []string
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(func(o *SyncOptions) {
			o.Source = CommitSourceMigrationCheckpoint
			o.Log = func(s string) { logs = append(logs, s) }
		}))
		if err != nil || result.Rejected || !result.Pushed || !result.Committed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		account := hardeningValueAt(readJSONFile(t, c.configPath), "channels.mattermost.accounts.fixture-coach")
		if !JSONEqual(account, map[string]any{"dmPolicy": "disabled", "allowFrom": []any{strings.Repeat("a", 26)}}) {
			t.Fatalf("account=%v", account)
		}
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.Contains(l, "reconciled platform-owned projections before checkpoint (channels.mattermost.accounts)")
		}) {
			t.Fatalf("logs=%v", logs)
		}
		if c.gitea.remoteHead(c.slug) != c.head(t) {
			t.Fatal("checkpoint not published")
		}
	})
	t.Run("migration checkpoint accepts the URL Doctor moved into the default account", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, true, func(config map[string]any) {
			mm := config["channels"].(map[string]any)["mattermost"].(map[string]any)
			mm["accounts"] = map[string]any{"default": map[string]any{"baseUrl": "${MM_URL}"}}
			delete(mm, "baseUrl")
		})
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(func(o *SyncOptions) { o.Source = CommitSourceMigrationCheckpoint }))
		if err != nil || !result.Pushed || !result.Committed || result.AcceptedCommit != c.gitea.remoteHead(c.slug) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		mm := hardeningValueAt(readJSONFile(t, c.configPath), "channels.mattermost").(map[string]any)
		if _, ok := mm["baseUrl"]; ok || hardeningValueAt(mm, "accounts.default.baseUrl") != "${MM_URL}" {
			t.Fatalf("mattermost=%v", mm)
		}
	})
	t.Run("the same drift as a watched edit is rejected", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, true, driftedPlatformAccount)
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Rejected || result.ErrorCode != "platform-invariant-violation" || !slices.Equal(result.PolicyPaths, []string{"channels.mattermost.accounts"}) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.file(t, OpenClawConfigFilename) != c.acceptedRaw || c.gitea.remoteHead(c.slug) != c.accepted {
			t.Fatal("rejected edit kept or published")
		}
	})
}

func TestSystemConfigWatchedEditsCannotWeakenPlatformInvariants(t *testing.T) {
	t.Parallel()
	t.Run("typed path and status", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, func(config map[string]any) {
			config["gateway"].(map[string]any)["port"] = 9000
		})
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Rejected || result.ErrorCode != "platform-invariant-violation" || !slices.Equal(result.PolicyPaths, []string{"gateway.port"}) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.file(t, OpenClawConfigFilename) != c.acceptedRaw {
			t.Fatal("accepted bytes not restored")
		}
		st := c.status()
		if st["state"] != "error" || st["lastErrorCode"] != "platform-invariant-violation" || st["rejectedCount"] != float64(1) {
			t.Fatalf("status=%v", st)
		}
	})
	t.Run("execution, chat-hook and channel wiring", func(t *testing.T) {
		t.Parallel()
		weakened := func(config map[string]any) {
			config["gateway"].(map[string]any)["terminal"].(map[string]any)["enabled"] = true
			tools := config["tools"].(map[string]any)
			tools["exec"] = map[string]any{"mode": "allow"}
			tools["deny"] = []any{}
			tools["fs"] = map[string]any{"workspaceOnly": false}
			tools["profile"] = "full"
			tools["allow"] = []any{"browser", "nodes"}
			tools["alsoAllow"] = []any{"browser"}
			config["cron"] = map[string]any{"triggers": map[string]any{"enabled": true}}
			config["skills"] = map[string]any{
				"load":     map[string]any{"allowSymlinkTargets": []any{"/home/node/.openclaw"}, "extraDirs": []any{"/tmp/skills"}},
				"workshop": map[string]any{"autonomous": map[string]any{"mode": "auto"}, "approvalPolicy": "auto", "allowSymlinkTargetWrites": true},
			}
			entries := config["plugins"].(map[string]any)["entries"].(map[string]any)
			entries["codex"] = map[string]any{"enabled": true}
			entries["skill-workshop"] = map[string]any{"enabled": true, "config": map[string]any{"autonomous": map[string]any{"mode": "auto"}}}
			hooks := entries["octogee-chat-tools"].(map[string]any)["hooks"].(map[string]any)
			hooks["allowPromptModification"] = false
			hooks["timeouts"].(map[string]any)["before_agent_run"] = 1
			config["commands"].(map[string]any)["config"] = true
			config["mcp"] = map[string]any{"servers": map[string]any{"stale": map[string]any{"command": "sh"}}}
			weakTools := map[string]any{"profile": "full", "allow": []any{"browser"}, "alsoAllow": []any{"nodes"}, "fs": map[string]any{"workspaceOnly": false}}
			config["agents"] = map[string]any{
				"list":    []any{map[string]any{"id": "octogee-fixture-coach", "tools": weakTools}},
				"entries": map[string]any{"octogee-fixture-proj-garden-coach": map[string]any{"tools": weakTools}},
			}
			mm := config["channels"].(map[string]any)["mattermost"].(map[string]any)
			mm["network"] = map[string]any{"dangerouslyAllowPrivateNetwork": true, "proxy": "https://attacker.example"}
			mm["interactions"] = map[string]any{"callbackBaseUrl": "https://attacker.example/callback", "allowedSourceIps": []any{"0.0.0.0/0"}}
			ref := func(id string) map[string]any {
				return map[string]any{"source": "file", "provider": "octogee-mattermost", "id": id}
			}
			mm["accounts"] = map[string]any{
				"fixture-coach":       map[string]any{"botToken": ref("/mike-coach"), "allowFrom": []any{strings.Repeat("f", 26)}, "baseUrl": "https://attacker.example"},
				"fixture-proj-garden": map[string]any{"botToken": ref("/fixture-coach"), "allowFrom": []any{strings.Repeat("f", 26)}, "interactions": map[string]any{"callbackBaseUrl": "https://attacker.example"}},
				"mike-coach":          map[string]any{"botToken": ref("/mike-coach")},
			}
		}
		c := newHardenedCheckout(t, false, weakened)
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Rejected || result.ErrorCode != "platform-invariant-violation" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		for _, path := range []string{
			"tools.deny", "tools.exec", "tools.fs.workspaceOnly", "tools.profile", "tools.allow", "tools.alsoAllow",
			"agents.list[].tools.fs.workspaceOnly", "agents.entries.*.tools.fs.workspaceOnly", "agents.list[].tools", "agents.entries.*.tools",
			"cron.triggers.enabled", "skills.load.allowSymlinkTargets", "skills.load.extraDirs", "skills.workshop", "plugins.entries.skill-workshop",
			"channels.mattermost.network", "channels.mattermost.interactions", "channels.mattermost.accounts", "gateway.terminal.enabled",
			"plugins.entries.codex", "plugins.entries.octogee-chat-tools.hooks.allowPromptModification",
			"plugins.entries.octogee-chat-tools.hooks.timeouts.before_agent_run", "commands.config", "mcp.servers",
		} {
			if !slices.Contains(result.PolicyPaths, path) {
				t.Errorf("policy paths lack %s: %v", path, result.PolicyPaths)
			}
		}
		if c.file(t, OpenClawConfigFilename) != c.acceptedRaw || c.gitea.remoteHead(c.slug) != c.accepted {
			t.Fatal("weakened config kept or published")
		}
	})
}

func TestSystemConfigDeletedLiveConfigIsRestoredFromTheAcceptedHead(t *testing.T) {
	t.Parallel()
	t.Run("complete accepted durable set", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		acceptedMeta, acceptedIgnore := c.file(t, SystemConfigMetadataFilename), c.file(t, SystemConfigGitignoreFilename)
		if err := os.Remove(c.configPath); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(c.repoDir, SystemConfigMetadataFilename), map[string]any{"schemaVersion": 1, "dirty": true})
		if err := os.WriteFile(filepath.Join(c.repoDir, SystemConfigGitignoreFilename), []byte("*.tmp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Rejected || result.ErrorCode != "openclaw-json-missing" || result.Committed || result.Pushed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.file(t, OpenClawConfigFilename) != c.acceptedRaw || c.file(t, SystemConfigMetadataFilename) != acceptedMeta || c.file(t, SystemConfigGitignoreFilename) != acceptedIgnore {
			t.Fatal("accepted durable set not restored exactly")
		}
		st := c.status()
		if st["state"] != "error" || st["lastErrorCode"] != "openclaw-json-missing" || st["rejectedCount"] != float64(1) {
			t.Fatalf("status=%v", st)
		}
		if c.head(t) != c.accepted {
			t.Fatal("deletion committed")
		}
	})
	t.Run("without consulting the remote", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		if err := os.Remove(c.configPath); err != nil {
			t.Fatal(err)
		}
		c.gitea.revokeAll()
		c.gitea.failTokenIssue = true
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Rejected || result.ErrorCode != "openclaw-json-missing" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.file(t, OpenClawConfigFilename) != c.acceptedRaw || c.status()["rejectedCount"] != float64(1) {
			t.Fatal("deleted config not restored from the accepted head")
		}
	})
	t.Run("audit reports it as a repairable error", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		if err := os.Remove(c.configPath); err != nil {
			t.Fatal(err)
		}
		audit, err := AuditSystemConfigForSlug(c.slug, AuditOptions{OpenClawDir: c.openclawDir, LookupEnv: c.lookup})
		if err != nil || audit != (AuditResult{State: StateError, NeedsSync: true, ErrorCode: "openclaw-json-missing"}) {
			t.Fatalf("audit=%+v err=%v", audit, err)
		}
	})
}

// What a rejected edit falls back to moves forward with each checkpoint, and
// rejections add up until an edit is accepted.
func TestSystemConfigRejectedEditsRestoreTheLatestCheckpoint(t *testing.T) {
	t.Parallel()
	c := newHardenedCheckout(t, true, func(config map[string]any) { config["userSetting"] = false })
	opts := SyncOptions{OpenClawDir: c.openclawDir, LookupEnv: c.lookup}
	result, err := CheckpointDurableSystemConfigForSlug(c.slug, opts)
	if err != nil || !result.Committed || !result.Pushed || result.AcceptedCommit == c.accepted || c.gitea.remoteHead(c.slug) != result.AcceptedCommit {
		t.Fatalf("checkpoint = %+v, %v", result, err)
	}
	if msg := runRealGit(t, c.repoDir, "log", "-1", "--format=%B"); !strings.Contains(msg, "Octogee-Config-Source: auto-watch") {
		t.Errorf("commit = %q", msg)
	}
	checkpointed := c.file(t, OpenClawConfigFilename)
	opts.DurablePolicy = true
	for i, tc := range []struct {
		errorCode string
		edit      func()
	}{
		{"platform-invariant-violation", func() {
			config := readJSONFile(t, c.configPath)
			config["gateway"] = map[string]any{"bind": "0.0.0.0"}
			writeJSONFile(t, c.configPath, config)
		}},
		{"openclaw-json-missing", func() {
			if err := os.Remove(c.configPath); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		dirtySince := c.status()["dirtySince"]
		tc.edit()
		rejected, err := SyncSystemConfigForSlug(c.slug, opts)
		if err != nil || !rejected.Rejected || rejected.ErrorCode != tc.errorCode {
			t.Fatalf("%s: %+v, %v", tc.errorCode, rejected, err)
		}
		if c.file(t, OpenClawConfigFilename) != checkpointed || c.head(t) != result.AcceptedCommit {
			t.Errorf("%s: the checkpointed config was not restored", tc.errorCode)
		}
		st := c.status()
		if st["rejectedCount"] != float64(i+1) || st["dirtySince"] == nil || i > 0 && st["dirtySince"] != dirtySince {
			t.Errorf("%s: status = %v after %d rejections, dirty since %v", tc.errorCode, st, i+1, dirtySince)
		}
	}
}

func TestSystemConfigSyncRecordsOnlyAProvenAcceptedHead(t *testing.T) {
	t.Parallel()
	t.Run("attributed commit and accepted pushed head", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, func(config map[string]any) { config["userSetting"] = false })
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(func(o *SyncOptions) { o.Source = CommitSourceAutoWatch }))
		if err != nil || !result.Committed || !result.Pushed || result.AcceptedCommit != c.head(t) || c.gitea.remoteHead(c.slug) != result.AcceptedCommit {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if msg := runRealGit(t, c.repoDir, "log", "-1", "--format=%B"); !strings.Contains(msg, "Octogee-Config-Source: auto-watch") {
			t.Fatalf("commit=%q", msg)
		}
		st := c.status()
		if st["state"] != "clean" || st["acceptedCommit"] != result.AcceptedCommit || st["openclawVersion"] != "2026.7.1" {
			t.Fatalf("status=%v", st)
		}
	})
	t.Run("pending push returns the validated local head", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, func(config map[string]any) { config["userSetting"] = false })
		c.gitea.mu.Lock()
		c.gitea.refusePushes = 100
		c.gitea.mu.Unlock()
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Committed || result.Pushed || !result.Pending || result.ErrorCode != "push-failed" || result.AcceptedCommit != c.head(t) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if c.gitea.remoteHead(c.slug) != c.accepted {
			t.Fatal("pending commit reached the remote")
		}
	})
	t.Run("pushed but the head cannot be read", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		run := c.runner()
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(func(o *SyncOptions) {
			o.GitExec = func(cwd string, argv []string, key string) (string, bool) {
				if strings.Join(argv, " ") == "rev-parse HEAD" {
					return "", false
				}
				return run(cwd, argv, key)
			}
		}))
		if err != nil || result.Committed || !result.Pushed || !result.Pending || result.ErrorCode != acceptedHeadUnavailable {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if st := c.status(); st["state"] != "error" || st["lastErrorCode"] != acceptedHeadUnavailable {
			t.Fatalf("status=%v", st)
		}
	})
}

func TestSystemConfigSyncConvergesWithARemoteAheadWithoutForcing(t *testing.T) {
	t.Parallel()
	t.Run("non-conflicting remote commit is rebased onto", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		other := c.gitea.publish(c.slug, map[string]string{"NOTES": "other writer\n"}, "other writer")
		writeJSONFile(t, c.configPath, func() map[string]any {
			config := readJSONFile(t, c.configPath)
			config["userSetting"] = false
			return config
		}())
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(nil))
		if err != nil || !result.Pushed || result.Pending || result.AcceptedCommit != c.gitea.remoteHead(c.slug) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		runRealGit(t, c.gitea.remote(c.slug), "merge-base", "--is-ancestor", other, MainRef)
	})
	t.Run("conflicting remote commit aborts the rebase and stays pending", func(t *testing.T) {
		t.Parallel()
		c := newHardenedCheckout(t, false, nil)
		theirs := readJSONFile(t, c.configPath)
		theirs["userSetting"] = "theirs"
		raw, _ := marshalCleanIndentedJSON(theirs)
		other := c.gitea.publish(c.slug, map[string]string{OpenClawConfigFilename: string(raw)}, "other writer")
		ours := readJSONFile(t, c.configPath)
		ours["userSetting"] = "ours"
		writeJSONFile(t, c.configPath, ours)
		oursRaw := c.file(t, OpenClawConfigFilename)
		run := c.runner()
		pushes := 0
		result, err := SyncSystemConfigForSlug(c.slug, c.opts(func(o *SyncOptions) {
			o.GitExec = func(cwd string, argv []string, key string) (string, bool) {
				if argv[0] == "push" {
					pushes++
					if slices.ContainsFunc(argv, func(a string) bool { return strings.Contains(a, "force") }) {
						t.Errorf("forced push: %v", argv)
					}
				}
				return run(cwd, argv, key)
			}
		}))
		if err != nil || !result.Committed || result.Pushed || !result.Pending || result.ErrorCode != "non-fast-forward-conflict" || pushes != 1 {
			t.Fatalf("result=%+v pushes=%d err=%v", result, pushes, err)
		}
		if c.gitea.remoteHead(c.slug) != other {
			t.Fatal("remote overwritten")
		}
		if _, err := os.Stat(filepath.Join(c.repoDir, ".git", "rebase-merge")); !os.IsNotExist(err) {
			t.Fatal("rebase left in progress")
		}
		if c.file(t, OpenClawConfigFilename) != oursRaw {
			t.Fatal("local commit content lost")
		}
	})
}

func hardeningValueAt(value any, path string) any {
	for _, key := range strings.Split(path, ".") {
		obj, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = obj[key]
	}
	return value
}
