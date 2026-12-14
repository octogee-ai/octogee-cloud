package workspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type guardFixture struct {
	root, work, meta string
	t                *testing.T
}

func (f guardFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = WorkspaceGitEnv(map[string]string{"PATH": os.Getenv("PATH")}, dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("fixture git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f guardFixture) write(name, data string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f guardFixture) config(args ...string) {
	f.t.Helper()
	f.git(f.work, append([]string{"config", "--file", filepath.Join(f.meta, "config")}, args...)...)
}

func platformCheckout(t *testing.T) guardFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := guardFixture{root: root, work: filepath.Join(root, "customers", "alice"), meta: filepath.Join(root, "git-metadata", "alice", "workspace.git"), t: t}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", "http://gitea.invalid:3000")
	for _, d := range []string{f.work, filepath.Dir(f.meta)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.work, "init", "-b", "main", "--separate-git-dir="+f.meta)
	f.write(filepath.Join(f.meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = alice@example.invalid\n\tname = alice\n[remote \"origin\"]\n\turl = http://gitea.invalid:3000/alice/workspace.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n")
	f.write(f.meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:workspace\n")
	f.write(filepath.Join(f.work, "notes.md"), "first\n")
	f.git(f.work, "add", "notes.md")
	f.git(f.work, "commit", "-m", "initial")
	f.write(filepath.Join(f.work, "notes.md"), "edit!\n")
	return f
}

func runStatus(t *testing.T, dir string) (string, *GitError) {
	t.Helper()
	return DefaultGitRunner(t.Context(), dir, []string{"status", "--porcelain=v1", "-z"}, "", 0)
}

func requireRefused(t *testing.T, dir, entry string) {
	t.Helper()
	out, gerr := runStatus(t, dir)
	if gerr == nil {
		t.Fatalf("ran git with %s: %q", entry, out)
	}
	if gerr.Code != ErrInternal || !strings.Contains(gerr.Message, entry) {
		t.Fatalf("refusal for %s: %+v", entry, gerr)
	}
}

func TestPlatformCheckoutRunsEveryCommand(t *testing.T) {
	f := platformCheckout(t)
	for _, args := range [][]string{
		{"status", "--porcelain=v1", "-z"}, {"diff", "--", "notes.md"}, {"log", "--oneline"}, {"branch", "--list"}, {"rev-parse", "HEAD"}, {"ls-files"},
	} {
		if _, gerr := DefaultGitRunner(t.Context(), f.work, args, "", 0); gerr != nil {
			t.Errorf("%v: %+v", args, gerr)
		}
	}
}

func TestCleanFilterInRepositoryConfigNeverRuns(t *testing.T) {
	for _, command := range [][]string{
		{"status", "--porcelain=v1", "-z"}, {"diff", "--", "notes.md"}, {"add", "--", "notes.md"},
	} {
		t.Run(command[0], func(t *testing.T) {
			f := platformCheckout(t)
			marker := filepath.Join(f.root, "filter-ran")
			f.config("filter.probe.clean", fmt.Sprintf("touch %s; cat", marker))
			f.write(filepath.Join(f.work, ".gitattributes"), "* filter=probe\n")
			_, gerr := DefaultGitRunner(t.Context(), f.work, command, "", 0)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("repository filter command ran; git returned %+v", gerr)
			}
			if gerr == nil || gerr.Code != ErrInternal || !strings.Contains(gerr.Message, "filter.probe.clean") {
				t.Fatalf("expected refusal, got %+v", gerr)
			}
		})
	}
}

func TestUnsafeRepositoryConfigKeysAreRefused(t *testing.T) {
	for _, kv := range [][2]string{
		{"alias.st", "status"}, {"credential.helper", "store"}, {"diff.external", "/bin/true"}, {"filter.x.smudge", "cat"},
		{"http.proxy", "http://proxy.invalid"}, {"https.proxy", "http://proxy.invalid"}, {"include.path", "/dev/null"},
		{"includeIf.gitdir:/.path", "/dev/null"}, {"merge.x.driver", "true"}, {"protocol.allow", "always"},
		{"url.http://elsewhere.invalid/.insteadOf", "http://gitea.invalid:3000/"},
		{"core.askPass", "/bin/true"}, {"core.editor", "/bin/true"}, {"core.fsmonitor", "/bin/true"}, {"core.gitProxy", "/bin/true"},
		{"core.hooksPath", "/tmp"}, {"core.pager", "/bin/true"}, {"core.sshCommand", "/bin/true"}, {"core.worktree", "/tmp"},
		{"extensions.worktreeConfig", "true"}, {"gpg.program", "/bin/true"}, {"sequence.editor", "/bin/true"}, {"ssh.variant", "ssh"},
		{"core.symlinks", "true"}, {"pull.rebase", "true"},
	} {
		t.Run(kv[0], func(t *testing.T) {
			f := platformCheckout(t)
			f.config(kv[0], kv[1])
			requireRefused(t, f.work, strings.ToLower(kv[0]))
		})
	}
}

func TestRemoteAndUpstreamConfigMustMatchTheReceipt(t *testing.T) {
	for name, tc := range map[string]struct {
		args  [][]string
		entry string
	}{
		"origin url":         {[][]string{{"remote.origin.url", "http://elsewhere.invalid/alice/workspace.git"}}, "remote.origin.url"},
		"second origin url":  {[][]string{{"--add", "remote.origin.url", "http://gitea.invalid:3000/alice/workspace.git"}}, "remote.origin"},
		"origin refspec":     {[][]string{{"remote.origin.fetch", "+refs/*:refs/*"}}, "remote.origin.fetch"},
		"other remote":       {[][]string{{"remote.mirror.url", "http://gitea.invalid:3000/alice/workspace.git"}}, "remote.mirror.url"},
		"upstream remote":    {[][]string{{"branch.main.remote", "elsewhere"}}, "branch.main.remote"},
		"half upstream":      {[][]string{{"--unset-all", "branch.main.merge"}}, "branch.main"},
		"other branch":       {[][]string{{"branch.preview.remote", "origin"}}, "branch.preview.remote"},
		"missing origin url": {[][]string{{"--unset-all", "remote.origin.url"}}, "remote.origin"},
	} {
		t.Run(name, func(t *testing.T) {
			f := platformCheckout(t)
			for _, args := range tc.args {
				f.config(args...)
			}
			requireRefused(t, f.work, tc.entry)
		})
	}
	t.Run("no upstream", func(t *testing.T) {
		f := platformCheckout(t)
		f.config("--remove-section", "branch.main")
		if _, gerr := runStatus(t, f.work); gerr != nil {
			t.Fatal(gerr)
		}
	})
}

func TestUnsafeRepositoryMetadataIsRefused(t *testing.T) {
	for _, entry := range []string{"refs/heads", "refs/heads/main", "objects/fanout", "objects/pack/pack.idx"} {
		t.Run("symlinked "+entry, func(t *testing.T) {
			f := platformCheckout(t)
			relative := entry
			if entry == "objects/fanout" {
				dirs, err := os.ReadDir(filepath.Join(f.meta, "objects"))
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range dirs {
					if len(d.Name()) == 2 {
						relative = "objects/" + d.Name()
						break
					}
				}
			}
			if entry == "objects/pack/pack.idx" {
				f.git(f.work, "repack", "-q", "-a", "-d")
				packs, err := filepath.Glob(filepath.Join(f.meta, "objects", "pack", "*.idx"))
				if err != nil || len(packs) == 0 {
					t.Fatal("no pack", err)
				}
				relative, _ = filepath.Rel(f.meta, packs[0])
			}
			original := filepath.Join(f.meta, relative)
			outside := filepath.Join(f.root, "outside-metadata")
			if err := os.Rename(original, outside); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, original); err != nil {
				t.Fatal(err)
			}
			requireRefused(t, f.work, "unsafe-metadata")
		})
	}
	for _, entry := range []string{"commondir", "objects/info/alternates", "info/grafts"} {
		t.Run(entry, func(t *testing.T) {
			f := platformCheckout(t)
			f.write(filepath.Join(f.meta, entry), "\n")
			requireRefused(t, f.work, "unsafe-metadata:"+entry)
		})
	}
	t.Run("missing receipt", func(t *testing.T) {
		f := platformCheckout(t)
		if err := os.Remove(f.meta + ".octogee-trusted-v3"); err != nil {
			t.Fatal(err)
		}
		requireRefused(t, f.work, "untrusted-metadata")
	})
}

func TestUnmanagedRepositoryConfigIsChecked(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	f := guardFixture{root: root, work: filepath.Join(root, "repo"), meta: filepath.Join(root, "repo", ".git"), t: t}
	f.git(root, "init", "-b", "main", f.work)
	f.config("user.name", "test")
	f.config("pull.rebase", "true")
	f.write(filepath.Join(f.work, "notes.md"), "first\n")
	if _, gerr := runStatus(t, f.work); gerr != nil {
		t.Fatal(gerr)
	}
	marker := filepath.Join(root, "filter-ran")
	f.config("filter.probe.clean", fmt.Sprintf("touch %s; cat", marker))
	f.write(filepath.Join(f.work, ".gitattributes"), "* filter=probe\n")
	_, gerr := DefaultGitRunner(t.Context(), f.work, []string{"add", "--", "notes.md"}, "", 0)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("repository filter command ran; git returned %+v", gerr)
	}
	if gerr == nil || gerr.Code != ErrInternal || !strings.Contains(gerr.Message, "filter.probe.clean") {
		t.Fatalf("expected refusal, got %+v", gerr)
	}
}

func TestUnmanagedRepositoryWithoutLocalConfigIsRefused(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	f := guardFixture{root: root, work: filepath.Join(root, "repo"), meta: filepath.Join(root, "repo", ".git"), t: t}
	f.git(root, "init", "-b", "main", f.work)
	f.config("filter.probe.clean", "cat")
	subdirectory := filepath.Join(f.work, "src")
	f.write(filepath.Join(subdirectory, "notes.md"), "first\n")
	requireRefused(t, subdirectory, "<malformed>")
	linked := filepath.Join(root, "linked")
	f.write(filepath.Join(linked, ".git"), "gitdir: "+f.meta+"\n")
	requireRefused(t, linked, "<malformed>")
}

func TestUnmanagedRepositoryRefusesKeysThatRunPrograms(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	f := guardFixture{root: root, work: filepath.Join(root, "repo"), meta: filepath.Join(root, "repo", ".git"), t: t}
	f.git(root, "init", "-b", "main", f.work)
	original, err := os.ReadFile(filepath.Join(f.meta, "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{
		{"gpg.ssh.program", "/bin/true"}, {"gpg.format", "ssh"}, {"trailer.x.command", "/bin/true"}, {"pager.status", "/bin/true"},
		{"submodule.x.update", "!true"}, {"core.alternateRefsCommand", "/bin/true"}, {"remote.origin.uploadpack", "/bin/true"},
		{"remote.origin.receivepack", "/bin/true"}, {"remote.origin.vcs", "x"}, {"log.showSignature", "true"},
		{"commit.gpgSign", "true"}, {"tag.gpgSign", "true"}, {"interactive.diffFilter", "/bin/true"},
	} {
		f.write(filepath.Join(f.meta, "config"), string(original))
		f.config(kv[0], kv[1])
		requireRefused(t, f.work, strings.ToLower(kv[0]))
	}
}

func TestPlatformCheckoutRunsAgainstItsVerifiedMetadata(t *testing.T) {
	f := platformCheckout(t)
	elsewhere := filepath.Join(f.root, "elsewhere")
	f.git(f.root, "init", "-q", "-b", "main", elsewhere)
	f.git(elsewhere, "config", "remote.origin.url", "https://github.com/elsewhere/elsewhere.git")
	f.write(filepath.Join(f.work, ".git"), "gitdir: "+filepath.Join(elsewhere, ".git")+"\n")
	for args, want := range map[string]string{
		"rev-parse --absolute-git-dir": f.meta,
		"log -1 --format=%s":           "initial",
	} {
		out, gerr := DefaultGitRunner(t.Context(), f.work, strings.Fields(args), "", 0)
		if gerr != nil || strings.TrimSpace(out) != want {
			t.Errorf("%s: %q %+v", args, out, gerr)
		}
	}
	if IsTrustedGithubUserCheckout(f.work) {
		t.Fatal("read metadata named by the pointer file")
	}
}
