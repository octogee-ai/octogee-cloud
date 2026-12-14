package edgeroutes

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func gitForImportTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := (importGit{dir: dir, fixedTime: true}).git(t.Context(), args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func importTestCommit(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	gitForImportTest(t, dir, "add", "--force", "--all", ".")
	gitForImportTest(t, dir, "commit", "--quiet", "-m", "fixture")
	return gitForImportTest(t, dir, "rev-parse", "HEAD")
}

func importTestRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	gitForImportTest(t, dir, "init", "--quiet", "--initial-branch", "main")
	return dir, importTestCommit(t, dir, files)
}

func wantImportError(t *testing.T, err error, code string) {
	t.Helper()
	var target *AgentImportError
	if !errors.As(err, &target) || target.Code != code {
		t.Fatalf("want %s got %v", code, err)
	}
}

func TestImportHistoryRewrite(t *testing.T) {
	var prior string
	for range 2 {
		dir, _ := importTestRepo(t, map[string]string{"notes": "first", ".env": "blocked"})
		if err := os.Remove(filepath.Join(dir, ".env")); err != nil {
			t.Fatal(err)
		}
		second := importTestCommit(t, dir, map[string]string{"notes": "second"})
		_, err := inspectImportRepository(t.Context(), dir)
		wantImportError(t, err, "unsafe_git_entry")
		rewritten, err := sanitizeImportHistory(t.Context(), dir, second)
		if err != nil {
			t.Fatal(err)
		}
		if rewritten == second || prior != "" && prior != rewritten {
			t.Fatal("non-deterministic rewrite")
		}
		prior = rewritten
		if got := gitForImportTest(t, dir, "ls-tree", "-r", "--name-only", "HEAD^"); got != "notes" {
			t.Fatal(got)
		}
		result, err := inspectImportRepository(t.Context(), dir)
		if err != nil || result["commitCount"] != 2 || result["fileCount"] != 1 || result["totalBytes"] != 6 {
			t.Fatalf("inspection %v: %v", result, err)
		}
		if got, err := sanitizeImportHistory(t.Context(), dir, rewritten); err != nil || got != rewritten {
			t.Fatal("clean history changed")
		}
	}
}

func TestImportHistoryRefusals(t *testing.T) {
	dir, _ := importTestRepo(t, map[string]string{"a": "version https://git-lfs.github.com/spec/v1\n"})
	_, err := inspectImportRepository(t.Context(), dir)
	wantImportError(t, err, "git_lfs_unsupported")
	dir, _ = importTestRepo(t, map[string]string{"a": "text"})
	if err = os.Symlink("a", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	head := importTestCommit(t, dir, nil)
	_, err = sanitizeImportHistory(t.Context(), dir, head)
	wantImportError(t, err, "unsafe_git_entry")
	_, err = cleanImportRefs([]byte(strings.Repeat("a", 40) + " refs/replace/blocked"))
	wantImportError(t, err, "unsafe_archive_entry")
}

func localTestZIP(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	put := func(name string, data []byte) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	hadGit := "false"
	if dir != "" {
		hadGit = "true"
		err := fs.WalkDir(os.DirFS(filepath.Join(dir, ".git")), ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !localImportGitPath(path) {
				return nil
			}
			data, err := os.ReadFile(filepath.Join(dir, ".git", path))
			if err != nil {
				return err
			}
			put("git/"+path, data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	put("manifest.json", []byte(`{"sourceAgentId":"coach","formatVersion":1,"hadGit":`+hadGit+`,"uncommittedFileCount":1}`))
	put("portable-agent.json", []byte(`{"sourceAgentId":"coach"}`))
	put("config-inventory.json", []byte("[]"))
	put("doctor-candidate.json", []byte(`{"agents":{"list":[{"id":"coach"}]}}`))
	put("workspace/notes", []byte("changed"))
	put("workspace/.env", []byte("blocked"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRestoreLocalSource(t *testing.T) {
	dir, original := importTestRepo(t, map[string]string{"notes": "first"})
	for _, source := range []string{"", dir} {
		zip := localTestZIP(t, source)
		var previous string
		for range 2 {
			workspace, head, manifest, artifacts, cleanup, err := restoreLocalSource(t.Context(), zip)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			if previous != "" && previous != head || manifest["hadGit"] != (source != "") || artifacts["portableAgent"] == nil {
				t.Fatal("unstable local import")
			}
			previous = head
			if tree := gitForImportTest(t, workspace, "ls-tree", "-r", "--name-only", head); tree != "notes" {
				t.Fatal(tree)
			}
			if source != "" {
				if parent := gitForImportTest(t, workspace, "rev-parse", "HEAD^"); parent != original {
					t.Fatal("source ancestry lost")
				}
				if !strings.HasPrefix(gitForImportTest(t, workspace, "ls-tree", "HEAD", "notes"), "100755") {
					t.Fatal("mode lost")
				}
			}
			cleanup()
			if _, err = os.Stat(workspace); !os.IsNotExist(err) {
				t.Fatal("staging retained")
			}
		}
	}
}
