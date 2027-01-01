package sysconfig

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const recoveryMetadata = "{\"schemaVersion\":1}\n"

type recoveryRepo struct {
	openclawDir string
	repoDir     string
	configPath  string
	remoteDir   string
	lookup      func(string) string
	mu          sync.Mutex
	commands    []string
}

func recoveryLookup() func(string) string {
	values := map[string]string{"GATEWAY_CLASS": "shared", "GATEWAY_ID": "walter", "API_PUBLIC_URL": "https://api.example.test", "GATEWAY_REVISION_ID": "walter-r9", "OPENCLAW_VERSION": "2026.7.1"}
	return func(k string) string { return values[k] }
}

func validRecoveryConfig(t *testing.T, extra map[string]any) string {
	t.Helper()
	config := map[string]any{}
	for k, v := range extra {
		config[k] = v
	}
	if _, err := ReconcilePlatformInvariants(config, recoveryLookup()); err != nil {
		t.Fatal(err)
	}
	raw, err := marshalCleanIndentedJSON(config)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func newRecoveryRepo(t *testing.T, config string) (*recoveryRepo, string) {
	t.Helper()
	root := t.TempDir()
	r := &recoveryRepo{
		openclawDir: filepath.Join(root, ".openclaw"),
		remoteDir:   filepath.Join(root, "remote.git"),
		lookup:      recoveryLookup(),
	}
	r.repoDir = SystemConfigDir(r.openclawDir)
	r.configPath = filepath.Join(r.repoDir, OpenClawConfigFilename)
	if err := os.MkdirAll(r.repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, root, "init", "-q", "--bare", "-b", "main", r.remoteDir)
	runRealGit(t, r.repoDir, "init", "-q", "-b", "main")
	runRealGit(t, r.repoDir, "config", "user.email", "test@example.test")
	runRealGit(t, r.repoDir, "config", "user.name", "Fixture")
	runRealGit(t, r.repoDir, "remote", "add", "origin", r.remoteDir)
	accepted := r.commit(t, map[string]string{OpenClawConfigFilename: config, SystemConfigMetadataFilename: recoveryMetadata, SystemConfigGitignoreFilename: SystemConfigGitignore}, "accepted")
	runRealGit(t, r.repoDir, "-c", "protocol.file.allow=always", "push", "-q", "-u", "origin", "main")
	return r, accepted
}

func (r *recoveryRepo) commit(t *testing.T, files map[string]string, message string) string {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(r.repoDir, name)
		if contents == "" {
			runRealGit(t, r.repoDir, "rm", "-q", name)
			continue
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		runRealGit(t, r.repoDir, "add", name)
	}
	runRealGit(t, r.repoDir, "commit", "-q", "-m", message)
	return runRealGit(t, r.repoDir, "rev-parse", "HEAD")
}

func (r *recoveryRepo) publishFromOtherClone(t *testing.T, files map[string]string, message string) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "other")
	runRealGit(t, filepath.Dir(clone), "-c", "protocol.file.allow=always", "clone", "-q", r.remoteDir, clone)
	runRealGit(t, clone, "config", "user.email", "test@example.test")
	runRealGit(t, clone, "config", "user.name", "Other")
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(clone, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		runRealGit(t, clone, "add", name)
	}
	runRealGit(t, clone, "commit", "-q", "--allow-empty", "-m", message)
	runRealGit(t, clone, "-c", "protocol.file.allow=always", "push", "-q", "origin", "main")
	return runRealGit(t, clone, "rev-parse", "HEAD")
}

func (r *recoveryRepo) gitExec() GitExecFn {
	run := localTestGitRunner()
	return func(cwd string, argv []string, key string) (string, bool) {
		r.mu.Lock()
		r.commands = append(r.commands, strings.Join(argv, " "))
		r.mu.Unlock()
		return run(cwd, argv, key)
	}
}

func (r *recoveryRepo) ran(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.commands {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (r *recoveryRepo) recover(validate func(string) error, acceptCurrent *bool) RecoveryResult {
	return RecoverSystemConfigHead(RecoveryOptions{
		Slug: "fixture", OpenClawDir: r.openclawDir, RepoDir: r.repoDir, ConfigPath: r.configPath,
		LookupEnv: r.lookup, GitExec: r.gitExec(), ValidateConfig: validate, AcceptCurrent: acceptCurrent,
		Now: func() time.Time { return time.Date(2026, 7, 14, 20, 0, 0, 0, time.UTC) },
	})
}

func (r *recoveryRepo) converge(expected string) RemoteConvergenceResult {
	return r.convergeWith(expected, acceptAll)
}

func (r *recoveryRepo) convergeWith(expected string, validate func(string) error) RemoteConvergenceResult {
	return ConvergeSystemConfigToRemoteCommit(RemoteConvergenceOptions{
		Slug: "fixture", OpenClawDir: r.openclawDir, RepoDir: r.repoDir, ConfigPath: r.configPath,
		ExpectedCommit: expected, LookupEnv: r.lookup, GitExec: r.gitExec(), ValidateConfig: validate,
	})
}

func (r *recoveryRepo) read(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.repoDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (r *recoveryRepo) remoteHead(t *testing.T) string {
	return runRealGit(t, r.remoteDir, "rev-parse", "main")
}

func acceptAll(string) error { return nil }

func rejectAll(string) error { return os.ErrInvalid }

func TestSystemConfigConvergenceAdoptsOnlyThePinnedOrAttributedRemoteCommit(t *testing.T) {
	t.Parallel()
	t.Run("exact pinned commit, without touching external secrets or committing", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"staleTarget": true}))
		source := r.publishFromOtherClone(t, map[string]string{OpenClawConfigFilename: `{"sourceFinal":true}`}, "source final")
		secretsPath := filepath.Join(r.openclawDir, "secrets", "mattermost-accounts.json")
		if err := os.MkdirAll(filepath.Dir(secretsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secretsPath, []byte("{\"alice-coach\":\"secret-token\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := r.converge(source); got != (RemoteConvergenceResult{Outcome: ConvergenceAdopted, AdoptedCommit: source}) {
			t.Fatalf("result=%+v", got)
		}
		config := readJSONFile(t, r.configPath)
		if config["sourceFinal"] != true || config["staleTarget"] != nil || recoveryValueAt(config, "gateway.port") != float64(18789) ||
			!JSONEqual(recoveryValueAt(config, "gateway.controlUi.allowedOrigins"), []any{"http://localhost:18789", "http://127.0.0.1:18789"}) {
			t.Fatalf("config=%v", config)
		}
		if raw, _ := os.ReadFile(secretsPath); string(raw) != "{\"alice-coach\":\"secret-token\"}\n" {
			t.Fatalf("secrets=%q", raw)
		}
		if r.ran("add") != 0 || r.ran("commit") != 0 || r.ran("push") != 0 {
			t.Fatalf("commands=%v", r.commands)
		}
	})

	replay := func(t *testing.T, r *recoveryRepo, source string, parentOverride bool, message string) string {
		t.Helper()
		if parentOverride {
			r.publishFromOtherClone(t, nil, "unrelated")
		}
		return r.publishFromOtherClone(t, map[string]string{OpenClawConfigFilename: validRecoveryConfig(t, map[string]any{"sourceFinal": true})}, message)
	}
	trailers := func(source, gateway, pin string) string {
		return "checkpoint\n\nOctogee-Config-Source: " + source + "\nOctogee-Gateway: " + gateway + "\nOpenClaw-Version: 2026.7.1\nOctogee-Migration-Source: " + pin
	}
	for _, tc := range []struct{ name, source, gateway string }{
		{"attributed migration checkpoint child", "migration-checkpoint", "walter"},
		{"this gateway's boot checkpoint child", "boot-migration", "walter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"staleTarget": true}))
			source := r.publishFromOtherClone(t, nil, "source pin")
			target := replay(t, r, source, false, trailers(tc.source, tc.gateway, source))
			if got := r.converge(source); got != (RemoteConvergenceResult{Outcome: ConvergenceAdopted, AdoptedCommit: target}) {
				t.Fatalf("result=%+v", got)
			}
			if runRealGit(t, r.repoDir, "rev-parse", "HEAD") != target || readJSONFile(t, r.configPath)["sourceFinal"] != true {
				t.Fatal("target not adopted")
			}
		})
	}
	for _, tc := range []struct {
		name, source, gateway string
		otherPin, notChild    bool
	}{
		{name: "a non-direct descendant", source: "migration-checkpoint", gateway: "walter", notChild: true},
		{name: "another gateway", source: "migration-checkpoint", gateway: "other"},
		{name: "an ordinary config commit", source: "auto-watch", gateway: "walter"},
		{name: "another gateway boot checkpoint", source: "boot-migration", gateway: "other"},
		{name: "another source pin", source: "migration-checkpoint", gateway: "walter", otherPin: true},
	} {
		t.Run("rejects a fetched tip attributed to "+tc.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"staleTarget": true}))
			before := runRealGit(t, r.repoDir, "rev-parse", "HEAD")
			beforeConfig := r.read(t, OpenClawConfigFilename)
			source := r.publishFromOtherClone(t, nil, "source pin")
			pin := source
			if tc.otherPin {
				pin = strings.Repeat("c", 40)
			}
			replay(t, r, source, tc.notChild, trailers(tc.source, tc.gateway, pin))
			if got := r.converge(source); got != (RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-commit-mismatch"}) {
				t.Fatalf("result=%+v", got)
			}
			if r.ran("reset") != 0 || runRealGit(t, r.repoDir, "rev-parse", "HEAD") != before || r.read(t, OpenClawConfigFilename) != beforeConfig {
				t.Fatal("checkout changed")
			}
		})
	}
	t.Run("the pinned commit is already checked out", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, nil))
		for _, validate := range []func(string) error{acceptAll, nil} {
			if got := r.convergeWith(accepted, validate); got != (RemoteConvergenceResult{Outcome: ConvergenceAdopted, AdoptedCommit: accepted}) {
				t.Fatalf("result=%+v", got)
			}
		}
	})
	t.Run("invalid pinned commit is refused before any git command", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, validRecoveryConfig(t, nil))
		if got := r.converge("--upload-pack=evil"); got != (RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "invalid-expected-commit"}) {
			t.Fatalf("result=%+v", got)
		}
		if len(r.commands) != 0 {
			t.Fatalf("commands=%v", r.commands)
		}
	})
}

func TestSystemConfigCheckpointKeepsActivationEditsOnTopOfTheFencedCommit(t *testing.T) {
	t.Parallel()
	gitea := newFakeGitea(t)
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	lookup := gitea.env(openclawDir, map[string]string{"GATEWAY_CLASS": "shared", "GATEWAY_ID": "walter", "API_PUBLIC_URL": "https://api.example.test", "GATEWAY_REVISION_ID": "walter-r9", "OPENCLAW_VERSION": "2026.7.1"})
	seeded := map[string]any{"seeded": true}
	if _, err := ReconcilePlatformInvariants(seeded, lookup); err != nil {
		t.Fatal(err)
	}
	fenced := gitea.publish("oct06", trackedFiles(seeded, 1), "seeded")
	repoDir := gitea.checkout(openclawDir, "oct06")
	configPath := SystemConfigPath(openclawDir)
	activated := readJSONFile(t, configPath)
	activated["activation"] = map[string]any{"completed": true}
	writeJSONFile(t, configPath, activated)
	activatedRaw, _ := os.ReadFile(configPath)

	result, err := CheckpointDurableSystemConfigForSlug("oct06", SyncOptions{
		OpenClawDir: openclawDir, LookupEnv: lookup, DurablePolicy: true, ExpectedRemoteCommit: fenced,
		ValidateConfig: acceptAll,
	})
	if err != nil || !result.Pushed {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if raw, _ := os.ReadFile(configPath); string(raw) != string(activatedRaw) {
		t.Fatal("activation edits discarded")
	}
	remote := gitea.remote("oct06")
	if got := runRealGit(t, remote, "show", "main:"+OpenClawConfigFilename); got+"\n" != string(activatedRaw) {
		t.Fatalf("remote config=%q", got)
	}
	if runRealGit(t, remote, "rev-parse", "main^") != fenced || result.AcceptedCommit != runRealGit(t, repoDir, "rev-parse", "HEAD") {
		t.Fatalf("result=%+v", result)
	}
}

func TestSystemConfigHistoryReadsAreExactBytes(t *testing.T) {
	t.Parallel()
	config := validRecoveryConfig(t, map[string]any{"accepted": true})
	r, accepted := newRecoveryRepo(t, config)
	for name, want := range map[string]string{OpenClawConfigFilename: config, SystemConfigMetadataFilename: recoveryMetadata, SystemConfigGitignoreFilename: SystemConfigGitignore} {
		got, ok := DefaultReadSystemConfigCommitBlob(r.repoDir, accepted, name)
		if !ok || string(got) != want {
			t.Fatalf("%s=%q ok=%v", name, got, ok)
		}
	}
}

func TestSystemConfigRecoveryAppendsARecoveryCommitFromTheNewestValidAncestor(t *testing.T) {
	t.Parallel()
	t.Run("real accepted ancestor with exact support-file bytes", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"ancestor": true}))
		r.commit(t, map[string]string{OpenClawConfigFilename: "not-json\n"}, "invalid head")
		runRealGit(t, r.repoDir, "-c", "protocol.file.allow=always", "push", "-q", "origin", "main")
		got := r.recover(acceptAll, nil)
		if got.Outcome != RecoveryRecovered || got.RecoveredFromCommit != accepted {
			t.Fatalf("result=%+v", got)
		}
		if r.read(t, SystemConfigMetadataFilename) != recoveryMetadata || r.read(t, SystemConfigGitignoreFilename) != SystemConfigGitignore {
			t.Fatal("support files not exact")
		}
	})
	t.Run("attributed, pushed, and reconciled", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"userSetting": false}))
		newest := r.commit(t, map[string]string{OpenClawConfigFilename: "{\"userSetting\":true}\n"}, "newest valid")
		bad := r.commit(t, map[string]string{OpenClawConfigFilename: "{\"gateway\":{\"port\":9999}}\n"}, "bad")
		got := r.recover(func(path string) error {
			if _, ok := readJSONFile(t, path)["userSetting"]; !ok {
				return os.ErrInvalid
			}
			return nil
		}, nil)
		head := runRealGit(t, r.repoDir, "rev-parse", "HEAD")
		if got != (RecoveryResult{Outcome: RecoveryRecovered, RejectedCommit: bad, RecoveredFromCommit: newest, AcceptedCommit: head}) || r.remoteHead(t) != head {
			t.Fatalf("result=%+v head=%s", got, head)
		}
		config := readJSONFile(t, r.configPath)
		if config["userSetting"] != true || recoveryValueAt(config, "gateway.port") != float64(18789) ||
			!JSONEqual(recoveryValueAt(config, "gateway.controlUi.allowedOrigins"), []any{"http://localhost:18789", "http://127.0.0.1:18789"}) {
			t.Fatalf("config=%v", config)
		}
		message := runRealGit(t, r.repoDir, "log", "-1", "--format=%B")
		for _, trailer := range []string{"Octogee-Config-Source: recovery", "Octogee-Gateway: walter", "OpenClaw-Version: 2026.7.1"} {
			if !strings.Contains(message, trailer) {
				t.Fatalf("commit lacks %s: %q", trailer, message)
			}
		}
		if last := r.commands[len(r.commands)-1]; last != "rev-parse HEAD" {
			t.Fatalf("last command %q", last)
		}
	})
	t.Run("latest commit reconciled before any older ancestor", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"userSetting": "ancestor"}))
		latest := r.commit(t, map[string]string{OpenClawConfigFilename: "{\"gateway\":{\"port\":9000},\"userSetting\":\"latest\"}\n"}, "latest")
		got := r.recover(acceptAll, nil)
		if got.Outcome != RecoveryRecovered || got.RejectedCommit != latest || got.RecoveredFromCommit != latest || got.AcceptedCommit != r.remoteHead(t) {
			t.Fatalf("result=%+v", got)
		}
		config := readJSONFile(t, r.configPath)
		if config["userSetting"] != "latest" || recoveryValueAt(config, "gateway.port") != float64(18789) ||
			recoveryValueAt(config, "gateway.mode") != "local" || recoveryValueAt(config, "gateway.bind") != "lan" {
			t.Fatalf("config=%v", config)
		}
		if r.ran("commit") != 1 || r.ran("push origin main") != 1 {
			t.Fatalf("commands=%v", r.commands)
		}
	})
	t.Run("committed deletion recovers the newest complete ancestor", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"recovered": true}))
		deleted := r.commit(t, map[string]string{OpenClawConfigFilename: ""}, "delete config")
		got := r.recover(acceptAll, nil)
		if got.Outcome != RecoveryRecovered || got.RejectedCommit != deleted || got.RecoveredFromCommit != accepted || got.AcceptedCommit != r.remoteHead(t) {
			t.Fatalf("result=%+v", got)
		}
		if readJSONFile(t, r.configPath)["recovered"] != true {
			t.Fatal("config not recovered")
		}
	})
	t.Run("skips a candidate with an unknown pending state cleanup", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"recovered": true}))
		r.commit(t, map[string]string{
			OpenClawConfigFilename:       validRecoveryConfig(t, map[string]any{"rejected": true}),
			SystemConfigMetadataFilename: "{\"schemaVersion\":1,\"pendingStateCleanup\":\"unknown\"}\n",
		}, "unknown cleanup")
		if err := os.WriteFile(r.configPath, []byte("not-json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := r.recover(acceptAll, nil)
		if got.Outcome != RecoveryRecovered || got.RecoveredFromCommit != accepted || readJSONFile(t, r.configPath)["recovered"] != true {
			t.Fatalf("result=%+v", got)
		}
	})
	t.Run("malformed metadata restores the complete accepted ancestor", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, nil))
		r.commit(t, map[string]string{
			OpenClawConfigFilename:       validRecoveryConfig(t, map[string]any{"current": true}),
			SystemConfigMetadataFilename: "{ invalid",
		}, "malformed metadata")
		got := r.recover(acceptAll, nil)
		if got.Outcome != RecoveryRecovered || got.RecoveredFromCommit != accepted || r.read(t, SystemConfigMetadataFilename) != recoveryMetadata {
			t.Fatalf("result=%+v metadata=%q", got, r.read(t, SystemConfigMetadataFilename))
		}
	})
}

func TestSystemConfigRecoveryKeepsTheRejectedHeadWhenNothingIsValid(t *testing.T) {
	t.Parallel()
	t.Run("no valid ancestor", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, "{\"gateway\":{\"port\":1}}\n")
		bad := r.commit(t, map[string]string{OpenClawConfigFilename: "not-json\n"}, "bad")
		before := r.remoteHead(t)
		if got := r.recover(rejectAll, nil); got != (RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: bad}) {
			t.Fatalf("result=%+v", got)
		}
		if r.read(t, OpenClawConfigFilename) != "not-json\n" || r.ran("commit") != 0 || runRealGit(t, r.repoDir, "rev-parse", "HEAD") != bad || r.remoteHead(t) != before {
			t.Fatal("rejected head changed")
		}
	})
	t.Run("non-SHA history entries are skipped", func(t *testing.T) {
		t.Parallel()
		r, _ := newRecoveryRepo(t, "not-json\n")
		run := r.gitExec()
		got := RecoverSystemConfigHead(RecoveryOptions{
			Slug: "fixture", OpenClawDir: r.openclawDir, RepoDir: r.repoDir, ConfigPath: r.configPath, LookupEnv: r.lookup, ValidateConfig: rejectAll,
			GitExec: func(cwd string, argv []string, key string) (string, bool) {
				out, ok := run(cwd, argv, key)
				if strings.Join(argv, " ") == "rev-list HEAD" {
					return out + "\n--help", ok
				}
				return out, ok
			},
		})
		if got.Outcome != RecoveryUnavailable {
			t.Fatalf("result=%+v", got)
		}
		if slices.ContainsFunc(r.commands, func(c string) bool { return strings.Contains(c, "--help") }) {
			t.Fatalf("commands=%v", r.commands)
		}
	})
}

func TestSystemConfigRecoveryPrefersTheValidCommittedHead(t *testing.T) {
	t.Parallel()
	t.Run("current head already valid", func(t *testing.T) {
		t.Parallel()
		r, accepted := newRecoveryRepo(t, validRecoveryConfig(t, map[string]any{"harmless": "value"}))
		if got := r.recover(acceptAll, nil); got != (RecoveryResult{Outcome: RecoveryAccepted, AcceptedCommit: accepted}) {
			t.Fatalf("result=%+v", got)
		}
	})
	t.Run("Doctor worktree mutations are reverted without new commits", func(t *testing.T) {
		t.Parallel()
		acceptedConfig := validRecoveryConfig(t, map[string]any{"acceptedHead": true})
		r, accepted := newRecoveryRepo(t, acceptedConfig)
		acceptCurrent := false
		for _, mutation := range []string{"doctorMutation", "secondDoctorMutation"} {
			if err := os.WriteFile(r.configPath, []byte(validRecoveryConfig(t, map[string]any{mutation: true})), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := r.recover(acceptAll, &acceptCurrent); got != (RecoveryResult{Outcome: RecoveryAccepted, AcceptedCommit: accepted}) {
				t.Fatalf("result=%+v", got)
			}
			if r.read(t, OpenClawConfigFilename) != acceptedConfig {
				t.Fatalf("%s not reverted", mutation)
			}
		}
		if r.ran("rev-list") != 0 || r.ran("add") != 0 || r.ran("commit") != 0 || r.ran("push") != 0 {
			t.Fatalf("commands=%v", r.commands)
		}
	})
	t.Run("invalid working bytes restore the valid head before older history", func(t *testing.T) {
		t.Parallel()
		acceptedConfig := validRecoveryConfig(t, map[string]any{"acceptedHead": true})
		r, accepted := newRecoveryRepo(t, acceptedConfig)
		acceptCurrent := false
		for _, run := range []func() RecoveryResult{
			func() RecoveryResult { return r.recover(acceptAll, nil) },
			func() RecoveryResult { return r.recover(nil, &acceptCurrent) },
		} {
			if err := os.WriteFile(r.configPath, []byte("not-json\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := run(); got != (RecoveryResult{Outcome: RecoveryAccepted, AcceptedCommit: accepted}) {
				t.Fatalf("result=%+v", got)
			}
			if r.read(t, OpenClawConfigFilename) != acceptedConfig {
				t.Fatal("the accepted config was not restored")
			}
		}
		if r.ran("rev-list") != 0 || r.ran("commit") != 0 || r.ran("push") != 0 {
			t.Fatalf("commands=%v", r.commands)
		}
	})
}

func recoveryValueAt(value any, path string) any {
	for _, key := range strings.Split(path, ".") {
		obj, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = obj[key]
	}
	return value
}
