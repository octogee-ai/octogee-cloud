package sysconfig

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
	"sync"
	"testing"
	"time"
)

type fakeGitea struct {
	t       *testing.T
	srv     *httptest.Server
	root    string
	backend http.Handler

	mu             sync.Mutex
	brokerCalls    []string
	scopes         []string
	issued         int
	valid          map[string][]string
	gitRequests    []string
	refusePushes   int
	refuseFetches  int
	failTokenIssue bool
}

var gitExecPath = sync.OnceValues(func() (string, error) {
	out, err := exec.Command(resolveGitBinary(), "--exec-path").Output()
	return strings.TrimSpace(string(out)), err
})

func newFakeGitea(t *testing.T) *fakeGitea {
	t.Helper()
	execPath, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	f := &fakeGitea{t: t, root: root, scopes: []string{"write:repository"}, valid: map[string][]string{}}
	f.backend = &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"REMOTE_USER=fixture",
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitea) remote(slug string) string {
	return filepath.Join(f.root, slug, "system_config.git")
}

func (f *fakeGitea) createRemote(slug, branch string) string {
	f.t.Helper()
	dir := f.remote(slug)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		f.t.Fatal(err)
	}
	runRealGit(f.t, f.root, "init", "--bare", "--initial-branch="+branch, dir)
	runRealGit(f.t, dir, "config", "http.receivepack", "true")
	return dir
}

func (f *fakeGitea) remoteHead(slug string) string {
	f.t.Helper()
	cmd := exec.Command(resolveGitBinary(), "--git-dir", f.remote(slug), "rev-parse", "--verify", "--quiet", MainRef)
	cmd.Env = sanitizedGitEnv(nil, nil)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func (f *fakeGitea) setScopes(scopes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopes = scopes
}

func (f *fakeGitea) revokeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.valid = map[string][]string{}
}

func (f *fakeGitea) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.brokerCalls...)
}

func (f *fakeGitea) gitLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gitRequests...)
}

func (f *fakeGitea) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/internal/gitea/") {
		f.serveBroker(w, r)
		return
	}
	push := strings.HasSuffix(r.URL.Path, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
	f.mu.Lock()
	scopes, known := f.valid[r.Header.Get("Authorization")]
	kind := "fetch"
	if push {
		kind = "push"
	}
	f.gitRequests = append(f.gitRequests, kind+" "+r.Header.Get("Authorization"))
	refuse := false
	if push && f.refusePushes > 0 && r.Method == http.MethodPost {
		f.refusePushes--
		refuse = true
	}
	if !push && f.refuseFetches > 0 && r.Method == http.MethodGet {
		f.refuseFetches--
		refuse = true
	}
	f.mu.Unlock()
	if !known {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if refuse {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if push && !containsString(scopes, "write:repository") {
		http.Error(w, "read-only token", http.StatusForbidden)
		return
	}
	f.backend.ServeHTTP(w, r)
}

func (f *fakeGitea) serveBroker(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Slug string `json:"slug"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	route := strings.TrimPrefix(r.URL.Path, "/internal/gitea/")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.brokerCalls = append(f.brokerCalls, route+":"+body.Slug)
	if route != "http-token" {
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	if f.failTokenIssue {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	f.issued++
	token := fmt.Sprintf("tok-%d", f.issued)
	header := "Bearer " + token
	f.valid[header] = append([]string(nil), f.scopes...)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"username":            "ws-" + body.Slug,
		"token":               token,
		"authorizationHeader": header,
		"remoteBaseUrl":       f.srv.URL,
		"expiresAt":           float64(time.Now().Add(time.Hour).UnixMilli()),
		"scopes":              f.scopes,
	})
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func (f *fakeGitea) env(openclawDir string, extra map[string]string) func(string) string {
	values := map[string]string{
		"OPENCLAW_DIR":              openclawDir,
		"GITEA_URL":                 f.srv.URL,
		"GITEA_ADMIN_BROKER_URL":    f.srv.URL,
		"OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(openclawDir, "no-projected-token"),
	}
	for k, v := range extra {
		values[k] = v
	}
	return func(k string) string { return values[k] }
}

func writeUserClaim(t *testing.T, openclawDir, gatewayID, slug string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"schemaVersion":    1,
		"gatewayId":        gatewayID,
		"ownerUid":         "uid-" + slug,
		"builderSlug":      slug,
		"leaseId":          nil,
		"generation":       nil,
		"claimedAt":        float64(1700000000000),
		"overlayAppliedAt": nil,
	})
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "builder-claim.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func repoTemplatePath(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "gateway", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}

func writeJSONFile(t *testing.T, path string, value any) {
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

func (f *fakeGitea) publish(slug string, files map[string]string, message string) string {
	f.t.Helper()
	if _, err := os.Stat(f.remote(slug)); os.IsNotExist(err) {
		f.createRemote(slug, "main")
	}
	work := filepath.Join(f.t.TempDir(), "publisher")
	runRealGit(f.t, filepath.Dir(work), "clone", f.remote(slug), work)
	runRealGit(f.t, work, "config", "user.email", "fixture@example.test")
	runRealGit(f.t, work, "config", "user.name", "Fixture")
	runRealGit(f.t, work, "checkout", "-B", "main")
	for name, contents := range files {
		if contents == "" {
			runRealGit(f.t, work, "rm", "-q", "--", name)
			continue
		}
		if err := os.WriteFile(filepath.Join(work, name), []byte(contents), 0o600); err != nil {
			f.t.Fatal(err)
		}
		runRealGit(f.t, work, "add", "--", name)
	}
	runRealGit(f.t, work, "commit", "-q", "-m", message)
	runRealGit(f.t, work, "push", "-q", "origin", "HEAD:"+MainRef)
	return runRealGit(f.t, work, "rev-parse", "HEAD")
}

func (f *fakeGitea) checkout(openclawDir, slug string) string {
	f.t.Helper()
	repoDir := SystemConfigDir(openclawDir)
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	runRealGit(f.t, openclawDir, "clone", "-q", f.remote(slug), filepath.Base(repoDir))
	runRealGit(f.t, repoDir, "config", "user.email", "fixture@example.test")
	runRealGit(f.t, repoDir, "config", "user.name", "Fixture")
	return repoDir
}

func trackedFiles(config any, schemaVersion int) map[string]string {
	cfg, _ := marshalCleanIndentedJSON(config)
	meta, _ := marshalCleanIndentedJSON(map[string]any{"schemaVersion": schemaVersion, "lastMigration": "initial"})
	return map[string]string{
		OpenClawConfigFilename:        string(cfg),
		SystemConfigMetadataFilename:  string(meta),
		SystemConfigGitignoreFilename: SystemConfigGitignore,
	}
}

func (f *fakeGitea) pushRequests() int {
	n := 0
	for _, entry := range f.gitLog() {
		if strings.HasPrefix(entry, "push ") {
			n++
		}
	}
	return n
}
