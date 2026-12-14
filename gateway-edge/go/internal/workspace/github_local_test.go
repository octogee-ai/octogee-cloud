package workspace

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthorizedGitHubProjectLocalOperations(t *testing.T) {
	for _, layout := range []string{"inline", "separate"} {
		t.Run(layout, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			customers := filepath.Join(root, "customers")
			t.Setenv("CUSTOMERS_DIR", customers)
			dir := filepath.Join(customers, "alice", "projects", "docs")
			f := guardFixture{t: t, root: root, work: dir, meta: filepath.Join(dir, ".git")}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"init", "-b", "trunk"}
			if layout == "separate" {
				f.meta = filepath.Join(root, "git-metadata", "alice", "projects", "docs.git")
				f.write(f.meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngithub:acme/docs\n")
				args = append(args, "--separate-git-dir="+f.meta)
			}
			f.git(dir, args...)
			f.git(dir, "remote", "add", "origin", "https://github.com/acme/docs.git")
			f.config("branch.trunk.remote", "origin")
			f.config("branch.trunk.merge", "refs/heads/trunk")
			f.config("user.name", "Example")
			f.config("user.email", "alice@example.invalid")
			f.write(filepath.Join(dir, "notes"), "v1\n")
			f.git(dir, "add", "notes")
			f.git(dir, "commit", "-m", "initial")
			f.write(filepath.Join(dir, "notes"), "v2\n")
			kind := "github-checkout"
			h := NewWorkspaceGitHandler(GitHandlerDeps{
				LocalGatewayID: func() string { return "gw" },
				Authorize: func(_ context.Context, req GitAuthRequest) (GitAuthOutcome, error) {
					return GitAuthOutcome{Kind: "authorized", Authorization: &GitAuthorization{
						GatewayID: "gw", UID: "uid", Slug: req.Slug, ProjectSlug: req.ProjectSlug,
						Repository:   CheckoutRepository{Kind: kind},
						CommitAuthor: CommitAuthor{Name: "Alice", Email: "alice@example.invalid"},
					}}, nil
				},
			}, func(*http.Request) string { return "gw" })
			call := func(path, body string, want int) {
				t.Helper()
				method := http.MethodGet
				if body != "" {
					method = http.MethodPost
				}
				req := httptest.NewRequest(method, "/git/"+path+"?slug=alice&project=docs", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer fixture")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("%s returned %d: %s", path, rec.Code, rec.Body.String())
				}
			}
			for _, path := range []string{"status", "diff", "log", "branches"} {
				call(path, "", http.StatusOK)
			}
			call("commit", `{"message":"edit"}`, http.StatusOK)
			if f.git(dir, "show", "HEAD:notes") != "v2" {
				t.Fatal("missing GitHub-local edit")
			}
			call("branch/checkout", `{"branch":"edit","create":true}`, http.StatusOK)
			call("push", `{}`, http.StatusConflict)
			repo := CheckoutRepository{Kind: "github-checkout"}
			for _, command := range []string{"fetch", "ls-remote", "push"} {
				if _, err := workspaceCommandEnv(repo.localContext(t.Context(), dir), dir, command, nil); err == nil {
					t.Fatalf("allowed %s for local GitHub checkout", command)
				}
			}
			f.write(filepath.Join(dir, "notes"), "v3\n")
			res, gerr := CommitAndPushWorkspace(t.Context(), DefaultGitRunner, dir, CommitAndPushOptions{
				Author: CommitAuthor{Name: "Alice", Email: "alice@example.invalid"}, Message: "save edit", Repository: repo, SkipRemoteSyncWhenClean: true,
			})
			if gerr != nil || !res.Committed || res.Pushed || res.PushError != githubPublishRequiredMsg {
				t.Fatalf("github save: %+v %v", res, gerr)
			}
			kind = "unrecorded-project"
			call("status", "", http.StatusInternalServerError)
			kind = "github-checkout"
			f.config("core.symlinks", "true")
			call("status", "", http.StatusInternalServerError)
			f.config("core.symlinks", "false")
			if layout == "separate" {
				f.config("remote.origin.url", "https://github.com/acme/other.git")
			} else {
				f.config("remote.origin.url", "https://example.invalid/acme/docs.git")
			}
			call("status", "", http.StatusInternalServerError)
		})
	}
}
