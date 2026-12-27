package workspace

import (
	"net/http"
	"net/http/httptest"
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

func TestWorkspaceCleanSaveRetiresTrackedMarkersAndPreservesGitlink(t *testing.T) {
	f, remote := pushableCheckout(t, "nora")
	pin := filepath.Join(f.work, ".system", ".migrating-in")
	f.write(pin, "")
	const oid = "1234567890123456789012345678901234567890"
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("workspace save contacted the submodule remote")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer child.Close()
	f.git(f.work, "config", "-f", ".gitmodules", "submodule.child.path", "vendor/child")
	f.git(f.work, "config", "-f", ".gitmodules", "submodule.child.url", child.URL+"/child.git")
	f.git(f.work, "add", "notes.md", pin, ".gitmodules")
	f.git(f.work, "update-index", "--add", "--cacheinfo", "160000,"+oid+",vendor/child", "--cacheinfo", "160000,"+oid+",undeclared")
	f.git(f.work, "commit", "-qm", "legacy")
	// Match the supervisor's nonrecursive checkout and live pin handling.
	f.git(f.work, "update-index", "--skip-worktree", "--", pin)
	f.git(f.work, "checkout-index", "--all")
	f.git(f.work, "push", "-q", remote, "main")
	f.git(f.work, "fetch", "-q", "--no-recurse-submodules", remote, "+refs/heads/main:refs/remotes/origin/main")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}, SkipRemoteSyncWhenClean: true}
	for i := range 3 {
		if i == 2 {
			f.write(filepath.Join(f.work, "notes.md"), "ordinary edit\n")
		}
		res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
		if gerr != nil || !res.Pushed || res.Committed != (i != 1) {
			t.Fatalf("clean save #%d: %+v %v", i, res, gerr)
		}
		if tree := f.git(remote, "ls-tree", "-r", "--name-only", "main"); tree != ".gitmodules\nnotes.md\nundeclared\nvendor/child" {
			t.Fatalf("saved %q", tree)
		}
		for _, path := range []string{"vendor/child", "undeclared"} {
			if link := f.git(remote, "ls-tree", "main", "--", path); link != "160000 commit "+oid+"\t"+path {
				t.Fatalf("published gitlink %q", link)
			}
			if entries, err := os.ReadDir(filepath.Join(f.work, path)); err != nil || len(entries) != 0 {
				t.Fatalf("expected empty %s, got %d entries, %v", path, len(entries), err)
			}
		}
		if _, err := os.Lstat(filepath.Join(f.meta, "modules")); !os.IsNotExist(err) {
			t.Fatalf("unexpected submodule metadata: %v", err)
		}
		if _, err := os.Stat(pin); err != nil {
			t.Fatal("lost migration pin")
		}
	}
}

func TestWorkspaceMarkerRetirementMergesUnrelatedRemoteEdit(t *testing.T) {
	f, remote := pushableCheckout(t, "dana")
	pin := filepath.Join(f.work, workspaceMigratingIn)
	f.write(pin, "")
	f.git(f.work, "add", "notes.md", pin)
	f.git(f.work, "commit", "-qm", "legacy")
	f.git(f.work, "push", "-q", remote, "main")
	f.git(f.work, "update-index", "--skip-worktree", "--", pin)
	before, err := os.Stat(pin)
	if err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(f.root, "other")
	f.git(f.root, "clone", "-q", remote, other)
	f.write(filepath.Join(other, "remote.md"), "other edit")
	f.git(other, "add", "remote.md")
	f.git(other, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "unrelated remote edit")
	f.git(other, "push", "-q", remote, "main")

	f.write(filepath.Join(f.work, "notes.md"), "local edit")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "save", Repository: CheckoutRepository{Kind: "workspace"}}
	res, gerr := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if gerr != nil || !res.Pushed || !res.Committed {
		t.Fatalf("workspace save: %+v %v", res, gerr)
	}
	if f.git(remote, "show", "main:notes.md") != "local edit" || f.git(remote, "show", "main:remote.md") != "other edit" || f.git(remote, "ls-tree", "main", "--", workspaceMigratingIn) != "" {
		t.Fatal("remote must contain both edits and no migration pin")
	}
	after, err := os.Stat(pin)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("live migration pin replaced")
	}
}

func TestWorkspaceSaveRejectsUnexpectedTrackedMarkers(t *testing.T) {
	for _, kind := range []string{"nonempty", "overwritten", "directory", "staged", "staged-empty", "staged-deletion", "locally-modified"} {
		t.Run(kind, func(t *testing.T) {
			f := platformCheckout(t)
			marker := filepath.Join(f.work, workspaceMounted)
			switch kind {
			case "directory":
				f.write(filepath.Join(marker, "data"), "unexpected")
			case "staged", "locally-modified":
				f.write(marker, "")
			default:
				f.write(marker, "unexpected")
			}
			f.git(f.work, "add", ".system")
			f.git(f.work, "commit", "-qm", "existing checkout")
			switch kind {
			case "overwritten", "staged-empty":
				f.write(marker, "")
				if kind == "staged-empty" {
					f.git(f.work, "add", ".system")
				}
			case "staged-deletion":
				f.git(f.work, "rm", "--cached", marker)
			case "staged", "locally-modified":
				f.write(marker, "unexpected")
				if kind == "staged" {
					f.git(f.work, "add", ".system")
				}
			}
			index := f.git(f.work, "ls-files", "--stage")
			head := f.git(f.work, "rev-parse", "HEAD")
			_, gerr := GitCommit(t.Context(), nil, f.work, "save", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
			if gerr == nil || f.git(f.work, "rev-parse", "HEAD") != head || f.git(f.work, "ls-files", "--stage") != index {
				t.Fatal("unrecognized marker was silently removed or modified the index")
			}
		})
	}
}
