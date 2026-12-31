package provisioner

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
)

const checkoutProjectID = "0123456789abcdef0123456789abcdef"

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

var checkoutTemplate struct {
	sync.Mutex
	files fstest.MapFS
}

// checkoutRepositories copies one repository and its two bare clones into root.
// They are built once: every test gets files of its own to change.
func checkoutRepositories(t *testing.T, root string) {
	t.Helper()
	checkoutTemplate.Lock()
	defer checkoutTemplate.Unlock()
	if checkoutTemplate.files == nil {
		dir := t.TempDir()
		fixture := filepath.Join(dir, "fixture")
		gitIn(t, dir, "init", "-b", "main", fixture)
		if err := os.WriteFile(filepath.Join(fixture, "content"), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, fixture, "add", "content")
		gitIn(t, fixture, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-m", "fixture")
		gitIn(t, fixture, "branch", "octogee-"+checkoutProjectID)
		for _, repo := range []string{"workspace", "github_checkpoint_" + checkoutProjectID} {
			bare := filepath.Join(dir, "alice", repo+".git")
			gitIn(t, dir, "clone", "--bare", fixture, bare)
			gitIn(t, bare, "update-server-info")
		}
		files := fstest.MapFS{}
		if err := fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil || name == "." {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			file := &fstest.MapFile{Mode: info.Mode()}
			if !d.IsDir() {
				file.Data, err = os.ReadFile(filepath.Join(dir, name))
			}
			files[name] = file
			return err
		}); err != nil {
			t.Fatal(err)
		}
		checkoutTemplate.files = files
	}
	if err := os.CopyFS(root, checkoutTemplate.files); err != nil {
		t.Fatal(err)
	}
}

func checkoutFixture(t *testing.T) (*httptest.Server, func(string, ...string) string, string, string) {
	t.Helper()
	root := t.TempDir()
	checkoutRepositories(t, root)
	git := func(dir string, args ...string) string {
		t.Helper()
		return gitIn(t, dir, args...)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic fixture" {
			t.Error("missing broker authorization")
			w.WriteHeader(403)
			return
		}
		http.FileServer(http.Dir(root)).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, git, filepath.Join(root, "fixture"), checkoutProjectID
}

func checkoutService(t *testing.T, srv *httptest.Server) *LifecycleService {
	t.Helper()
	dir, canonicalErr := filepath.EvalSymlinks(t.TempDir())
	if canonicalErr != nil {
		t.Fatal(canonicalErr)
	}
	return checkoutServiceAt(srv.URL, dir)
}

func checkoutServiceAt(remote, dir string) *LifecycleService {
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return remote
		}
		return ""
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: remote, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
	return l
}

func TestBrokeredCheckout(t *testing.T) {
	srv, git, fixture, id := checkoutFixture(t)
	ctx := context.Background()
	l := checkoutService(t, srv)
	workspace := filepath.Join(l.CustomersDir, "alice")
	if err := os.MkdirAll(filepath.Join(workspace, "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "content"), []byte("local edits"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{{ProjectSlug: "app", GiteaRepoName: "github_checkpoint_" + id}, {ProjectSlug: "pending", GiteaRepoName: "pending", ProvisioningState: "provisioning"}}}
	if _, err := l.ensureWorkspaceCheckouts(ctx, snap); err == nil || !strings.Contains(err.Error(), "would overwrite") {
		t.Fatalf("collision: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "content")); err != nil || string(data) != "local edits" {
		t.Fatal("lost user files")
	}
	if err := os.Rename(filepath.Join(workspace, "content"), filepath.Join(workspace, "local")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := l.ensureWorkspaceCheckouts(ctx, snap); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(workspace, "projects", "app")
	if !l.hasCanonicalWorkspace(ctx, "alice") || git(project, "branch", "--show-current") != "octogee-"+id || git(workspace, "status", "--porcelain", "--untracked-files=no") != "" {
		t.Fatal("incorrect workspace checkout")
	}
	if _, err := os.Stat(filepath.Join(workspace, "projects", "pending")); !os.IsNotExist(err) {
		t.Fatal("pending project was mounted")
	}
	if strings.Contains(git(project, "config", "--local", "--list"), "Basic fixture") {
		t.Fatal("persisted broker header")
	}
	for range 2 {
		if err := octoproject.PrepareAssets(ctx, nil, nil, l.CustomersDir, "alice", "app", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "projects", ".octogee-state", "app.json")); err != nil {
		t.Fatal(err)
	}
	l.GatewayID, l.Runtime = "gw-fixture", NewRuntimeTracker()
	fenced := true
	snap.UID, snap.GatewayID, snap.RepoURL, snap.RuntimeMutationFenced = "uid", l.GatewayID, srv.URL, &fenced
	snap.RestoreAuthority = &RestoreAuthority{UID: snap.UID, GatewayID: l.GatewayID, Slug: "alice", MigrationID: "migration", FreshRuntimeStores: true, Phase: "dispatched"}
	sha := git(fixture, "rev-parse", "HEAD")
	commits := map[string]string{"workspace": sha, snap.Projects[0].GiteaRepoName: sha}
	check := func() error { return nil }
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err != nil {
		t.Fatal(err)
	}
	commits["pending"] = sha
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err == nil {
		t.Fatal("accepted pending project")
	}
	delete(commits, "pending")
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, func() error { return context.Canceled }); err == nil {
		t.Fatal("accepted stale authority")
	}
	l.Runtime.MarkMounted("alice")
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err != nil {
		t.Fatal(err)
	}
	commits["workspace"] = strings.Repeat("0", 40)
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err == nil {
		t.Fatal("accepted different HEAD")
	}
	commits["workspace"] = sha
	if err := os.WriteFile(filepath.Join(workspace, "content"), []byte("new work"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.restoreCommittedWorkspace(ctx, snap, commits, check); err == nil {
		t.Fatal("accepted dirty workspace")
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "content")); err != nil || string(data) != "new work" {
		t.Fatal("restore changed uncommitted work")
	}
	snap.Projects[0].GiteaRepoName = "other"
	var logged []string
	l.Log = func(s string) { logged = append(logged, s) }
	if pending, err := l.ensureWorkspaceCheckouts(ctx, snap); err != nil || !slices.Equal(pending, []string{"app"}) || len(logged) != 1 || !strings.Contains(logged[0], "checkout source changed") {
		t.Fatalf("a changed source must leave the project pending: %v %v %q", pending, err, logged)
	}
}

func TestCheckoutGuards(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "alice")); err != nil {
		t.Fatal(err)
	}
	if checkoutDirectory(filepath.Join(dir, "alice")) == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if checkCheckoutSize(2, dir) == nil {
		t.Fatal("ignored total budget")
	}
}

func TestRestoreTrackedRuntimeMarkersWithUninitializedGitlink(t *testing.T) {
	srv, git, fixture, _ := checkoutFixture(t)
	remote := filepath.Join(filepath.Dir(fixture), "alice", "workspace.git")
	if err := os.MkdirAll(filepath.Join(fixture, ".system"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{MigratingInPinFile, MountedMarkerFile} {
		if err := os.WriteFile(filepath.Join(fixture, rel), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// This gitlink names a child commit absent from the workspace object store.
	const oid = "1234567890123456789012345678901234567890"
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("workspace restore contacted the submodule remote")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer child.Close()
	git(fixture, "config", "-f", ".gitmodules", "submodule.child.path", "vendor/child")
	git(fixture, "config", "-f", ".gitmodules", "submodule.child.url", child.URL+"/child.git")
	git(fixture, "add", ".system", ".gitmodules")
	git(fixture, "update-index", "--add", "--cacheinfo", "160000,"+oid+",vendor/child", "--cacheinfo", "160000,"+oid+",undeclared")
	git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-m", "add tracked state")
	git(fixture, "push", remote, "main")
	git(remote, "update-server-info")
	l := checkoutService(t, srv)
	workspace := filepath.Join(l.CustomersDir, "alice")
	pin := filepath.Join(workspace, MigratingInPinFile)
	if err := WriteMigratingInPin(l.CustomersDir, "alice", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}
	sha := git(fixture, "rev-parse", "HEAD")
	for range 2 {
		if _, err = l.ensureWorkspaceCheckouts(t.Context(), &BrokerUserSnapshot{Slug: "alice"}); err != nil {
			t.Fatal(err)
		}
		if HasMountedMarker(l.CustomersDir, "alice") {
			t.Fatal("cloned a stale mount marker")
		}
		if after, e := os.Stat(pin); e != nil || !os.SameFile(before, after) {
			t.Fatal("replaced migration pin")
		}
		if err = l.restoreCheckout(t.Context(), "alice", "", "workspace", sha, false, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err = WriteMountedMarker(l.CustomersDir, "alice"); err != nil {
		t.Fatal(err)
	}
	if err = clearMigratingInPin(l.CustomersDir, "alice"); err != nil {
		t.Fatal(err)
	}
	if err = l.restoreCheckout(t.Context(), "alice", "", "workspace", sha, true, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"vendor/child", "undeclared"} {
		if got := git(workspace, "ls-files", "--stage", "--", path); got != "160000 "+oid+" 0\t"+path {
			t.Fatalf("restored gitlink %q", got)
		}
		if entries, err := os.ReadDir(filepath.Join(workspace, path)); err != nil || len(entries) != 0 {
			t.Fatalf("expected empty %s, got %d entries, %v", path, len(entries), err)
		}
	}
	if strings.Contains(git(workspace, "config", "--local", "--list"), "submodule.") {
		t.Fatal("restored a submodule configuration")
	}
	if _, err := os.Lstat(filepath.Join(l.metadataPath("alice", ""), "modules")); !os.IsNotExist(err) {
		t.Fatalf("unexpected submodule metadata: %v", err)
	}
}

func TestRestoreRefusesNonEmptyRuntimeMarker(t *testing.T) {
	srv, git, fixture, _ := checkoutFixture(t)
	if err := os.MkdirAll(filepath.Join(fixture, ".system"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, MountedMarkerFile), []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	git(fixture, "add", ".system")
	git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-m", "nonempty marker")
	stage := t.TempDir()
	git(stage, "clone", "--no-checkout", fixture, ".")
	if err := checkoutService(t, srv).populateWorkspace(t.Context(), stage); err == nil || !strings.Contains(err.Error(), "unexpected runtime marker") {
		t.Fatalf("expected marker rejection, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stage, ".system")); !os.IsNotExist(err) {
		t.Fatalf("materialized a marker before rejection: %v", err)
	}
}

func legacyMarkerFixture(t *testing.T) (*LifecycleService, func(string, ...string) string, string, string) {
	t.Helper()
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	srv, git, fixture, _ := checkoutFixture(t)
	remote := filepath.Join(filepath.Dir(fixture), "alice", "workspace.git")
	if err := os.MkdirAll(filepath.Join(fixture, ".system"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, MigratingInPinFile), nil, 0600); err != nil {
		t.Fatal(err)
	}
	git(fixture, "add", MigratingInPinFile)
	git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "legacy")
	git(fixture, "push", remote, "main")
	git(remote, "update-server-info")
	l := checkoutService(t, srv)
	dir := filepath.Join(l.CustomersDir, "alice")
	if err := WriteMigratingInPin(l.CustomersDir, "alice", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ensureWorkspaceCheckouts(t.Context(), &BrokerUserSnapshot{Slug: "alice"}); err != nil {
		t.Fatal(err)
	}
	return l, git, fixture, dir
}

func TestFastForwardRetiresOnlyLegacyMarkers(t *testing.T) {
	l, git, fixture, dir := legacyMarkerFixture(t)
	write := func(dir, path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() {
		t.Helper()
		git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "legacy edit")
	}
	pin := filepath.Join(dir, MigratingInPinFile)
	before, err := os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}
	original := git(dir, "rev-parse", "HEAD")
	restore := func(want bool) {
		t.Helper()
		git(dir, "fetch", "--no-recurse-submodules", fixture, "+refs/heads/main:refs/remotes/origin/main")
		sha := git(fixture, "rev-parse", "HEAD")
		err := l.restoreCheckout(t.Context(), "alice", "", "workspace", sha, false, func() error { return nil })
		if want != (err == nil) {
			t.Fatalf("restore accepted=%v, want %v: %v", err == nil, want, err)
		}
		head := original
		if want {
			head = sha
		}
		if git(dir, "rev-parse", "HEAD") != head || git(dir, "status", "--porcelain", "--untracked-files=no") != "" {
			t.Fatal("unexpected HEAD or staged changes")
		}
		if after, e := os.Stat(pin); e != nil || !os.SameFile(before, after) || after.ModTime() != before.ModTime() || HasMountedMarker(l.CustomersDir, "alice") {
			t.Fatal("live runtime markers changed")
		}
	}
	write(fixture, MigratingInPinFile, "unexpected")
	git(fixture, "add", MigratingInPinFile)
	commit()
	restore(false)
	git(fixture, "rm", "--cached", MigratingInPinFile)
	write(fixture, MountedMarkerFile, "")
	git(fixture, "add", MountedMarkerFile)
	commit()
	restore(false)
	git(fixture, "rm", "--cached", MountedMarkerFile)
	write(fixture, "incoming", "remote")
	write(fixture, "content", "updated")
	git(fixture, "add", "incoming", "content")
	commit()
	write(dir, "incoming", "local")
	restore(false)
	if data, err := os.ReadFile(filepath.Join(dir, "incoming")); err != nil || string(data) != "local" {
		t.Fatal("lost local content")
	}
	if err := os.Rename(filepath.Join(dir, "incoming"), filepath.Join(dir, "preserved")); err != nil {
		t.Fatal(err)
	}
	write(dir, MigratingInPinFile, "unrecognized")
	before, err = os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}
	restore(false)
	if data, e := os.ReadFile(pin); e != nil || string(data) != "unrecognized" {
		t.Fatal("unrecognized marker changed")
	}
	write(dir, MigratingInPinFile, "")
	before, err = os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}
	restore(true)
	if data, err := os.ReadFile(filepath.Join(dir, "content")); err != nil || string(data) != "updated" {
		t.Fatal("missing ordinary edit")
	}
}

func TestResumeMarkerRetirementOnlyForExactTarget(t *testing.T) {
	l, git, fixture, dir := legacyMarkerFixture(t)
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pin := filepath.Join(dir, MigratingInPinFile)
	before, err := os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}
	original := git(dir, "rev-parse", "HEAD")
	git(fixture, "rm", MigratingInPinFile)
	write(filepath.Join(fixture, "content"), "target")
	git(fixture, "add", "content")
	git(fixture, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "retired")
	git(dir, "fetch", "--no-recurse-submodules", fixture, "+refs/heads/main:refs/remotes/origin/main")
	target := git(fixture, "rev-parse", "HEAD")
	content := filepath.Join(dir, "content")
	check := func() error { return nil }
	restore := func() error { return l.restoreCheckout(t.Context(), "alice", "", "workspace", target, false, check) }
	// Lose authority just after the ordinary files move, before index retirement.
	check = func() error {
		if git(dir, "show", ":content") == "target" {
			return context.Canceled
		}
		return nil
	}
	if err := restore(); err != context.Canceled || git(dir, "rev-parse", "HEAD") != original || git(dir, "ls-files", MigratingInPinFile) == "" {
		t.Fatalf("interruption before index removal: %v", err)
	}
	check = func() error { return nil }
	write(content, "local changes")
	if restore() == nil {
		t.Fatal("overwrote local work")
	}
	if data, err := os.ReadFile(content); err != nil || string(data) != "local changes" {
		t.Fatal("local changes lost")
	}
	git(dir, "add", "content")
	if restore() == nil || git(dir, "show", ":content") != "local changes" {
		t.Fatal("accepted a different staged tree")
	}
	write(content, "target")
	git(dir, "add", "content")
	// Prevent the ref update after index retirement.
	metadata := l.metadataPath("alice", "")
	lock := filepath.Join(metadata, "refs", "heads", "main.lock")
	write(lock, "")
	if restore() == nil || git(dir, "rev-parse", "HEAD") != original || git(dir, "ls-files", MigratingInPinFile) != "" {
		t.Fatal("expected interruption before update-ref")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	receipt := metadata + ".octogee-retiring"
	if err := os.Rename(receipt, receipt+".held"); err != nil {
		t.Fatal(err)
	}
	if restore() == nil {
		t.Fatal("accepted staged tree without our receipt")
	}
	write(receipt, target+" "+target+"\n")
	if restore() == nil {
		t.Fatal("accepted mismatched source commit")
	}
	if err := os.Rename(receipt+".held", receipt); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil || git(dir, "rev-parse", "HEAD") != target {
		t.Fatalf("retry: %v", err)
	}
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatal("left retirement receipt")
	}
	if after, err := os.Stat(pin); err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("retry touched migration pin")
	}
}
