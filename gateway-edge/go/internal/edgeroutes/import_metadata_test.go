package edgeroutes

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestImportRunnerUsesTheCheckoutsVerifiedMetadata(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	work := filepath.Join(root, "customers", "alice")
	meta := filepath.Join(root, "git-metadata", "alice", "workspace.git")
	elsewhere := filepath.Join(root, "elsewhere")
	for _, d := range []string{work, filepath.Dir(meta)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main", "--separate-git-dir=" + meta, work}, {"init", "-q", "-b", "main", elsewhere}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: "+filepath.Join(elsewhere, ".git")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := (importGit{dir: work}).git(t.Context(), "rev-parse", "--absolute-git-dir")
	if err != nil || got != meta {
		t.Fatalf("git dir %q %v", got, err)
	}
}
