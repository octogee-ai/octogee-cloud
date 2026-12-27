package hosts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCheckpointHistory(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("git unavailable")
	}
	g := checkpointGit{directory: t.TempDir()}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", args...)
		cmd.Dir = g.directory
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git fixture: %v %s", err, out)
		}
		sha, err := g.run(t.Context(), "", "", "rev-parse", "HEAD")
		if err != nil && args[0] == "commit" {
			t.Fatal(err)
		}
		return sha
	}
	run("init", ".")
	base := run("commit", "--allow-empty", "-m", "base")
	head := run("commit", "--allow-empty", "-m", "next")
	if err := g.verify(t.Context(), base, head); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(g.directory, ".files"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.directory, ".files", "manifest.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", ".files/manifest.json")
	reserved := run("commit", "-m", "reserved")
	for _, tc := range [][2]string{{base, base}, {head, base}, {base, reserved}} {
		if err := g.verify(t.Context(), tc[0], tc[1]); !errors.Is(err, ErrDiverged) {
			t.Errorf("invalid history accepted: %v", err)
		}
	}

	run("checkout", "-q", "-b", "local", head)
	run("commit", "--allow-empty", "-m", "local work")
	run("merge", "-q", "--no-ff", "-m", "join", reserved)
	join, err := g.run(t.Context(), "", "", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.verify(t.Context(), reserved, join); err != nil {
		t.Errorf("a join that takes the file from its base was refused: %v", err)
	}
	if err := os.WriteFile(filepath.Join(g.directory, ".files", "manifest.json"), []byte("{\"changed\":true}"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", ".files/manifest.json")
	changed := run("commit", "--amend", "-m", "join with a change of its own")
	if err := g.verify(t.Context(), reserved, changed); !errors.Is(err, ErrDiverged) {
		t.Errorf("a join that changes the file itself was accepted: %v", err)
	}

	run("checkout", "-q", "-b", "stale", head)
	run("commit", "--allow-empty", "-m", "more local work")
	undone := run("merge", "-q", "--no-ff", "-s", "ours", "-m", "keep the older file", reserved)
	if err := g.verify(t.Context(), reserved, undone); !errors.Is(err, ErrDiverged) {
		t.Errorf("a join that undoes the file of its base was accepted: %v", err)
	}
}
