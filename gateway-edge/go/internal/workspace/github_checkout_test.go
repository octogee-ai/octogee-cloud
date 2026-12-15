package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func githubProjectCheckout(t *testing.T, receipt, origin string) guardFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := guardFixture{root: root, work: filepath.Join(root, "customers", "alice", "projects", "app"), meta: filepath.Join(root, "git-metadata", "alice", "projects", "app.git"), t: t}
	t.Setenv("CUSTOMERS_DIR", filepath.Join(root, "customers"))
	t.Setenv("GITEA_URL", "http://gitea.invalid:3000")
	for _, d := range []string{f.work, filepath.Dir(f.meta)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.work, "init", "-b", "main", "--separate-git-dir="+f.meta)
	f.write(filepath.Join(f.meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[user]\n\temail = alice@example.invalid\n\tname = alice\n[remote \"origin\"]\n\turl = "+origin+"\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n")
	f.write(f.meta+".octogee-trusted-v3", receipt)
	f.write(filepath.Join(f.work, "notes.md"), "first\n")
	return f
}

func TestCanonicalGithubProjectCheckoutRunsGit(t *testing.T) {
	f := githubProjectCheckout(t, "octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://github.com/Octo-Org/app.repo.git")
	if _, gerr := runStatus(t, f.work); gerr != nil {
		t.Fatalf("canonical GitHub checkout refused: %+v", gerr)
	}
}

func TestGithubProjectCheckoutMustMatchItsReceipt(t *testing.T) {
	for name, tc := range map[string][2]string{
		"other repository": {"octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://github.com/Octo-Org/other.git"},
		"other host":       {"octogee-customer-git-v3\ngithub:Octo-Org/app.repo\n", "https://elsewhere.invalid/Octo-Org/app.repo.git"},
		"path in owner":    {"octogee-customer-git-v3\ngithub:Octo-Org/x/app\n", "https://github.com/Octo-Org/x/app.git"},
		"unsafe repo name": {"octogee-customer-git-v3\ngithub:Octo-Org/.app\n", "https://github.com/Octo-Org/.app.git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := githubProjectCheckout(t, tc[0], tc[1])
			if out, gerr := runStatus(t, f.work); gerr == nil {
				t.Fatalf("ran git on a mismatched GitHub checkout: %q", out)
			}
		})
	}
}
