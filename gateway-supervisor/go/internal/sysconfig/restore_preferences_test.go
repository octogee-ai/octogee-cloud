package sysconfig

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

func TestHeldRestoreRetainsOnlyCommittedMetadata(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	lookup := writeValidIsolatedEnv(t, root, "alice")
	repo := t.TempDir()
	git := localTestGitRunner()
	run := func(args ...string) string {
		t.Helper()
		out, ok := git(repo, args, "")
		if !ok {
			t.Fatal(args)
		}
		return out
	}
	run("init", "-b", "main")
	write := func(path, contents string) {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	id := "octogee-alice-coach"
	write(filepath.Join(repo, OpenClawConfigFilename), `{"agents":{"entries":{"octogee-alice-coach":{"name":"desired","timeoutSeconds":12,"workspace":"never import"}}},"cron":{"enabled":true}}`)
	write(filepath.Join(repo, SystemConfigMetadataFilename), `{"version":1}`)
	run("add", ".")
	run("-c", "user.email=test@example.com", "-c", "user.name=fixture", "commit", "--no-gpg-sign", "-m", "accepted")
	revision := run("rev-parse", "HEAD")
	if _, err := sysconfiglease.DisableSystemConfigWatch(t.Context(), root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(SystemConfigDir(root), 0700); err != nil {
		t.Fatal(err)
	}
	held := `{"agents":{"ownership":"explicit","entries":{"octogee-unmatched-route":{},"octogee-alice-coach":{"workspace":"local"}}},"cron":{"enabled":false}}`
	write(SystemConfigPath(root), held)
	opts := AuditOptions{OpenClawDir: root, LookupEnv: lookup, GitExec: func(cwd string, args []string, key string) (string, bool) {
		if args[0] == "ls-remote" || args[0] == "clone" {
			args = slices.Clone(args)
			args[1] = repo
		}
		return git(cwd, args, key)
	}}
	for range 2 {
		desired, err := ReadRestorePreferences("alice", revision, true, opts)
		if err != nil {
			t.Fatal(err)
		}
		applied, err := os.ReadFile(SystemConfigPath(root))
		if err != nil || string(applied) != held {
			t.Fatal("restore overwrote held policy")
		}
		omitted := []ConfigProjectionOmission{{Path: "agents.entries." + id + ".name", Reason: "target_rejected"}}
		patch, err := preferencePatch(desired, readTrackedConfigObject(held), []string{id}, true, omitted)
		if err != nil || !JSONEqual(patch, map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"timeoutSeconds": 12.0}}}}) {
			t.Fatal(patch, err)
		}
		if err := VerifyRestoredPreferences(desired, patch, []string{id}, true, omitted); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(SystemConfigDir(root), SystemConfigMetadataFilename), "drifted")
	if _, err := ReadRestorePreferences("alice", revision, true, opts); err == nil {
		t.Fatal("accepted changed metadata")
	}
}
