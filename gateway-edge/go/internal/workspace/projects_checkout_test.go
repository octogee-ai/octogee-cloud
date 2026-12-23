package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const githubCheckpointFixtureID = "0123456789abcdef0123456789abcdef"

func (f guardFixture) projectCheckout(slug, name, repo, branch string) string {
	f.t.Helper()
	work := filepath.Join(f.work, "projects", name)
	meta := filepath.Join(f.root, "git-metadata", slug, "projects", name+".git")
	if err := os.MkdirAll(filepath.Dir(meta), 0700); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.root, "init", "-q", "-b", branch, "--separate-git-dir="+meta, work)
	remoteName, _, _ := strings.Cut(repo, "@")
	f.write(filepath.Join(meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[remote \"origin\"]\n\turl = "+os.Getenv("GITEA_URL")+"/"+slug+"/"+remoteName+".git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \""+branch+"\"]\n\tremote = origin\n\tmerge = refs/heads/"+branch+"\n")
	f.write(meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:"+repo+"\n")
	f.write(filepath.Join(work, "README.md"), name+"\n")
	f.git(work, "add", "README.md")
	f.git(work, "-c", "user.name=p", "-c", "user.email=p@example.invalid", "commit", "-qm", "project")
	f.write(filepath.Join(work, "README.md"), name+" edited\n")
	return work
}

func TestWorkspaceCheckpointLeavesProjectCheckoutsToTheirOwnRepositories(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "recorded as gitlinks"}[recorded], func(t *testing.T) {
			f, remote := pushableCheckout(t, "nora")
			demo := f.projectCheckout("nora", "demo", "demo@71", "main")
			github := f.projectCheckout("nora", "gh", "github_checkpoint_"+githubCheckpointFixtureID, "octogee-"+githubCheckpointFixtureID)
			if recorded {
				f.git(f.work, "add", "notes.md")
				f.stageGitlink("projects/demo")
				f.stageGitlink("projects/gh")
				f.git(f.work, "commit", "-qm", "projects recorded")
				f.git(f.work, "push", "-q", remote, "main")
				f.git(f.work, "fetch", "-q", "--no-recurse-submodules", remote, "+refs/heads/main:refs/remotes/origin/main")
				f.write(filepath.Join(f.work, "notes.md"), "edited\n")
			}
			log := captureRepairLog(t)
			res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, CommitAndPushOptions{
				Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"},
			})
			if gerr != nil || !res.Committed || !res.Pushed {
				t.Fatalf("checkpoint: %+v %+v", res, gerr)
			}
			if tree := f.git(remote, "ls-tree", "-r", "main"); strings.Contains(tree, "projects") || !strings.Contains(tree, "notes.md") {
				t.Fatalf("workspace remote: %s", tree)
			}
			if got := strings.Count(log.String(), "removed a nested repository from the index"); recorded != (got == 2) || !recorded && got != 0 {
				t.Fatalf("repair log %q", log.String())
			}
			entries, gerr := GitStatus(t.Context(), nil, f.work, true)
			if gerr != nil || len(entries) != 0 {
				t.Fatalf("workspace status %+v %+v", entries, gerr)
			}
			clean, _, gerr := CheckCleanAndSyncedWithOrigin(t.Context(), nil, f.work, CheckoutRepository{Kind: "workspace"})
			if gerr != nil || !clean {
				t.Fatalf("workspace not clean and synced: %+v", gerr)
			}
			id := int64(71)
			for dir, repo := range map[string]CheckoutRepository{demo: {Kind: "repository", ID: &id}, github: {Kind: "project-checkpoint"}} {
				c, gerr := GitCommit(t.Context(), nil, dir, "project save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, repo)
				if gerr != nil || c.Empty || f.git(dir, "ls-files", "-s", "--stage") == "" {
					t.Fatalf("project commit in %s: %+v %+v", dir, c, gerr)
				}
				if got := f.git(dir, "show", "HEAD:README.md"); !strings.HasSuffix(got, "edited") {
					t.Fatalf("project %s saved %q", dir, got)
				}
			}
		})
	}
}

// A sync can move the private branch on the Git host while this checkout
// holds work that has not been saved yet. Saving then never writes files.
func TestProjectSaveLeavesTheMergeOfAPrivateBranchToItsCheckout(t *testing.T) {
	const branch = "octogee-" + githubCheckpointFixtureID
	f, _ := pushableCheckout(t, "ines")
	remote := filepath.Join(f.root, "store", "ines", "github_checkpoint_"+githubCheckpointFixtureID+".git")
	f.git(f.root, "init", "-q", "--bare", "-b", branch, remote)
	f.git(remote, "config", "http.receivepack", "true")
	work := f.projectCheckout("ines", "gh", "github_checkpoint_"+githubCheckpointFixtureID, branch)
	f.git(work, "config", "user.name", "a")
	f.git(work, "config", "user.email", "a@example.invalid")
	f.git(work, "push", "-q", remote, branch)
	other := filepath.Join(f.root, "sync")
	f.git(f.root, "clone", "-q", remote, other)
	arrive := func(content string) string {
		f.write(filepath.Join(other, "from-github.md"), content+"\n")
		f.git(other, "add", "from-github.md")
		f.git(other, "-c", "user.name=s", "-c", "user.email=s@example.invalid", "commit", "-qm", content)
		f.git(other, "push", "-q", "origin", branch)
		return f.git(other, "rev-parse", "HEAD")
	}
	save := func() (CommitAndPushResult, *GitError) {
		return CommitAndPushWorkspace(t.Context(), nil, work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "project-checkpoint"}})
	}

	arrived := arrive("one")
	if res, gerr := save(); gerr != nil || !res.Committed || res.Pushed || res.PushError != fmt.Sprintf(mergeByHandMsg, "origin/"+branch) {
		t.Fatalf("save: %+v %+v", res, gerr)
	}
	if _, err := os.Stat(filepath.Join(work, "from-github.md")); !os.IsNotExist(err) || f.git(work, "status", "--porcelain=v1") != "" || f.git(remote, "rev-parse", branch) != arrived {
		t.Fatalf("the refused save changed the checkout or the branch: %v", err)
	}

	if _, gerr := DefaultGitRunner(t.Context(), work, []string{"merge", "--no-edit", "refs/remotes/origin/" + branch}, "", 0); gerr != nil {
		t.Fatal(gerr)
	}
	if res, gerr := save(); gerr != nil || !res.Pushed {
		t.Fatalf("saving must work once the branch is merged: %+v %+v", res, gerr)
	}
	if got := f.git(remote, "show", branch+":from-github.md") + "|" + f.git(remote, "show", branch+":README.md"); got != "one|gh edited" {
		t.Fatalf("private branch content: %q", got)
	}

	f.git(other, "pull", "-q", "--ff-only", "origin", branch)
	arrived = arrive("two")
	if res, gerr := save(); gerr != nil || !res.Pushed || res.Commit != arrived || f.git(work, "show", "HEAD:from-github.md") != "two" {
		t.Fatalf("a checkout without its own commits must follow the branch: %+v %+v", res, gerr)
	}
}

// The owner can push to a hosted project from their own computer while this
// checkout holds work that has not been saved.
func TestProjectSaveKeepsCommitsTheOwnerPushedFromElsewhere(t *testing.T) {
	author := CommitAuthor{Name: "a", Email: "a@example.invalid"}
	id := int64(71)
	for _, tc := range []struct{ name, slug, pushed, pushError string }{
		{"different files", "lena", "from-laptop.md", ""},
		{"same file", "yuki", "README.md", checkpointConflictMsg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := pushableCheckout(t, tc.slug)
			remote := filepath.Join(f.root, "store", tc.slug, "demo.git")
			f.git(f.root, "init", "-q", "--bare", "-b", "main", remote)
			f.git(remote, "config", "http.receivepack", "true")
			work := f.projectCheckout(tc.slug, "demo", "demo@71", "main")
			f.git(work, "push", "-q", remote, "main")

			laptop := filepath.Join(f.root, "laptop")
			f.git(f.root, "clone", "-q", remote, laptop)
			f.write(filepath.Join(laptop, tc.pushed), "from the owner's computer\n")
			f.git(laptop, "add", tc.pushed)
			f.git(laptop, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qm", "pushed")
			f.git(laptop, "push", "-q", "origin", "main")
			pushed := f.git(laptop, "rev-parse", "HEAD")

			res, gerr := CommitAndPushWorkspace(t.Context(), nil, work, CommitAndPushOptions{Author: author, Message: "save", Repository: CheckoutRepository{Kind: "repository", ID: &id}})
			if gerr != nil || !res.Committed || res.PushError != tc.pushError || res.Pushed != (tc.pushError == "") {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			if got := f.git(work, "show", "HEAD:README.md"); got != "demo edited" {
				t.Fatalf("the save lost its own change: %q", got)
			}
			if status := f.git(work, "status", "--porcelain=v1"); status != "" {
				t.Fatalf("checkout left unsettled: %q", status)
			}
			head := f.git(remote, "rev-parse", "main")
			if tc.pushError != "" {
				if head != pushed || f.git(remote, "show", "main:README.md") != "from the owner's computer" {
					t.Fatalf("a conflicting save replaced what the owner pushed: %s", head)
				}
				return
			}
			if got := f.git(remote, "show", "main:from-laptop.md") + "|" + f.git(remote, "show", "main:README.md"); got != "from the owner's computer|demo edited" {
				t.Fatalf("the project lost one side: %q", got)
			}
			if f.git(remote, "merge-base", "--is-ancestor", pushed, "main") != "" {
				t.Fatal("the owner's commit is not in the project's history")
			}
		})
	}
}

// A save that could not be joined or pushed for another reason than a conflict
// must say so: the next step is to retry or sign in, not to merge.
func TestProjectSaveReportsTheRealFailure(t *testing.T) {
	const checkpointBranch = "octogee-" + githubCheckpointFixtureID
	id := int64(71)
	refused := &GitError{Code: ErrGitFailed, Status: 128, Stderr: "fatal: Authentication failed"}
	for _, tc := range []struct {
		name, slug, dir, repo, remote, branch string
		kind                                  CheckoutRepository
		arrived, fails, want                  string
		failure                               *GitError
	}{
		{"writing the joined files times out", "vera", "demo", "demo@71", "demo", "main",
			CheckoutRepository{Kind: "repository", ID: &id}, "from-laptop.md", "merge", "git timed out", &GitError{Code: ErrTimeout}},
		{"history check times out", "lova", "gh", "github_checkpoint_" + githubCheckpointFixtureID, "github_checkpoint_" + githubCheckpointFixtureID, checkpointBranch,
			CheckoutRepository{Kind: "project-checkpoint"}, "from-github.md", "merge-base", "git timed out", &GitError{Code: ErrTimeout}},
		{"conflict, then the push is not signed in", "timo", "demo", "demo@71", "demo", "main",
			CheckoutRepository{Kind: "repository", ID: &id}, "README.md", "push", "git failed (status 128)", refused},
		{"join fails without a conflict", "ruth", "demo", "demo@71", "demo", "main",
			CheckoutRepository{Kind: "repository", ID: &id}, "from-laptop.md", "merge-tree", "git failed (status 128)", refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := pushableCheckout(t, tc.slug)
			remote := filepath.Join(f.root, "store", tc.slug, tc.remote+".git")
			f.git(f.root, "init", "-q", "--bare", "-b", tc.branch, remote)
			f.git(remote, "config", "http.receivepack", "true")
			work := f.projectCheckout(tc.slug, tc.dir, tc.repo, tc.branch)
			f.git(work, "push", "-q", remote, tc.branch)
			other := filepath.Join(f.root, "other")
			f.git(f.root, "clone", "-q", remote, other)
			f.write(filepath.Join(other, tc.arrived), "from elsewhere\n")
			f.git(other, "add", tc.arrived)
			f.git(other, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qm", "arrived")
			f.git(other, "push", "-q", "origin", tc.branch)
			arrived := f.git(other, "rev-parse", "HEAD")

			failed := false
			runner := func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
				if !failed && slices.Contains(args, tc.fails) {
					failed = true
					return "", tc.failure
				}
				return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
			}
			res, gerr := CommitAndPushWorkspace(t.Context(), runner, work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: tc.kind})
			if gerr != nil || !failed || !res.Committed || res.Pushed || res.PushError != tc.want {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			if status := f.git(work, "status", "--porcelain=v1"); status != "" {
				t.Fatalf("checkout left unsettled: %q", status)
			}
			if head := f.git(remote, "rev-parse", tc.branch); head != arrived {
				t.Fatalf("a failed save moved the branch to %s", head)
			}
		})
	}
}

// The checkout is live: its owner or agent can be in the middle of a merge, or
// change files while a save runs.
func TestProjectSaveRespectsWorkInProgress(t *testing.T) {
	const branch = "main"
	id := int64(71)
	setup := func(t *testing.T, slug string, arrived map[string]string) (f guardFixture, work, remote string, save func(GitRunner) (CommitAndPushResult, *GitError)) {
		f, _ = pushableCheckout(t, slug)
		remote = filepath.Join(f.root, "store", slug, "demo.git")
		f.git(f.root, "init", "-q", "--bare", "-b", branch, remote)
		f.git(remote, "config", "http.receivepack", "true")
		work = f.projectCheckout(slug, "demo", "demo@71", branch)
		f.git(work, "config", "user.name", "a")
		f.git(work, "config", "user.email", "a@example.invalid")
		f.git(work, "push", "-q", remote, branch)
		other := filepath.Join(f.root, "other")
		f.git(f.root, "clone", "-q", remote, other)
		for name, content := range arrived {
			f.write(filepath.Join(other, name), content)
		}
		f.git(other, "add", "-A", "-f")
		f.git(other, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-q", "--allow-empty", "-m", "arrived")
		f.git(other, "push", "-q", "origin", branch)
		return f, work, remote, func(runner GitRunner) (CommitAndPushResult, *GitError) {
			return CommitAndPushWorkspace(t.Context(), runner, work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "repository", ID: &id}})
		}
	}
	duringFetch := func(change func()) GitRunner {
		return func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
			if args[0] == "fetch" {
				change()
			}
			return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		}
	}

	openMerge := func(f guardFixture, work string) {
		t.Helper()
		_, gerr := DefaultGitRunner(t.Context(), work, []string{"merge", "refs/remotes/origin/" + branch}, "", 0)
		if gerr == nil || f.git(work, "ls-files", "--unmerged") == "" {
			t.Fatalf("the fixture must leave a merge with conflicts open: %+v", gerr)
		}
	}

	t.Run("a merge opened by hand is finished by hand", func(t *testing.T) {
		f, work, remote, save := setup(t, "olga", map[string]string{"README.md": "from elsewhere\n"})
		if res, gerr := save(nil); gerr != nil || res.PushError != checkpointConflictMsg {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		before := f.git(remote, "rev-parse", branch)
		openMerge(f, work)
		refused := func(state string) {
			t.Helper()
			f.write(filepath.Join(work, "draft.md"), "mine\n")
			files := f.git(work, "ls-files", "--stage") + f.git(work, "status", "--porcelain=v1")
			if res, gerr := save(nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || gerr.Message != openMergeMsg {
				t.Fatalf("the save touched a merge that is %s: %+v %+v", state, res, gerr)
			}
			if f.git(work, "ls-files", "--stage")+f.git(work, "status", "--porcelain=v1") != files || f.git(work, "show", "HEAD:README.md") != "demo edited" || f.git(remote, "rev-parse", branch) != before {
				t.Fatalf("the refused save changed a merge that is %s", state)
			}
		}
		refused("in conflict")
		f.write(filepath.Join(work, "README.md"), "demo edited\n")
		f.git(work, "add", "README.md")
		refused("resolved")
		f.git(work, "commit", "-q", "--no-edit")
		if res, gerr := save(nil); gerr != nil || !res.Pushed {
			t.Fatalf("saving must work once the merge is committed: %+v %+v", res, gerr)
		}
		if got := f.git(remote, "show", branch+":README.md") + "|" + f.git(remote, "show", branch+":draft.md"); got != "demo edited|mine" || f.git(remote, "merge-base", "--is-ancestor", before, branch) != "" {
			t.Fatalf("the merge was not pushed: %q", got)
		}
	})

	t.Run("conflict markers without an open merge are not saved", func(t *testing.T) {
		f, work, _, save := setup(t, "oda", nil)
		f.git(work, "stash", "-q")
		f.write(filepath.Join(work, "README.md"), "another edit\n")
		f.git(work, "commit", "-qam", "another edit")
		if _, err := exec.Command("git", "-C", work, "stash", "pop").CombinedOutput(); err == nil || f.git(work, "ls-files", "--unmerged") == "" {
			t.Fatalf("the fixture must leave a conflict: %v", err)
		}
		if res, gerr := save(nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || gerr.Message != unresolvedFilesMsg {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
	})

	// The save can end after Git moved to the newer commits but before it could
	// clear its note.
	for _, tc := range []struct {
		name, slug, edited string
		arrived            map[string]string
	}{
		{"a finished join does not hold back later edits", "ravi", "notes.md", map[string]string{"notes.md": "from elsewhere\n"}},
		{"neither does one that changed no file", "runa", "README.md", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, work, remote, save := setup(t, tc.slug, tc.arrived)
			merged := false
			res, gerr := save(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
				if merged && args[0] == "merge-base" {
					return "", &GitError{Code: ErrTimeout}
				}
				out, gerr := DefaultGitRunner(ctx, cwd, args, stdin, timeout)
				if args[0] == "merge" {
					merged = true
					f.write(filepath.Join(work, tc.edited), "edited here\n")
					return "", &GitError{Code: ErrTimeout}
				}
				return out, gerr
			})
			if gerr == nil || gerr.Code != ErrTimeout {
				t.Fatalf("a check that timed out must not blame the edit on the join: %+v %+v", res, gerr)
			}
			if res, gerr = save(nil); gerr != nil || !res.Pushed || f.git(remote, "show", branch+":"+tc.edited) != "edited here" {
				t.Fatalf("the next save must work: %+v %+v", res, gerr)
			}
		})
	}

	for _, tc := range []struct {
		note, slug string
		damage     func(string) error
	}{
		{"empty", "maja", func(note string) error { return os.Truncate(note, 0) }},
		{"cut off", "milo", func(note string) error { return os.Truncate(note, 20) }},
		{"cut off after a file name", "maud", func(note string) error {
			raw, err := os.ReadFile(note)
			end := strings.Index(string(raw), "about.md\x00") + len("about.md\x00")
			return errors.Join(err, os.Truncate(note, int64(end)))
		}},
		{"unreadable", "mira", func(note string) error { return errors.Join(os.Remove(note), os.Mkdir(note, 0o700)) }},
	} {
		t.Run("files of a cut-short join are not saved when its note is "+tc.note, func(t *testing.T) {
			f, work, remote, save := setup(t, tc.slug, map[string]string{"about.md": "from elsewhere\n", "notes.md": "from elsewhere\n"})
			res, gerr := save(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
				if args[0] == "merge" {
					f.write(filepath.Join(work, "notes.md"), "from el")
					return "", &GitError{Code: ErrTimeout}
				}
				return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
			})
			if gerr == nil || gerr.Code != ErrUnfinishedMerge {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			gitDir, _ := gitMetadataDir(work)
			if err := tc.damage(filepath.Join(gitDir, unfinishedJoinNote)); err != nil {
				t.Fatal(err)
			}
			head := f.git(work, "rev-parse", "HEAD")
			if res, gerr = save(nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || f.git(work, "rev-parse", "HEAD") != head {
				t.Fatalf("the next save must be refused: %+v %+v", res, gerr)
			}
			if err := os.Remove(filepath.Join(work, "notes.md")); err != nil {
				t.Fatal(err)
			}
			if res, gerr = save(nil); gerr != nil || !res.Pushed || f.git(remote, "show", branch+":notes.md") != "from elsewhere" {
				t.Fatalf("saving must work again once the files are settled: %+v %+v", res, gerr)
			}
		})
	}

	// A machine crash can keep the note but damage the commit it names.
	t.Run("a damaged commit of a cut-short join does not block later saves", func(t *testing.T) {
		f, work, remote, save := setup(t, "saga", map[string]string{"notes.md": "from elsewhere\n"})
		res, gerr := save(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
			if args[0] != "merge" {
				return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
			}
			f.write(filepath.Join(work, "notes.md"), "from el")
			gitDir, _ := gitMetadataDir(work)
			target := args[len(args)-1]
			object := filepath.Join(gitDir, "objects", target[:2], target[2:])
			if err := errors.Join(os.Chmod(object, 0o600), os.Truncate(object, 0)); err != nil {
				t.Fatal(err)
			}
			return "", &GitError{Code: ErrTimeout}
		})
		if gerr == nil || gerr.Code != ErrUnfinishedMerge {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		if err := os.Remove(filepath.Join(work, "notes.md")); err != nil {
			t.Fatal(err)
		}
		f.write(filepath.Join(work, "README.md"), "edited again\n")
		if res, gerr = save(nil); gerr != nil || !res.Pushed || f.git(remote, "show", branch+":notes.md") != "from elsewhere" {
			t.Fatalf("saving must work again once the files are settled: %+v %+v", res, gerr)
		}
	})

	// Git's messages name files, and a file can be called anything.
	for slug, stderr := range map[string]string{
		"liv":   "fatal: Unable to create '/x/refs/heads/index.lock': File exists.",
		"livia": "error: unable to create file would be overwritten by merge/index.lock: Permission denied",
	} {
		t.Run("files stay unsaved after "+stderr, func(t *testing.T) {
			f, work, _, save := setup(t, slug, map[string]string{"notes.md": "from elsewhere\n"})
			res, gerr := save(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
				if args[0] == "merge" {
					f.write(filepath.Join(work, "notes.md"), "from elsewhere\n")
					return "", &GitError{Code: ErrGitFailed, Status: 1, Stderr: stderr}
				}
				return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
			})
			if gerr == nil || gerr.Code != ErrUnfinishedMerge {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			if res, gerr = save(nil); gerr == nil || gerr.Code != ErrUnfinishedMerge {
				t.Fatalf("the next save must be refused: %+v %+v", res, gerr)
			}
		})
	}

	t.Run("a file changed during the save stops the join", func(t *testing.T) {
		f, work, _, save := setup(t, "ylva", map[string]string{"notes.md": "from elsewhere\n"})
		res, gerr := save(duringFetch(func() { f.write(filepath.Join(work, "README.md"), "typed meanwhile\n") }))
		if _, err := os.Stat(filepath.Join(work, "notes.md")); gerr != nil || res.PushError != changedDuringSaveMsg+": README.md" || !os.IsNotExist(err) {
			t.Fatalf("save: %+v %+v, notes.md %v", res, gerr, err)
		}
	})

	t.Run("a file deleted during the save does not come back", func(t *testing.T) {
		f, work, remote, save := setup(t, "tove", map[string]string{"notes.md": "from elsewhere\n"})
		if res, gerr := save(nil); gerr != nil || !res.Pushed {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		other := filepath.Join(f.root, "other")
		f.git(other, "pull", "-q", "--ff-only", "origin", branch)
		f.write(filepath.Join(other, "notes.md"), "changed elsewhere\n")
		f.git(other, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qam", "changed")
		f.git(other, "push", "-q", "origin", branch)
		f.write(filepath.Join(work, "README.md"), "edited again\n")
		notes := filepath.Join(work, "notes.md")
		res, gerr := save(duringFetch(func() { _ = os.Remove(notes) }))
		if _, err := os.Stat(notes); gerr != nil || res.PushError != changedDuringSaveMsg+": notes.md" || !os.IsNotExist(err) {
			t.Fatalf("save: %+v %+v, notes.md %v", res, gerr, err)
		}
		if res, gerr = save(nil); gerr != nil || res.PushError != checkpointConflictMsg || f.git(remote, "show", branch+":notes.md") != "changed elsewhere" {
			t.Fatalf("the next save must report the conflict: %+v %+v", res, gerr)
		}
	})

	t.Run("a conflict leaves files written during the save alone", func(t *testing.T) {
		f, work, _, save := setup(t, "emil", map[string]string{"README.md": "from elsewhere\n"})
		res, gerr := save(duringFetch(func() {
			f.write(filepath.Join(work, "README.md"), "typed meanwhile\n")
			f.write(filepath.Join(work, "draft.md"), "mine\n")
		}))
		if gerr != nil || res.PushError != checkpointConflictMsg {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		readme, _ := os.ReadFile(filepath.Join(work, "README.md"))
		draft, _ := os.ReadFile(filepath.Join(work, "draft.md"))
		if got := string(readme) + string(draft); got != "typed meanwhile\nmine\n" {
			t.Fatalf("live edits were lost: %q", got)
		}
	})

	t.Run("incoming files never replace unsaved ones", func(t *testing.T) {
		f, work, remote, save := setup(t, "iris", map[string]string{"notes.md": "from elsewhere\n"})
		res, gerr := save(duringFetch(func() { f.write(filepath.Join(work, "notes.md"), "typed meanwhile\n") }))
		if gerr != nil || res.Pushed || res.PushError != joinBlockedMsg+": notes.md" {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		if raw, _ := os.ReadFile(filepath.Join(work, "notes.md")); string(raw) != "typed meanwhile\n" {
			t.Fatalf("the unsaved file was replaced: %q", raw)
		}
		if res, gerr = save(nil); gerr != nil || res.PushError != checkpointConflictMsg || f.git(remote, "show", branch+":notes.md") != "from elsewhere" {
			t.Fatalf("the next save must report the conflict: %+v %+v", res, gerr)
		}
	})

	t.Run("incoming files never replace ignored ones", func(t *testing.T) {
		f, work, _, save := setup(t, "nils", map[string]string{".env": "from elsewhere\n"})
		f.write(filepath.Join(work, ".gitignore"), ".env\n")
		f.write(filepath.Join(work, ".env"), "local\n")
		res, gerr := save(nil)
		raw, _ := os.ReadFile(filepath.Join(work, ".env"))
		if gerr != nil || res.PushError != joinBlockedMsg+": .env" || string(raw) != "local\n" {
			t.Fatalf("save: %+v %+v, .env %q", res, gerr, raw)
		}
	})
}

// Someone can fetch while a save runs. The commit that was checked for runtime
// markers must be the one that is joined.
func TestWorkspaceSaveJoinsTheCommitItChecked(t *testing.T) {
	const tracking = "refs/remotes/origin/main"
	f, remote := pushableCheckout(t, "ella")
	f.git(f.work, "add", "notes.md")
	f.git(f.work, "commit", "-qm", "first")
	f.git(f.work, "push", "-q", remote, "main")
	other := filepath.Join(f.root, "other")
	f.git(f.root, "clone", "-q", remote, other)
	arrive := func(name string) string {
		f.write(filepath.Join(other, name), "from elsewhere\n")
		f.git(other, "add", "-f", name)
		f.git(other, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qm", name)
		f.git(other, "push", "-q", "origin", "main")
		return f.git(other, "rev-parse", "HEAD")
	}
	arrive("plan.md")
	f.write(filepath.Join(f.work, "notes.md"), "edited\n")
	fetched := false
	_, gerr := CommitAndPushWorkspace(t.Context(), func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		out, gerr := DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		if !fetched && args[0] == "log" && slices.Contains(args, workspaceMounted) {
			fetched = true
			newer := arrive(workspaceMounted)
			f.git(f.work, "fetch", "-q", remote, "+refs/heads/main:"+tracking)
			if f.git(f.work, "rev-parse", tracking) != newer {
				t.Fatal("the fixture must move the fetched branch")
			}
		}
		return out, gerr
	}, f.work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}})
	if gerr != nil || !fetched || f.git(f.work, "show", "HEAD:plan.md") != "from elsewhere" {
		t.Fatalf("save: fetched %v, %+v", fetched, gerr)
	}
	if _, err := os.Lstat(filepath.Join(f.work, workspaceMounted)); !os.IsNotExist(err) {
		t.Fatalf("a runtime marker from the remote reached the live workspace: %v", err)
	}
}

// The files the platform keeps in a GitHub-connected checkout are never saved
// from it, and a damaged note must not wait for them.
func TestProjectSaveKeepsReservedFilesOutOfAPrivateBranch(t *testing.T) {
	const branch = "octogee-" + githubCheckpointFixtureID
	f, _ := pushableCheckout(t, "thea")
	remote := filepath.Join(f.root, "store", "thea", "github_checkpoint_"+githubCheckpointFixtureID+".git")
	f.git(f.root, "init", "-q", "--bare", "-b", branch, remote)
	f.git(remote, "config", "http.receivepack", "true")
	work := f.projectCheckout("thea", "gh", "github_checkpoint_"+githubCheckpointFixtureID, branch)
	f.git(work, "config", "user.name", "a")
	f.git(work, "config", "user.email", "a@example.invalid")
	f.git(work, "push", "-q", remote, branch)
	other := filepath.Join(f.root, "sync")
	f.git(f.root, "clone", "-q", remote, other)
	f.write(filepath.Join(other, "README.md"), "from GitHub\n")
	f.write(filepath.Join(other, ".octogee", "avatar.svg"), "<svg/>\n")
	f.git(other, "add", "-A")
	f.git(other, "-c", "user.name=s", "-c", "user.email=s@example.invalid", "commit", "-qm", "arrived")
	f.git(other, "push", "-q", "origin", branch)
	save := func() (CommitAndPushResult, *GitError) {
		return CommitAndPushWorkspace(t.Context(), nil, work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "project-checkpoint"}})
	}
	if res, gerr := save(); gerr != nil || res.PushError != fmt.Sprintf(mergeByHandMsg, "origin/"+branch) {
		t.Fatalf("save: %+v %+v", res, gerr)
	}
	if _, gerr := DefaultGitRunner(t.Context(), work, []string{"merge", "refs/remotes/origin/" + branch}, "", 0); gerr == nil || f.git(work, "ls-files", "--unmerged") == "" {
		t.Fatalf("the fixture must leave a merge with conflicts open: %+v", gerr)
	}
	f.write(filepath.Join(work, "README.md"), "both\n")
	f.git(work, "add", "README.md")
	f.git(work, "commit", "-q", "--no-edit")
	f.write(filepath.Join(work, ".files", "manifest.json"), "{}\n")
	if res, gerr := save(); gerr != nil || !res.Pushed {
		t.Fatalf("save: %+v %+v", res, gerr)
	}
	if got := f.git(remote, "show", branch+":README.md") + f.git(remote, "show", branch+":.octogee/avatar.svg"); got != "both<svg/>" {
		t.Fatalf("the merge dropped one side: %q", got)
	}
	if got := f.git(remote, "ls-tree", "-r", "--name-only", branch, "--", ".files"); got != "" {
		t.Fatalf("the save published a reserved file of this checkout: %q", got)
	}

	gitDir, _ := gitMetadataDir(work)
	f.write(filepath.Join(gitDir, unfinishedJoinNote), "")
	if res, gerr := save(); gerr != nil || !res.Pushed {
		t.Fatalf("a damaged note must not wait for a file that is never saved: %+v %+v", res, gerr)
	}
}

// A merge that is killed while Git writes the incoming files leaves some of
// them behind with nothing to abort.
func TestProjectSaveNeverSavesTheFilesOfAKilledMerge(t *testing.T) {
	const branch, files = "main", 3
	id := int64(71)
	f, _ := pushableCheckout(t, "alma")
	remote := filepath.Join(f.root, "store", "alma", "demo.git")
	f.git(f.root, "init", "-q", "--bare", "-b", branch, remote)
	f.git(remote, "config", "http.receivepack", "true")
	work := f.projectCheckout("alma", "demo", "demo@71", branch)
	data := func(root string, i int) string { return filepath.Join(root, "data", fmt.Sprintf("%d.txt", i)) }
	for i := range files {
		f.write(data(work, i), "base\n")
	}
	f.git(work, "add", "data")
	f.git(work, "-c", "user.name=p", "-c", "user.email=p@example.invalid", "commit", "-qm", "data")
	f.git(work, "push", "-q", remote, branch)
	other := filepath.Join(f.root, "other")
	f.git(f.root, "clone", "-q", remote, other)
	for i := range files {
		f.write(data(other, i), "from elsewhere\n")
	}
	f.git(other, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qam", "arrived")
	f.git(other, "push", "-q", "origin", branch)
	arrived := f.git(other, "rev-parse", "HEAD")

	save := func(runner GitRunner) (CommitAndPushResult, *GitError) {
		return CommitAndPushWorkspace(t.Context(), runner, work, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "repository", ID: &id}})
	}
	unsaved := filepath.Join(work, "typed-meanwhile.txt")
	gitDir, _ := gitMetadataDir(work)
	attributes, paused := filepath.Join(gitDir, "info", "attributes"), filepath.Join(f.root, "paused")
	f.write(attributes, "data/1.txt filter=pause\n")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.root, "bin")
	f.write(filepath.Join(bin, "git"), "#!/bin/sh\nexec '"+git+"' -c \"filter.pause.smudge=touch '"+paused+"'; while kill -0 \\$PPID 2>/dev/null; do sleep 0.05; done\" \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	killer := func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		if args[0] == "fetch" {
			f.write(unsaved, "mine\n")
		}
		if args[0] == "merge" {
			running, kill := context.WithCancel(ctx)
			defer kill()
			go func() {
				defer kill()
				for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(paused); err == nil {
						return
					}
				}
			}()
			return DefaultGitRunner(running, cwd, args, stdin, timeout)
		}
		return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
	}
	res, gerr := save(killer)
	changed := strings.Count(f.git(work, "diff", "--name-only"), "data/")
	if changed == 0 || changed == files {
		t.Fatalf("the merge was not killed in the middle: %d files changed, %+v %+v", changed, res, gerr)
	}
	if err := os.Remove(attributes); err != nil {
		t.Fatal(err)
	}
	if gerr == nil || gerr.Code != ErrUnfinishedMerge {
		t.Fatalf("files of a killed merge were reported as an ordinary result: %+v %+v", res, gerr)
	}

	head := f.git(work, "rev-parse", "HEAD")
	if res, gerr := save(nil); gerr == nil || gerr.Code != ErrUnfinishedMerge {
		t.Fatalf("the next save must be refused: %+v %+v", res, gerr)
	}
	if got := f.git(work, "rev-parse", "HEAD") + f.git(remote, "rev-parse", branch); got != head+arrived {
		t.Fatal("files of a killed merge were committed or pushed")
	}
	if raw, err := os.ReadFile(unsaved); err != nil || string(raw) != "mine\n" {
		t.Fatalf("the owner's unsaved file was thrown away: %q %v", raw, err)
	}

	f.git(work, "checkout", "-q", "HEAD", "--", "data")
	if res, gerr := save(nil); gerr != nil || !res.Pushed {
		t.Fatalf("saving must work again once the merge's files are restored: %+v %+v", res, gerr)
	}
	if got := f.git(remote, "show", branch+":data/2.txt") + "|" + f.git(remote, "show", branch+":typed-meanwhile.txt") + "|" + f.git(remote, "show", branch+":README.md"); got != "from elsewhere|mine|demo edited" {
		t.Fatalf("the project lost one side: %q", got)
	}
}
