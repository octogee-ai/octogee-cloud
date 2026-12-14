package edgeroutes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func importNestedRepository(t *testing.T, parent, name, marker string) (string, string) {
	t.Helper()
	nested := filepath.Join(parent, name)
	gitForImportTest(t, t.TempDir(), "init", "--quiet", "--initial-branch", "main", nested)
	head := importTestCommit(t, nested, map[string]string{".gitattributes": "* filter=probe\n", "a.txt": "aaaa\n"})
	gitForImportTest(t, nested, "config", "filter.probe.clean", "touch "+marker+"; cat")
	if err := os.WriteFile(filepath.Join(nested, "a.txt"), []byte("bbbb\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return nested, head
}

func importRequireNotRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("nested repository command ran")
	}
}

func TestImportRunnerRemovesNestedRepositoriesFromAWorkspaceIndex(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", "http://gitea.invalid:3000")
	target := filepath.Join(root, "customers", "alice")
	meta := filepath.Join(root, "git-metadata", "alice", "workspace.git")
	if err := os.MkdirAll(filepath.Dir(meta), 0700); err != nil {
		t.Fatal(err)
	}
	gitForImportTest(t, root, "init", "--quiet", "--initial-branch", "main", "--separate-git-dir="+meta, target)
	if err := os.WriteFile(filepath.Join(meta, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[remote \"origin\"]\n\turl = http://gitea.invalid:3000/alice/workspace.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta+".octogee-trusted-v3", []byte("octogee-customer-git-v3\ngitea:workspace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	importTestCommit(t, target, map[string]string{"notes": "before"})
	marker := filepath.Join(root, "filter-ran")
	_, nestedHead := importNestedRepository(t, target, "nested", marker)
	gitForImportTest(t, target, "update-index", "--add", "--cacheinfo", "160000,"+nestedHead+",nested")

	_, err = (importGit{dir: target}).cleanMain(t.Context())
	importRequireNotRun(t, marker)
	wantImportError(t, err, "destination_dirty")
	if entry := gitForImportTest(t, target, "ls-files", "--stage", "--", "nested"); entry != "" {
		t.Fatalf("gitlink still in the index: %s", entry)
	}
}

func TestImportFetchNeverEntersANestedRepository(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "upload-pack-ran")
	script := filepath.Join(root, "upload-pack")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexec git-upload-pack \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	upstream, _ := importTestRepo(t, map[string]string{"a.txt": "upstream\n"})
	target := filepath.Join(root, "target")
	gitForImportTest(t, root, "init", "--quiet", "--initial-branch", "main", target)
	nested := filepath.Join(target, "nested")
	gitForImportTest(t, target, "clone", "--quiet", "--", upstream, nested)
	gitForImportTest(t, nested, "config", "remote.origin.uploadpack", script)
	nestedHead := gitForImportTest(t, nested, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(target, ".gitmodules"), []byte("[submodule \"nested\"]\n\tpath = nested\n\turl = "+upstream+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitForImportTest(t, target, "add", ".gitmodules")
	gitForImportTest(t, target, "update-index", "--add", "--cacheinfo", "160000,"+nestedHead+",nested")
	gitForImportTest(t, target, "commit", "--quiet", "-m", "nested")

	source := filepath.Join(root, "source")
	gitForImportTest(t, root, "clone", "--quiet", "--", target, source)
	bumped := importTestCommit(t, upstream, map[string]string{"a.txt": "bumped\n"})
	gitForImportTest(t, source, "update-index", "--cacheinfo", "160000,"+bumped+",nested")
	gitForImportTest(t, source, "commit", "--quiet", "-m", "bump")
	head := gitForImportTest(t, source, "rev-parse", "HEAD")

	if _, err := (importGit{dir: target}).git(t.Context(), "fetch", "--quiet", "--no-tags", "--", source, head); err != nil {
		t.Fatal(err)
	}
	importRequireNotRun(t, marker)
	if strings.Contains(gitForImportTest(t, nested, "rev-list", "--all"), bumped) {
		t.Fatal("fetch recursed into the nested repository")
	}
}

func TestImportRunnerRefusesAnUnsafeWorkspaceCheckout(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", "http://gitea.invalid:3000")
	target := filepath.Join(root, "customers", "alice")
	meta := filepath.Join(root, "git-metadata", "alice", "workspace.git")
	if err := os.MkdirAll(filepath.Dir(meta), 0700); err != nil {
		t.Fatal(err)
	}
	gitForImportTest(t, root, "init", "--quiet", "--initial-branch", "main", "--separate-git-dir="+meta, target)
	marker := filepath.Join(root, "fsmonitor-ran")
	if err := os.WriteFile(filepath.Join(meta, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tfsmonitor = touch "+marker+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta+".octogee-trusted-v3", []byte("octogee-customer-git-v3\ngitea:workspace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = (importGit{dir: target}).git(t.Context(), "status", "--porcelain")
	wantImportError(t, err, "unsafe_workspace_repository")
	if strings.Contains(err.Error(), root) {
		t.Fatalf("refusal exposes a path: %v", err)
	}
	importRequireNotRun(t, marker)
}
