package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceSaveLeavesProjectCoachWorkspacesOut(t *testing.T) {
	f := platformCheckout(t)
	f.write(filepath.Join(f.work, ".system", "project-coaches", "site", "IDENTITY.md"), "coach\n")
	entries, gerr := GitStatus(t.Context(), nil, f.work, true)
	if gerr != nil {
		t.Fatal(gerr)
	}
	for _, e := range entries {
		if e.Path != "notes.md" {
			t.Errorf("status lists %s", e.Path)
		}
	}
	res, gerr := GitCommit(t.Context(), nil, f.work, "save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
	if gerr != nil || res.SHA == "" {
		t.Fatalf("commit %+v %+v", res, gerr)
	}
	if tree := f.git(f.work, "ls-tree", "-r", "--name-only", "HEAD"); tree != "notes.md" {
		t.Fatalf("saved %q", tree)
	}
}

func TestWorkspaceSaveUntracksProjectCoachFilesAnEarlierSaveRecorded(t *testing.T) {
	f := platformCheckout(t)
	coach := filepath.Join(f.work, ".system", "project-coaches", "site", "IDENTITY.md")
	f.write(coach, "coach\n")
	f.git(f.work, "add", "--", coach)
	f.git(f.work, "commit", "-q", "-m", "recorded coach")
	f.write(coach, "coach, later\n")
	res, gerr := GitCommit(t.Context(), nil, f.work, "save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
	if gerr != nil || res.SHA == "" {
		t.Fatalf("commit %+v %+v", res, gerr)
	}
	if tree := f.git(f.work, "ls-tree", "-r", "--name-only", "HEAD"); tree != "notes.md" {
		t.Fatalf("saved %q", tree)
	}
	if raw, err := os.ReadFile(coach); err != nil || string(raw) != "coach, later\n" {
		t.Fatalf("coach file on disk %q %v", raw, err)
	}
}

func TestWorkspaceSaveDoesNotPublishRuntimeMarkers(t *testing.T) {
	f := platformCheckout(t)
	mounted := filepath.Join(f.work, ".system", ".mounted")
	pin := filepath.Join(f.work, ".system", ".migrating-in")
	f.write(mounted, "")
	f.write(pin, "")
	f.git(f.work, "add", "--", mounted, pin)
	f.git(f.work, "commit", "-m", "legacy runtime markers")
	f.git(f.work, "update-index", "--skip-worktree", "--", mounted, pin)
	if err := os.Remove(mounted); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		entries, gerr := GitStatus(t.Context(), nil, f.work, true)
		if gerr != nil || len(entries) != 1 || entries[0].Path != "notes.md" {
			t.Fatalf("unexpected status: %+v %v", entries, gerr)
		}
		res, gerr := GitCommit(t.Context(), nil, f.work, "save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
		if gerr != nil || res.SHA == "" {
			t.Fatalf("commit %+v %+v", res, gerr)
		}
		if tree := f.git(f.work, "ls-tree", "-r", "--name-only", "HEAD"); tree != "notes.md" {
			t.Fatalf("saved %q", tree)
		}
		if _, err := os.Stat(pin); err != nil {
			t.Fatal("lost migration pin")
		}
		f.write(mounted, "")
		f.write(filepath.Join(f.work, "notes.md"), "new notes")
	}
}

func TestWorkspaceSaveRefusesRemoteMountMarker(t *testing.T) {
	f, remote := pushableCheckout(t, "alice")
	f.git(f.work, "add", "notes.md")
	f.git(f.work, "commit", "-qm", "baseline")
	f.git(f.work, "push", "-q", remote, "main")

	other := filepath.Join(f.root, "old-edge")
	f.git(f.root, "clone", "-q", remote, other)
	f.write(filepath.Join(other, ".system", ".mounted"), "")
	f.git(other, "add", ".system/.mounted")
	f.git(other, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "old save")
	f.git(other, "push", "-q", remote, "main")

	f.write(filepath.Join(f.work, "notes.md"), "new notes")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}}
	res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if gerr != nil || !res.Committed || res.Pushed || res.PushError == "" {
		t.Fatalf("expected local save with rejected push, got %+v %v", res, gerr)
	}
	if _, err := os.Lstat(filepath.Join(f.work, ".system", ".mounted")); !os.IsNotExist(err) {
		t.Fatalf("unexpected mount marker after remote sync: %v", err)
	}
	if f.git(f.work, "show", "HEAD:notes.md") != "new notes" {
		t.Fatal("lost local edits")
	}
}

func TestWorkspaceCleanSaveRetiresTrackedMarkers(t *testing.T) {
	f, remote := pushableCheckout(t, "nora")
	pin := filepath.Join(f.work, ".system", ".migrating-in")
	f.write(pin, "")
	f.git(f.work, "add", "notes.md", pin)
	f.git(f.work, "commit", "-qm", "legacy")
	f.git(f.work, "push", "-q", remote, "main")
	f.git(f.work, "fetch", "-q", "--no-recurse-submodules", remote, "+refs/heads/main:refs/remotes/origin/main")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}, SkipRemoteSyncWhenClean: true}
	for i := range 2 {
		res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
		if gerr != nil || !res.Pushed || res.Committed != (i == 0) {
			t.Fatalf("clean save #%d: %+v %v", i, res, gerr)
		}
		if tree := f.git(remote, "ls-tree", "-r", "--name-only", "main"); tree != "notes.md" {
			t.Fatalf("saved %q", tree)
		}
		if _, err := os.Stat(pin); err != nil {
			t.Fatal("lost migration pin")
		}
	}
}
