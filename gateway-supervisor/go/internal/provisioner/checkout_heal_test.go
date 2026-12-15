package provisioner

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

type healFixture struct {
	l         *LifecycleService
	snap      *BrokerUserSnapshot
	workspace string
	meta      string
	git       func(string, ...string) string
	logs      []string
	id        string
	fixture   string
}

func newHealFixture(t *testing.T) *healFixture {
	t.Helper()
	srv, git, fixture, id := checkoutFixture(t)
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &healFixture{git: git, id: id, fixture: fixture}
	f.l = &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup}), Log: func(s string) { f.logs = append(f.logs, s) }}
	f.l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	f.snap = &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-only"}
	f.workspace = filepath.Join(f.l.CustomersDir, "alice")
	f.meta = f.l.metadataPath("alice", "")
	return f
}

func (f *healFixture) mount(t *testing.T) {
	t.Helper()
	if _, err := f.l.ensureWorkspaceCheckouts(context.Background(), f.snap); err != nil {
		t.Fatal(err)
	}
}

func (f *healFixture) quarantined(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.l.OpenClawDir, "git-metadata-quarantine", "alice"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (f *healFixture) assertHealed(t *testing.T) {
	t.Helper()
	if !f.l.hasCanonicalWorkspace(context.Background(), "alice") {
		t.Fatal("workspace checkout is not canonical")
	}
	if data, err := os.ReadFile(filepath.Join(f.workspace, "content")); err != nil || string(data) != "test" {
		t.Fatalf("tracked file: %q %v", data, err)
	}
	if out := f.git(f.workspace, "status", "--porcelain", "--untracked-files=no"); out != "" {
		t.Fatalf("checkout differs from its source: %s", out)
	}
	if _, err := os.Lstat(f.meta + ".octogee-refresh-required"); !os.IsNotExist(err) {
		t.Fatal("refresh marker left behind")
	}
	before, err := os.Lstat(f.meta)
	if err != nil {
		t.Fatal(err)
	}
	quarantined := f.quarantined(t)
	f.mount(t)
	after, err := os.Lstat(f.meta)
	if err != nil || !os.SameFile(before, after) || len(f.quarantined(t)) != len(quarantined) {
		t.Fatal("second mount after healing was not a no-op")
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutHealsForeignPointer(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	pointer := filepath.Join(f.workspace, ".git")
	if err := os.Chmod(pointer, 0644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, pointer, "gitdir: /elsewhere\n")
	f.mount(t)
	if data, _ := os.ReadFile(pointer); string(data) != "gitdir: "+f.meta+"\n" {
		t.Fatalf("pointer not restored: %q", data)
	}
	if len(f.quarantined(t)) != 1 {
		t.Fatalf("foreign pointer not quarantined: %v", f.quarantined(t))
	}
	f.assertHealed(t)
}

func TestCheckoutHealsMetadataWithoutPointer(t *testing.T) {
	f := newHealFixture(t)
	if err := os.MkdirAll(filepath.Join(f.meta, "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.meta, "HEAD"), "ref: refs/heads/stale\n")
	f.mount(t)
	if len(f.quarantined(t)) != 1 {
		t.Fatalf("stale metadata not quarantined: %v", f.quarantined(t))
	}
	f.assertHealed(t)
}

func TestCheckoutHealsInterruptedClone(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	for _, path := range []string{filepath.Join(f.workspace, ".git"), f.meta + ".octogee-trusted-v3", filepath.Join(f.workspace, "content")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(f.workspace, "local"), "local work")
	f.mount(t)
	if data, err := os.ReadFile(filepath.Join(f.workspace, "local")); err != nil || string(data) != "local work" {
		t.Fatal("lost user files")
	}
	f.assertHealed(t)
}

func TestCheckoutHealsMissingMetadata(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	if err := os.RemoveAll(f.meta); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.workspace, "content"), "unsaved")
	f.mount(t)
	if data, _ := os.ReadFile(filepath.Join(f.workspace, "content")); string(data) != "unsaved" {
		t.Fatal("healing replaced user work")
	}
	if out := f.git(f.workspace, "status", "--porcelain", "--untracked-files=no"); out != "M content" {
		t.Fatalf("user change not visible against the canonical source: %q", out)
	}
	writeFile(t, filepath.Join(f.workspace, "content"), "test")
	f.assertHealed(t)
}

func TestCheckoutHealsMismatchedReceipt(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	receipt := f.meta + ".octogee-trusted-v3"
	if err := os.Chmod(receipt, 0600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, receipt, "octogee-customer-git-v3\ngitea:other\n")
	f.mount(t)
	if len(f.quarantined(t)) != 3 {
		t.Fatalf("metadata, receipt and pointer not quarantined: %v", f.quarantined(t))
	}
	f.assertHealed(t)
}

func TestCheckoutHealsInterruptedHealing(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	for _, path := range []string{filepath.Join(f.workspace, ".git"), f.meta + ".octogee-trusted-v3"} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(f.meta); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.meta+".octogee-refresh-required", "octogee-customer-git-v3\n")
	f.mount(t)
	f.assertHealed(t)
}

func TestCheckoutQuarantinesInTreeGitDirectory(t *testing.T) {
	f := newHealFixture(t)
	f.mount(t)
	pointer := filepath.Join(f.workspace, ".git")
	for _, path := range []string{pointer, f.meta + ".octogee-trusted-v3", f.meta} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pointer, "refs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pointer, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pointer, "refs", "link")); err != nil {
		t.Fatal(err)
	}
	f.mount(t)
	quarantined := f.quarantined(t)
	if len(quarantined) != 1 {
		t.Fatalf("in-tree metadata not quarantined: %v", quarantined)
	}
	root := filepath.Join(f.l.OpenClawDir, "git-metadata-quarantine")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if target, err := os.Readlink(path); err != nil || target != outside {
				t.Errorf("symlink changed: %s", path)
			}
		case info.IsDir() && info.Mode().Perm() != 0700, !info.IsDir() && info.Mode().Perm() != 0600:
			t.Errorf("%s has mode %v", strings.TrimPrefix(path, root), info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("followed a symlink in the quarantined tree")
	}
	f.assertHealed(t)
}

func TestChangedProjectSourceFailsOnlyThatProject(t *testing.T) {
	f := newHealFixture(t)
	f.snap.ProjectCheckoutScope = "workspace-and-projects"
	f.snap.Projects = []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "github_checkpoint_" + f.id}}
	f.mount(t)
	app := filepath.Join(f.workspace, "projects", "app")
	writeFile(t, filepath.Join(app, "content"), "app work")
	f.snap.Projects = []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "other"}, {ProjectSlug: "docs", GiteaRepoName: "workspace"}}
	f.mount(t)
	if data, _ := os.ReadFile(filepath.Join(app, "content")); string(data) != "app work" {
		t.Fatal("changed project lost its work")
	}
	if f.git(filepath.Join(f.workspace, "projects", "docs"), "status", "--porcelain") != "" {
		t.Fatal("other project did not mount")
	}
	if len(f.logs) != 1 || !strings.HasPrefix(f.logs[0], "[restore:alice/app] ⚠ project clone failed (non-fatal): ") || !strings.Contains(f.logs[0], "checkout source changed") {
		t.Fatalf("changed project not reported: %q", f.logs)
	}
}

func (f *healFixture) projectFixture(t *testing.T, id *int64) string {
	t.Helper()
	f.snap.ProjectCheckoutScope = "workspace-and-projects"
	f.snap.Projects = []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "workspace", GiteaRepoID: id}}
	f.mount(t)
	return filepath.Join(f.workspace, "projects", "app")
}

func (f *healFixture) setAside(t *testing.T) []string {
	t.Helper()
	root := filepath.Join(f.l.OpenClawDir, "git-worktree-quarantine", "alice")
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var contents []string
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(root, e.Name(), "content"))
		contents = append(contents, string(data))
	}
	return contents
}

func (f *healFixture) assertFreshProject(t *testing.T, app string) {
	t.Helper()
	if data, _ := os.ReadFile(filepath.Join(app, "content")); string(data) != "test" {
		t.Fatalf("project kept the old tree: %q", data)
	}
	if f.git(app, "status", "--porcelain") != "" {
		t.Fatal("project differs from its source")
	}
	meta := f.l.metadataPath("alice", "app")
	before, err := os.Lstat(meta)
	if err != nil {
		t.Fatal(err)
	}
	f.mount(t)
	if after, err := os.Lstat(meta); err != nil || !os.SameFile(before, after) || len(f.setAside(t)) != 1 {
		t.Fatal("second mount after setting the checkout aside was not a no-op")
	}
}

func TestProjectWithRepositoryIDAndMissingMetadataIsSetAside(t *testing.T) {
	f := newHealFixture(t)
	id := int64(7)
	app := f.projectFixture(t, &id)
	if err := os.RemoveAll(f.l.metadataPath("alice", "app")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(app, "content"), "old repository work")
	f.mount(t)
	if got := f.setAside(t); len(got) != 1 || got[0] != "old repository work" {
		t.Fatalf("old tree not set aside: %q", got)
	}
	if len(f.logs) != 1 || !strings.Contains(f.logs[0], "PROJECT_REPOSITORY_REPLACED alice/app") {
		t.Fatalf("replacement not reported: %q", f.logs)
	}
	f.assertFreshProject(t, app)
}

func TestProjectWithForeignRemoteAndNoReceiptIsSetAside(t *testing.T) {
	f := newHealFixture(t)
	app := f.projectFixture(t, nil)
	meta := f.l.metadataPath("alice", "app")
	if err := os.Remove(meta + ".octogee-trusted-v3"); err != nil {
		t.Fatal(err)
	}
	f.git(app, "config", "--file", filepath.Join(meta, "config"), "remote.origin.url", "https://example.invalid/other.git")
	writeFile(t, filepath.Join(app, "content"), "other repository work")
	f.mount(t)
	if got := f.setAside(t); len(got) != 1 || got[0] != "other repository work" {
		t.Fatalf("foreign tree not set aside: %q", got)
	}
	f.assertFreshProject(t, app)
}

func TestProjectWithCanonicalRemoteAndGarbledReceiptKeepsTree(t *testing.T) {
	f := newHealFixture(t)
	app := f.projectFixture(t, nil)
	receipt := f.l.metadataPath("alice", "app") + ".octogee-trusted-v3"
	if err := os.Chmod(receipt, 0600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, receipt, "garbled\n")
	writeFile(t, filepath.Join(app, "content"), "unsaved")
	f.mount(t)
	if data, _ := os.ReadFile(filepath.Join(app, "content")); string(data) != "unsaved" {
		t.Fatal("repair replaced user work")
	}
	if len(f.setAside(t)) != 0 || readCheckoutFile(receipt) != "octogee-customer-git-v3\ngitea:workspace\n" {
		t.Fatal("canonical checkout was not repaired in place")
	}
}

func TestProjectRepairInterruptedAfterMetadataSetAsideKeepsTree(t *testing.T) {
	f := newHealFixture(t)
	id := int64(7)
	app := f.projectFixture(t, &id)
	meta := f.l.metadataPath("alice", "app")
	for _, path := range []string{filepath.Join(app, ".git"), meta + ".octogee-trusted-v3", meta} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, meta+".octogee-refresh-required", "octogee-customer-git-v3\n")
	writeFile(t, filepath.Join(app, "content"), "unsaved")
	f.mount(t)
	if data, _ := os.ReadFile(filepath.Join(app, "content")); string(data) != "unsaved" || len(f.setAside(t)) != 0 || len(f.logs) != 0 {
		t.Fatalf("interrupted repair was treated as a replaced repository: %q %q", data, f.logs)
	}
	if !f.l.canonicalCheckout(context.Background(), "alice", "app", "gitea:workspace@7", f.l.LookupEnv("GITEA_URL")+"/alice/workspace.git") {
		t.Fatal("project checkout is not canonical")
	}
}

func TestProjectWithInTreeGitAndMissingMetadataIsSetAside(t *testing.T) {
	f := newHealFixture(t)
	app := f.projectFixture(t, nil)
	meta := f.l.metadataPath("alice", "app")
	for _, path := range []string{filepath.Join(app, ".git"), meta + ".octogee-trusted-v3", meta} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(app, ".git", "refs"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(app, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(app, "content"), "unknown repository work")
	f.mount(t)
	if got := f.setAside(t); len(got) != 1 || got[0] != "unknown repository work" {
		t.Fatalf("tree with its own .git not set aside: %q", got)
	}
	if len(f.logs) != 1 || !strings.Contains(f.logs[0], "alice/app: checkout metadata is missing and the checkout carries its own .git") {
		t.Fatalf("set-aside not reported: %q", f.logs)
	}
	f.assertFreshProject(t, app)
}
