package provisioner

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

type githubFixture struct {
	*healFixture
	app   string
	calls atomic.Int32
	fail  atomic.Bool
}

func newGithubFixture(t *testing.T) *githubFixture {
	t.Helper()
	g := &githubFixture{healFixture: newHealFixture(t)}
	g.app = filepath.Join(g.workspace, "projects", "app")
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		if g.fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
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

func (g *githubFixture) localClone(t *testing.T, origin string) {
	t.Helper()
	g.mountWorkspace(t)
	g.git(filepath.Dir(g.app), "clone", "-q", g.fixture, g.app)
	g.git(g.app, "remote", "set-url", "origin", origin)
	writeFile(t, filepath.Join(g.app, "local"), "local work")
}

func (g *githubFixture) assertUnadopted(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(g.l.metadataPath("alice", "app")); !os.IsNotExist(err) {
		t.Fatal("checkout metadata was adopted")
	}
	if data, _ := os.ReadFile(filepath.Join(g.app, "local")); string(data) != "local work" {
		t.Fatal("checkout was not left in place")
	}
}

func (g *githubFixture) assertProjectFailed(t *testing.T, want string) {
	t.Helper()
	for _, line := range g.logs {
		if strings.Contains(line, "project clone failed") && strings.Contains(line, want) {
			return
		}
	}
	t.Fatalf("no project failure naming %q: %v", want, g.logs)
}

func TestGithubCheckoutWithIndirectMetadataIsSetAsideNotAdopted(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, git string){
		"alternates": func(t *testing.T, git string) {
			writeFile(t, filepath.Join(git, "objects", "info", "alternates"), "/elsewhere/objects\n")
		},
		"symlink": func(t *testing.T, git string) {
			if err := os.Symlink("/elsewhere", filepath.Join(git, "refs", "elsewhere")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGithubFixture(t)
			g.localClone(t, "https://github.com/Octo-Org/app.git")
			plant(t, filepath.Join(g.app, ".git"))
			g.checkout(t)
			if aside := g.setAside(t); len(aside) != 1 {
				t.Fatalf("checkout with indirect metadata not set aside: %v", aside)
			}
			g.assertCanonical(t, "app")
		})
	}
}

func TestOversizedGithubCheckoutIsNotAdopted(t *testing.T) {
	g := newGithubFixture(t)
	g.mountWorkspace(t)
	lookup := g.l.LookupEnv
	g.l.LookupEnv = func(k string) string {
		if k == "OCTOGEE_WORKSPACE_REPO_MAX_BYTES" {
			return "64"
		}
		return lookup(k)
	}
	if err := g.l.ensureCheckout(t.Context(), "alice", g.app, g.snap.Projects[0]); err == nil {
		t.Fatal("oversized checkout adopted")
	}
	if _, err := os.Lstat(g.l.metadataPath("alice", "app")); !os.IsNotExist(err) {
		t.Fatal("oversized checkout metadata adopted")
	}
}

func TestGithubCheckoutInUseIsNotAdopted(t *testing.T) {
	g := newGithubFixture(t)
	g.localClone(t, "https://github.com/Octo-Org/app.git")
	lease, err := workspacelease.Acquire(g.app, g.l.CustomersDir)
	if err != nil || lease == nil {
		t.Fatal("lease", err)
	}
	g.mount(t)
	g.assertProjectFailed(t, "in use")
	g.assertUnadopted(t)
	lease.Release()
	g.checkout(t)
	g.assertCanonical(t, "app")
}

func TestGithubSwitchFailuresStayWithTheProject(t *testing.T) {
	t.Run("checkout in use", func(t *testing.T) {
		g := newGithubFixture(t)
		g.localClone(t, "https://github.com/Octo-Org/elsewhere.git")
		lease, err := workspacelease.Acquire(g.app, g.l.CustomersDir)
		if err != nil || lease == nil {
			t.Fatal("lease", err)
		}
		defer lease.Release()
		g.mount(t)
		g.assertProjectFailed(t, "in use")
		g.assertUnadopted(t)
	})
	t.Run("not the configured owner", func(t *testing.T) {
		g := newGithubFixture(t)
		g.localClone(t, "https://github.com/Octo-Org/elsewhere.git")
		g.l.BuilderSlug = "bob"
		g.mount(t)
		g.assertProjectFailed(t, "configured owner")
		g.assertUnadopted(t)
	})
	t.Run("broker fails after the tree is set aside", func(t *testing.T) {
		g := newGithubFixture(t)
		g.localClone(t, "https://github.com/Octo-Org/elsewhere.git")
		g.fail.Store(true)
		g.mount(t)
		g.assertProjectFailed(t, "GitHub clone broker returned 502")
		if _, err := os.Lstat(g.app); !os.IsNotExist(err) {
			t.Fatal("project directory present after a failed clone")
		}
		g.fail.Store(false)
		g.checkout(t)
		g.assertCanonical(t, "app")
		if aside := g.setAside(t); len(aside) != 1 {
			t.Fatalf("set-aside trees: %v", aside)
		}
	})
}

func TestAdoptedGithubCheckoutLeavesItsHooksBehind(t *testing.T) {
	g := newGithubFixture(t)
	g.localClone(t, "https://github.com/Octo-Org/app.git")
	hook := filepath.Join(g.app, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch /elsewhere\n"), 0700); err != nil {
		t.Fatal(err)
	}
	g.checkout(t)
	g.assertCanonical(t, "app")
	if entries, err := os.ReadDir(filepath.Join(g.l.metadataPath("alice", "app"), "hooks")); err == nil && len(entries) > 0 {
		t.Fatalf("adopted metadata kept the checkout's hooks: %d entries", len(entries))
	}
	if data, _ := os.ReadFile(filepath.Join(g.app, "local")); string(data) != "local work" {
		t.Fatal("adoption lost local work")
	}
}

func TestGithubCheckoutWithALargeWorkTreeIsAdoptedInPlace(t *testing.T) {
	g := newGithubFixture(t)
	g.localClone(t, "https://github.com/Octo-Org/app.git")
	var metadata int64
	if err := filepath.WalkDir(filepath.Join(g.app, ".git"), func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			info, ierr := entry.Info()
			if ierr != nil {
				return ierr
			}
			metadata += info.Size()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(g.app, "build.out"), strings.Repeat("x", 8192))
	lookup := g.l.LookupEnv
	g.l.LookupEnv = func(k string) string {
		if k == "OCTOGEE_WORKSPACE_REPO_MAX_BYTES" {
			return strconv.FormatInt(metadata+1024, 10)
		}
		return lookup(k)
	}
	g.checkout(t)
	if aside := g.setAside(t); len(aside) != 0 {
		t.Fatalf("checkout with a large work tree set aside: %v", aside)
	}
	g.assertCanonical(t, "app")
}

func TestSharedGatewayNeverAdoptsAGithubCheckout(t *testing.T) {
	g := newGithubFixture(t)
	g.localClone(t, "https://github.com/Octo-Org/app.git")
	g.l.Isolated = false
	g.mount(t)
	g.assertProjectFailed(t, "configured owner")
	g.assertUnadopted(t)
	if _, err := os.Lstat(g.l.metadataPath("alice", "app") + trustReceiptSuffix); !os.IsNotExist(err) {
		t.Fatal("shared gateway wrote a trust receipt")
	}
	if g.calls.Load() != 0 {
		t.Fatal("shared gateway called the GitHub broker")
	}
}
