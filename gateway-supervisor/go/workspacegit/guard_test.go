package workspacegit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestTruncatedIndexNeverPanics(t *testing.T) {
	for _, version := range []string{"3", "4"} {
		t.Run("version "+version, func(t *testing.T) {
			work := t.TempDir()
			git := func(args ...string) {
				cmd := exec.Command("git", args...)
				cmd.Dir = work
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %v %s", args, err, out)
				}
			}
			git("init", "-q")
			for _, name := range []string{"a.md", "b.md"} {
				if err := os.WriteFile(filepath.Join(work, name), []byte(name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			git("add", "a.md")
			git("add", "-N", "b.md")
			git("update-index", "--index-version", version)
			full, err := os.ReadFile(filepath.Join(work, ".git", "index"))
			if err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(t.TempDir(), "index")
			for length := 0; length < len(full); length++ {
				if err := os.WriteFile(index, full[:length], 0600); err != nil {
					t.Fatal(err)
				}
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("length %d: panic %v", length, r)
						}
					}()
					populatedGitlink(index, work, sha1Length)
				}()
			}
		})
	}
}
