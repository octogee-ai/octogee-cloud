package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
)

func (f guardFixture) nestedRepository(name string) (string, string) {
	f.t.Helper()
	nested := filepath.Join(f.work, name)
	f.git(f.work, "init", "-q", "-b", "main", nested)
	f.write(filepath.Join(nested, ".gitattributes"), "* filter=probe\n")
	f.write(filepath.Join(nested, "a.txt"), "aaaa\n")
	f.git(nested, "add", ".")
	f.git(nested, "-c", "user.name=n", "-c", "user.email=n@example.invalid", "commit", "-qm", "nested")
	marker := filepath.Join(f.root, strings.ReplaceAll(name, "/", "-")+"-filter-ran")
	f.git(nested, "config", "filter.probe.clean", "touch "+marker+"; cat")
	f.write(filepath.Join(nested, "a.txt"), "bbbb\n")
	return nested, marker
}

func (f guardFixture) stageGitlink(name string) {
	f.t.Helper()
	head := f.git(filepath.Join(f.work, name), "rev-parse", "HEAD")
	f.git(f.work, "update-index", "--add", "--cacheinfo", "160000,"+head+","+name)
}

func (f guardFixture) indexEntry(name string) string {
	f.t.Helper()
	return f.git(f.work, "ls-files", "-s", "--", name)
}

func requireNotRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("nested repository filter command ran")
	}
}

func captureRepairLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := gitRepairLogger
	gitRepairLogger = logging.NewLoggerWithWriters("gateway-edge", logging.LevelDebug, &out, &out)
	t.Cleanup(func() { gitRepairLogger = previous })
	return &out
}

func pushableCheckout(t *testing.T, slug string) (guardFixture, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := guardFixture{root: root, work: filepath.Join(root, "customers", slug), meta: filepath.Join(root, "git-metadata", slug, "workspace.git"), t: t}
	store := filepath.Join(root, "store")
	remote := filepath.Join(store, slug, "workspace.git")
	for _, d := range []string{f.work, filepath.Dir(f.meta), remote} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.git(remote, "init", "-q", "--bare", "-b", "main")
	f.git(remote, "config", "http.receivepack", "true")
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := cgi.Handler{Path: path, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + store, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-fixture" || !strings.HasPrefix(r.URL.Path, "/"+slug+"/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Slug string }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Slug != slug {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"username":%q,"token":"local-fixture","authorizationHeader":"Bearer local-fixture","remoteBaseUrl":%q,"expiresAt":%d,"scopes":["write:repository"]}`, slug, server.URL, time.Now().Add(time.Minute).UnixMilli())
	}))
	t.Cleanup(broker.Close)
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", server.URL)
	t.Setenv("FLEET_BROKER_URL", broker.URL)
	t.Setenv("GITEA_ADMIN_BROKER_URL", "")
	t.Setenv("OCTOGEE_API_URL", "")
	t.Setenv("OCTOGEE_API_SA_TOKEN_PATH", filepath.Join(root, "unused"))
	t.Setenv("INTERNAL_SERVICE_KEY", "")
	f.git(f.work, "init", "-q", "-b", "main", "--separate-git-dir="+f.meta)
	f.write(filepath.Join(f.meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = "+slug+"@example.invalid\n\tname = "+slug+"\n[remote \"origin\"]\n\turl = "+server.URL+"/"+slug+"/workspace.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n")
	f.write(f.meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:workspace\n")
	f.write(filepath.Join(f.work, "notes.md"), "first\n")
	return f, remote
}

func TestPopulatedGitlinkIsRemovedBeforeEveryRunnerCommand(t *testing.T) {
	f := platformCheckout(t)
	_, marker := f.nestedRepository("nested")
	log := captureRepairLog(t)
	for _, args := range [][]string{
		{"status", "--porcelain=v1", "-z"},
		{"status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all"},
		{"diff", "--no-color", "--no-ext-diff", endOfOptions, "HEAD"},
		{"diff", "--cached", "--name-only", "-z"},
		{"diff-tree", "--no-commit-id", "--no-color", "--no-ext-diff", "-p", "-r", "--root", endOfOptions, "HEAD"},
		{"log", "--no-ext-diff", "-n5", "--pretty=format:%H", endOfOptions},
		{"branch", "--list"},
		{"switch", "-c", "feature"},
		{"ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z", "--", "."},
		{"add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"},
		{"reset", "-q", "HEAD", "--", "notes.md"},
		{"rm", "-r", "--cached", "--ignore-unmatch", "--", "nested"},
		{"rev-parse", "HEAD"},
		{"ls-tree", "HEAD"},
		{"cat-file", "-t", "HEAD"},
		{"ls-remote", endOfOptions, "origin"},
		{"fetch", "--no-tags", endOfOptions, "origin"},
		{"push", endOfOptions, "origin", "HEAD:refs/heads/main"},
		{"merge-base", "--is-ancestor", "HEAD", "HEAD"},
		{"merge", "--ff-only", "HEAD"},
		{"-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit", "--no-verify", "-am", "c"},
		{"-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit-tree", "HEAD^{tree}", "-m", "c"},
		{"merge-tree", "--write-tree", "HEAD", "HEAD"},
	} {
		f.stageGitlink("nested")
		log.Reset()
		stdin := ""
		if args[0] == "add" {
			stdin = ":(literal)notes.md\x00"
		}
		_, gerr := DefaultGitRunner(t.Context(), f.work, args, stdin, 0)
		if gerr != nil && strings.Contains(gerr.Message, "unsafe key") {
			t.Errorf("%v: refused: %+v", args, gerr)
		}
		requireNotRun(t, marker)
		if entry := f.indexEntry("nested"); entry != "" {
			t.Errorf("%v: gitlink still in the index: %s", args, entry)
		}
		if line := log.String(); strings.Count(line, "removed a nested repository from the index") != 1 || !strings.Contains(line, `"path":"nested"`) || strings.Contains(line, "bbbb") {
			t.Errorf("%v: repair log %q", args, line)
		}
	}
}

func TestUnpopulatedGitlinkIsLeftAlone(t *testing.T) {
	f := platformCheckout(t)
	nested, _ := f.nestedRepository("nested")
	f.stageGitlink("nested")
	if err := os.RemoveAll(filepath.Join(nested, ".git")); err != nil {
		t.Fatal(err)
	}
	log := captureRepairLog(t)
	if _, gerr := runStatus(t, f.work); gerr != nil {
		t.Fatal(gerr)
	}
	if !strings.HasPrefix(f.indexEntry("nested"), "160000 ") || log.Len() != 0 {
		t.Fatalf("unpopulated gitlink changed: %q %q", f.indexEntry("nested"), log.String())
	}
}

func TestCommitLeavesANestedRepositoryUntracked(t *testing.T) {
	f := platformCheckout(t)
	_, first := f.nestedRepository("nested")
	_, marker := f.nestedRepository("deeper/inside")
	f.write(filepath.Join(f.work, "deeper", "sibling.md"), "kept\n")
	res, gerr := GitCommit(t.Context(), nil, f.work, "save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
	if gerr != nil || res.Empty {
		t.Fatalf("commit: %+v %+v", res, gerr)
	}
	if tracked := f.git(f.work, "ls-files", "-s"); strings.Contains(tracked, "160000") || !strings.Contains(tracked, "deeper/sibling.md") || !strings.Contains(tracked, "notes.md") {
		t.Fatalf("tracked: %s", tracked)
	}
	out, gerr := runStatus(t, f.work)
	if gerr != nil || !strings.Contains(out, "?? nested/") || !strings.Contains(out, "?? deeper/inside/") {
		t.Fatalf("status %q %+v", out, gerr)
	}
	requireNotRun(t, first)
	requireNotRun(t, marker)
}

func TestCommitAndPushSavesOtherFilesBesideARecordedNestedRepository(t *testing.T) {
	f, remote := pushableCheckout(t, "nora")
	nested, marker := f.nestedRepository("nested")
	nestedHead := f.git(nested, "rev-parse", "HEAD")
	f.git(f.work, "add", "notes.md")
	f.stageGitlink("nested")
	f.git(f.work, "commit", "-qm", "recorded nested repository")
	f.git(f.work, "push", "-q", remote, "main")
	f.git(f.work, "fetch", "-q", "--no-recurse-submodules", remote, "+refs/heads/main:refs/remotes/origin/main")
	if tree := f.git(remote, "ls-tree", "-r", "main"); !strings.Contains(tree, "160000 commit "+nestedHead+"\tnested") || strings.Contains(tree, "nested/") {
		t.Fatalf("remote before repair: %s", tree)
	}
	if exec.Command("git", "--git-dir="+remote, "cat-file", "-e", nestedHead).Run() == nil {
		t.Fatal("remote holds the nested repository's commit")
	}
	f.write(filepath.Join(f.work, "notes.md"), "saved\n")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}}
	res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if gerr != nil || !res.Committed || !res.Pushed {
		t.Fatalf("checkpoint: %+v %+v", res, gerr)
	}
	requireNotRun(t, marker)
	if got := f.git(remote, "show", "main:notes.md"); got != "saved" {
		t.Fatalf("notes.md on remote: %q", got)
	}
	if tree := f.git(remote, "ls-tree", "-r", "main"); strings.Contains(tree, "nested") {
		t.Fatalf("remote after repair: %s", tree)
	}
	f.write(filepath.Join(f.work, "notes.md"), "saved again\n")
	res, gerr = CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if gerr != nil || !res.Committed || !res.Pushed {
		t.Fatalf("second checkpoint: %+v %+v", res, gerr)
	}
	requireNotRun(t, marker)
	if entry := f.indexEntry("nested"); entry != "" || strings.Contains(f.git(remote, "ls-tree", "-r", "main"), "nested") {
		t.Fatalf("gitlink returned: %q", entry)
	}
	if got := f.git(nested, "rev-parse", "HEAD"); got != nestedHead {
		t.Fatalf("nested repository changed: %s", got)
	}
}

func TestGitlinkIsFoundInEveryIndexFormat(t *testing.T) {
	for name, prepare := range map[string][]string{
		"version 4":      {"update-index", "--index-version", "4"},
		"extended flags": {"add", "-N", "later.md"},
	} {
		t.Run(name, func(t *testing.T) {
			f := platformCheckout(t)
			_, marker := f.nestedRepository("zz/nested")
			f.write(filepath.Join(f.work, "later.md"), "later\n")
			f.stageGitlink("zz/nested")
			f.git(f.work, prepare...)
			if _, gerr := runStatus(t, f.work); gerr != nil {
				t.Fatal(gerr)
			}
			requireNotRun(t, marker)
			if entry := f.indexEntry("zz/nested"); entry != "" {
				t.Fatalf("gitlink still in the index: %s", entry)
			}
		})
	}
	t.Run("split index", func(t *testing.T) {
		f := platformCheckout(t)
		f.git(f.work, "update-index", "--split-index")
		requireRefused(t, f.work, "<split-index>")
	})
}

func TestGitlinkThatCannotBeRemovedIsRefused(t *testing.T) {
	f := platformCheckout(t)
	_, marker := f.nestedRepository("nested")
	f.stageGitlink("nested")
	f.write(filepath.Join(f.meta, "index.lock"), "")
	_, gerr := runStatus(t, f.work)
	if gerr == nil || gerr.Code != ErrInternal || !strings.Contains(gerr.Message, "untrack nested repository nested") {
		t.Fatalf("expected refusal, got %+v", gerr)
	}
	requireNotRun(t, marker)
}

func TestGuardFailureIsLoggedWithItsCause(t *testing.T) {
	f := platformCheckout(t)
	f.nestedRepository("nested")
	f.stageGitlink("nested")
	f.write(filepath.Join(f.meta, "index.lock"), "")
	out := captureRepairLog(t)
	if err := GuardCustomerCheckout(t.Context(), f.work, WorkspaceGitEnv(map[string]string{"PATH": os.Getenv("PATH")}, f.work)); err == nil {
		t.Fatal("guard accepted a checkout whose index cannot be repaired")
	}
	if !strings.Contains(out.String(), "workspace-git: refused a workspace checkout") || !strings.Contains(out.String(), "untrack nested repository nested") {
		t.Fatalf("guard failure log %q", out.String())
	}
}
