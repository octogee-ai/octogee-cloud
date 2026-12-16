package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f *healFixture) checkpointProject(t *testing.T) string {
	t.Helper()
	f.snap.ProjectCheckoutScope = "workspace-and-projects"
	f.snap.Projects = []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "github_checkpoint_" + f.id}}
	f.mount(t)
	app := filepath.Join(f.workspace, "projects", "app")
	writeFile(t, filepath.Join(app, "local"), "old source work")
	return app
}

func (f *healFixture) canonical(slug, project, source, repo string) bool {
	return f.l.canonicalCheckout(context.Background(), slug, project, source, f.l.LookupEnv("GITEA_URL")+"/alice/"+repo+".git")
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestChangedProjectSourceSwitchesCheckout(t *testing.T) {
	f := newHealFixture(t)
	app := f.checkpointProject(t)
	f.snap.Projects[0].GiteaRepoName = "workspace"
	f.mount(t)
	if !f.canonical("alice", "app", "gitea:workspace", "workspace") || f.git(app, "status", "--porcelain") != "" || f.git(app, "branch", "--show-current") != "main" {
		t.Fatal("project not switched to its new source")
	}
	aside := dirNames(t, filepath.Join(f.l.OpenClawDir, "git-worktree-quarantine", "alice"))
	if len(aside) != 1 {
		t.Fatalf("old tree not set aside: %v", aside)
	}
	if data, _ := os.ReadFile(filepath.Join(f.l.OpenClawDir, "git-worktree-quarantine", "alice", aside[0], "local")); string(data) != "old source work" {
		t.Fatal("old tree lost its work")
	}
	if backups := dirNames(t, filepath.Join(f.l.OpenClawDir, "git-metadata-source-switch-backups", "alice")); len(backups) != 1 {
		t.Fatalf("old metadata not kept: %v", backups)
	}
	if left := dirNames(t, filepath.Join(f.workspace, "projects", ".octogee-state")); len(left) != 0 {
		t.Fatalf("switch staging left behind: %v", left)
	}
	if len(f.logs) != 1 || !strings.Contains(f.logs[0], "Switched alice/app to gitea:workspace") {
		t.Fatalf("switch not reported: %q", f.logs)
	}
	before, err := os.Lstat(f.l.metadataPath("alice", "app"))
	if err != nil {
		t.Fatal(err)
	}
	f.mount(t)
	if after, err := os.Lstat(f.l.metadataPath("alice", "app")); err != nil || !os.SameFile(before, after) || len(f.logs) != 1 {
		t.Fatal("second mount after the switch was not a no-op")
	}
}

func TestChangedProjectSourceRollsBackWhenTheSwapFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop root")
	}
	f := newHealFixture(t)
	app := f.checkpointProject(t)
	meta := f.l.metadataPath("alice", "app")
	if err := os.Chmod(meta, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(meta, 0700) })
	f.snap.Projects[0].GiteaRepoName = "workspace"
	f.mount(t)
	if data, _ := os.ReadFile(filepath.Join(app, "local")); string(data) != "old source work" {
		t.Fatal("failed switch lost the old tree")
	}
	if !f.canonical("alice", "app", "gitea:github_checkpoint_"+f.id, "github_checkpoint_"+f.id) {
		t.Fatal("failed switch did not restore the old checkout")
	}
	if aside := dirNames(t, filepath.Join(f.l.OpenClawDir, "git-worktree-quarantine", "alice")); len(aside) != 0 {
		t.Fatalf("failed switch left the tree aside: %v", aside)
	}
	if left := dirNames(t, filepath.Join(f.workspace, "projects", ".octogee-state")); len(left) != 0 {
		t.Fatalf("failed switch left staging behind: %v", left)
	}
	if len(f.logs) != 1 || !strings.HasPrefix(f.logs[0], "[restore:alice/app] ⚠ project clone failed (non-fatal): ") || !strings.Contains(f.logs[0], "checkout source changed") {
		t.Fatalf("failed switch not reported: %q", f.logs)
	}
	if err := os.Chmod(meta, 0700); err != nil {
		t.Fatal(err)
	}
	f.logs = nil
	f.mount(t)
	if !f.canonical("alice", "app", "gitea:workspace", "workspace") {
		t.Fatal("switch did not succeed once the swap could run")
	}
}
