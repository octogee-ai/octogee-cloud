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
