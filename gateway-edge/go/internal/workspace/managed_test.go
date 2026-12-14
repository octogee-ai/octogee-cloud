package workspace

import (
	"encoding/json"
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
	"time"
)

func TestManagedWorkspaceCheckpoint(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	customers := filepath.Join(root, "customers")
	work := filepath.Join(customers, "ada")
	meta := filepath.Join(root, "git-metadata", "ada", "workspace.git")
	store := filepath.Join(root, "store")
	remote := filepath.Join(store, "ada", "workspace.git")
	for _, d := range []string{work, filepath.Dir(meta), remote} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = WorkspaceGitEnv(map[string]string{"PATH": os.Getenv("PATH")}, dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(remote, "init", "--bare", "-b", "main")
	git(remote, "config", "http.receivepack", "true")
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := cgi.Handler{Path: path, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + store, "GIT_HTTP_EXPORT_ALL=1"}}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-fixture" || !strings.HasPrefix(r.URL.Path, "/ada/workspace.git/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		requests.Add(1)
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	var issued atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Slug string }
		if r.Method != "POST" || r.URL.Path != "/internal/gitea/http-token" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Slug != "ada" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		issued.Add(1)
		fmt.Fprintf(w, `{"username":"ada","token":"local-fixture","authorizationHeader":"Bearer local-fixture","remoteBaseUrl":%q,"expiresAt":%d,"scopes":["write:repository"]}`, server.URL, time.Now().Add(time.Minute).UnixMilli())
	}))
	defer broker.Close()
	t.Setenv("CUSTOMERS_DIR", customers)
	t.Setenv("GITEA_URL", server.URL)
	t.Setenv("FLEET_BROKER_URL", broker.URL)
	t.Setenv("GITEA_ADMIN_BROKER_URL", "")
	t.Setenv("OCTOGEE_API_URL", "")
	t.Setenv("OCTOGEE_API_SA_TOKEN_PATH", filepath.Join(root, "unused"))
	t.Setenv("INTERNAL_SERVICE_KEY", "")
	git(work, "init", "-b", "main", "--separate-git-dir="+meta)
	git(work, "remote", "add", "origin", server.URL+"/ada/workspace.git")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	receipt := meta + ".octogee-trusted-v3"
	write(receipt, "octogee-customer-git-v3\ngitea:workspace\n")
	write(filepath.Join(work, "state.md"), "preserve this state\n")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "fixture", Email: "fixture@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}}
	m, ok := customerCheckout(work)
	if !ok || !m.bind(work) {
		t.Fatal("binding failed")
	}
	if _, err := workspaceCommandEnv(t.Context(), work, "status", WorkspaceGitEnv(nil, work)); err != nil {
		t.Fatalf("config mismatched: %v", err)
	}
	res, gerr := CommitAndPushWorkspace(t.Context(), nil, work, opts)
	if gerr != nil || !res.Committed || !res.Pushed || res.Commit == "" {
		t.Fatalf("checkpoint: %+v, %v", res, gerr)
	}
	if git(remote, "rev-parse", "main") != res.Commit || requests.Load() == 0 || issued.Load() == 0 {
		t.Fatal("unverified checkpoint")
	}
	if git(remote, "show", "main:state.md") != "preserve this state" {
		t.Fatal("lost workspace contents")
	}
	before := issued.Load()
	write(receipt, "octogee-customer-git-v3\ngitea:different\n")
	if _, err := DefaultGitRunner(t.Context(), work, []string{"ls-remote", "origin"}, "", 0); err == nil || issued.Load() != before {
		t.Fatal("accepted inconsistent receipt")
	}
}

func TestCheckoutRepositoryBinding(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	customers := filepath.Join(root, "customers")
	t.Setenv("CUSTOMERS_DIR", customers)
	dir := filepath.Join(customers, "alice", "projects", "demo")
	meta := filepath.Join(root, "git-metadata", "alice", "projects", "demo.git")
	for _, path := range []string{dir, filepath.Join(meta, "objects")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+meta+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta+".octogee-trusted-v3", []byte("octogee-customer-git-v3\ngitea:demo@71\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind string
		id   any
		want GitErrorCode
	}{
		{"repository", float64(71), ""}, {"repository", int64(72), ErrRepoMismatch}, {"workspace", nil, ErrInternal}, {"project-checkpoint", nil, ErrRepoMismatch}, {"github-checkout", nil, ErrRepoMismatch}, {"unrecorded-project", nil, ErrRepoMismatch},
	} {
		descriptor := map[string]any{"kind": tc.kind}
		if tc.id != nil {
			descriptor["id"] = tc.id
		}
		repo, ok := ParseCheckoutRepository(descriptor)
		if !ok {
			t.Fatalf("invalid descriptor %+v", descriptor)
		}
		failure := RequireCheckoutRepository(dir, repo)
		if failure == nil && tc.want != "" || failure != nil && failure.Code != tc.want {
			t.Errorf("%+v got %+v", tc, failure)
		}
	}
	for _, bad := range []map[string]any{
		{"kind": "repository", "id": 0}, {"kind": "repository", "id": 71.5}, {"kind": "repository", "id": int64(1 << 53)}, {"kind": "workspace", "id": nil}, {"kind": "project-checkpoint", "id": 71}, {"kind": "project"}, {"kind": "gitea-project", "id": 71},
	} {
		if _, ok := ParseCheckoutRepository(bad); ok {
			t.Errorf("accepted malformed %+v", bad)
		}
	}
}
