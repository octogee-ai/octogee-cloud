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
	for _, scenario := range []string{"stock", "deleted", "edited", "staged", "staged-deleted", "custom-head", "custom-head-deleted", "symlink", "hardlink", "untracked", "empty"} {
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
			case "deleted":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "empty":
				f.write(path, "")
			case "edited":
				f.write(path, "my changes")
			case "staged", "staged-deleted", "custom-head", "custom-head-deleted":
				f.write(path, "my changes")
				f.git(f.work, "add", bootstrapFile)
				if scenario == "custom-head" || scenario == "custom-head-deleted" {
					f.git(f.work, "commit", "-qm", "custom first run")
				}
				if scenario == "staged-deleted" || scenario == "custom-head-deleted" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					f.write(path, stock)
				}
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
			before, beforeErr := os.Lstat(path)
			if beforeErr != nil && !os.IsNotExist(beforeErr) {
				t.Fatal(beforeErr)
			}
			entry := f.indexEntry(bootstrapFile)
			release, ok := AcquireWorkspaceMutationLease(f.work)
			if !ok {
				t.Fatal("missing workspace lease")
			}
			defer release()
			e := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest)
			after, err := os.Lstat(path)
			if scenario == "stock" || scenario == "deleted" {
				if e != nil || !os.IsNotExist(err) || f.indexEntry(bootstrapFile) != "" {
					t.Fatalf("stock template was not retired: %v %v", e, err)
				}
				if retry := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest); retry != nil {
					t.Fatalf("retry before commit failed: %v", retry)
				}
				if verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, "HEAD") == nil {
					t.Fatal("accepted a commit still containing BOOTSTRAP.md")
				}
				committed, cerr := GitCommit(t.Context(), DefaultGitRunner, f.work, "finish onboarding", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
				if cerr != nil || committed.Empty {
					t.Fatalf("commit after retire failed: %+v %v", committed, cerr)
				}
				if verr := verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, committed.SHA); verr != nil {
					t.Fatalf("verify after commit failed: %v", verr)
				}
				if retry := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest); retry != nil {
					t.Fatalf("retry after commit failed: %v", retry)
				}
				return
			}
			sameDisk := (os.IsNotExist(beforeErr) && os.IsNotExist(err)) || (beforeErr == nil && err == nil && os.SameFile(before, after))
			if e == nil || e.Code != ErrOnboardingConflict || !sameDisk || f.indexEntry(bootstrapFile) != entry {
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
