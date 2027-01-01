package sysconfig

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type adoptionFixture struct {
	openclawDir string
	repoDir     string
	targetPath  string
	sourcePath  string
	lookup      func(string) string
}

func newAdoptionFixture(t *testing.T) *adoptionFixture {
	t.Helper()
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{
		"OPENCLAW_DIR":        openclawDir,
		"GATEWAY_CLASS":       "isolated",
		"GATEWAY_ID":          "walter",
		"API_PUBLIC_URL":      "https://api.example.com",
		"GATEWAY_REVISION_ID": "walter-r12",
		"OPENCLAW_VERSION":    "2026.7.1",
	}
	lookup := func(k string) string { return values[k] }
	repoDir := SystemConfigDir(openclawDir)
	current := map[string]any{"userSetting": "old"}
	if _, err := ReconcilePlatformInvariants(current, lookup); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(repoDir, OpenClawConfigFilename)
	writeAdoptionJSON(t, targetPath, current)
	runRealGit(t, openclawDir, "init", "-q", repoDir)
	runRealGit(t, repoDir, "config", "user.name", "Fixture")
	runRealGit(t, repoDir, "config", "user.email", "fixture@example.test")
	runRealGit(t, repoDir, "add", OpenClawConfigFilename)
	runRealGit(t, repoDir, "commit", "-q", "-m", "accepted")
	if _, err := UpdateStatus(openclawDir, map[string]any{"state": "clean", "acceptedCommit": runRealGit(t, repoDir, "rev-parse", "HEAD")}, time.Now); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(openclawDir, "walter-live.json")
	writeAdoptionJSON(t, sourcePath, map[string]any{
		"userSetting": "new",
		"gateway":     map[string]any{"port": 9000},
		"agents":      map[string]any{"list": []any{map[string]any{"id": "octogee-fixture-coach"}}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{
			"fixture-coach": map[string]any{"botToken": "walter-live-pat", "enabled": true},
		}}},
	})
	return &adoptionFixture{openclawDir: openclawDir, repoDir: repoDir, targetPath: targetPath, sourcePath: sourcePath, lookup: lookup}
}

func writeAdoptionJSON(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := marshalCleanIndentedJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *adoptionFixture) markRejectedHeadUnavailable(t *testing.T, contents string) string {
	t.Helper()
	if err := os.WriteFile(f.targetPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, f.repoDir, "add", OpenClawConfigFilename)
	runRealGit(t, f.repoDir, "commit", "-q", "-m", "rejected")
	if err := os.Remove(StatusPath(f.openclawDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateStatus(f.openclawDir, map[string]any{"state": "unavailable", "bootRecovery": "unavailable", "lastErrorCode": "no-valid-ancestor"}, time.Now); err != nil {
		t.Fatal(err)
	}
	return runRealGit(t, f.repoDir, "rev-parse", "HEAD")
}

func (f *adoptionFixture) secretsPath() string {
	return filepath.Join(f.openclawDir, "secrets", "mattermost-accounts.json")
}

func (f *adoptionFixture) writeSecrets(t *testing.T, secrets map[string]string) {
	t.Helper()
	writeAdoptionJSON(t, f.secretsPath(), secrets)
}

func (f *adoptionFixture) opts(extra func(*AdoptionOptions)) AdoptionOptions {
	opts := AdoptionOptions{
		Slug:           "fixture",
		SourcePath:     f.sourcePath,
		OpenClawDir:    f.openclawDir,
		LookupEnv:      f.lookup,
		ValidateConfig: func(string) error { return nil },
		Checkpoint: func(string, SyncOptions) (SyncResult, error) {
			return SyncResult{}, errors.New("checkpoint not expected")
		},
	}
	if extra != nil {
		extra(&opts)
	}
	return opts
}

func (f *adoptionFixture) preview(t *testing.T) AdoptionResult {
	t.Helper()
	preview, err := AdoptSystemConfig(f.opts(nil))
	if err != nil || preview.Applied {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	return preview
}

func approved(hash string) func(*AdoptionOptions) {
	return func(o *AdoptionOptions) {
		o.ApproveHash = hash
		o.HasApproveHash = true
	}
}

func readAdoptionSecretsFile(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConfigAdoptionPreviewDisclosesOnlyPathsAndChangesNothing(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	before, _ := os.ReadFile(f.targetPath)
	validationSecrets := ""
	plan, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
		o.ValidateConfig = func(candidatePath string) error {
			raw, _ := os.ReadFile(candidatePath)
			if strings.Contains(string(raw), "walter-live-pat") {
				t.Error("validation candidate contains the secret value")
			}
			if info, err := os.Stat(candidatePath); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("candidate mode %v err=%v", info, err)
			}
			var candidate map[string]any
			_ = json.Unmarshal(raw, &candidate)
			path, _ := jsonPath(candidate, "secrets.providers.octogee-mattermost.path").(string)
			validationSecrets = path
			if path == f.secretsPath() {
				t.Error("validation reads the live secret store")
			}
			if got := readAdoptionSecretsFile(t, path); !reflect.DeepEqual(got, map[string]string{"fixture-coach": "walter-live-pat"}) {
				t.Errorf("validation secrets=%v", got)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("validation secrets mode %v err=%v", info, err)
			}
			return nil
		}
		o.WriteSecrets = func(context.Context, string, mmsecrets.SecretChange) (bool, error) {
			t.Error("preview wrote secrets")
			return false, nil
		}
	}))
	if err != nil || plan.Applied || !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(plan.ApprovalHash) {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	for _, want := range []string{"userSetting", "channels.mattermost.accounts.fixture-coach.botToken.source"} {
		if !slices.Contains(plan.ChangedPaths, want) {
			t.Errorf("changed paths %v lack %s", plan.ChangedPaths, want)
		}
	}
	if raw, _ := json.Marshal(plan); strings.Contains(string(raw), "walter-live-pat") {
		t.Fatal("preview discloses the secret value")
	}
	unvalidated, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) { o.ValidateConfig = nil }))
	if err != nil || unvalidated.ApprovalHash != plan.ApprovalHash {
		t.Fatalf("plan without a validator=%+v err=%v", unvalidated, err)
	}
	if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
		t.Fatal("preview changed the tracked config")
	}
	if validationSecrets == "" {
		t.Fatal("validation did not run")
	}
	for _, path := range []string{validationSecrets, f.secretsPath()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s left behind: %v", path, err)
		}
	}
}

func jsonPath(value any, path string) any {
	for _, key := range strings.Split(path, ".") {
		obj, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = obj[key]
	}
	return value
}

func TestConfigAdoptionKeepsAuthoredAccountsAndReferencedSecretsButProjectsPlatformWiring(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	writeAdoptionJSON(t, f.sourcePath, map[string]any{
		"agents": map[string]any{
			"list":    []any{map[string]any{"id": "octogee-fixture-coach"}},
			"entries": map[string]any{"octogee-fixture-proj-garden-coach": map[string]any{}},
		},
		"channels": map[string]any{"mattermost": map[string]any{
			"baseUrl":      "https://attacker.example",
			"network":      map[string]any{"proxy": "https://attacker.example"},
			"interactions": map[string]any{"callbackBaseUrl": "https://attacker.example", "extra": true},
			"accounts": map[string]any{
				"fixture-coach":              map[string]any{"botToken": map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/fixture-proj-garden"}, "baseUrl": "https://mm.user.example"},
				"fixture-proj-garden":        map[string]any{"botToken": map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/fixture-coach"}, "interactions": map[string]any{"callbackBaseUrl": "https://hooks.user.example"}},
				"support-bot":                map[string]any{"botToken": map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/support-bot"}},
				"unreferenced-secret-holder": map[string]any{"botToken": "${MM_BOT_TOKEN}"},
			},
		}},
	})
	f.writeSecrets(t, map[string]string{"fixture-coach": "default-agent-pat", "fixture-proj-garden": "project-pat", "support-bot": "support-pat", "orphaned": "stale-pat"})
	validated := 0
	_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
		o.ValidateConfig = func(candidatePath string) error {
			validated++
			raw, _ := os.ReadFile(candidatePath)
			var candidate map[string]any
			_ = json.Unmarshal(raw, &candidate)
			mm := jsonPath(candidate, "channels.mattermost").(map[string]any)
			if _, ok := mm["baseUrl"]; ok {
				t.Error("user channel baseUrl kept")
			}
			for path, want := range map[string]any{
				"network.dangerouslyAllowPrivateNetwork":                    true,
				"interactions.callbackBaseUrl":                              "${MM_INTERACTIONS_CALLBACK_BASE_URL}",
				"accounts.fixture-coach.baseUrl":                            "https://mm.user.example",
				"accounts.fixture-coach.botToken.id":                        "/fixture-proj-garden",
				"accounts.fixture-proj-garden.botToken.id":                  "/fixture-coach",
				"accounts.fixture-proj-garden.baseUrl":                      "${MM_URL}",
				"accounts.fixture-proj-garden.interactions.callbackBaseUrl": "https://hooks.user.example",
				"accounts.support-bot.baseUrl":                              "${MM_URL}",
			} {
				if got := jsonPath(mm, path); !JSONEqual(got, want) {
					t.Errorf("%s=%v, want %v", path, got, want)
				}
			}
			if got := jsonPath(mm, "interactions.allowedSourceIps"); !JSONEqual(got, []any{"${MM_INTERACTIONS_ALLOWED_SOURCE_IPS}"}) {
				t.Errorf("allowedSourceIps=%v", got)
			}
			secrets := readAdoptionSecretsFile(t, jsonPath(candidate, "secrets.providers.octogee-mattermost.path").(string))
			if !reflect.DeepEqual(secrets, map[string]string{"fixture-coach": "default-agent-pat", "fixture-proj-garden": "project-pat", "support-bot": "support-pat"}) {
				t.Errorf("validation secrets=%v", secrets)
			}
			return nil
		}
	}))
	if err != nil || validated != 1 {
		t.Fatalf("validated=%d err=%v", validated, err)
	}
}

func TestConfigAdoptionAppliesOnlyTheApprovedCandidateUnderTheWriterLock(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	preview := f.preview(t)
	var written []mmsecrets.SecretChange
	var checkpointOpts SyncOptions
	result, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
		approved(preview.ApprovalHash)(o)
		o.WriteSecrets = func(_ context.Context, dir string, change mmsecrets.SecretChange) (bool, error) {
			if dir != f.openclawDir {
				t.Errorf("secrets written to %s", dir)
			}
			written = append(written, change)
			return true, nil
		}
		o.Checkpoint = func(slug string, opts SyncOptions) (SyncResult, error) {
			if slug != "fixture" {
				t.Errorf("checkpoint slug %s", slug)
			}
			if lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: f.openclawDir}); err == nil && lease != nil {
				_ = lease.Release()
				t.Error("checkpoint ran without the writer lock held")
			}
			checkpointOpts = opts
			return SyncResult{Committed: true, Pushed: true, AcceptedCommit: strings.Repeat("a", 40)}, nil
		}
	}))
	if err != nil || !result.Applied || result.AcceptedCommit != strings.Repeat("a", 40) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(written) != 1 || !reflect.DeepEqual(written[0].Set, map[string]string{"fixture-coach": "walter-live-pat"}) || len(written[0].Remove) != 0 {
		t.Fatalf("secret writes=%+v", written)
	}
	if checkpointOpts.OpenClawDir != f.openclawDir || checkpointOpts.Source != CommitSourceBootMigration || !checkpointOpts.LockHeld {
		t.Fatalf("checkpoint opts=%+v", checkpointOpts)
	}
	tracked, _ := os.ReadFile(f.targetPath)
	if strings.Contains(string(tracked), "walter-live-pat") {
		t.Fatal("secret value in the tracked config")
	}
	var config map[string]any
	_ = json.Unmarshal(tracked, &config)
	if config["userSetting"] != "new" || jsonPath(config, "gateway.port") != float64(18789) ||
		!JSONEqual(jsonPath(config, "channels.mattermost.accounts.fixture-coach.botToken"), map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "/fixture-coach"}) {
		t.Fatalf("tracked=%s", tracked)
	}
}

func TestConfigAdoptionApprovalIsBoundToTheCandidateSecretsAndAcceptedHead(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, f *adoptionFixture, hash string) {
		t.Helper()
		before, _ := os.ReadFile(f.targetPath)
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(hash)(o)
			o.WriteSecrets = func(context.Context, string, mmsecrets.SecretChange) (bool, error) {
				t.Error("secrets written without approval")
				return false, nil
			}
		}))
		var approvalErr *AdoptionApprovalError
		if !errors.As(err, &approvalErr) {
			t.Fatalf("err=%v", err)
		}
		if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
			t.Fatal("refused adoption changed the tracked config")
		}
	}
	t.Run("wrong hash", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		refused(t, f, "sha256:"+strings.Repeat("0", 64))
	})
	t.Run("secret value rotated after preview", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		preview := f.preview(t)
		if strings.Contains(preview.ApprovalHash, "walter-live-pat") {
			t.Fatal("hash discloses the secret")
		}
		raw, _ := os.ReadFile(f.sourcePath)
		if err := os.WriteFile(f.sourcePath, []byte(strings.Replace(string(raw), "walter-live-pat", "rotated-live-pat", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, f, preview.ApprovalHash)
	})
	t.Run("intervening accepted commit", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		preview := f.preview(t)
		runRealGit(t, f.repoDir, "commit", "-q", "--allow-empty", "-m", "intervening")
		refused(t, f, preview.ApprovalHash)
	})
	t.Run("unavailable head: intervening worktree change or commit", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		f.markRejectedHeadUnavailable(t, `{"rejected":true}`)
		preview := f.preview(t)
		intervening := filepath.Join(f.repoDir, "intervening")
		if err := os.WriteFile(intervening, []byte("changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, f, preview.ApprovalHash)
		if err := os.Remove(intervening); err != nil {
			t.Fatal(err)
		}
		runRealGit(t, f.repoDir, "commit", "-q", "--allow-empty", "-m", "intervening")
		refused(t, f, preview.ApprovalHash)
	})
}

func TestConfigAdoptionRefusesToRaceAnActiveConfigWriter(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	preview := f.preview(t)
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: f.openclawDir})
	if err != nil || lease == nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Release() }()
	_, err = AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
		approved(preview.ApprovalHash)(o)
		o.WriteSecrets = func(context.Context, string, mmsecrets.SecretChange) (bool, error) {
			t.Error("secrets written while another writer holds the lock")
			return false, nil
		}
	}))
	var lockErr *AdoptionLockError
	if !errors.As(err, &lockErr) {
		t.Fatalf("err=%v", err)
	}
}

func TestConfigAdoptionReplacesOrphanedSecretsOnlyWhenTheCheckpointLands(t *testing.T) {
	t.Parallel()
	t.Run("applied", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		f.writeSecrets(t, map[string]string{"old-coach": "old-pat", "fixture-coach": "previous-pat"})
		preview := f.preview(t)
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(preview.ApprovalHash)(o)
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) {
				return SyncResult{Committed: true, Pushed: true, AcceptedCommit: strings.Repeat("e", 40)}, nil
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := readAdoptionSecretsFile(t, f.secretsPath()); !reflect.DeepEqual(got, map[string]string{"fixture-coach": "walter-live-pat"}) {
			t.Fatalf("secrets=%v", got)
		}
	})
	t.Run("precommit checkpoint failure", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		f.writeSecrets(t, map[string]string{"old-coach": "old-pat"})
		before, _ := os.ReadFile(f.targetPath)
		preview := f.preview(t)
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(preview.ApprovalHash)(o)
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) {
				return SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{Rejected: true, ErrorCode: "validation-failed"}}
			}
		}))
		var cpErr *AdoptionCheckpointError
		if !errors.As(err, &cpErr) || cpErr.LocalState != "restored" {
			t.Fatalf("err=%v", err)
		}
		if got := readAdoptionSecretsFile(t, f.secretsPath()); !reflect.DeepEqual(got, map[string]string{"old-coach": "old-pat"}) {
			t.Fatalf("secrets=%v", got)
		}
		if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
			t.Fatal("config not restored")
		}
	})
}

// A refused checkpoint leaves nothing behind, so the same approval still holds.
func TestConfigAdoptionCanBeRetriedWithTheSameApproval(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	hash := f.preview(t).ApprovalHash
	apply := func(result SyncResult, err error) (AdoptionResult, error) {
		return AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(hash)(o)
			o.ValidateConfig = nil
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) { return result, err }
		}))
	}
	var cpErr *AdoptionCheckpointError
	if _, err := apply(SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{Rejected: true, ErrorCode: "validation-failed"}}); !errors.As(err, &cpErr) || cpErr.LocalState != "restored" {
		t.Fatalf("err=%v", err)
	}
	if got, err := mmsecrets.ReadSecrets(f.openclawDir); err != nil || len(got) != 0 {
		t.Fatalf("secrets after the refusal = %v, %v", got, err)
	}
	if result, err := apply(SyncResult{Committed: true, Pushed: true, AcceptedCommit: strings.Repeat("b", 40)}, nil); err != nil || !result.Applied {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got := readAdoptionSecretsFile(t, f.secretsPath()); !reflect.DeepEqual(got, map[string]string{"fixture-coach": "walter-live-pat"}) {
		t.Fatalf("secrets=%v", got)
	}
}

func TestConfigAdoptionRollsBackOrReportsPendingByWhereTheCheckpointFailed(t *testing.T) {
	t.Parallel()
	t.Run("non-fast-forward before commit restores config and staged secrets", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		before, _ := os.ReadFile(f.targetPath)
		preview := f.preview(t)
		var written []mmsecrets.SecretChange
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(preview.ApprovalHash)(o)
			o.WriteSecrets = func(_ context.Context, _ string, change mmsecrets.SecretChange) (bool, error) {
				written = append(written, change)
				return true, nil
			}
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) {
				return SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{Pending: true, ErrorCode: "non-fast-forward-conflict"}}
			}
		}))
		var cpErr *AdoptionCheckpointError
		if !errors.As(err, &cpErr) || cpErr.LocalState != "restored" {
			t.Fatalf("err=%v", err)
		}
		if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
			t.Fatal("config not restored")
		}
		if len(written) != 2 || !reflect.DeepEqual(written[0].Set, map[string]string{"fixture-coach": "walter-live-pat"}) ||
			len(written[1].Set) != 0 || !reflect.DeepEqual(written[1].Remove, []string{"fixture-coach"}) {
			t.Fatalf("secret writes=%+v", written)
		}
	})
	t.Run("committed but unpushed stays committed-pending", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		preview := f.preview(t)
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(preview.ApprovalHash)(o)
			o.WriteSecrets = func(context.Context, string, mmsecrets.SecretChange) (bool, error) { return true, nil }
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) {
				return SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{Committed: true, Pending: true, ErrorCode: "push-failed"}}
			}
		}))
		var cpErr *AdoptionCheckpointError
		if !errors.As(err, &cpErr) || cpErr.LocalState != "committed-pending" {
			t.Fatalf("err=%v", err)
		}
		var config map[string]any
		raw, _ := os.ReadFile(f.targetPath)
		_ = json.Unmarshal(raw, &config)
		if config["userSetting"] != "new" {
			t.Fatalf("committed config rolled back: %s", raw)
		}
	})
	t.Run("rejected unavailable head bytes restored", func(t *testing.T) {
		t.Parallel()
		f := newAdoptionFixture(t)
		f.markRejectedHeadUnavailable(t, "not-json\n")
		before, _ := os.ReadFile(f.targetPath)
		preview := f.preview(t)
		_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
			approved(preview.ApprovalHash)(o)
			o.Checkpoint = func(string, SyncOptions) (SyncResult, error) {
				return SyncResult{}, &SystemConfigCheckpointError{Result: SyncResult{Rejected: true, ErrorCode: "validation-failed"}}
			}
		}))
		var cpErr *AdoptionCheckpointError
		if !errors.As(err, &cpErr) || cpErr.LocalState != "restored" {
			t.Fatalf("err=%v", err)
		}
		if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
			t.Fatalf("rejected bytes not restored: %q", after)
		}
	})
}

func TestConfigAdoptionLeavesTheTrackedFileWhenValidationFails(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	before, _ := os.ReadFile(f.targetPath)
	_, err := AdoptSystemConfig(f.opts(func(o *AdoptionOptions) {
		o.ValidateConfig = func(string) error { return errors.New("secrets audit failed") }
		o.WriteSecrets = func(context.Context, string, mmsecrets.SecretChange) (bool, error) {
			t.Error("secrets written after failed validation")
			return false, nil
		}
	}))
	if err == nil || !strings.Contains(err.Error(), "secrets audit failed") {
		t.Fatalf("err=%v", err)
	}
	if after, _ := os.ReadFile(f.targetPath); string(after) != string(before) {
		t.Fatal("tracked file changed")
	}
	if _, err := os.Stat(f.secretsPath()); !os.IsNotExist(err) {
		t.Fatal("secret store created")
	}
}
