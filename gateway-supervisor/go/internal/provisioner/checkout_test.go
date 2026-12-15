package provisioner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
)

func checkoutFixture(t *testing.T) (*httptest.Server, func(string, ...string) string, string, string) {
	t.Helper()
	root := t.TempDir()
	git := func(dir string, args ...string) string {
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
	fixture := filepath.Join(root, "fixture")
	git(root, "init", "-b", "main", fixture)
	if err := os.WriteFile(filepath.Join(fixture, "content"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	git(fixture, "add", "content")
	git(fixture, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-m", "fixture")
	const id = "0123456789abcdef0123456789abcdef"
	git(fixture, "branch", "octogee-"+id)
	for _, repo := range []string{"workspace", "github_checkpoint_" + id} {
		dir := filepath.Join(root, "alice", repo+".git")
		git(root, "clone", "--bare", fixture, dir)
		git(dir, "update-server-info")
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
	return srv, git, fixture, id
}

func TestBrokeredCheckout(t *testing.T) {
	srv, git, fixture, id := checkoutFixture(t)
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return srv.URL
		}
		return ""
	}
	ctx := context.Background()
	dir, canonicalErr := filepath.EvalSymlinks(t.TempDir())
	if canonicalErr != nil {
		t.Fatal(canonicalErr)
	}
	l := &LifecycleService{OpenClawDir: dir, CustomersDir: filepath.Join(dir, "customers"), LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})}
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{AuthorizationHeader: "Basic fixture", RemoteBaseURL: srv.URL, ExpiresAt: float64(time.Now().Add(time.Hour).UnixMilli())})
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
