package workspace

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func githubProjectCheckout(t *testing.T, receipt, origin string) guardFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := guardFixture{root: root, work: filepath.Join(root, "customers", "alice", "projects", "app"), meta: filepath.Join(root, "git-metadata", "alice", "projects", "app.git"), t: t}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", "http://gitea.invalid:3000")
	for _, d := range []string{f.work, filepath.Dir(f.meta)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.work, "init", "-b", "main", "--separate-git-dir="+f.meta)
	f.write(filepath.Join(f.meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = alice@example.invalid\n\tname = alice\n[remote \"origin\"]\n\turl = "+origin+"\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n")
	f.write(f.meta+".octogee-trusted-v3", receipt)
	f.write(filepath.Join(f.work, "notes.md"), "first\n")
	return f
}

func TestCanonicalGithubProjectEditsStayLocal(t *testing.T) {
	f := githubProjectCheckout(t, "octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://github.com/Octo-Org/app.repo.git")
	f.git(f.work, "add", "notes.md")
	f.git(f.work, "commit", "-m", "initial")
	f.write(filepath.Join(f.work, "notes.md"), "edited\n")

	repo := CheckoutRepository{Kind: "github-checkout"}
	g := newGitRouteHarnessAt(t, customersRoot())
	g.outcome = func(req GitAuthRequest) (GitAuthOutcome, error) {
		out := g.authorized(req, nil)
		out.Authorization.Repository = repo
		return out, nil
	}
	const project = "?slug=alice&project=app"
	for _, action := range []string{"status", "diff", "log", "branches"} {
		if code, out := g.call("GET", "/git/"+action+project, ""); code != http.StatusOK {
			t.Fatalf("%s: %d %v", action, code, out)
		}
	}
	if code, out := g.call("POST", "/git/branch/checkout"+project, `{"branch":"edit","create":true}`); code != http.StatusOK {
		t.Fatalf("checkout: %d %v", code, out)
	}
	if code, out := g.call("POST", "/git/commit"+project, `{"message":"edit"}`); code != http.StatusOK || f.git(f.work, "show", "edit:notes.md") != "edited" {
		t.Fatalf("commit: %d %v", code, out)
	}
	runs := g.gitRuns.Load()
	if code, out := g.call("POST", "/git/push"+project, `{}`); code != http.StatusConflict || out["error"] != githubPublishRequiredMsg || g.gitRuns.Load() != runs {
		t.Errorf("direct push: %d %v", code, out)
	}
	if _, err := workspaceCommandEnv(t.Context(), f.work, "push", WorkspaceGitEnv(nil, f.work)); err == nil {
		t.Error("allowed a direct push to a GitHub remote")
	}

	runner := func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		switch args[0] {
		case "push", "fetch", "ls-remote":
			t.Fatalf("local save attempted %s", args[0])
		}
		return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
	}
	f.write(filepath.Join(f.work, "notes.md"), "saved\n")
	res, err := CommitAndPushWorkspace(t.Context(), runner, f.work, CommitAndPushOptions{
		Author: CommitAuthor{Name: "Alice", Email: "alice@example.invalid"}, Message: "save", Repository: repo, SkipRemoteSyncWhenClean: true,
	})
	if err != nil || !res.Committed || res.Pushed || res.PushError != githubPublishRequiredMsg || f.git(f.work, "show", "HEAD:notes.md") != "saved" {
		t.Fatalf("local save: %+v %v", res, err)
	}
	f.config("remote.origin.url", "https://github.com/Octo-Org/other.git")
	if code, _ := g.call("GET", "/git/status"+project, ""); code == http.StatusOK {
		t.Fatal("did not recheck origin on the next command")
	}
}

func TestGithubProjectCheckoutMustMatchItsReceipt(t *testing.T) {
	for name, tc := range map[string][2]string{
		"other repository": {"octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://github.com/Octo-Org/other.git"},
		"other host":       {"octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://elsewhere.invalid/Octo-Org/app.repo.git"},
		"path in owner":    {"octogee-customer-git-v3\ngithub:Octo-Org/x/app\n", "https://github.com/Octo-Org/x/app.git"},
		"unsafe repo name": {"octogee-customer-git-v3\ngithub:Octo-Org/.app\n", "https://github.com/Octo-Org/.app.git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := githubProjectCheckout(t, tc[0], tc[1])
			if out, gerr := runStatus(t, f.work); gerr == nil {
				t.Fatalf("ran git on a mismatched GitHub checkout: %q", out)
			}
		})
	}
}
