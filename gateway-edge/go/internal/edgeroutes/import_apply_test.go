package edgeroutes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

// Only exercise synthetic file remotes. The production runner binds origin
// to the delegated workspace repository and disallows the file protocol.
func localImportRemote(ctx context.Context, dir string, args []string, stdin string, timeout time.Duration) (string, *workspace.GitError) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pins := append(workspace.WorkspaceGitHardeningPins(), "-c", "protocol.file.allow=always")
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(pins, args...)...)
	cmd.Dir = dir
	cmd.Env = workspace.WorkspaceGitEnv(map[string]string{"GIT_ALLOW_PROTOCOL": "file", "HOME": os.TempDir()}, dir)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		return "", &workspace.GitError{Code: workspace.ErrGitFailed}
	}
	return string(out), nil
}

func TestImportPublicationAndRollback(t *testing.T) {
	ctx := t.Context()
	source, head := importTestRepo(t, map[string]string{"notes": "imported", "pic.bin": "\x00image", "AGENTS.md": "source", ".gitignore": "source-only\nshared\n", "projects/wrong": "source"})
	target, original := importTestRepo(t, map[string]string{"notes": "before", "AGENTS.md": "target", ".gitignore": "target-only\nshared\n", "projects/kept": "keep", ".files/manifest.json": `{"notes":{"type":"blob"},"retained":{"type":"blob","mimeType":"image/png","size":1,"uploadedAt":"2026-01-01T00:00:00Z","gcsPath":"customers/alice/retained"}}`})
	bare := t.TempDir()
	gitForImportTest(t, bare, "init", "--quiet", "--bare", "--initial-branch", "main")
	gitForImportTest(t, target, "remote", "add", "origin", bare)
	if _, err := localImportRemote(ctx, target, []string{"push", "origin", "main"}, "", time.Minute); err != nil {
		t.Fatal(err)
	}
	cleaned, uploaded := 0, 0
	opts := importRepositoryOptions{SourceDir: source, SourceHead: head, TargetDir: target, DestinationHead: original, ImportID: "transfer1", Slug: "alice",
		WorkspacePolicy: map[string]any{"preserveConvergedContextFiles": true},
		StoreBlob: func(_ context.Context, name string, body []byte, mime string) (map[string]any, error) {
			if name != "pic.bin" || string(body) != "\x00image" || mime == "" {
				t.Fatal("unexpected upload")
			}
			uploaded++
			return testImportBlob(body, mime), nil
		},
		CleanupBlobs: func(context.Context) error { cleaned++; return nil },
	}
	refused := &workspace.GitError{Code: workspace.ErrGitFailed}
	opts.Remote = func(ctx context.Context, dir string, args []string, in string, timeout time.Duration) (string, *workspace.GitError) {
		if args[0] == "push" {
			return "", refused
		}
		return localImportRemote(ctx, dir, args, in, timeout)
	}
	_, _, err := applyImportRepository(ctx, opts)
	wantImportError(t, err, "git_command_failed")
	if got := gitForImportTest(t, target, "rev-parse", "HEAD"); got != original || cleaned != 1 {
		t.Fatalf("restore failed, head=%s cleanup=%d", got, cleaned)
	}
	if applied, err := importRepositoryApplied(ctx, target, opts.ImportID); err != nil || applied {
		t.Fatalf("unpublished receipt: %v", err)
	}
	opts.Remote = func(context.Context, string, []string, string, time.Duration) (string, *workspace.GitError) {
		return "", refused
	}
	_, _, err = applyImportRepository(ctx, opts)
	wantImportError(t, err, "push_outcome_unknown")
	if cleaned != 1 {
		t.Fatal("deleted blobs with uncertain publication")
	}
	opts.Remote = localImportRemote
	commit, sourceRef, err := applyImportRepository(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != 2 || gitForImportTest(t, bare, "rev-parse", sourceRef) != head || gitForImportTest(t, bare, "rev-parse", "HEAD") != commit {
		t.Fatal("resume republished blobs or lost refs")
	}
	if got := gitForImportTest(t, target, "show", "-s", "--format=%P", commit); got != original+" "+head {
		t.Fatal("wrong ancestry")
	}
	for path, want := range map[string]string{"notes": "imported", "AGENTS.md": "target", "projects/kept": "keep", ".gitignore": "source-only\nshared\ntarget-only"} {
		if got := gitForImportTest(t, bare, "show", commit+":"+path); got != want {
			t.Fatalf("content mismatch %s", path)
		}
	}
	if got := gitForImportTest(t, bare, "show", commit+":.files/manifest.json"); strings.Contains(got, "notes") || !strings.Contains(got, "pic.bin") || !strings.Contains(got, "retained") {
		t.Fatal("incorrect blob merge")
	}
	for _, name := range []string{"projects/wrong", "pic.bin"} {
		if _, err := os.Stat(filepath.Join(target, name)); !os.IsNotExist(err) {
			t.Fatal(name)
		}
	}
	opts.ImportCommit = commit
	// Simulate loss of the acknowledgement after successful publication.
	opts.Remote = func(ctx context.Context, dir string, args []string, in string, timeout time.Duration) (string, *workspace.GitError) {
		out, err := localImportRemote(ctx, dir, args, in, timeout)
		if args[0] == "push" {
			return "", refused
		}
		return out, err
	}
	rolled, err := rollbackImportRepository(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	again, err := rollbackImportRepository(ctx, opts)
	if err != nil || again != rolled {
		t.Fatalf("rollback replay: %v", err)
	}
	if gitForImportTest(t, bare, "rev-parse", "HEAD^{tree}") != gitForImportTest(t, target, "rev-parse", original+"^{tree}") {
		t.Fatal("did not restore original tree")
	}
	importTestCommit(t, target, map[string]string{"later": "keep"})
	_, err = rollbackImportRepository(ctx, opts)
	wantImportError(t, err, "rollback_window_closed")
}

func TestImportRechecksUnderMutationLease(t *testing.T) {
	source, head := importTestRepo(t, map[string]string{"notes": "new"})
	target, destination := importTestRepo(t, map[string]string{"notes": "original"})
	opts := importRepositoryOptions{SourceDir: source, SourceHead: head, TargetDir: target, DestinationHead: destination, ImportID: "race", NoPush: true,
		AcquireMutationLease: func(context.Context) (func(), error) {
			importTestCommit(t, target, map[string]string{"notes": "concurrent"})
			return func() {}, nil
		}}
	_, _, err := applyImportRepository(t.Context(), opts)
	wantImportError(t, err, "destination_changed")
	if got := gitForImportTest(t, target, "show", "HEAD:notes"); got != "concurrent" {
		t.Fatal("overwrote concurrent writer")
	}
}
