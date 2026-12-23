package internalroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

type commitCheckout struct {
	t            *testing.T
	root         string
	work         string
	remote       string
	project      string
	refuseProof  bool
	storeFailing bool
	afterStatus  func()
}

func newCommitCheckout(t *testing.T, project string) *commitCheckout {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &commitCheckout{t: t, root: root, project: project, remote: filepath.Join(root, "remote.git")}
	alice := filepath.Join(root, "customers", "alice")
	c.work = alice
	c.initRepo(alice)
	if project != "" {
		c.work = filepath.Join(alice, "projects", project)
		c.initRepo(c.work)
	}
	c.git(root, "init", "-q", "--bare", "-b", "main", c.remote)
	c.git(c.work, "remote", "add", "origin", c.remote)
	c.write("README.md", "hello\n")
	c.write("server/index.js", "listen()\n")
	c.write("server/lib/db.js", "query()\n")
	c.write("server-notes.md", "keep me\n")
	if code, body := c.commit(nil); code != http.StatusOK {
		t.Fatalf("first save: %d %v", code, body)
	}
	return c
}

func (c *commitCheckout) initRepo(dir string) {
	c.t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.t.Fatal(err)
	}
	c.git(dir, "init", "-q", "-b", "main")
}

func (c *commitCheckout) git(dir string, args ...string) string {
	c.t.Helper()
	out, gerr := plainGit(c.t.Context(), dir, args, "", 0)
	if gerr != nil {
		c.t.Fatalf("git %v: %+v", args, gerr)
	}
	return strings.TrimSpace(out)
}

func plainGit(ctx context.Context, dir string, args []string, stdin string, _ time.Duration) (string, *workspace.GitError) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = workspace.WorkspaceGitEnv(map[string]string{"PATH": os.Getenv("PATH")}, dir)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &workspace.GitError{Code: workspace.ErrGitFailed, Cwd: dir, Stderr: stderr.String()}
	}
	return stdout.String(), nil
}

// The production runner refuses file remotes, so only remote commands bypass it.
func localRemoteGit(ctx context.Context, dir string, args []string, stdin string, timeout time.Duration) (string, *workspace.GitError) {
	switch args[0] {
	case "fetch", "ls-remote", "push":
		return plainGit(ctx, dir, args, stdin, timeout)
	}
	return workspace.DefaultGitRunner(ctx, dir, args, stdin, timeout)
}

func (c *commitCheckout) write(name, body string) {
	c.t.Helper()
	target := filepath.Join(c.work, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *commitCheckout) onDisk(name string) bool {
	_, err := os.Lstat(filepath.Join(c.work, name))
	return err == nil
}

func (c *commitCheckout) commit(deletePaths any) (int, map[string]any) {
	c.t.Helper()
	body := map[string]any{"slug": "alice", "agentId": "octogee-alice-coach", "message": "save"}
	repo := workspace.CheckoutRepository{Kind: "workspace"}
	if c.project != "" {
		body["project"] = c.project
		repo.Kind = "unrecorded-project"
	}
	if deletePaths != nil {
		body["deletePaths"] = deletePaths
	}
	store := func(_ context.Context, target workspace.BlobTarget, _ string, contents []byte, _ string, _ bool) (workspace.StoredBlob, error) {
		if c.storeFailing {
			return workspace.StoredBlob{}, fmt.Errorf("store unavailable")
		}
		sum := sha256.Sum256(contents)
		sha := hex.EncodeToString(sum[:])
		return workspace.StoredBlob{GCSPath: target.GCSPrefix + "/.objects/" + sha, SHA256: sha, Size: int64(len(contents))}, nil
	}
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{
		Getenv: func(k string) string {
			return map[string]string{"CUSTOMERS_DIR": filepath.Join(c.root, "customers")}[k]
		},
		Runner: func(ctx context.Context, dir string, args []string, stdin string, timeout time.Duration) (string, *workspace.GitError) {
			out, gerr := localRemoteGit(ctx, dir, args, stdin, timeout)
			if args[0] == "status" && c.afterStatus != nil {
				c.afterStatus()
			}
			return out, gerr
		},
		VerifyProof: func(context.Context, CommitProofTarget, string, string, string) (workspace.CheckoutRepository, bool, error) {
			return repo, !c.refuseProof, nil
		},
		Divert: func(ctx context.Context, dir string, target workspace.BlobTarget, retain bool, exclude []string) workspace.DivertResult {
			return workspace.DivertWorktreeBinaries(ctx, localRemoteGit, store, dir, target, retain, exclude)
		},
	})
	raw, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/commit", bytes.NewReader(raw)))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		c.t.Fatalf("response %q: %v", w.Body.String(), err)
	}
	return w.Code, out
}

func (c *commitCheckout) saved(ref string) []string {
	c.t.Helper()
	return strings.Split(c.git(c.remote, "ls-tree", "-r", "--name-only", ref), "\n")
}

func (c *commitCheckout) requireRefused(code int, body map[string]any, status int, errorCode string, names ...string) {
	c.t.Helper()
	if code != status || body["code"] != errorCode {
		c.t.Fatalf("answer = %d %v, want %d %s", code, body, status, errorCode)
	}
	for _, name := range names {
		if text, _ := body["error"].(string); !strings.Contains(text, name) {
			c.t.Fatalf("answer does not name %q: %v", name, body)
		}
	}
}

func TestCommitDeletesNamedPathsTogetherWithOtherChanges(t *testing.T) {
	for _, project := range []string{"app", ""} {
		t.Run("project="+project, func(t *testing.T) {
			c := newCommitCheckout(t, project)
			c.write("old.md", "old\n")
			c.write("README.md", "second\n")
			if code, body := c.commit(nil); code != http.StatusOK || body["deleted"] != nil {
				t.Fatalf("plain save: %d %v", code, body)
			}
			c.write("README.md", "third\n")

			code, body := c.commit([]string{"server/", "old.md"})

			want := []any{map[string]any{"path": "server", "files": float64(2)}, map[string]any{"path": "old.md", "files": float64(1)}}
			if code != http.StatusOK || body["pushed"] != true || !reflect.DeepEqual(body["deleted"], want) {
				t.Fatalf("answer = %d %v", code, body)
			}
			if got := strings.Join(c.saved("main"), " "); got != "README.md server-notes.md" {
				t.Fatalf("saved files = %s", got)
			}
			if got := c.git(c.remote, "show", "main:README.md"); got != "third" {
				t.Fatalf("the other change was not saved: %q", got)
			}
			if c.onDisk("server") || c.onDisk("old.md") || !c.onDisk("server-notes.md") {
				t.Fatal("the checkout does not match the commit")
			}
			if got := c.git(c.remote, "show", "main~1:server/lib/db.js"); got != "query()" {
				t.Fatalf("history lost the deleted file: %q", got)
			}
		})
	}
}

func TestCommitRefusesUnsafeDeletePaths(t *testing.T) {
	c := newCommitCheckout(t, "app")
	head := c.git(c.remote, "rev-parse", "main")
	c.write("README.md", "pending\n")
	tooMany := make([]string, 51)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("file-%d", i)
	}
	for _, paths := range []any{
		[]string{""}, []string{"."}, []string{"./"}, []string{"/"}, []string{filepath.Join(c.work, "README.md")},
		[]string{".."}, []string{"../app/README.md"}, []string{"server/../README.md"}, []string{"server//index.js"}, []string{"./README.md"},
		[]string{".git"}, []string{".git/config"}, []string{"server/.GIT/config"},
		[]string{"server", "../../../bob"}, []string{"server\x00"}, tooMany, "server", []any{"server", 7}, map[string]any{"path": "server"},
	} {
		code, body := c.commit(paths)
		c.requireRefused(code, body, http.StatusBadRequest, "BAD_DELETE_PATHS")
	}
	for _, name := range []string{".files", ".files/manifest.json"} {
		code, body := c.commit([]string{name})
		c.requireRefused(code, body, http.StatusConflict, "DELETE_PROTECTED", name)
	}
	if c.git(c.remote, "rev-parse", "main") != head || !c.onDisk("server/index.js") || !c.onDisk(".git/config") {
		t.Fatal("a refused request changed the project")
	}
}

func TestCommitProtectsWorkspaceStateFromDeletePaths(t *testing.T) {
	c := newCommitCheckout(t, "")
	c.write("BOOTSTRAP.md", "custom first run\n")
	c.write("projects/app/README.md", "another repository\n")
	if code, body := c.commit(nil); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, body)
	}
	for _, name := range []string{"BOOTSTRAP.md", "projects", "projects/app/README.md", ".openclaw/tmp", ".system/.mounted"} {
		code, body := c.commit([]string{name})
		c.requireRefused(code, body, http.StatusConflict, "DELETE_PROTECTED", name)
	}
	if !c.onDisk("BOOTSTRAP.md") || !c.onDisk("projects/app/README.md") {
		t.Fatal("protected workspace files were deleted")
	}
}

func TestCommitWithAMissingDeletePathSavesNothing(t *testing.T) {
	c := newCommitCheckout(t, "app")
	head := c.git(c.remote, "rev-parse", "main")
	c.write("README.md", "pending\n")
	for _, missing := range []string{"servr", "server/*.js", "README.md/x"} {
		code, body := c.commit([]string{"server", missing})
		c.requireRefused(code, body, http.StatusConflict, "DELETE_PATH_NOT_FOUND", missing)
	}
	if c.git(c.work, "rev-parse", "HEAD") != head || c.git(c.remote, "rev-parse", "main") != head {
		t.Fatal("a commit was created")
	}
	if !c.onDisk("server/index.js") {
		t.Fatal("the existing path was deleted although the request was refused")
	}
}

func TestCommitRefusesToDeleteContentThatWasNeverSaved(t *testing.T) {
	for name, change := range map[string]func(*commitCheckout){
		"edited file": func(c *commitCheckout) { c.write("server/index.js", "listen(8080)\n") },
		"new file":    func(c *commitCheckout) { c.write("server/draft.md", "draft\n") },
		"untracked and rewritten": func(c *commitCheckout) {
			c.git(c.work, "rm", "-q", "--cached", "server/index.js")
			c.write("server/index.js", "listen(8080)\n")
		},
		"staged new file": func(c *commitCheckout) { c.write("server/draft.md", "draft\n"); c.git(c.work, "add", ".") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCheckout(t, "app")
			change(c)
			code, body := c.commit([]string{"server"})
			c.requireRefused(code, body, http.StatusConflict, "DELETE_NOT_SAVED", "server/")
			if !c.onDisk("server/index.js") || !c.onDisk("server/lib/db.js") {
				t.Fatal("files were deleted")
			}
			if code, body := c.commit(nil); code != http.StatusOK {
				t.Fatalf("save: %d %v", code, body)
			}
			if code, body := c.commit([]string{"server"}); code != http.StatusOK || c.onDisk("server") {
				t.Fatalf("delete after saving: %d %v", code, body)
			}
		})
	}
}

func TestCommitRefusesToDeleteChangesThatGitStatusHides(t *testing.T) {
	for name, hide := range map[string]func(*commitCheckout){
		"dropped from the index and ignored": func(c *commitCheckout) { c.git(c.work, "rm", "-q", "--cached", "server/index.js") },
		"assumed unchanged":                  func(c *commitCheckout) { c.git(c.work, "update-index", "--assume-unchanged", "server/index.js") },
		"skipped in the worktree":            func(c *commitCheckout) { c.git(c.work, "update-index", "--skip-worktree", "server/index.js") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCheckout(t, "app")
			c.write(".gitignore", "server/index.js\n")
			if code, body := c.commit(nil); code != http.StatusOK {
				t.Fatalf("save: %d %v", code, body)
			}
			hide(c)
			c.write("server/index.js", "listen(8080)\n")
			code, body := c.commit([]string{"server"})
			c.requireRefused(code, body, http.StatusConflict, "DELETE_NOT_SAVED", "server/index.js")
			if !c.onDisk("server/index.js") || !c.onDisk("server/lib/db.js") {
				t.Fatal("files were deleted")
			}
		})
	}
}

func TestCommitKeepsAFileThatIsSavedDuringTheDelete(t *testing.T) {
	for name, save := range map[string]func(c *commitCheckout){
		"edited in place": func(c *commitCheckout) { c.write("server/lib/db.js", "insert()\n") },
		"replaced": func(c *commitCheckout) {
			c.write("db.tmp", "insert()\n")
			if err := os.Rename(filepath.Join(c.work, "db.tmp"), filepath.Join(c.work, "server/lib/db.js")); err != nil {
				c.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCheckout(t, "app")
			c.afterStatus = func() { c.afterStatus = nil; save(c) }
			code, body := c.commit([]string{"server"})
			c.requireRefused(code, body, http.StatusConflict, "DELETE_NOT_SAVED", "server/lib/db.js")
			if code, body := c.commit(nil); code != http.StatusOK {
				t.Fatalf("save: %d %v", code, body)
			}
			if got := c.git(c.remote, "show", "main:server/lib/db.js"); got != "insert()" || !c.onDisk("server/index.js") {
				t.Fatalf("the new content was lost: %q", got)
			}
		})
	}
}

func TestCommitKeepsAnAssetThatIsSavedDuringTheDelete(t *testing.T) {
	c := newCommitCheckout(t, "app")
	c.write("public/logo.png", "\x89PNG\x00one")
	if code, body := c.commit(nil); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, body)
	}
	c.afterStatus = func() { c.afterStatus = nil; c.write("public/logo.png", "\x89PNG\x00two") }
	code, body := c.commit([]string{"public"})
	c.requireRefused(code, body, http.StatusConflict, "DELETE_NOT_SAVED", "public/logo.png")
	if !c.onDisk("public/logo.png") {
		t.Fatal("the new image was lost")
	}
}

func TestDeletingNoPathsRemovesNothing(t *testing.T) {
	c := newCommitCheckout(t, "app")
	deleted, gerr := workspace.DeleteSavedPaths(t.Context(), localRemoteGit, c.work, workspace.CheckoutRepository{}, "", nil)
	if gerr != nil || len(deleted) != 0 || !c.onDisk("README.md") || !c.onDisk("server/index.js") {
		t.Fatalf("deleted = %v %v", deleted, gerr)
	}
}

func TestADeleteThatStopsHalfwayCanBeSentAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only folder")
	}
	c := newCommitCheckout(t, "app")
	locked := filepath.Join(c.work, "server", "lib")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	code, body := c.commit([]string{"server"})
	c.requireRefused(code, body, http.StatusInternalServerError, "INTERNAL", "same request")
	if c.onDisk("server/index.js") || !c.onDisk("server/lib/db.js") {
		t.Fatal("the delete did not stop halfway")
	}
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"path": "server", "files": float64(2)}}
	if code, body := c.commit([]string{"server"}); code != http.StatusOK || !reflect.DeepEqual(body["deleted"], want) {
		t.Fatalf("second try: %d %v", code, body)
	}
	if got := strings.Join(c.saved("main"), " "); got != "README.md server-notes.md" {
		t.Fatalf("saved files = %s", got)
	}
}

func TestCommitDeleteDoesNotFollowSymlinks(t *testing.T) {
	for name, paths := range map[string][]string{"folder": {"server"}, "file below it": {"server/index.js"}} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCheckout(t, "app")
			outside := filepath.Join(c.root, "customers", "bob")
			if err := os.Rename(filepath.Join(c.work, "server"), outside); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(c.work, "server")); err != nil {
				t.Fatal(err)
			}
			if code, body := c.commit(paths); code != http.StatusConflict {
				t.Fatalf("answer = %d %v", code, body)
			}
			for _, kept := range []string{"index.js", "lib/db.js"} {
				if _, err := os.Stat(filepath.Join(outside, kept)); err != nil {
					t.Fatalf("a file outside the project was deleted: %v", err)
				}
			}
		})
	}
}

func TestCommitDeletesASavedProjectAsset(t *testing.T) {
	c := newCommitCheckout(t, "app")
	c.write("public/logo.png", "\x89PNG\x00one")
	c.write("public-press/photo.png", "\x89PNG\x00press")
	c.write("public/index.html", "<img>\n")
	if code, body := c.commit(nil); code != http.StatusOK || body["divertedBlobs"] != float64(2) {
		t.Fatalf("save: %d %v", code, body)
	}
	c.write("public/logo.png", "\x89PNG\x00two")
	code, body := c.commit([]string{"public"})
	c.requireRefused(code, body, http.StatusConflict, "DELETE_NOT_SAVED", "public/logo.png")
	if code, body := c.commit(nil); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, body)
	}

	code, body = c.commit([]string{"public"})

	if want := []any{map[string]any{"path": "public", "files": float64(2)}}; code != http.StatusOK || !reflect.DeepEqual(body["deleted"], want) {
		t.Fatalf("answer = %d %v", code, body)
	}
	manifest := c.git(c.remote, "show", "main:.files/manifest.json")
	if c.onDisk("public") || strings.Contains(manifest, "logo.png") {
		t.Fatal("the asset is still part of the project")
	}
	if !c.onDisk("public-press/photo.png") || !strings.Contains(manifest, "public-press/photo.png") {
		t.Fatal("an asset in a folder with a similar name was deleted")
	}
	if !strings.Contains(c.git(c.remote, "show", "main~1:.files/manifest.json"), "public/logo.png") {
		t.Fatal("history lost the asset")
	}
}

func TestTheSameDeleteCanBeSentAgainAfterAFailedSave(t *testing.T) {
	lock := func(c *commitCheckout) string { return filepath.Join(c.work, ".git", "index.lock") }
	for name, tc := range map[string]struct {
		breakSave, repair func(*commitCheckout)
		status            int
		code              string
	}{
		"binary store unavailable": {
			breakSave: func(c *commitCheckout) { c.storeFailing = true },
			repair:    func(c *commitCheckout) { c.storeFailing = false },
			status:    http.StatusServiceUnavailable, code: "BLOB_DIVERSION_FAILED",
		},
		"index locked": {
			breakSave: func(c *commitCheckout) {
				if err := os.WriteFile(lock(c), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			repair: func(c *commitCheckout) {
				if err := os.Remove(lock(c)); err != nil {
					t.Fatal(err)
				}
			},
			status: http.StatusInternalServerError, code: "GIT_FAILED",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCheckout(t, "app")
			c.write("public/logo.png", "\x89PNG\x00one")
			if code, body := c.commit(nil); code != http.StatusOK {
				t.Fatalf("save: %d %v", code, body)
			}
			c.write("photo.png", "\x89PNG\x00new")
			tc.breakSave(c)
			code, body := c.commit([]string{"server", "public/logo.png"})
			c.requireRefused(code, body, tc.status, tc.code, "same request")
			tc.repair(c)
			if code, body := c.commit([]string{"server", "public/logo.png"}); code != http.StatusOK || body["pushed"] != true {
				t.Fatalf("second try: %d %v", code, body)
			}
			if got := strings.Join(c.saved("main"), " "); strings.Contains(got, "server/") || strings.Contains(c.git(c.remote, "show", "main:.files/manifest.json"), "logo.png") {
				t.Fatalf("saved files = %s", got)
			}
		})
	}
}

func TestADeleteWhosePushFailsIsStillReported(t *testing.T) {
	c := newCommitCheckout(t, "app")
	c.git(c.work, "remote", "set-url", "origin", filepath.Join(c.root, "gone.git"))
	code, body := c.commit([]string{"server"})
	c.requireRefused(code, body, http.StatusBadGateway, "PUSH_FAILED", "without naming those paths")
	if want := []any{map[string]any{"path": "server", "files": float64(2)}}; !reflect.DeepEqual(body["deleted"], want) {
		t.Fatalf("answer = %v", body)
	}
	c.git(c.work, "remote", "set-url", "origin", c.remote)
	if code, body := c.commit(nil); code != http.StatusOK {
		t.Fatalf("second try: %d %v", code, body)
	}
	if got := strings.Join(c.saved("main"), " "); got != "README.md server-notes.md" {
		t.Fatalf("saved files = %s", got)
	}
}

func TestAnUnprovenAgentCannotDelete(t *testing.T) {
	c := newCommitCheckout(t, "app")
	c.refuseProof = true
	code, body := c.commit([]string{"server"})
	c.requireRefused(code, body, http.StatusForbidden, "PROOF_REJECTED")
	if !c.onDisk("server/index.js") {
		t.Fatal("files were deleted without a proof")
	}
}
