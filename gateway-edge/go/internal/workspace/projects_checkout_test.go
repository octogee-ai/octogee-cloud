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

// A sync can move the private branch on the Git host while this checkout
// holds work that has not been saved yet.
func TestProjectSaveKeepsCommitsThatArrivedOnThePrivateBranch(t *testing.T) {
	const branch = "octogee-" + githubCheckpointFixtureID
	author := CommitAuthor{Name: "a", Email: "a@example.invalid"}
	for _, tc := range []struct{ name, slug, arrived, pushError string }{
		{"different files", "ines", "from-github.md", ""},
		{"same file", "omar", "README.md", checkpointConflictMsg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := pushableCheckout(t, tc.slug)
			remote := filepath.Join(f.root, "store", tc.slug, "github_checkpoint_"+githubCheckpointFixtureID+".git")
			f.git(f.root, "init", "-q", "--bare", "-b", branch, remote)
			f.git(remote, "config", "http.receivepack", "true")
			work := f.projectCheckout(tc.slug, "gh", "github_checkpoint_"+githubCheckpointFixtureID, branch)
			f.git(work, "push", "-q", remote, branch)

			other := filepath.Join(f.root, "sync")
			f.git(f.root, "clone", "-q", remote, other)
			f.write(filepath.Join(other, tc.arrived), "from GitHub\n")
			f.git(other, "add", tc.arrived)
			f.git(other, "-c", "user.name=s", "-c", "user.email=s@example.invalid", "commit", "-qm", "arrived")
			f.git(other, "push", "-q", "origin", branch)
			arrived := f.git(other, "rev-parse", "HEAD")

			res, gerr := CommitAndPushWorkspace(t.Context(), nil, work, CommitAndPushOptions{Author: author, Message: "save", Repository: CheckoutRepository{Kind: "project-checkpoint"}})
			if gerr != nil || !res.Committed || res.PushError != tc.pushError || res.Pushed != (tc.pushError == "") {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			if got := f.git(work, "show", "HEAD:README.md"); got != "gh edited" {
				t.Fatalf("the save lost its own change: %q", got)
			}
			if status := f.git(work, "status", "--porcelain=v1"); status != "" {
				t.Fatalf("checkout left unsettled: %q", status)
			}
			head := f.git(remote, "rev-parse", branch)
			if tc.pushError != "" {
				if head != arrived {
					t.Fatalf("a conflicting save moved the private branch to %s", head)
				}
				return
			}
			if parents := strings.Fields(f.git(remote, "show", "-s", "--format=%P", branch)); len(parents) != 2 || parents[1] != arrived {
				t.Fatalf("the private branch does not join both sides: %v", parents)
			}
			if got := f.git(remote, "show", branch+":from-github.md") + "|" + f.git(remote, "show", branch+":README.md"); got != "from GitHub|gh edited" {
				t.Fatalf("private branch content: %q", got)
			}
		})
	}
}

// The owner can push to a hosted project from their own computer while this
// checkout holds work that has not been saved.
func TestProjectSaveKeepsCommitsTheOwnerPushedFromElsewhere(t *testing.T) {
	author := CommitAuthor{Name: "a", Email: "a@example.invalid"}
	id := int64(71)
	for _, tc := range []struct{ name, slug, pushed, pushError string }{
		{"different files", "lena", "from-laptop.md", ""},
		{"same file", "yuki", "README.md", checkpointConflictMsg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := pushableCheckout(t, tc.slug)
			remote := filepath.Join(f.root, "store", tc.slug, "demo.git")
			f.git(f.root, "init", "-q", "--bare", "-b", "main", remote)
			f.git(remote, "config", "http.receivepack", "true")
			work := f.projectCheckout(tc.slug, "demo", "demo@71", "main")
			f.git(work, "push", "-q", remote, "main")

			laptop := filepath.Join(f.root, "laptop")
			f.git(f.root, "clone", "-q", remote, laptop)
			f.write(filepath.Join(laptop, tc.pushed), "from the owner's computer\n")
			f.git(laptop, "add", tc.pushed)
			f.git(laptop, "-c", "user.name=o", "-c", "user.email=o@example.invalid", "commit", "-qm", "pushed")
			f.git(laptop, "push", "-q", "origin", "main")
			pushed := f.git(laptop, "rev-parse", "HEAD")

			res, gerr := CommitAndPushWorkspace(t.Context(), nil, work, CommitAndPushOptions{Author: author, Message: "save", Repository: CheckoutRepository{Kind: "repository", ID: &id}})
			if gerr != nil || !res.Committed || res.PushError != tc.pushError || res.Pushed != (tc.pushError == "") {
				t.Fatalf("save: %+v %+v", res, gerr)
			}
			if got := f.git(work, "show", "HEAD:README.md"); got != "demo edited" {
				t.Fatalf("the save lost its own change: %q", got)
			}
			if status := f.git(work, "status", "--porcelain=v1"); status != "" {
				t.Fatalf("checkout left unsettled: %q", status)
			}
			head := f.git(remote, "rev-parse", "main")
			if tc.pushError != "" {
				if head != pushed || f.git(remote, "show", "main:README.md") != "from the owner's computer" {
					t.Fatalf("a conflicting save replaced what the owner pushed: %s", head)
				}
				return
			}
			if got := f.git(remote, "show", "main:from-laptop.md") + "|" + f.git(remote, "show", "main:README.md"); got != "from the owner's computer|demo edited" {
				t.Fatalf("the project lost one side: %q", got)
			}
			if f.git(remote, "merge-base", "--is-ancestor", pushed, "main") != "" {
				t.Fatal("the owner's commit is not in the project's history")
			}
		})
	}
}
