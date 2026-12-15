package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type gitRouteHarness struct {
	t       *testing.T
	root    string
	h       http.Handler
	mu      sync.Mutex
	asked   []GitAuthRequest
	gitRuns atomic.Int32
	gitCmds []string
	outcome func(GitAuthRequest) (GitAuthOutcome, error)
	block   chan struct{}
	entered chan struct{}
}

func newGitRouteHarness(t *testing.T) *gitRouteHarness {
	t.Helper()
	root := t.TempDir()
	initTestRepo(t, filepath.Join(root, "alice"))
	initTestRepo(t, filepath.Join(root, "alice", "projects", "demo"))
	return newGitRouteHarnessAt(t, root)
}

func newGitRouteHarnessAt(t *testing.T, root string) *gitRouteHarness {
	t.Helper()
	g := &gitRouteHarness{t: t, root: root}
	g.outcome = func(req GitAuthRequest) (GitAuthOutcome, error) { return g.authorized(req, nil), nil }
	g.h = NewWorkspaceGitHandler(GitHandlerDeps{
		LocalGatewayID: func() string { return "gw-1" },
		UsersRoot:      func() string { return g.root },
		Runner: func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
			g.gitRuns.Add(1)
			g.mu.Lock()
			g.gitCmds = append(g.gitCmds, args[0])
			g.mu.Unlock()
			if g.block != nil {
				g.entered <- struct{}{}
				<-g.block
			}
			return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		},
		Authorize: func(_ context.Context, req GitAuthRequest) (GitAuthOutcome, error) {
			g.mu.Lock()
			g.asked = append(g.asked, req)
			g.mu.Unlock()
			return g.outcome(req)
		},
	}, func(r *http.Request) string { return r.Header.Get("X-Test-Gateway") })
	return g
}

func (g *gitRouteHarness) authorized(req GitAuthRequest, github *string) GitAuthOutcome {
	return GitAuthOutcome{Kind: "authorized", Authorization: &GitAuthorization{
		GatewayID:    req.GatewayID,
		UID:          "u-alice",
		Slug:         req.Slug,
		ProjectSlug:  req.ProjectSlug,
		GithubToken:  github,
		CommitAuthor: CommitAuthor{Name: "Alice Broker", Email: "alice-broker@octogee.com"},
	}}
}

func (g *gitRouteHarness) call(method, target, body string, headers ...string) (int, map[string]any) {
	g.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Test-Gateway", "gw-1")
	req.Header.Set("Authorization", "Bearer caller-token")
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (g *gitRouteHarness) brokerCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.asked)
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

var everyGitRoute = []struct{ method, target, body string }{
	{"GET", "/git/status?slug=alice", ""},
	{"GET", "/git/diff?slug=alice", ""},
	{"GET", "/git/commit-diff?slug=alice&commit=HEAD", ""},
	{"GET", "/git/log?slug=alice", ""},
	{"GET", "/git/branches?slug=alice", ""},
	{"POST", "/git/commit", `{"slug":"alice","message":"save"}`},
	{"POST", "/git/push", `{"slug":"alice"}`},
	{"POST", "/git/branch/checkout", `{"slug":"alice","branch":"feature"}`},
}

func TestWorkspaceGitRefusesCallersTheBrokerDoesNotAuthorize(t *testing.T) {
	for _, route := range everyGitRoute {
		t.Run(route.method+" "+route.target, func(t *testing.T) {
			g := newGitRouteHarness(t)
			if code, _ := g.call(route.method, route.target, route.body, "X-Test-Gateway", "gw-other"); code != http.StatusNotFound || g.brokerCalls() != 0 {
				t.Fatalf("another gateway's path: %d broker=%d", code, g.brokerCalls())
			}
			if code, _ := g.call(route.method, route.target, route.body, "Authorization", ""); code != http.StatusUnauthorized || g.brokerCalls() != 0 {
				t.Fatalf("no bearer: %d broker=%d", code, g.brokerCalls())
			}
			noSlug := strings.Replace(route.target, "slug=alice", "slug=", 1)
			if code, _ := g.call(route.method, noSlug, strings.Replace(route.body, `"slug":"alice"`, `"slug":""`, 1)); code != http.StatusBadRequest || g.brokerCalls() != 0 {
				t.Fatalf("no slug: %d broker=%d", code, g.brokerCalls())
			}

			g.outcome = func(GitAuthRequest) (GitAuthOutcome, error) {
				return GitAuthOutcome{Kind: "forbidden", Status: http.StatusForbidden, Error: "Forbidden", Reason: "not_workspace_owner"}, nil
			}
			if code, out := g.call(route.method, route.target, route.body); code != http.StatusForbidden || out["error"] != "Forbidden" || out["reason"] != "not_workspace_owner" {
				t.Fatalf("broker refusal not passed through: %d %v", code, out)
			}
			g.outcome = func(GitAuthRequest) (GitAuthOutcome, error) { return GitAuthOutcome{Kind: "unauthenticated"}, nil }
			if code, _ := g.call(route.method, route.target, route.body); code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated caller: %d", code)
			}
			g.outcome = func(GitAuthRequest) (GitAuthOutcome, error) { return GitAuthOutcome{}, context.DeadlineExceeded }
			if code, out := g.call(route.method, route.target, route.body); code != http.StatusServiceUnavailable || out["code"] != "AUTH_BROKER_UNAVAILABLE" {
				t.Fatalf("broker failure: %d %v", code, out)
			}
			if g.gitRuns.Load() != 0 {
				t.Fatalf("git ran for an unauthorized caller: %d", g.gitRuns.Load())
			}
		})
	}
}

func TestWorkspaceGitAsksTheBrokerWithTheCallersBearerLocalGatewayAndLane(t *testing.T) {
	g := newGitRouteHarness(t)
	for _, tc := range []struct {
		method, target, body string
		access               string
		github               bool
	}{
		{"GET", "/git/status?slug=alice&project=demo", "", "read", false},
		{"POST", "/git/commit", `{"slug":"alice","project":"demo","message":"save"}`, "write", false},
		{"POST", "/git/push", `{"slug":"alice","project":"demo"}`, "write", true},
	} {
		before := g.brokerCalls()
		g.call(tc.method, tc.target, tc.body)
		if g.brokerCalls() != before+1 {
			t.Fatalf("%s: broker not asked once", tc.target)
		}
		got := g.asked[before]
		if got.GatewayID != "gw-1" || got.Authorization != "Bearer caller-token" || got.Slug != "alice" || got.ProjectSlug == nil || *got.ProjectSlug != "demo" || got.Lane.Access != tc.access || got.Lane.ResolveGithubToken != tc.github {
			t.Errorf("%s: asked %+v", tc.target, got)
		}
	}
}

func TestWorkspaceGitRefusesUnsafeInputsBeforeRunningGit(t *testing.T) {
	for _, tc := range []struct {
		method, target, body, code string
	}{
		{"GET", "/git/diff?slug=alice&path=../../etc/passwd", "", "BAD_PATH"},
		{"GET", "/git/diff?slug=alice&path=/etc/passwd", "", "BAD_PATH"},
		{"GET", "/git/diff?slug=alice&ref=main%3Brm%20-rf", "", "BAD_REF"},
		{"GET", "/git/diff?slug=alice&ref=--output=/tmp/x", "", "BAD_REF"},
		{"GET", "/git/log?slug=alice&branch=main%24%28id%29", "", "BAD_BRANCH"},
		{"GET", "/git/commit-diff?slug=alice", "", "BAD_REF"},
		{"GET", "/git/commit-diff?slug=alice&commit=HEAD%7Ccat", "", "BAD_REF"},
		{"POST", "/git/commit", `{"slug":"alice","message":"   "}`, "BAD_MESSAGE"},
		{"POST", "/git/push", `{"slug":"alice","branch":"main;reboot"}`, "BAD_BRANCH"},
		{"POST", "/git/push", `{"slug":"alice","branch":"-f"}`, "BAD_BRANCH"},
		{"POST", "/git/branch/checkout", `{"slug":"alice","branch":"x y"}`, "BAD_BRANCH"},
		{"POST", "/git/branch/checkout", `{"slug":"alice"}`, "BAD_BRANCH"},
	} {
		g := newGitRouteHarness(t)
		if status, out := g.call(tc.method, tc.target, tc.body); status != http.StatusBadRequest || out["code"] != tc.code || g.gitRuns.Load() != 0 {
			t.Errorf("%s %s: %d %v git=%d", tc.target, tc.body, status, out, g.gitRuns.Load())
		}
	}
}

func TestWorkspaceGitCommitsAsTheBrokerResolvedAuthorInTheAuthorizedTreeOnly(t *testing.T) {
	g := newGitRouteHarness(t)
	workspace := filepath.Join(g.root, "alice")
	project := filepath.Join(workspace, "projects", "demo")
	if err := os.WriteFile(filepath.Join(project, "plan.md"), []byte("ship\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "private.md"), []byte("owner only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	workspaceHead := gitOut(t, workspace, "rev-parse", "HEAD")

	code, out := g.call("POST", "/git/commit", `{"slug":"alice","project":"demo","message":"plan","author":{"name":"Mallory","email":"m@example.com"}}`)
	if code != 200 || out["empty"] != false {
		t.Fatalf("commit: %d %v", code, out)
	}
	if got := gitOut(t, project, "log", "-1", "--format=%an <%ae>|%s"); got != "Alice Broker <alice-broker@octogee.com>|plan" {
		t.Fatalf("project commit author: %q", got)
	}
	if gitOut(t, workspace, "rev-parse", "HEAD") != workspaceHead || !strings.Contains(gitOut(t, workspace, "status", "--porcelain"), "private.md") {
		t.Fatal("a project commit wrote the workspace tree")
	}

	code, out = g.call("POST", "/git/commit", `{"slug":"alice","project":"demo","message":"again"}`)
	if code != 200 || out["empty"] != true || gitOut(t, project, "log", "-1", "--format=%s") != "plan" {
		t.Fatalf("clean tree commit: %d %v", code, out)
	}
}

var pushFixtureRuns atomic.Int32

func TestWorkspaceGitPushPublishesOnlyWithoutAGithubCredential(t *testing.T) {
	slug := fmt.Sprintf("pusher%d", pushFixtureRuns.Add(1))
	f, remote := pushableCheckout(t, slug)
	g := newGitRouteHarnessAt(t, filepath.Dir(f.work))
	if code, out := g.call("POST", "/git/commit", `{"slug":"`+slug+`","message":"first"}`); code != 200 || out["empty"] != false {
		t.Fatalf("commit: %d %v", code, out)
	}
	runs := g.gitRuns.Load()

	token := "ghs_fixture"
	g.outcome = func(req GitAuthRequest) (GitAuthOutcome, error) { return g.authorized(req, &token), nil }
	if code, out := g.call("POST", "/git/push", `{"slug":"`+slug+`","branch":"main"}`); code != http.StatusConflict || g.gitRuns.Load() != runs || strings.Contains(out["error"].(string), token) {
		t.Fatalf("GitHub credential: %d %v git=%d", code, out, g.gitRuns.Load())
	}

	g.outcome = func(req GitAuthRequest) (GitAuthOutcome, error) { return g.authorized(req, nil), nil }
	if code, out := g.call("POST", "/git/push", `{"slug":"`+slug+`","branch":"main"}`); code != 200 || out["ok"] != true {
		t.Fatalf("push: %d %v", code, out)
	}
	if gitOut(t, filepath.Dir(remote), "--git-dir="+remote, "rev-parse", "refs/heads/main") != f.git(f.work, "rev-parse", "HEAD") {
		t.Fatal("remote did not receive the workspace head")
	}
}

func TestWorkspaceGitServesAndCommitsAGithubProjectCheckoutButNeverPushesIt(t *testing.T) {
	g := newGitRouteHarness(t)
	project := filepath.Join(g.root, "alice", "projects", "demo")
	gitOut(t, project, "remote", "add", "origin", "https://github.com/acme/demo.git")
	if err := os.WriteFile(filepath.Join(project, "plan.md"), []byte("ship\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := g.call("GET", "/git/status?slug=alice&project=demo", ""); code != 200 || !strings.Contains(fmtJSON(out), "plan.md") {
		t.Fatalf("status of the GitHub checkout: %d %v", code, out)
	}
	if code, out := g.call("POST", "/git/commit", `{"slug":"alice","project":"demo","message":"plan"}`); code != 200 || out["empty"] != false {
		t.Fatalf("commit to the GitHub checkout: %d %v", code, out)
	}
	if code, _ := g.call("POST", "/git/push", `{"slug":"alice","project":"demo","branch":"main"}`); code < 400 {
		t.Fatalf("pushed a GitHub checkout: %d", code)
	}
	for _, cmd := range g.gitCmds {
		if cmd == "push" || cmd == "ls-remote" {
			t.Fatalf("git %s ran for a GitHub checkout", cmd)
		}
	}
}

func fmtJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestWorkspaceGitMutationsRefuseWhileAnotherWriterHoldsTheFence(t *testing.T) {
	g := newGitRouteHarness(t)
	project := filepath.Join(g.root, "alice", "projects", "demo")
	if err := os.WriteFile(filepath.Join(project, "plan.md"), []byte("ship\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := gitOut(t, project, "rev-parse", "HEAD")
	release, ok := AcquireWorkspaceMutationLease(project)
	if !ok {
		t.Fatal("fixture lease refused")
	}
	if code, out := g.call("POST", "/git/commit", `{"slug":"alice","project":"demo","message":"plan"}`); code != http.StatusConflict || out["code"] != "WORKSPACE_BUSY" {
		t.Errorf("commit under the fence: %d %v", code, out)
	}
	if code, out := g.call("POST", "/git/push", `{"slug":"alice","project":"demo"}`); code != http.StatusConflict || out["code"] != "WORKSPACE_BUSY" {
		t.Errorf("push under the fence: %d %v", code, out)
	}
	if code, out := g.call("POST", "/git/branch/checkout", `{"slug":"alice","project":"demo","branch":"other","create":true}`); code != http.StatusConflict || out["code"] != "WORKSPACE_BUSY" {
		t.Errorf("checkout under the fence: %d %v", code, out)
	}
	if gitOut(t, project, "rev-parse", "HEAD") != head || gitOut(t, project, "branch", "--show-current") != "main" || g.gitRuns.Load() != 0 {
		t.Fatal("the fenced checkout changed")
	}
	release()
	if code, _ := g.call("POST", "/git/commit", `{"slug":"alice","project":"demo","message":"plan"}`); code != 200 {
		t.Fatalf("commit after release: %d", code)
	}
}

func TestWorkspaceGitCapsConcurrentOperationsPerWorkspace(t *testing.T) {
	g := newGitRouteHarness(t)
	initTestRepo(t, filepath.Join(g.root, "bob"))
	g.block, g.entered = make(chan struct{}), make(chan struct{}, maxConcurrentPerSlug+1)
	var wg sync.WaitGroup
	codes := make(chan int, maxConcurrentPerSlug)
	for i := 0; i < maxConcurrentPerSlug; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := g.call("GET", "/git/status?slug=alice", "")
			codes <- code
		}()
	}
	for i := 0; i < maxConcurrentPerSlug; i++ {
		<-g.entered
	}
	code, out := g.call("GET", "/git/status?slug=alice", "")
	if code != http.StatusTooManyRequests || out["code"] != "CONCURRENCY_LIMIT" || out["limit"] != float64(maxConcurrentPerSlug) {
		t.Errorf("fifth operation: %d %v", code, out)
	}
	other := make(chan int, 1)
	go func() {
		code, _ := g.call("GET", "/git/status?slug=bob", "")
		other <- code
	}()
	<-g.entered
	close(g.block)
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Errorf("an admitted operation failed: %d", c)
		}
	}
	if c := <-other; c != 200 {
		t.Errorf("another workspace was capped: %d", c)
	}
}

func TestWorkspaceGitLimitsMutationsPerBrokerIdentityAndLeavesReadsAvailable(t *testing.T) {
	g := newGitRouteHarness(t)
	uid := "u-alice"
	g.outcome = func(req GitAuthRequest) (GitAuthOutcome, error) {
		out := g.authorized(req, nil)
		out.Authorization.UID = uid
		return out, nil
	}
	for i := 0; i < 30; i++ {
		if code, _ := g.call("POST", "/git/commit", `{"slug":"alice","message":" "}`); code != http.StatusBadRequest {
			t.Fatalf("write %d: %d", i, code)
		}
	}
	if code, _ := g.call("POST", "/git/commit", `{"slug":"alice","message":"save"}`); code != http.StatusTooManyRequests {
		t.Fatalf("31st write: %d", code)
	}
	if code, _ := g.call("GET", "/git/status?slug=alice", ""); code != 200 {
		t.Fatalf("read after the write limit: %d", code)
	}
	uid = "u-bob"
	if code, _ := g.call("POST", "/git/commit", `{"slug":"alice","message":" "}`); code != http.StatusBadRequest {
		t.Fatalf("another identity was limited: %d", code)
	}
}
