package workspace

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestOnboardingCompletionPreservesCustomizations(t *testing.T) {
	const stock = "fixture onboarding\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(stock)))
	for _, scenario := range []string{"stock", "edited", "staged", "custom-head", "symlink", "hardlink", "untracked", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			f, _ := pushableCheckout(t, "onboard")
			path := filepath.Join(f.work, bootstrapFile)
			f.write(path, stock)
			f.git(f.work, "add", "notes.md")
			if scenario != "untracked" {
				f.git(f.work, "add", bootstrapFile)
			}
			f.git(f.work, "commit", "-qm", "initial workspace")
			switch scenario {
			case "empty":
				f.write(path, "")
			case "edited":
				f.write(path, "my changes")
			case "staged", "custom-head":
				f.write(path, "my changes")
				f.git(f.work, "add", bootstrapFile)
				if scenario == "custom-head" {
					f.git(f.work, "commit", "-qm", "custom first run")
				}
				f.write(path, stock)
			case "symlink", "hardlink":
				other := filepath.Join(f.work, "personal.md")
				f.write(other, stock)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				link := os.Link
				if scenario == "symlink" {
					link = os.Symlink
				}
				if err := link(other, path); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			entry := f.indexEntry(bootstrapFile)
			release, ok := AcquireWorkspaceMutationLease(f.work)
			if !ok {
				t.Fatal("missing workspace lease")
			}
			defer release()
			e := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest)
			after, err := os.Lstat(path)
			if scenario == "stock" {
				if e != nil || !os.IsNotExist(err) || f.indexEntry(bootstrapFile) != "" {
					t.Fatalf("stock template was not retired: %v %v", e, err)
				}
				if retry := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest); retry != nil {
					t.Fatalf("retry before commit failed: %v", retry)
				}
				if verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, "HEAD") == nil {
					t.Fatal("accepted a commit still containing BOOTSTRAP.md")
				}
				return
			}
			if e == nil || e.Code != ErrOnboardingConflict || err != nil || !os.SameFile(before, after) || f.indexEntry(bootstrapFile) != entry {
				t.Fatalf("modified or accepted non-stock file: %v %v", e, err)
			}
		})
	}
}

func TestOnboardingCommitRequiresExplicitIntentAndStockTemplate(t *testing.T) {
	f, remote := pushableCheckout(t, "onboard")
	file := filepath.Join(f.work, bootstrapFile)
	f.write(file, "custom instructions\n")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "finish onboarding", Repository: CheckoutRepository{Kind: "workspace"}}
	saved, e := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if e != nil || !saved.Pushed || f.git(remote, "show", "main:"+bootstrapFile) != "custom instructions" {
		t.Fatalf("ordinary commit: %+v %+v", saved, e)
	}
	opts.CompleteOnboarding = true
	release, ok := AcquireWorkspaceMutationLease(f.work)
	if !ok {
		t.Fatal("missing workspace lease")
	}
	_, busy := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	release()
	if busy == nil || busy.Code != ErrWorkspaceBusy {
		t.Fatal("completion bypassed mutation lease")
	}
	if _, e := CommitAndPushWorkspace(t.Context(), nil, f.work, opts); e == nil || e.Code != ErrOnboardingConflict {
		t.Fatalf("accepted customized template: %+v", e)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "custom instructions\n" || f.git(remote, "rev-parse", "main") != saved.Commit {
		t.Fatal("customized instructions changed")
	}
}
