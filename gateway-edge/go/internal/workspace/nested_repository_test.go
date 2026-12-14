package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f guardFixture) nestedRepository(name string) (string, string) {
	f.t.Helper()
	nested := filepath.Join(f.work, name)
	f.git(f.work, "init", "-q", "-b", "main", nested)
	f.write(filepath.Join(nested, ".gitattributes"), "* filter=probe\n")
	f.write(filepath.Join(nested, "a.txt"), "aaaa\n")
	f.git(nested, "add", ".")
	f.git(nested, "-c", "user.name=n", "-c", "user.email=n@example.invalid", "commit", "-qm", "nested")
	marker := filepath.Join(f.root, name+"-filter-ran")
	f.git(nested, "config", "filter.probe.clean", "touch "+marker+"; cat")
	f.write(filepath.Join(nested, "a.txt"), "bbbb\n")
	return nested, marker
}

func requireNotRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("nested repository filter command ran")
	}
}

func TestPopulatedGitlinkRefusesEveryRunnerCommand(t *testing.T) {
	f := platformCheckout(t)
	_, marker := f.nestedRepository("nested")
	f.git(f.work, "add", "nested")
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
		{"add", "-A", "--", "notes.md", "nested"},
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
		{"-c", "user.name=a", "-c", "user.email=a@example.invalid", "rebase", endOfOptions, "HEAD"},
	} {
		_, gerr := DefaultGitRunner(t.Context(), f.work, args, "", 0)
		if gerr == nil || gerr.Code != ErrInternal || !strings.Contains(gerr.Message, "<gitlink:nested>") {
			t.Errorf("%v: expected refusal, got %+v", args, gerr)
		}
		requireNotRun(t, marker)
	}
}

func TestUnpopulatedGitlinkStillRuns(t *testing.T) {
	f := platformCheckout(t)
	nested, _ := f.nestedRepository("nested")
	f.git(f.work, "add", "nested")
	if err := os.RemoveAll(filepath.Join(nested, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, gerr := runStatus(t, f.work); gerr != nil {
		t.Fatal(gerr)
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

func TestGitlinkIsFoundInEveryIndexFormat(t *testing.T) {
	for name, prepare := range map[string][]string{
		"version 4":      {"update-index", "--index-version", "4"},
		"extended flags": {"add", "-N", "later.md"},
	} {
		t.Run(name, func(t *testing.T) {
			f := platformCheckout(t)
			_, marker := f.nestedRepository("zz/nested")
			f.write(filepath.Join(f.work, "later.md"), "later\n")
			f.git(f.work, "add", "zz/nested")
			f.git(f.work, prepare...)
			requireRefused(t, f.work, "<gitlink:zz/nested>")
			requireNotRun(t, marker)
		})
	}
	t.Run("split index", func(t *testing.T) {
		f := platformCheckout(t)
		f.git(f.work, "update-index", "--split-index")
		requireRefused(t, f.work, "<split-index>")
	})
}
