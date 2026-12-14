package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const githubCheckpointFixtureID = "0123456789abcdef0123456789abcdef"

func (f guardFixture) projectCheckout(slug, name, repo, branch string) string {
	f.t.Helper()
	work := filepath.Join(f.work, "projects", name)
	meta := filepath.Join(f.root, "git-metadata", slug, "projects", name+".git")
	if err := os.MkdirAll(filepath.Dir(meta), 0700); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.root, "init", "-q", "-b", branch, "--separate-git-dir="+meta, work)
	remoteName, _, _ := strings.Cut(repo, "@")
	f.write(filepath.Join(meta, "config"), "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tlogallrefupdates = true\n\tsymlinks = false\n[remote \"origin\"]\n\turl = "+os.Getenv("GITEA_URL")+"/"+slug+"/"+remoteName+".git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \""+branch+"\"]\n\tremote = origin\n\tmerge = refs/heads/"+branch+"\n")
	f.write(meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:"+repo+"\n")
	f.write(filepath.Join(work, "README.md"), name+"\n")
	f.git(work, "add", "README.md")
	f.git(work, "-c", "user.name=p", "-c", "user.email=p@example.invalid", "commit", "-qm", "project")
	f.write(filepath.Join(work, "README.md"), name+" edited\n")
	return work
}

func TestWorkspaceCheckpointLeavesProjectCheckoutsToTheirOwnRepositories(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "recorded as gitlinks"}[recorded], func(t *testing.T) {
			f, remote := pushableCheckout(t, "nora")
			demo := f.projectCheckout("nora", "demo", "demo@71", "main")
			github := f.projectCheckout("nora", "gh", "github_checkpoint_"+githubCheckpointFixtureID, "octogee-"+githubCheckpointFixtureID)
			if recorded {
				f.git(f.work, "add", "notes.md")
				f.stageGitlink("projects/demo")
				f.stageGitlink("projects/gh")
				f.git(f.work, "commit", "-qm", "projects recorded")
				f.git(f.work, "push", "-q", remote, "main")
				f.git(f.work, "fetch", "-q", "--no-recurse-submodules", remote, "+refs/heads/main:refs/remotes/origin/main")
				f.write(filepath.Join(f.work, "notes.md"), "edited\n")
			}
			log := captureRepairLog(t)
			res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, CommitAndPushOptions{
				Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"},
			})
			if gerr != nil || !res.Committed || !res.Pushed {
				t.Fatalf("checkpoint: %+v %+v", res, gerr)
			}
			if tree := f.git(remote, "ls-tree", "-r", "main"); strings.Contains(tree, "projects") || !strings.Contains(tree, "notes.md") {
				t.Fatalf("workspace remote: %s", tree)
			}
			if got := strings.Count(log.String(), "removed a nested repository from the index"); recorded != (got == 2) || !recorded && got != 0 {
				t.Fatalf("repair log %q", log.String())
			}
			entries, gerr := GitStatus(t.Context(), nil, f.work, true)
			if gerr != nil || len(entries) != 0 {
				t.Fatalf("workspace status %+v %+v", entries, gerr)
			}
			clean, _, gerr := CheckCleanAndSyncedWithOrigin(t.Context(), nil, f.work, CheckoutRepository{Kind: "workspace"})
			if gerr != nil || !clean {
				t.Fatalf("workspace not clean and synced: %+v", gerr)
			}
			id := int64(71)
			for dir, repo := range map[string]CheckoutRepository{demo: {Kind: "repository", ID: &id}, github: {Kind: "project-checkpoint"}} {
				c, gerr := GitCommit(t.Context(), nil, dir, "project save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, repo)
				if gerr != nil || c.Empty || f.git(dir, "ls-files", "-s", "--stage") == "" {
					t.Fatalf("project commit in %s: %+v %+v", dir, c, gerr)
				}
				if got := f.git(dir, "show", "HEAD:README.md"); !strings.HasSuffix(got, "edited") {
					t.Fatalf("project %s saved %q", dir, got)
				}
			}
		})
	}
}
