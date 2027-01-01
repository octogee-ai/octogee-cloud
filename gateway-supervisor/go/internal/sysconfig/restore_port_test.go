package sysconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemConfigRestoreSkipsAnInvalidSlugBeforeTheBroker(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	for _, slug := range []string{"../bad", "", "Alice", "a/b"} {
		result, err := RestoreSystemConfigForSlug(slug, RestoreOptions{OpenClawDir: openclawDir, LookupEnv: gitea.env(openclawDir, nil)})
		if err != nil || result != (RestoreResult{Skipped: "invalid-builder-slug"}) {
			t.Fatalf("%q: result=%+v err=%v", slug, result, err)
		}
	}
	if calls := gitea.calls(); len(calls) != 0 || len(gitea.gitLog()) != 0 {
		t.Fatalf("invalid slugs reached Gitea: broker=%v git=%v", calls, gitea.gitLog())
	}
	if _, err := os.Stat(openclawDir); !os.IsNotExist(err) {
		t.Fatalf("invalid slug touched the state directory: %v", err)
	}
}

func TestSystemConfigRestoreSeedsAnEmptyRemoteFromTheTemplateWithoutResolvingSecrets(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	template := filepath.Join(root, "template.json")
	writeJSONFile(t, template, map[string]any{
		"agents":   map[string]any{"list": []any{}},
		"channels": map[string]any{"mattermost": map[string]any{"baseUrl": "${MM_URL}", "accounts": map[string]any{}}},
	})
	gitea.createRemote("acme", "master")
	writeUserClaim(t, openclawDir, "walter-green", "walter")
	lookup := gitea.env(openclawDir, map[string]string{"GATEWAY_ID": "walter-green", "MM_URL": "http://mm.internal"})

	result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: template, LookupEnv: lookup})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := SystemConfigDir(openclawDir)
	if result != (RestoreResult{Seeded: true, Restored: true, ConfigPath: filepath.Join(repoDir, OpenClawConfigFilename)}) {
		t.Fatalf("result=%+v", result)
	}
	calls := strings.Join(gitea.calls(), ",")
	if !strings.HasPrefix(calls, "ensure-org:acme,ensure-system-config-repo:acme,http-token:acme") {
		t.Fatalf("broker calls=%s", calls)
	}
	if branch := runRealGit(t, repoDir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("seeded branch %q", branch)
	}
	published := runRealGit(t, gitea.remote("acme"), "show", MainRef+":"+OpenClawConfigFilename)
	tracked, _ := os.ReadFile(filepath.Join(repoDir, OpenClawConfigFilename))
	if strings.TrimSpace(string(tracked)) != published {
		t.Fatal("published seed differs from the checkout")
	}
	for _, leaked := range []string{"http://mm.internal", "botToken", "Mac"} {
		if strings.Contains(published, leaked) {
			t.Fatalf("seed contains %q:\n%s", leaked, published)
		}
	}
	mm := readJSONFile(t, filepath.Join(repoDir, OpenClawConfigFilename))["channels"].(map[string]any)["mattermost"].(map[string]any)
	if _, ok := mm["baseUrl"]; ok || len(mm["accounts"].(map[string]any)) != 0 {
		t.Fatalf("mattermost=%v", mm)
	}
	if got := mm["interactions"].(map[string]any)["callbackBaseUrl"]; got != "${MM_INTERACTIONS_CALLBACK_BASE_URL}" {
		t.Fatalf("callbackBaseUrl=%v", got)
	}
	meta := readJSONFile(t, filepath.Join(repoDir, SystemConfigMetadataFilename))
	if meta["schemaVersion"] != float64(CurrentSystemConfigSchemaVersion) || meta["lastMigration"] != "initial" || len(meta) != 2 {
		t.Fatalf("metadata=%v", meta)
	}
	if ignore, _ := os.ReadFile(filepath.Join(repoDir, SystemConfigGitignoreFilename)); !strings.Contains(string(ignore), "*.tmp") {
		t.Fatalf(".gitignore=%q", ignore)
	}
}

func isolatedEnv(gitea *fakeGitea, t *testing.T, openclawDir, slug string, extra map[string]string) func(string) string {
	t.Helper()
	writeUserClaim(t, openclawDir, slug+"-xs-12345678", slug)
	values := map[string]string{
		"GATEWAY_CLASS":  "isolated",
		"GATEWAY_ID":     slug + "-xs-12345678",
		"API_PUBLIC_URL": "https://api.example.test",
	}
	for k, v := range extra {
		values[k] = v
	}
	return gitea.env(openclawDir, values)
}

func TestSystemConfigDurableHeadIsReadOnlyFromTheRemote(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	accepted := gitea.publish("alice", trackedFiles(map[string]any{}, CurrentSystemConfigSchemaVersion), "accepted")
	lookup := gitea.env(openclawDir, nil)
	head, err := ReadDurableSystemConfigHeadForSlug("alice", AuditOptions{OpenClawDir: openclawDir, LookupEnv: lookup})
	if err != nil || head != accepted {
		t.Fatalf("head=%q err=%v", head, err)
	}
	if _, err := os.Stat(SystemConfigDir(openclawDir)); !os.IsNotExist(err) {
		t.Fatal("reading the durable head created a checkout")
	}
	gitea.revokeAll()
	gitea.failTokenIssue = true
	if _, err := ReadDurableSystemConfigHeadForSlug("alice", AuditOptions{OpenClawDir: openclawDir, LookupEnv: lookup}); err == nil || err.Error() != "durable system config head unavailable for alice" {
		t.Fatalf("unreadable remote err=%v", err)
	}
	if _, err := ReadDurableSystemConfigHeadForSlug("../alice", AuditOptions{OpenClawDir: openclawDir, LookupEnv: lookup}); err == nil {
		t.Fatal("invalid slug read a durable head")
	}
}

func TestBuilderHandoffPublishesNothingWithoutTheAcceptedRemoteHead(t *testing.T) {
	t.Parallel()
	t.Run("unreadable remote", func(t *testing.T) {
		t.Parallel()
		gitea := newFakeGitea(t)
		openclawDir := filepath.Join(t.TempDir(), ".openclaw")
		gitea.publish("alice", trackedFiles(map[string]any{}, CurrentSystemConfigSchemaVersion), "accepted")
		gitea.checkout(openclawDir, "alice")
		lookup := isolatedEnv(gitea, t, openclawDir, "alice", nil)
		gitea.failTokenIssue = true
		if _, err := EnsureBuilderHandoffSystemConfigCommit("alice", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: lookup}); err == nil {
			t.Fatal("handoff accepted an unreadable remote")
		}
		if gitea.pushRequests() != 0 {
			t.Fatalf("handoff pushed: %v", gitea.gitLog())
		}
	})
	t.Run("checkout differs from the accepted head", func(t *testing.T) {
		t.Parallel()
		gitea := newFakeGitea(t)
		openclawDir := filepath.Join(t.TempDir(), ".openclaw")
		gitea.publish("alice", trackedFiles(map[string]any{}, CurrentSystemConfigSchemaVersion), "first")
		repoDir := gitea.checkout(openclawDir, "alice")
		accepted := gitea.publish("alice", map[string]string{OpenClawConfigFilename: "{\"accepted\":true}\n"}, "accepted")
		if err := os.WriteFile(filepath.Join(repoDir, OpenClawConfigFilename), []byte("{\"local\":true}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runRealGit(t, repoDir, "commit", "-q", "-am", "local only")
		lookup := isolatedEnv(gitea, t, openclawDir, "alice", nil)
		for i := 0; i < 2; i++ {
			if _, err := EnsureBuilderHandoffSystemConfigCommit("alice", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: lookup}); err == nil {
				t.Fatal("handoff accepted a local revision the remote never accepted")
			}
		}
		if gitea.pushRequests() != 0 || gitea.remoteHead("alice") != accepted {
			t.Fatalf("handoff moved the remote: %v", gitea.gitLog())
		}
	})
}

func TestSystemConfigSeedNeverWritesThroughALink(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	template := filepath.Join(root, "template.json")
	writeJSONFile(t, template, map[string]any{"agents": map[string]any{"list": []any{}}})
	gitea.createRemote("acme", "main")
	repoDir := gitea.checkout(openclawDir, "acme")
	outsideConfig := filepath.Join(root, "outside-config.json")
	outsideMetadata := filepath.Join(root, "outside-metadata.json")
	if err := os.WriteFile(outsideMetadata, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(repoDir, OpenClawConfigFilename)
	if err := os.Symlink(outsideConfig, config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideMetadata, filepath.Join(repoDir, SystemConfigMetadataFilename+".tmp")); err != nil {
		t.Fatal(err)
	}
	lookup := gitea.env(openclawDir, nil)
	restore := func() (RestoreResult, error) {
		return RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: template, LookupEnv: lookup})
	}
	if result, err := restore(); !os.IsExist(err) {
		t.Fatalf("seed through a link: result=%+v err=%v", result, err)
	}
	if _, err := os.Lstat(outsideConfig); !os.IsNotExist(err) {
		t.Fatal("seed wrote through the config link")
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if result, err := restore(); err != nil || !result.Seeded || !result.Restored {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got, _ := os.ReadFile(outsideMetadata); string(got) != "unchanged" {
		t.Fatalf("metadata written through a predictable link: %q", got)
	}
	if gitea.remoteHead("acme") == "" {
		t.Fatal("seed not published")
	}
}

func TestSystemConfigSeedRefusesAnIsolatedGatewayWithoutItsApiOrigin(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	gitea.createRemote("robert", "main")
	lookup := isolatedEnv(gitea, t, openclawDir, "robert", map[string]string{"API_PUBLIC_URL": ""})
	_, err := RestoreSystemConfigForSlug("robert", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: repoTemplatePath(t, "openclaw.template.json"), LookupEnv: lookup})
	if err == nil || !strings.Contains(err.Error(), "apiOrigin") {
		t.Fatalf("err=%v", err)
	}
	if gitea.remoteHead("robert") != "" {
		t.Fatal("published a seed without the gateway's API origin")
	}
}

func TestSystemConfigInitialSeedIsReportedOnlyOncePushedAndItsRetainedCommitIsRetried(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	template := filepath.Join(root, "template.json")
	writeJSONFile(t, template, map[string]any{"agents": map[string]any{"list": []any{}}})
	gitea.createRemote("acme", "main")
	lookup := gitea.env(openclawDir, nil)
	restore := func() (RestoreResult, error) {
		return RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: template, LookupEnv: lookup})
	}
	gitea.mu.Lock()
	gitea.refusePushes = 2
	gitea.mu.Unlock()
	if result, err := restore(); err == nil || !strings.Contains(err.Error(), "initial push failed") {
		t.Fatalf("write-scoped push failure reported result=%+v err=%v", result, err)
	}
	if gitea.remoteHead("acme") != "" {
		t.Fatal("remote has a seed after the failed push")
	}
	seed := runRealGit(t, SystemConfigDir(openclawDir), "rev-parse", "HEAD")
	result, err := restore()
	if err != nil || result.Seeded || !result.Restored {
		t.Fatalf("retry result=%+v err=%v", result, err)
	}
	if got := gitea.remoteHead("acme"); got != seed {
		t.Fatalf("remote=%q, retained seed %q", got, seed)
	}
}

func TestSystemConfigRestoreNeverPushesARetainedHistoryThatIsNotTheInitialSeed(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	template := filepath.Join(root, "template.json")
	writeJSONFile(t, template, map[string]any{"agents": map[string]any{"list": []any{}}})
	gitea.createRemote("acme", "main")
	repoDir := gitea.checkout(openclawDir, "acme")
	for i, files := range []map[string]string{
		trackedFiles(map[string]any{"agents": map[string]any{"list": []any{}}}, 1),
		{OpenClawConfigFilename: "{\"edited\":true}\n"},
	} {
		for name, contents := range files {
			if err := os.WriteFile(filepath.Join(repoDir, name), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		runRealGit(t, repoDir, "add", "-A")
		runRealGit(t, repoDir, "commit", "-q", "-m", []string{"initial system_config openclaw template", "edit"}[i])
	}
	result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: template, LookupEnv: gitea.env(openclawDir, nil)})
	if err != nil || result != (RestoreResult{Skipped: "checkout-unavailable"}) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if gitea.remoteHead("acme") != "" || gitea.pushRequests() != 0 {
		t.Fatalf("pushed unaccepted history: %v", gitea.gitLog())
	}
}

func TestSystemConfigRestoreFastForwardsAReusedCheckoutBeforeReadingIt(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	gitea.publish("acme", trackedFiles(map[string]any{"revision": "first"}, CurrentSystemConfigSchemaVersion), "first")
	repoDir := gitea.checkout(openclawDir, "acme")
	latest := gitea.publish("acme", map[string]string{OpenClawConfigFilename: "{\"revision\":\"latest\"}\n"}, "latest")
	result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: gitea.env(openclawDir, nil)})
	if err != nil || !result.Restored {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if head := runRealGit(t, repoDir, "rev-parse", "HEAD"); head != latest {
		t.Fatalf("head=%s, remote %s", head, latest)
	}
	if got := readJSONFile(t, SystemConfigPath(openclawDir))["revision"]; got != "latest" {
		t.Fatalf("revision=%v", got)
	}
}

func TestSystemConfigRestoreDiscardsOnlyThisUsersFencedRuntimeProjection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		fence     string
		localOnly bool
		restored  bool
	}{
		{name: "fenced for the user", fence: "acme", restored: true},
		{name: "fenced for another user", fence: "other"},
		{name: "not fenced"},
		{name: "checkout ahead of the remote", fence: "acme", localOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gitea := newFakeGitea(t)
			openclawDir := filepath.Join(t.TempDir(), ".openclaw")
			gitea.publish("acme", trackedFiles(map[string]any{"agents": map[string]any{"entries": map[string]any{}}}, CurrentSystemConfigSchemaVersion), "first")
			repoDir := gitea.checkout(openclawDir, "acme")
			gitea.publish("acme", map[string]string{OpenClawConfigFilename: "{\"accepted\":true,\"agents\":{\"entries\":{}}}\n"}, "accepted")
			if tc.localOnly {
				writeJSONFile(t, filepath.Join(repoDir, OpenClawConfigFilename), map[string]any{"local": true})
				runRealGit(t, repoDir, "commit", "-q", "-am", "local only")
			}
			writeJSONFile(t, filepath.Join(repoDir, OpenClawConfigFilename), map[string]any{"projected": true, "agents": map[string]any{"entries": map[string]any{}}})
			if tc.fence != "" {
				writeJSONFile(t, filepath.Join(openclawDir, "system_config.watch.disabled"), map[string]any{"slug": tc.fence, "generation": "projection", "runtimeProjection": true})
			}
			lookup := isolatedEnv(gitea, t, openclawDir, "acme", nil)
			result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: lookup})
			if err != nil || result.Restored != tc.restored {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			config := readJSONFile(t, filepath.Join(repoDir, OpenClawConfigFilename))
			if tc.restored != (config["accepted"] == true) || tc.restored == (config["projected"] == true) {
				t.Fatalf("config=%v", config)
			}
		})
	}
}

func TestSystemConfigRestoreUsesTheTrackedFileWithoutResolvingPlaceholdersOrSecrets(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	accounts := map[string]any{
		"acme-coach": map[string]any{
			"baseUrl":  "${OWNER_MM_URL}",
			"botToken": map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/acme-coach"},
		},
		"acme-proj-orbit": map[string]any{
			"baseUrl":  "https://owner-project.example",
			"botToken": map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/acme-proj-orbit"},
		},
	}
	gitea.publish("acme", trackedFiles(map[string]any{
		"agents":   map[string]any{"list": []any{map[string]any{"id": "octogee-acme-coach"}, map[string]any{"id": "octogee-acme-proj-orbit-coach"}}},
		"channels": map[string]any{"mattermost": map[string]any{"baseUrl": "${MM_URL}", "accounts": accounts}},
	}, CurrentSystemConfigSchemaVersion), "accepted")
	gitea.checkout(openclawDir, "acme")
	lookup := isolatedEnv(gitea, t, openclawDir, "acme", map[string]string{
		"MM_URL":       "http://runtime-mattermost",
		"OWNER_MM_URL": "https://runtime-owner.example",
		"MM_BOT_TOKEN": "must-not-enter-git",
	})
	result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: lookup})
	if err != nil || result.Seeded || !result.Restored || result.ConfigPath != SystemConfigPath(openclawDir) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	tracked, _ := os.ReadFile(SystemConfigPath(openclawDir))
	for _, leaked := range []string{"http://runtime-mattermost", "https://runtime-owner.example", "must-not-enter-git"} {
		if strings.Contains(string(tracked), leaked) {
			t.Fatalf("tracked config contains %q", leaked)
		}
	}
	mm := readJSONFile(t, SystemConfigPath(openclawDir))["channels"].(map[string]any)["mattermost"].(map[string]any)
	if _, ok := mm["baseUrl"]; ok {
		t.Fatalf("channel baseUrl kept: %v", mm)
	}
	for id, want := range accounts {
		got := mm["accounts"].(map[string]any)[id].(map[string]any)
		w := want.(map[string]any)
		if got["baseUrl"] != w["baseUrl"] || !JSONEqual(got["botToken"], w["botToken"]) || got["dmPolicy"] != "disabled" {
			t.Fatalf("%s=%v", id, got)
		}
	}
	if _, err := os.Stat(filepath.Join(openclawDir, "openclaw.json")); !os.IsNotExist(err) {
		t.Fatal("restore wrote a second active config outside the checkout")
	}
}

func TestSystemConfigRestoreLeavesAnInvalidCheckedOutHeadForAcceptedAncestorRecovery(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	files := trackedFiles(map[string]any{}, 1)
	files[OpenClawConfigFilename] = "{ invalid\n"
	gitea.publish("acme", files, "invalid")
	gitea.checkout(openclawDir, "acme")
	result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: gitea.env(openclawDir, nil)})
	if err != nil || !result.Restored || result.ConfigPath != SystemConfigPath(openclawDir) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got, _ := os.ReadFile(SystemConfigPath(openclawDir)); string(got) != "{ invalid\n" {
		t.Fatalf("restore rewrote the invalid head: %q", got)
	}
}
