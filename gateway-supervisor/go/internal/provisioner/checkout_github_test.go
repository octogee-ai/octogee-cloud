package provisioner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type githubFixture struct {
	*healFixture
	app   string
	calls atomic.Int32
}

func newGithubFixture(t *testing.T) *githubFixture {
	t.Helper()
	g := &githubFixture{healFixture: newHealFixture(t)}
	g.app = filepath.Join(g.workspace, "projects", "app")
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		var body map[string]string
		if r.URL.Path != "/internal/connectors/github/clone" || json.NewDecoder(r.Body).Decode(&body) != nil || body["builderSlug"] != "alice" || body["projectSlug"] != "app" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if _, err := os.Lstat(filepath.Join(g.app, ".git")); err == nil {
			w.WriteHeader(http.StatusOK)
			return
		}
		if _, err := os.Lstat(g.app); err == nil {
			if err := os.Rename(g.app, filepath.Join(g.l.OpenClawDir, "broker-set-aside")); err != nil {
				t.Error(err)
			}
		}
		g.git(filepath.Dir(g.app), "clone", "-q", g.fixture, g.app)
		g.git(g.app, "remote", "set-url", "origin", "https://github.com/Octo-Org/"+g.snap.Projects[0].RepoSource.Repo+".git")
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(broker.Close)
	lookup := g.l.LookupEnv
	g.l.LookupEnv = func(k string) string {
		switch k {
		case "GATEWAY_EDGE_INTERNAL_URL":
			return broker.URL
		case "OCTOGEE_API_SA_TOKEN_PATH":
			return filepath.Join(g.l.OpenClawDir, "no-token")
		}
		return lookup(k)
	}
	g.l.Isolated, g.l.BuilderSlug = true, "alice"
	g.snap.ProjectCheckoutScope = "workspace-and-projects"
	g.snap.Projects = []BrokerProjectRestore{{ProjectSlug: "app", RepoSource: &BrokerProjectRepoSource{Provider: "github", Owner: "Octo-Org", Repo: "app"}}}
	return g
}

func (g *githubFixture) mountWorkspace(t *testing.T) {
	t.Helper()
	projects := g.snap.Projects
	g.snap.Projects = nil
	g.mount(t)
	g.snap.Projects = projects
}

func (g *githubFixture) checkout(t *testing.T) {
	t.Helper()
	g.mountWorkspace(t)
	if err := g.l.ensureCheckout(t.Context(), "alice", g.app, g.snap.Projects[0]); err != nil {
		t.Fatal(err)
	}
}

func (g *githubFixture) assertCanonical(t *testing.T, repo string) {
	t.Helper()
	if !g.l.githubCheckoutReady(t.Context(), g.snap, "app") {
		t.Fatalf("GitHub checkout for %s is not canonical", repo)
	}
	if info, err := os.Lstat(filepath.Join(g.app, ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("checkout still carries its own .git")
	}
	if g.git(g.app, "status", "--porcelain", "--untracked-files=no") != "" {
		t.Fatal("checkout differs from its source")
	}
	calls := g.calls.Load()
	before, err := os.Lstat(g.l.metadataPath("alice", "app"))
	if err != nil {
		t.Fatal(err)
	}
	g.checkout(t)
	if after, err := os.Lstat(g.l.metadataPath("alice", "app")); err != nil || !os.SameFile(before, after) || g.calls.Load() != calls {
		t.Fatal("second mount was not a no-op")
	}
}

func TestBrokeredGithubCloneGetsCanonicalMetadata(t *testing.T) {
	g := newGithubFixture(t)
	g.checkout(t)
	if g.calls.Load() != 1 {
		t.Fatalf("broker calls: %d", g.calls.Load())
	}
	g.assertCanonical(t, "app")
}

func TestExistingGithubCheckoutWithItsOwnGitIsAdopted(t *testing.T) {
	g := newGithubFixture(t)
	g.mountWorkspace(t)
	g.git(filepath.Dir(g.app), "clone", "-q", g.fixture, g.app)
	g.git(g.app, "remote", "set-url", "origin", "https://github.com/Octo-Org/app.git")
	writeFile(t, filepath.Join(g.app, "local"), "local work")
	g.checkout(t)
	if g.calls.Load() != 0 {
		t.Fatal("adoption went through the broker")
	}
	if data, _ := os.ReadFile(filepath.Join(g.app, "local")); string(data) != "local work" {
		t.Fatal("adoption lost local work")
	}
	g.assertCanonical(t, "app")
}

func TestGithubCheckoutWithForeignOriginIsSetAside(t *testing.T) {
	g := newGithubFixture(t)
	g.mountWorkspace(t)
	g.git(filepath.Dir(g.app), "clone", "-q", g.fixture, g.app)
	g.git(g.app, "remote", "set-url", "origin", "https://github.com/Octo-Org/elsewhere.git")
	writeFile(t, filepath.Join(g.app, "local"), "other repository work")
	g.checkout(t)
	if aside := g.setAside(t); len(aside) != 1 {
		t.Fatalf("foreign checkout not set aside: %v", aside)
	}
	if g.calls.Load() != 1 {
		t.Fatalf("broker calls: %d", g.calls.Load())
	}
	g.assertCanonical(t, "app")
}

func TestChangedGithubSourceSwitchesThroughTheBroker(t *testing.T) {
	g := newGithubFixture(t)
	g.checkout(t)
	writeFile(t, filepath.Join(g.app, "local"), "old source work")
	g.snap.Projects[0].RepoSource.Repo = "other"
	g.checkout(t)
	aside := g.setAside(t)
	if len(aside) != 1 {
		t.Fatalf("old tree not set aside: %v", aside)
	}
	if entries := dirNames(t, filepath.Join(g.l.OpenClawDir, "git-worktree-quarantine", "alice")); len(entries) != 1 {
		t.Fatal(entries)
	} else if data, _ := os.ReadFile(filepath.Join(g.l.OpenClawDir, "git-worktree-quarantine", "alice", entries[0], "local")); string(data) != "old source work" {
		t.Fatal("old tree lost its work")
	}
	if g.calls.Load() != 2 {
		t.Fatalf("broker calls: %d", g.calls.Load())
	}
	g.assertCanonical(t, "other")
}
