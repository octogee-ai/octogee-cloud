package hosts

import (
	"context"
	"errors"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type syncFixture struct {
	t   *testing.T
	git checkpointGit
}

func newSyncFixture(t *testing.T) syncFixture {
	t.Helper()
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("git unavailable")
	}
	f := syncFixture{t, checkpointGit{directory: t.TempDir()}}
	f.work("init", "-b", "main", ".")
	return f
}

func (f syncFixture) work(args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "/usr/bin/git", args...)
	cmd.Dir = f.git.directory
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit records the files on the named branch, or on a branch not yet born;
// an empty body deletes a file.
func (f syncFixture) commit(branch string, files map[string]string) string {
	f.t.Helper()
	if _, err := f.git.run(f.t.Context(), "", "", "rev-parse", "-q", "--verify", "refs/heads/"+branch); err == nil {
		f.work("checkout", "-q", branch)
	}
	for name, body := range files {
		path := filepath.Join(f.git.directory, name)
		if body == "" {
			f.work("rm", "-q", "--", name)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			f.t.Fatal(err)
		}
		f.work("add", "--", name)
	}
	f.work("commit", "-q", "--allow-empty", "-m", branch)
	return f.work("rev-parse", "HEAD")
}

// combine runs in a bare copy, as the service does, and brings the result back.
func (f syncFixture) combine(head, upstream, prefer string) (string, []string, error) {
	f.t.Helper()
	bare := checkpointGit{directory: f.t.TempDir()}
	f.work("clone", "-q", "--bare", ".", bare.directory)
	target, conflicts, err := bare.combine(f.t.Context(), GithubCheckpointSync{Workspace: "team", Branch: "main", Upstream: upstream, Prefer: prefer}, head)
	if target != "" {
		f.work("fetch", "-q", bare.directory, target)
	}
	return target, conflicts, err
}

func (f syncFixture) file(commit, name string) string {
	f.t.Helper()
	out, err := f.git.run(f.t.Context(), "", "", "show", commit+":"+name)
	if err != nil {
		return ""
	}
	return out
}

func TestSyncMovesTheProjectWithoutLosingWork(t *testing.T) {
	f := newSyncFixture(t)
	base := f.commit("main", map[string]string{"app.js": "one\ntwo\nthree\n", "README.md": "readme\n"})
	f.work("branch", "project", base)

	if target, _, err := f.combine(base, base, ""); err != nil || target != base {
		t.Fatalf("an unchanged upstream moved the project: %s %v", target, err)
	}
	upstream := f.commit("main", map[string]string{"README.md": "readme from GitHub\n"})
	if target, _, err := f.combine(base, upstream, ""); err != nil || target != upstream {
		t.Fatalf("a project with no work of its own must fast-forward: %s %v", target, err)
	}
	project := f.commit("project", map[string]string{"app.js": "one\ntwo\nthree\nfour\n"})
	merged, conflicts, err := f.combine(project, upstream, "")
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("separate files must merge: %v %v", conflicts, err)
	}
	if parents := f.work("rev-list", "--parents", "-n", "1", merged); parents != merged+" "+project+" "+upstream {
		t.Fatalf("merge must keep both histories, project first: %s", parents)
	}
	if f.file(merged, "README.md") != "readme from GitHub" || !strings.HasSuffix(f.file(merged, "app.js"), "four") {
		t.Fatal("merge lost one side's change")
	}
	if target, _, err := f.combine(merged, upstream, ""); err != nil || target != merged {
		t.Fatalf("an upstream the project already holds must change nothing: %s %v", target, err)
	}
}

func TestSyncConflictWaitsForAnAnswer(t *testing.T) {
	f := newSyncFixture(t)
	base := f.commit("main", map[string]string{"app.js": "one\n", "old name.txt": "kept\n", "notes.md": "notes\n"})
	f.work("branch", "project", base)
	upstream := f.commit("main", map[string]string{"app.js": "github\n", "old name.txt": "", "notes.md": "notes\nfrom GitHub\n"})
	project := f.commit("project", map[string]string{"app.js": "project\n", "old name.txt": "edited in the project\n", "mine.txt": "mine\n"})

	target, conflicts, err := f.combine(project, upstream, "")
	slices.Sort(conflicts)
	if err != nil || target != "" || !slices.Equal(conflicts, []string{"app.js", "old name.txt"}) {
		t.Fatalf("a conflict must be reported and nothing chosen: %q %v %v", target, conflicts, err)
	}
	for prefer, want := range map[string][2]string{
		PreferProject: {"project", "edited in the project"},
		PreferGithub:  {"github", ""},
	} {
		resolved, left, err := f.combine(project, upstream, prefer)
		if err != nil || len(left) != 0 {
			t.Fatalf("%s: %v %v", prefer, left, err)
		}
		if got := [2]string{f.file(resolved, "app.js"), f.file(resolved, "old name.txt")}; got != want {
			t.Errorf("%s kept %q", prefer, got)
		}
		if f.file(resolved, "mine.txt") != "mine" || f.file(resolved, "notes.md") != "notes\nfrom GitHub" {
			t.Errorf("%s dropped a change that did not conflict", prefer)
		}
		if parents := f.work("rev-list", "--parents", "-n", "1", resolved); parents != resolved+" "+project+" "+upstream {
			t.Errorf("%s rewrote history instead of merging: %s", prefer, parents)
		}
	}
}

func TestSyncConflictBetweenAFileAndAFolderIsNotChosenForTheOwner(t *testing.T) {
	f := newSyncFixture(t)
	base := f.commit("main", map[string]string{"guide": "one page\n", "app.js": "one\n"})
	f.work("branch", "project", base)
	f.commit("main", map[string]string{"guide": ""})
	upstream := f.commit("main", map[string]string{"guide/intro.md": "intro\n"})
	project := f.commit("project", map[string]string{"guide": "one page, edited in the project\n"})

	target, conflicts, err := f.combine(project, upstream, "")
	if !errors.Is(err, ErrUnresolvable) || target != "" || !slices.Equal(conflicts, []string{"guide"}) {
		t.Fatalf("a file that became a folder must be reported by its own name and not offered a side: %q %v %v", target, conflicts, err)
	}
	for _, prefer := range []string{PreferProject, PreferGithub} {
		if target, _, err := f.combine(project, upstream, prefer); !errors.Is(err, ErrUnresolvable) || target != "" {
			t.Fatalf("%s: a side was chosen where neither can be kept whole: %q %v", prefer, target, err)
		}
	}
}

const syncLines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"

func TestSyncConflictInARenamedFileKeepsTheChosenContent(t *testing.T) {
	edited := func(line string) string { return strings.Replace(syncLines, "four", line, 1) }
	for name, sides := range map[string]struct{ github, project map[string]string }{
		"renamed on GitHub":      {map[string]string{"old.txt": "", "new.txt": edited("github")}, map[string]string{"old.txt": edited("project")}},
		"renamed in the project": {map[string]string{"old.txt": edited("github")}, map[string]string{"old.txt": "", "new.txt": edited("project")}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSyncFixture(t)
			base := f.commit("main", map[string]string{"old.txt": syncLines, "app.js": "one\n"})
			f.work("branch", "project", base)
			upstream := f.commit("main", sides.github)
			project := f.commit("project", sides.project)
			if target, conflicts, err := f.combine(project, upstream, ""); err != nil || target != "" || !slices.Equal(conflicts, []string{"new.txt"}) {
				t.Fatalf("the conflict must be reported: %q %v %v", target, conflicts, err)
			}
			for prefer, want := range map[string]string{PreferProject: edited("project"), PreferGithub: edited("github")} {
				resolved, _, err := f.combine(project, upstream, prefer)
				if err != nil {
					t.Fatalf("%s: %v", prefer, err)
				}
				if got := f.file(resolved, "new.txt"); got != strings.TrimSpace(want) || f.file(resolved, "old.txt") != "" {
					t.Errorf("%s lost the file or kept the wrong content: %q", prefer, got)
				}
			}
		})
	}
}

func TestSyncDoesNotOfferASideWhenNeitherHoldsAllItsWork(t *testing.T) {
	f := newSyncFixture(t)
	base := f.commit("main", map[string]string{"old.txt": syncLines})
	f.work("branch", "project", base)
	upstream := f.commit("main", map[string]string{"old.txt": "", "new.txt": syncLines})
	project := f.commit("project", map[string]string{"old.txt": syncLines + "nine\n", "new.txt": "another file of the same name\n"})
	for _, prefer := range []string{"", PreferProject, PreferGithub} {
		target, conflicts, err := f.combine(project, upstream, prefer)
		if !errors.Is(err, ErrUnresolvable) || target != "" || !slices.Contains(conflicts, "new.txt") {
			t.Fatalf("%q: choosing a side would drop the edit to old.txt: %q %v %v", prefer, target, conflicts, err)
		}
	}
}

// GitHub renamed a file to a name the project gave to another one. Keeping the
// project's version of that name would drop the renamed file altogether.
func TestSyncAsksForAManualMergeWhenARenameMeetsAnotherFile(t *testing.T) {
	for name, edited := range map[string]string{"not edited": syncLines, "edited alike": syncLines + "same edit\n"} {
		for _, renamedIn := range []string{"main", "project"} {
			t.Run(name+", renamed in "+renamedIn, func(t *testing.T) {
				f := newSyncFixture(t)
				f.work("branch", "project", f.commit("main", map[string]string{"old.md": syncLines}))
				renamed := map[string]string{"old.md": "", "new.md": edited}
				added := map[string]string{"old.md": edited, "new.md": "another file\n"}
				if renamedIn == "project" {
					renamed, added = added, renamed
				}
				upstream, project := f.commit("main", renamed), f.commit("project", added)
				for _, prefer := range []string{"", PreferProject, PreferGithub} {
					if target, conflicts, err := f.combine(project, upstream, prefer); !errors.Is(err, ErrUnresolvable) || target != "" || !slices.Equal(conflicts, []string{"new.md"}) {
						t.Errorf("%q: the owner must be told to merge by hand: %q %v %v", prefer, target, conflicts, err)
					}
				}
			})
		}
	}
}

func TestSyncOffersASideWhenBothRenamedAFile(t *testing.T) {
	f := newSyncFixture(t)
	f.work("branch", "project", f.commit("main", map[string]string{"old.md": syncLines}))
	upstream := f.commit("main", map[string]string{"old.md": "", "github.md": syncLines})
	project := f.commit("project", map[string]string{"old.md": "", "project.md": syncLines})
	_, conflicts, err := f.combine(project, upstream, "")
	slices.Sort(conflicts)
	if err != nil || !slices.Equal(conflicts, []string{"github.md", "project.md"}) {
		t.Fatalf("conflicts: %v %v", conflicts, err)
	}
	for prefer, want := range map[string]string{PreferProject: "project.md", PreferGithub: "github.md"} {
		target, _, err := f.combine(project, upstream, prefer)
		if err != nil || f.work("ls-tree", "--name-only", target) != want {
			t.Errorf("%s: %q %v", prefer, target, err)
		}
	}
}

func TestSyncIsNotMisledByACopyOfTheMixedVersion(t *testing.T) {
	f := newSyncFixture(t)
	edited := syncLines + "nine\n"
	base := f.commit("main", map[string]string{"old.txt": syncLines})
	f.work("branch", "project", base)
	upstream := f.commit("main", map[string]string{"old.txt": "", "new.txt": syncLines, "copy.txt": edited})
	project := f.commit("project", map[string]string{"old.txt": edited, "new.txt": "another file of the same name\n"})
	for _, prefer := range []string{"", PreferProject, PreferGithub} {
		if target, _, err := f.combine(project, upstream, prefer); !errors.Is(err, ErrUnresolvable) || target != "" {
			t.Fatalf("%q: an unrelated copy of the project's edit does not keep that edit: %q %v", prefer, target, err)
		}
	}
}

// Git can call a merge unfinished without naming a file.
func TestSyncAsksForAManualMergeWhenAFolderWasSplit(t *testing.T) {
	f := newSyncFixture(t)
	base := f.commit("main", map[string]string{"z/b": "b\n" + syncLines, "z/c": syncLines + "c\n", "app.js": "one\n"})
	f.work("branch", "project", base)
	upstream := f.commit("main", map[string]string{"z/d": "added on GitHub\n"})
	project := f.commit("project", map[string]string{"z/b": "", "z/c": "", "y/b": "b\n" + syncLines, "w/c": syncLines + "c\n"})
	refused := func(want ...string) {
		t.Helper()
		for _, prefer := range []string{"", PreferProject, PreferGithub} {
			if target, conflicts, err := f.combine(project, upstream, prefer); !errors.Is(err, ErrUnresolvable) || target != "" || !slices.Equal(conflicts, want) {
				t.Fatalf("%q: the owner must be told to merge by hand: %q %v %v", prefer, target, conflicts, err)
			}
		}
	}
	refused()
	// An ordinary conflict in the same merge does not hide the split.
	upstream = f.commit("main", map[string]string{"app.js": "github\n"})
	project = f.commit("project", map[string]string{"app.js": "project\n"})
	refused("app.js")
}

func TestSyncReportsAFailedGitCommandAsAFailure(t *testing.T) {
	f := newSyncFixture(t)
	project := f.commit("main", map[string]string{"app.js": "one\n"})
	f.work("checkout", "-q", "--orphan", "replaced")
	replaced := f.commit("replaced", map[string]string{"app.js": "two\n"})
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	in := GithubCheckpointSync{Workspace: "team", Branch: "main", Upstream: replaced}
	_, _, stopped := f.git.combine(cancelled, in, project)
	_, stoppedQuestion := f.git.ask(cancelled, "merge-base", project, replaced)
	_, badEntry := f.git.resolve(t.Context(), project+"^{tree}", 2, []mergeConflict{{path: "app.js", stages: [4]string{2: "not an entry"}}})
	for name, err := range map[string]error{"stopped sync": stopped, "stopped history question": stoppedQuestion, "failed update-index": badEntry} {
		if err == nil || errors.Is(err, ErrUnrelated) || errors.Is(err, ErrUnresolvable) {
			t.Errorf("%s must be an error the caller can retry, not an answer about the project: %v", name, err)
		}
	}
}

func TestSyncPushOnlyMovesTheBranchItRead(t *testing.T) {
	f := newSyncFixture(t)
	first := f.commit("main", map[string]string{"app.js": "one\n"})
	head := f.commit("main", map[string]string{"app.js": "two\n"})
	target := f.commit("main", map[string]string{"app.js": "three\n"})
	store := t.TempDir()
	remote := filepath.Join(store, "project.git")
	f.work("init", "-q", "--bare", remote)
	f.work("--git-dir="+remote, "config", "http.receivepack", "true")
	server := httptest.NewServer(&cgi.Handler{Path: "/usr/bin/git", Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + store, "GIT_HTTP_EXPORT_ALL=1"}})
	t.Cleanup(server.Close)
	f.work("push", "-q", remote, head+":refs/heads/private")
	branch := func() string {
		return f.work("--git-dir="+remote, "for-each-ref", "--format=%(objectname)", "refs/heads/private")
	}
	push := func() error {
		return f.git.advance(t.Context(), server.URL+"/project.git", "user:fixture", "private", head, target)
	}
	confirm := func() error {
		return f.git.advance(t.Context(), server.URL+"/project.git", "user:fixture", "private", head, head)
	}
	if err := confirm(); err != nil || branch() != head {
		t.Fatalf("a branch that already holds everything must be confirmed: %v, now at %s", err, branch())
	}

	f.work("--git-dir="+remote, "update-ref", "refs/heads/private", first)
	if err := push(); !errors.Is(err, ErrCheckpointChanged) || branch() != first {
		t.Fatalf("a rewound branch must stay rewound: %v, now at %s", err, branch())
	}
	if err := confirm(); !errors.Is(err, ErrCheckpointChanged) || branch() != first {
		t.Fatalf("a branch rewound after it was read must not be confirmed: %v, now at %s", err, branch())
	}
	// The remote can also refuse, or apply, a push after it named its tip.
	for name, tc := range map[string]struct {
		hook, tip string
		want      error
	}{
		"another writer was faster": {"git update-ref refs/heads/private " + first + "; exit 1", first, ErrCheckpointChanged},
		"the branch was deleted":    {"git update-ref -d refs/heads/private; exit 1", "", ErrCheckpointChanged},
		"the answer was lost":       {"git update-ref refs/heads/private " + target + "; exit 1", target, nil},
	} {
		f.work("--git-dir="+remote, "update-ref", "refs/heads/private", head)
		hook := filepath.Join(remote, "hooks", "update")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nunset GIT_QUARANTINE_PATH\n"+tc.hook+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := push(); !errors.Is(err, tc.want) || branch() != tc.tip {
			t.Errorf("%s: got %v, now at %q", name, err, branch())
		}
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		f.work("--git-dir="+remote, "update-ref", "refs/heads/private", head)
		if err := push(); err == nil || errors.Is(err, ErrCheckpointChanged) || branch() != head {
			t.Errorf("a refusal without a change must stay a failure: %v, now at %q", err, branch())
		}
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
	}
	f.work("--git-dir="+remote, "update-ref", "-d", "refs/heads/private")
	if err := push(); !errors.Is(err, ErrCheckpointChanged) || branch() != "" {
		t.Fatalf("a deleted branch must stay deleted: %v, now at %q", err, branch())
	}
	f.work("--git-dir="+remote, "update-ref", "refs/heads/private", head)
	if err := push(); err != nil || branch() != target {
		t.Fatalf("an unchanged branch must move: %v, now at %s", err, branch())
	}
}

func TestSyncRefusesUnrelatedHistory(t *testing.T) {
	f := newSyncFixture(t)
	project := f.commit("main", map[string]string{"app.js": "one\n"})
	f.work("checkout", "-q", "--orphan", "replaced")
	replaced := f.commit("replaced", map[string]string{"app.js": "two\n"})
	if _, _, err := f.combine(project, replaced, PreferGithub); !errors.Is(err, ErrUnrelated) {
		t.Fatalf("a replaced upstream history must not be merged: %v", err)
	}
}

func TestConflictNamesAreSafeToShow(t *testing.T) {
	got := ConflictNames([]string{"src/app.js", "", "bad\x1bname", "a b.txt", "third", "fourth"}, 3)
	if !slices.Equal(got, []string{"src/app.js", "a b.txt", "third"}) {
		t.Fatalf("got %q", got)
	}
}
