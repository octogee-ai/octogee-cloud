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

// sharedCheckout is a checkout whose branch also moves elsewhere: on its
// owner's computer, or by a sync on the Git host.
type sharedCheckout struct {
	guardFixture
	t                           *testing.T
	checkout, remote, elsewhere string
	branch                      string
	repository                  CheckoutRepository
}

func newSharedCheckout(t *testing.T, kind, slug string) sharedCheckout {
	t.Helper()
	f, remote := pushableCheckout(t, slug)
	c := sharedCheckout{guardFixture: f, t: t, checkout: f.work, remote: remote, elsewhere: filepath.Join(f.root, "elsewhere"), branch: "main", repository: CheckoutRepository{Kind: kind}}
	if kind == "workspace" {
		f.git(f.work, "add", "notes.md")
		f.git(f.work, "commit", "-qm", "first")
	} else {
		name, repo, id := "demo", "demo@71", int64(71)
		c.remote = filepath.Join(f.root, "store", slug, "demo.git")
		if kind == "project-checkpoint" {
			name, repo, c.branch = "gh", "github_checkpoint_"+githubCheckpointFixtureID, "octogee-"+githubCheckpointFixtureID
			c.remote = filepath.Join(f.root, "store", slug, repo+".git")
		} else {
			c.repository.ID = &id
		}
		f.git(f.root, "init", "-q", "--bare", "-b", c.branch, c.remote)
		f.git(c.remote, "config", "http.receivepack", "true")
		c.checkout = f.projectCheckout(slug, name, repo, c.branch)
	}
	// Upkeep after a push would run on while the test's folders are removed.
	f.git(c.remote, "config", "receive.autogc", "false")
	f.git(c.checkout, "config", "user.name", "a")
	f.git(c.checkout, "config", "user.email", "a@example.invalid")
	f.git(c.checkout, "push", "-q", c.remote, c.branch)
	f.git(f.root, "clone", "-q", c.remote, c.elsewhere)
	return c
}

// arrive commits a file elsewhere and pushes it.
func (c sharedCheckout) arrive(name, content string) string {
	c.t.Helper()
	c.git(c.elsewhere, "pull", "-q", "--ff-only", "origin", c.branch)
	c.write(filepath.Join(c.elsewhere, name), content+"\n")
	c.git(c.elsewhere, "add", "-f", name)
	c.git(c.elsewhere, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qm", name)
	c.git(c.elsewhere, "push", "-q", "origin", c.branch)
	return c.git(c.elsewhere, "rev-parse", "HEAD")
}

func (c sharedCheckout) edit(name, content string) {
	c.t.Helper()
	c.write(filepath.Join(c.checkout, name), content+"\n")
}

func (c sharedCheckout) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(c.checkout, name))
	if err != nil {
		return "missing"
	}
	return strings.TrimSpace(string(raw))
}

func (c sharedCheckout) saveWith(ctx context.Context, runner GitRunner) (CommitAndPushResult, *GitError) {
	return CommitAndPushWorkspace(ctx, runner, c.checkout, CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: c.repository})
}

func (c sharedCheckout) saved() {
	c.t.Helper()
	if res, gerr := c.saveWith(c.t.Context(), nil); gerr != nil || !res.Pushed {
		c.t.Fatalf("the save must reach the remote: %+v %+v", res, gerr)
	}
}

func (c sharedCheckout) notPushed(runner GitRunner, reason string) {
	c.t.Helper()
	if res, gerr := c.saveWith(c.t.Context(), runner); gerr != nil || res.Pushed || res.PushError != reason {
		c.t.Fatalf("save: %+v %+v, want %q", res, gerr, reason)
	}
}

// published is a file as the remote has it now.
func (c sharedCheckout) published(name string) string {
	c.t.Helper()
	if c.git(c.remote, "ls-tree", "--name-only", c.branch, "--", name) == "" {
		return "missing"
	}
	return c.git(c.remote, "show", c.branch+":"+name)
}

// openMerge starts the merge that a refused save asks for.
func (c sharedCheckout) openMerge() {
	c.t.Helper()
	if _, gerr := DefaultGitRunner(c.t.Context(), c.checkout, []string{"merge", "refs/remotes/origin/" + c.branch}, "", 0); gerr == nil || c.git(c.checkout, "ls-files", "--unmerged") == "" {
		c.t.Fatalf("the fixture must leave a merge with conflicts open: %+v", gerr)
	}
}

func TestProjectSaveKeepsCommitsPushedFromElsewhere(t *testing.T) {
	c := newSharedCheckout(t, "repository", "lena")
	c.arrive("from-laptop.md", "theirs")
	c.saved()
	if got := c.published("from-laptop.md") + "|" + c.published("README.md"); got != "theirs|demo edited" {
		t.Fatalf("the project lost one side: %q", got)
	}

	pushed := c.arrive("README.md", "theirs")
	c.edit("README.md", "mine")
	c.notPushed(nil, fmt.Sprintf(joinConflictMsg, "origin/main"))
	if got := c.read("README.md") + "|" + c.git(c.checkout, "status", "--porcelain=v1") + "|" + c.git(c.remote, "rev-parse", "main"); got != "mine||"+pushed {
		t.Fatalf("the refused save left %q", got)
	}

	c.openMerge()
	refused := func(state string) {
		t.Helper()
		c.edit("draft.md", "draft")
		before := c.git(c.checkout, "ls-files", "--stage") + c.git(c.checkout, "status", "--porcelain=v1")
		if res, gerr := c.saveWith(t.Context(), nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || gerr.Message != openMergeMsg {
			t.Fatalf("the save touched a merge that is %s: %+v %+v", state, res, gerr)
		}
		if c.git(c.checkout, "ls-files", "--stage")+c.git(c.checkout, "status", "--porcelain=v1") != before {
			t.Fatalf("the refused save changed a merge that is %s", state)
		}
	}
	refused("in conflict")
	c.edit("README.md", "both")
	c.git(c.checkout, "add", "README.md")
	refused("resolved")
	c.git(c.checkout, "commit", "-q", "--no-edit")
	merge := c.git(c.checkout, "rev-parse", "HEAD")
	c.saved()
	if got := c.published("README.md") + "|" + c.published("draft.md"); got != "both|draft" || c.git(c.remote, "merge-base", "--is-ancestor", merge, "main") != "" {
		t.Fatalf("the merge made by hand was not pushed as it is: %q", got)
	}
}

// Agents reword and squash commits that a save already pushed. What they
// change afterwards must not be undone by the old copies on the remote.
func TestSaveFollowsRewrittenCommits(t *testing.T) {
	for _, kind := range []string{"repository", "workspace"} {
		for name, rewrite := range map[string][][]string{
			"reworded": {{"commit", "-q", "--amend", "-m", "Add report"}},
			"squashed": {{"reset", "-q", "--soft", "HEAD~2"}, {"commit", "-qm", "Add report"}},
		} {
			for change, want := range map[string]string{"deleted": "missing", "edited": "three"} {
				t.Run(kind+" "+name+" then "+change, func(t *testing.T) {
					c := newSharedCheckout(t, kind, kind[:4]+"-"+name+"-"+change)
					for _, content := range []string{"one", "two"} {
						c.edit("report.md", content)
						c.git(c.checkout, "add", "report.md")
						c.git(c.checkout, "commit", "-qm", content)
					}
					c.saved()
					for _, args := range rewrite {
						c.git(c.checkout, args...)
					}
					if change == "edited" {
						c.edit("report.md", want)
					} else if err := os.Remove(filepath.Join(c.checkout, "report.md")); err != nil {
						t.Fatal(err)
					}
					c.saved()
					if here, there := c.read("report.md"), c.published("report.md"); here != want || there != want {
						t.Fatalf("report.md is %q here and %q on the remote, want %q", here, there, want)
					}
				})
			}
		}
	}
}

func TestSaveRefusesConflictMarkersWithoutAnOpenMerge(t *testing.T) {
	c := newSharedCheckout(t, "repository", "oda")
	c.git(c.checkout, "stash", "-q")
	c.edit("README.md", "another edit")
	c.git(c.checkout, "commit", "-qam", "another edit")
	if _, err := exec.Command("git", "-C", c.checkout, "stash", "pop").CombinedOutput(); err == nil || c.git(c.checkout, "ls-files", "--unmerged") == "" {
		t.Fatalf("the fixture must leave a conflict: %v", err)
	}
	if res, gerr := c.saveWith(t.Context(), nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || gerr.Message != unresolvedFilesMsg {
		t.Fatalf("save: %+v %+v", res, gerr)
	}
}

func TestSaveKeepsLocalFilesThatNewerCommitsBring(t *testing.T) {
	for kind, slug := range map[string]string{"repository": "nils", "project-checkpoint": "nilla", "workspace": "nell"} {
		t.Run(kind, func(t *testing.T) {
			c := newSharedCheckout(t, kind, slug)
			c.edit(".gitignore", ".env")
			c.git(c.checkout, "add", ".gitignore")
			c.git(c.checkout, "commit", "-qam", "ignore")
			c.saved()
			c.arrive(".env", "theirs")
			c.edit(".env", "local")
			if kind != "project-checkpoint" {
				c.edit("README.md", "edited again")
			}
			c.notPushed(nil, joinBlockedMsg+": .env")
			if got := c.read(".env"); got != "local" {
				t.Fatalf("the ignored file was replaced: %q", got)
			}
			if err := os.Remove(filepath.Join(c.checkout, ".env")); err != nil {
				t.Fatal(err)
			}
			c.saved()
			if got := c.read(".env"); got != "theirs" {
				t.Fatalf(".env: %q", got)
			}
		})
	}
}

// Only a local file that a join would replace is in its way.
func TestSaveJoinsPastFilesThatAreNotInTheWay(t *testing.T) {
	t.Run("a folder became a link", func(t *testing.T) {
		c := newSharedCheckout(t, "repository", "silje")
		c.edit("docs/a.md", "a")
		c.git(c.checkout, "add", "docs")
		c.git(c.checkout, "commit", "-qm", "docs")
		c.saved()
		c.arrive("other.txt", "theirs")
		if err := errors.Join(os.Mkdir(filepath.Join(c.checkout, "site"), 0o700), os.Rename(filepath.Join(c.checkout, "docs"), filepath.Join(c.checkout, "site", "docs")), os.Symlink("site/docs", filepath.Join(c.checkout, "docs"))); err != nil {
			t.Fatal(err)
		}
		c.saved()
		if got := c.published("site/docs/a.md") + "|" + c.published("docs") + "|" + c.published("other.txt") + "|" + c.read("site/docs/a.md"); got != "a|site/docs|theirs|a" {
			t.Fatalf("the project is incomplete: %q", got)
		}
	})
	t.Run("a file in Git became a folder there", func(t *testing.T) {
		c := newSharedCheckout(t, "repository", "tyra")
		c.edit("data", "in Git")
		c.git(c.checkout, "add", "data")
		c.saved()
		if err := os.Mkdir(filepath.Join(c.checkout, "notes"), 0o700); err != nil {
			t.Fatal(err)
		}
		c.arrive("notes", "theirs")
		c.git(c.elsewhere, "rm", "-q", "data")
		c.arrive("data/a.txt", "theirs")
		c.edit("mine.md", "mine")
		c.saved()
		if got := c.read("data/a.txt") + "|" + c.read("notes") + "|" + c.published("mine.md"); got != "theirs|theirs|mine" {
			t.Fatalf("got %q", got)
		}
	})
	// The remote names a commit there, and Git leaves the folder as it is.
	for kind, slug := range map[string]string{"repository": "tora", "workspace": "torunn"} {
		t.Run("a repository inside a "+kind, func(t *testing.T) {
			c := newSharedCheckout(t, kind, slug)
			nested := filepath.Join(c.checkout, "vendor", "x")
			c.git(c.root, "init", "-q", nested)
			c.edit("vendor/x/lib.txt", "first")
			c.git(nested, "add", ".")
			c.git(nested, "-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit", "-qm", "lib")
			c.git(c.checkout, "add", "vendor/x")
			c.git(c.checkout, "commit", "-qm", "vendor")
			c.git(c.checkout, "push", "-q", c.remote, c.branch)
			c.arrive("other.txt", "theirs")
			c.edit("vendor/x/lib.txt", "edited")
			c.edit("mine.md", "mine")
			c.saved()
			if got := c.read("vendor/x/lib.txt") + "|" + c.read("other.txt") + "|" + c.published("mine.md"); got != "edited|theirs|mine" {
				t.Fatalf("got %q", got)
			}
		})
	}
	t.Run("too many files arrive to list", func(t *testing.T) {
		c := newSharedCheckout(t, "repository", "sanna")
		c.arrive("other.txt", "theirs")
		listed := false
		res, gerr := c.saveWith(t.Context(), func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
			if slices.Contains(args, "--diff-filter=A") {
				listed = true
				return "", &GitError{Code: ErrOutputTooLarge}
			}
			return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		})
		if gerr != nil || !listed || !res.Pushed || c.read("other.txt") != "theirs" {
			t.Fatalf("save: listed %v, %+v %+v", listed, res, gerr)
		}
	})
}

// Git makes room for a folder by removing a file of that name, and for a file
// by removing the folder with every ignored file in it.
func TestSaveKeepsALocalFileWhereAFolderArrivesAndTheReverse(t *testing.T) {
	for name, tc := range map[string]struct {
		kind, slug              string
		arrives, local, blocker string
		ownCommit, inGit        bool
		reason                  string
	}{
		"a folder arrives":                          {kind: "repository", slug: "tuva", arrives: "data/a.txt", local: "data", blocker: "data", ownCommit: true, reason: joinBlockedMsg},
		"a file arrives":                            {kind: "repository", slug: "thea", arrives: "data", local: "data/deep/x", blocker: "data/", ownCommit: true, reason: joinBlockedMsg},
		"a file arrives for a folder in Git":        {kind: "repository", slug: "tiril", arrives: "data", local: "data/x.tmp", blocker: "data/x.tmp", ownCommit: true, inGit: true, reason: joinBlockedMsg},
		"a folder arrives, merge by hand":           {kind: "project-checkpoint", slug: "tone", arrives: "data/a.txt", local: "data", blocker: "data", ownCommit: true, reason: mergeBlockedMsg},
		"a file arrives, merge by hand":             {kind: "project-checkpoint", slug: "trine", arrives: "data", local: "data/deep/x", blocker: "data/", ownCommit: true, reason: mergeBlockedMsg},
		"a folder arrives, nothing to combine with": {kind: "project-checkpoint", slug: "turid", arrives: "data/a.txt", local: "data", blocker: "data", reason: joinBlockedMsg},
		"a file arrives, nothing to combine with":   {kind: "project-checkpoint", slug: "torill", arrives: "data", local: "data/deep/x", blocker: "data/", reason: joinBlockedMsg},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSharedCheckout(t, tc.kind, tc.slug)
			c.edit(".gitignore", "*.tmp")
			if !tc.inGit {
				c.edit(".gitignore", "data")
			}
			c.git(c.checkout, "add", ".gitignore")
			if tc.inGit {
				c.edit("data/kept.txt", "in Git")
				c.git(c.checkout, "add", "data")
			}
			c.git(c.checkout, "commit", "-qam", "start")
			c.saved()
			if tc.inGit {
				c.git(c.elsewhere, "pull", "-q", "--ff-only", "origin", c.branch)
				c.git(c.elsewhere, "rm", "-rq", "data")
			}
			c.arrive(tc.arrives, "theirs")
			c.edit(tc.local, "local")
			if tc.ownCommit {
				c.edit("mine.md", "mine")
			}
			c.notPushed(nil, tc.reason+": "+tc.blocker)
			if got := c.read(tc.local); got != "local" {
				t.Fatalf("the local file was replaced: %q", got)
			}
			if err := os.Rename(filepath.Join(c.checkout, tc.blocker), filepath.Join(c.root, "aside")); err != nil {
				t.Fatal(err)
			}
			if tc.reason == mergeBlockedMsg {
				c.notPushed(nil, fmt.Sprintf(mergeByHandMsg, "origin/"+c.branch))
				c.git(c.checkout, "merge", "-q", "--no-edit", "refs/remotes/origin/"+c.branch)
			}
			c.saved()
			if got := c.read(tc.arrives) + "|" + c.published(tc.arrives); got != "theirs|theirs" {
				t.Fatalf("got %q", got)
			}
		})
	}
}

// Joining works from the remote's files, so an unsaved local copy of one of
// them would be replaced even if no newer commit touches it.
func TestSaveKeepsAFileThatWasTakenOutOfGit(t *testing.T) {
	c := newSharedCheckout(t, "repository", "sofie")
	c.edit(".env", "local")
	c.git(c.checkout, "add", "-f", ".env")
	c.git(c.checkout, "commit", "-qm", "env")
	c.saved()
	c.arrive("other.txt", "theirs")
	c.git(c.checkout, "rm", "-q", "--cached", ".env")
	c.edit(".gitignore", ".env")
	c.notPushed(nil, joinBlockedMsg+": .env")
	aside := filepath.Join(c.root, "aside")
	if err := os.Rename(filepath.Join(c.checkout, ".env"), aside); err != nil {
		t.Fatal(err)
	}
	c.saved()
	if err := os.Rename(aside, filepath.Join(c.checkout, ".env")); err != nil {
		t.Fatal(err)
	}
	c.saved()
	if got := c.read(".env") + "|" + c.published(".env") + "|" + c.published("other.txt"); got != "local|missing|theirs" {
		t.Fatalf("got %q", got)
	}
}

// A rebase replays every commit, so it can fail each time although the two
// sides fit together.
func TestSaveSaysHowToJoinWhatARebaseCannot(t *testing.T) {
	c := newSharedCheckout(t, "repository", "sigrid")
	c.edit("data.db", "local")
	c.git(c.checkout, "add", "data.db")
	c.git(c.checkout, "commit", "-qm", "add")
	c.git(c.checkout, "rm", "-q", "--cached", "data.db")
	c.edit(".gitignore", "data.db")
	c.git(c.checkout, "add", ".gitignore")
	c.git(c.checkout, "commit", "-qm", "take out")
	c.arrive("other.txt", "theirs")
	c.notPushed(nil, fmt.Sprintf(joinFailedMsg, "origin/main"))
	c.git(c.checkout, "merge", "-q", "--no-edit", "refs/remotes/origin/main")
	c.saved()
	if got := c.read("data.db") + "|" + c.published("data.db") + "|" + c.published("other.txt"); got != "local|missing|theirs" {
		t.Fatalf("got %q", got)
	}
}

func TestSaveAfterAnAbandonedPatchOrRebase(t *testing.T) {
	t.Run("patch", func(t *testing.T) {
		c := newSharedCheckout(t, "repository", "solveig")
		c.saved()
		patch := filepath.Join(c.root, "p.patch")
		c.write(patch, "From 0 Mon Sep 17 00:00:00 2001\nFrom: o <o@example.invalid>\nDate: Thu, 1 Jan 2026 00:00:00 +0000\nSubject: p\n\n---\ndiff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-something else\n+patched\n")
		if out, err := exec.Command("git", "-C", c.checkout, "am", patch).CombinedOutput(); err == nil {
			t.Fatalf("the fixture must leave the patch open: %s", out)
		}
		c.edit("README.md", "patched by hand")
		c.saved()
		if got := c.published("README.md"); got != "patched by hand" {
			t.Fatalf("README.md: %q", got)
		}
	})
	t.Run("rebase", func(t *testing.T) {
		c := newSharedCheckout(t, "repository", "sunniva")
		c.arrive("README.md", "theirs")
		c.notPushed(nil, fmt.Sprintf(joinConflictMsg, "origin/main"))
		if out, err := exec.Command("git", "-C", c.checkout, "rebase", "refs/remotes/origin/main").CombinedOutput(); err == nil {
			t.Fatalf("the fixture must leave the rebase open: %s", out)
		}
		c.git(c.checkout, "checkout", "-q", "-f", "main")
		c.edit("draft.md", "draft")
		if res, gerr := c.saveWith(t.Context(), nil); gerr == nil || gerr.Code != ErrUnfinishedMerge || gerr.Message != leftoverRebaseMsg {
			t.Fatalf("save: %+v %+v", res, gerr)
		}
		c.git(c.checkout, "rebase", "--quit")
		c.notPushed(nil, fmt.Sprintf(joinConflictMsg, "origin/main"))
		if got := c.read("draft.md") + "|" + c.git(c.checkout, "show", "HEAD:draft.md"); got != "draft|draft" {
			t.Fatalf("the work after the rebase was lost: %q", got)
		}
	})
}

// Retired runtime markers switch the join from a rebase to a merge.
func TestWorkspaceSaveThatMergesKeepsLocalFiles(t *testing.T) {
	setup := func(t *testing.T, slug string) sharedCheckout {
		c := newSharedCheckout(t, "workspace", slug)
		c.edit(".gitignore", ".env\n"+workspaceMounted)
		c.edit(workspaceMounted, "live")
		c.edit("settings.env", "old")
		c.git(c.checkout, "add", "-f", ".gitignore", workspaceMounted, "settings.env")
		c.git(c.checkout, "commit", "-qm", "old marker")
		c.git(c.checkout, "push", "-q", c.remote, "main")
		c.git(c.checkout, "rm", "-q", "--cached", workspaceMounted)
		c.git(c.checkout, "commit", "-qm", "retire marker")
		return c
	}
	t.Run("a new file on the remote", func(t *testing.T) {
		c := setup(t, "stine")
		c.arrive(".env", "theirs")
		c.edit(".env", "local")
		c.notPushed(nil, joinBlockedMsg+": .env")
		if got := c.read(".env") + "|" + c.read(workspaceMounted); got != "local|live" {
			t.Fatalf("local files were replaced: %q", got)
		}
		if err := os.Remove(filepath.Join(c.checkout, ".env")); err != nil {
			t.Fatal(err)
		}
		c.saved()
		if got := c.read(".env") + "|" + c.read(workspaceMounted) + "|" + c.published(workspaceMounted); got != "theirs|live|missing" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("a file taken out of Git here and changed there", func(t *testing.T) {
		c := setup(t, "synne")
		c.arrive("settings.env", "theirs")
		c.git(c.checkout, "rm", "-q", "--cached", "settings.env")
		c.edit(".gitignore", "*.env\n"+workspaceMounted)
		c.edit("settings.env", "local")
		c.notPushed(nil, joinBlockedMsg+": settings.env")
		if got := c.read("settings.env"); got != "local" {
			t.Fatalf("the local file was lost: %q", got)
		}
	})
	t.Run("the same new file on both sides", func(t *testing.T) {
		c := setup(t, "siren")
		c.arrive("plan.md", "same")
		c.edit("plan.md", "same")
		c.saved()
	})
}

// A sync can move the private branch while the checkout has its own commits.
func TestSaveLeavesTheMergeOfAPrivateBranchToItsCheckout(t *testing.T) {
	c := newSharedCheckout(t, "project-checkpoint", "ines")
	c.arrive(".octogee/avatar.svg", "<svg/>")
	arrived := c.arrive("README.md", "from GitHub")
	c.notPushed(nil, fmt.Sprintf(mergeByHandMsg, "origin/"+c.branch))
	if got := c.read("README.md") + "|" + c.git(c.checkout, "status", "--porcelain=v1") + "|" + c.git(c.remote, "rev-parse", c.branch); got != "gh edited||"+arrived {
		t.Fatalf("the refused save left %q", got)
	}

	c.openMerge()
	c.edit("README.md", "both")
	c.git(c.checkout, "add", "README.md")
	c.git(c.checkout, "commit", "-q", "--no-edit")
	c.edit(".files/manifest.json", "{}")
	c.saved()
	if got := c.published("README.md") + c.published(".octogee/avatar.svg") + c.published(".files/manifest.json"); got != "both<svg/>missing" {
		t.Fatalf("private branch content: %q", got)
	}

	arrived = c.arrive("later.md", "later")
	c.saved()
	if got := c.git(c.checkout, "rev-parse", "HEAD"); got != arrived {
		t.Fatalf("a checkout without its own commits must follow the branch, not %s", got)
	}
}

// The next step after a time limit or a failed sign-in is not a merge.
func TestSaveReportsTheRealFailure(t *testing.T) {
	refused := &GitError{Code: ErrGitFailed, Status: 128, Stderr: "fatal: Authentication failed"}
	for _, tc := range []struct {
		slug, arrives, fails, want string
		failure                    *GitError
	}{
		{"vera", "from-laptop.md", "rebase", "git timed out", &GitError{Code: ErrTimeout}},
		{"ruth", "from-laptop.md", "rebase", fmt.Sprintf(joinFailedMsg, "origin/main"), refused},
		{"timo", "README.md", "push", "git failed (status 128)", refused},
	} {
		t.Run(tc.fails+" "+string(tc.failure.Code), func(t *testing.T) {
			c := newSharedCheckout(t, "repository", tc.slug)
			arrived := c.arrive(tc.arrives, "theirs")
			failed := false
			c.notPushed(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
				if !failed && slices.Contains(args, tc.fails) {
					failed = true
					return "", tc.failure
				}
				return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
			}, tc.want)
			if head := c.git(c.remote, "rev-parse", "main"); !failed || head != arrived {
				t.Fatalf("a failed save moved the branch to %s", head)
			}
		})
	}
}

// Whoever asked for the save can be gone before it ends.
func TestSaveLeavesNothingOpenWhenItsRequestEnds(t *testing.T) {
	c := newSharedCheckout(t, "repository", "alma")
	c.arrive("README.md", "theirs")
	ctx, end := context.WithCancelCause(t.Context())
	_, _ = c.saveWith(ctx, func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		out, gerr := DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		if slices.Contains(args, "rebase") && !slices.Contains(args, "--abort") {
			end(errors.New("the client went away"))
		}
		return out, gerr
	})
	if ctx.Err() == nil {
		t.Fatal("the fixture must end the request during the join")
	}
	c.notPushed(nil, fmt.Sprintf(joinConflictMsg, "origin/main"))
	if got := c.read("README.md"); got != "demo edited" {
		t.Fatalf("the checkout lost its change: %q", got)
	}
}

// A rebase that stopped halfway and stays open has replayed only some of the
// local commits. They must not be pushed as if they were all.
func TestSaveDoesNotPushHalfARebase(t *testing.T) {
	c := newSharedCheckout(t, "repository", "alva")
	arrived := c.arrive("README.md", "theirs")
	c.git(c.checkout, "stash", "-q")
	c.edit("first.md", "mine")
	c.git(c.checkout, "add", "first.md")
	c.git(c.checkout, "commit", "-qm", "first")
	c.edit("README.md", "mine")
	c.notPushed(func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		if slices.Contains(args, "--abort") {
			return "", &GitError{Code: ErrGitFailed, Status: 128, Stderr: "fatal: Unable to create 'index.lock': File exists."}
		}
		return DefaultGitRunner(ctx, cwd, args, stdin, timeout)
	}, openMergeMsg)
	if got := c.git(c.remote, "rev-parse", "main"); got != arrived {
		t.Fatalf("the remote moved to %s", got)
	}
	c.git(c.checkout, "rebase", "--abort")
	c.notPushed(nil, fmt.Sprintf(joinConflictMsg, "origin/main"))
	if got := c.read("first.md") + "|" + c.read("README.md"); got != "mine|mine" {
		t.Fatalf("local work was lost: %q", got)
	}
}

// Git replaces ignored files in a merge without asking. The merge is asked for
// only when every such file, also those not named at first, is out of the way.
func TestSaveNamesLocalFilesBeforeItAsksForAMerge(t *testing.T) {
	c := newSharedCheckout(t, "project-checkpoint", "asta")
	c.edit(".gitignore", "*.csv")
	names := []string{"0.csv", "1.csv", "2.csv", "3.csv", "4.csv", "5.csv", "6.csv"}
	for _, name := range names {
		c.arrive(name, "from GitHub")
		c.edit(name, "local")
	}
	aside := t.TempDir()
	moveAside := func(names []string) {
		for _, name := range names {
			if err := os.Rename(filepath.Join(c.checkout, name), filepath.Join(aside, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.notPushed(nil, mergeBlockedMsg+": 0.csv, 1.csv, 2.csv, 3.csv, 4.csv and 2 more")
	moveAside(names[:5])
	c.notPushed(nil, mergeBlockedMsg+": 5.csv, 6.csv")
	moveAside(names[5:])
	c.notPushed(nil, fmt.Sprintf(mergeByHandMsg, "origin/"+c.branch))
	c.git(c.checkout, "merge", "-q", "--no-edit", "refs/remotes/origin/"+c.branch)
	c.saved()
	if got := c.published("6.csv") + "|" + c.published("README.md"); got != "from GitHub|gh edited" {
		t.Fatalf("private branch content: %q", got)
	}
}

// Someone can fetch while a save runs. The commit that was checked for runtime
// markers must be the one that is joined.
func TestWorkspaceSaveJoinsTheCommitItChecked(t *testing.T) {
	const tracking = "refs/remotes/origin/main"
	c := newSharedCheckout(t, "workspace", "ella")
	c.arrive("plan.md", "theirs")
	c.edit("notes.md", "edited")
	fetched := false
	_, gerr := c.saveWith(t.Context(), func(ctx context.Context, cwd string, args []string, stdin string, timeout time.Duration) (string, *GitError) {
		out, gerr := DefaultGitRunner(ctx, cwd, args, stdin, timeout)
		if !fetched && args[0] == "log" && slices.Contains(args, workspaceMounted) {
			fetched = true
			newer := c.arrive(workspaceMounted, "theirs")
			c.git(c.checkout, "fetch", "-q", c.remote, "+refs/heads/main:"+tracking)
			if c.git(c.checkout, "rev-parse", tracking) != newer {
				t.Fatal("the fixture must move the fetched branch")
			}
		}
		return out, gerr
	})
	if gerr != nil || !fetched || c.read("plan.md") != "theirs" {
		t.Fatalf("save: fetched %v, %+v", fetched, gerr)
	}
	if _, err := os.Lstat(filepath.Join(c.checkout, workspaceMounted)); !os.IsNotExist(err) {
		t.Fatalf("a runtime marker from the remote reached the live workspace: %v", err)
	}
}
