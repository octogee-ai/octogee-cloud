package hosts

import (
	"errors"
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
		if !f.git.contains(t.Context(), project, resolved) || !f.git.contains(t.Context(), upstream, resolved) {
			t.Errorf("%s rewrote history instead of merging", prefer)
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
