package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func coachWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCoachRestoreDelegated(t *testing.T) {
	ctx := t.Context()
	temp := t.TempDir()
	state := filepath.Join(temp, "state")
	local := filepath.Join(state, "customers/alice/.system/project-coaches/app1")
	coachWrite(t, filepath.Join(local, "IDENTITY.md"), "from migration")
	repo := filepath.Join(temp, "alice/project-coaches.git")
	for name, data := range map[string]string{"AGENTS.md": "guide", "IDENTITY.md": "old", "SOUL.md": "persona", "memory/notes.md": "notes", "memory/.skip.md": "ignore", "index.js": "ignore"} {
		coachWrite(t, filepath.Join(repo, "app1", name), data)
	}
	coachWrite(t, filepath.Join(repo, "app2/AGENTS.md"), "other")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + temp, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v %s", err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	git("init", "--initial-branch=main")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "snapshot")
	backend := &cgi.Handler{Path: filepath.Join(git("--exec-path"), "git-http-backend"), Dir: temp, Env: []string{"GIT_PROJECT_ROOT=" + temp, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + temp}}
	var tokens, ensures, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/internal/gitea/") {
			var b map[string]string
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&b) != nil || b["slug"] != "alice" {
				http.Error(w, "scope", 400)
				return
			}
			switch r.URL.Path {
			case "/internal/gitea/ensure-project-coach-repo":
				ensures.Add(1)
				w.WriteHeader(200)
			case "/internal/gitea/http-token":
				n := tokens.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("fixture%d", n), "username": "fixture", "authorizationHeader": fmt.Sprintf("Bearer fixture%d", n), "remoteBaseUrl": "http://" + r.Host, "expiresAt": 480000, "scopes": []string{"read:repository"}})
			default:
				http.NotFound(w, r)
			}
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/alice/project-coaches.git/") || r.Header.Get("Authorization") != "Bearer fixture2" {
			http.Error(w, "denied", 403)
			return
		}
		reads.Add(1)
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	lookup := func(k string) string {
		if k == "GITEA_URL" || k == "GITEA_ADMIN_BROKER_URL" {
			return server.URL
		}
		return ""
	}
	l := &LifecycleService{OpenClawDir: state, LookupEnv: lookup, Gitea: giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup, Now: func() int64 { return 1000 }, HTTPClient: server.Client()})}
	count := 0
	expired := errors.New("changed custody")
	if err := l.restoreProjectCoaches(ctx, "alice", []string{"app1"}, func(context.Context) error {
		count++
		if count > 2 {
			return expired
		}
		return nil
	}); !errors.Is(err, expired) {
		t.Fatalf("stale grant: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatal("wrote before custody check")
	}
	if err := l.restoreProjectCoaches(ctx, "alice", []string{"app1"}, func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"IDENTITY.md": "from migration", "AGENTS.md": "guide", "memory/notes.md": "notes", "SOUL.md": "persona"} {
		if raw, err := os.ReadFile(filepath.Join(local, name)); err != nil || string(raw) != want {
			t.Fatal("wrong content", name, err)
		}
	}
	for _, name := range []string{"../app2", "memory/.skip.md", "index.js", ".git"} {
		if _, err := os.Lstat(filepath.Join(local, name)); !os.IsNotExist(err) {
			t.Fatal("unexpected import", name)
		}
	}
	requests := reads.Load()
	if err := l.restoreProjectCoaches(ctx, "alice", []string{"app1"}, func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != requests || tokens.Load() != 2 || ensures.Load() != 3 {
		t.Fatal("completed workspace should require no fetch", reads.Load(), tokens.Load(), ensures.Load())
	}
}

func TestCoachContentBoundaries(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	coachWrite(t, filepath.Join(dir, "outside"), "untouched")
	for name, setup := range map[string]func(string, string) error{
		"hardlink": os.Link, "symlink": os.Symlink,
		"oversized": func(_, dest string) error { coachWrite(t, dest, ""); return os.Truncate(dest, 4<<20+1) },
	} {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := setup(filepath.Join(dir, "outside"), filepath.Join(path, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := readCoachFiles(root, []string{name}); err == nil {
			t.Fatal("accepted", name)
		}
	}
	if err := os.Symlink("hardlink", filepath.Join(dir, "sibling")); err != nil {
		t.Fatal(err)
	}
	if _, err := coachDirectory(root, []string{"sibling"}, false); err == nil {
		t.Fatal("accepted directory link")
	}
}

func TestGithubCheckoutAndSandbox(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	lookup := func(k string) string {
		if k == "GITEA_URL" {
			return "https://git.invalid"
		}
		return ""
	}
	l := &LifecycleService{OpenClawDir: state, CustomersDir: filepath.Join(state, "customers"), LookupEnv: lookup, Isolated: true}
	const id = "octogee-alice-proj-app1-coach"
	dir := filepath.Join(l.CustomersDir, "alice/projects/app1")
	meta := l.metadataPath("alice", "app1")
	coachWrite(t, filepath.Join(dir, ".git"), "gitdir: "+meta+"\n")
	source := &BrokerProjectRepoSource{Provider: "github", Owner: "Example", Repo: "Case"}
	snap := &BrokerUserSnapshot{Slug: "alice", ProjectCheckoutScope: "workspace-and-projects", Projects: []BrokerProjectRestore{{ProjectSlug: "app1", RepoSource: source}}}
	receipt := func(source, remote string) {
		coachWrite(t, meta+".octogee-trusted-v3", "octogee-customer-git-v3\n"+source+"\n")
		coachWrite(t, filepath.Join(meta, "config"), "[remote \"origin\"]\n  url = "+remote+"\n")
	}
	check := func(want bool) {
		t.Helper()
		if got := l.githubCheckoutReady(ctx, snap, "app1"); got != want {
			t.Fatalf("ready %t want %t", got, want)
		}
	}
	receipt("github:Example/Case", "https://github.com/Example/Case.git")
	check(true)
	snap.ProjectCheckoutScope = "workspace-only"
	check(false)
	snap.ProjectCheckoutScope = "workspace-and-projects"
	snap.Projects[0].CheckoutEnabled = new(bool)
	check(false)
	snap.Projects[0].CheckoutEnabled = nil
	l.Isolated = false
	check(false)
	l.Isolated = true
	receipt("github:Example/Case", "https://github.com/Example/Other.git")
	check(false)
	source.WorkingCopy = &struct {
		Ready bool `json:"ready"`
	}{true}
	repo := "github_checkpoint_" + strings.Repeat("a", 32)
	snap.Projects[0].GiteaRepoName = repo
	rid := int64(17)
	snap.Projects[0].GiteaRepoID = &rid
	receipt("gitea:"+repo+"@17", "https://git.invalid/alice/"+repo+".git")
	check(true)
	rid++
	check(false)
	home := filepath.Join(l.CustomersDir, "alice/.system/project-coaches/app1")
	p := &sourcetransferstage.SharedProjection{Slug: "alice", Private: map[string]bool{id: true}, Agents: []map[string]any{{"id": "octogee-alice-coach"}, {"id": id, "workspace": home, "cwd": "old"}}}
	b := &builderAdmission{owner: strings.Repeat("a", 26), githubCheckoutReady: map[string]string{id: dir}}
	for _, tc := range []struct{ mode, local, want string }{{"", "", dir}, {"all", "", home}, {"off", "all", home}, {"all", "off", dir}} {
		defaults := map[string]any{"cwd": "old"}
		old := map[string]any{}
		if tc.mode != "" {
			defaults["sandbox"] = map[string]any{"mode": tc.mode}
		}
		if tc.local != "" {
			old["sandbox"] = map[string]any{"mode": tc.local}
		}
		current := map[string]any{"agents": map[string]any{"entries": map[string]any{id: old}, "defaults": defaults}}
		change, err := activationPatch(current, p, "", b, lookup)
		if err != nil {
			t.Fatal(err)
		}
		entry := asMap(asMap(asMap(change.Patch["agents"])["entries"])[id])
		if entry["cwd"] != tc.want || entry["workspace"] != home {
			t.Fatalf("sandbox %+v cwd %v workspace %v", tc, entry["cwd"], entry["workspace"])
		}
	}
}
