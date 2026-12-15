package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIsolatedAutosaveSkipsUntilMountedAndAssigned(t *testing.T) {
	runtime := NewRuntimeTracker()
	var (
		reads    int
		assigned []string
		readErr  error
		attempts []string
		saveErr  error
		messages []string
	)
	read := func(context.Context) ([]string, error) {
		reads++
		return assigned, readErr
	}
	save := func(_ context.Context, slug string) error {
		attempts = append(attempts, slug)
		return saveErr
	}
	logFn := func(msg string) { messages = append(messages, msg) }

	if err := PersistAssignedIsolatedUser(t.Context(), "alice", runtime, read, save, logFn); err != nil {
		t.Fatalf("unexpected error while unmounted: %v", err)
	}
	if reads != 0 || len(attempts) != 0 || len(messages) != 0 {
		t.Fatalf("expected no broker or flush calls while unmounted, got reads=%d attempts=%v messages=%v", reads, attempts, messages)
	}

	runtime.MarkMounted("alice")
	if err := PersistAssignedIsolatedUser(t.Context(), "alice", runtime, read, save, logFn); err != nil {
		t.Fatalf("unexpected error while unassigned: %v", err)
	}
	if reads != 1 || len(attempts) != 0 || len(messages) != 0 {
		t.Fatalf("expected unassigned isolated user to skip flush quietly, got reads=%d attempts=%v messages=%v", reads, attempts, messages)
	}

	readErr = errors.New("broker unavailable")
	if err := PersistAssignedIsolatedUser(t.Context(), "alice", runtime, read, save, logFn); err != nil {
		t.Fatalf("expected broker read failure to log instead of surfacing flush failure, got %v", err)
	}
	if len(attempts) != 0 || len(messages) != 1 || !strings.Contains(messages[0], "assigned user read failed") {
		t.Fatalf("expected single assigned user read failure log, got attempts=%v messages=%v", attempts, messages)
	}

	readErr = nil
	assigned = []string{"alice"}
	if err := PersistAssignedIsolatedUser(t.Context(), "alice", runtime, read, save, logFn); err != nil {
		t.Fatalf("expected assigned mounted user to persist cleanly, got %v", err)
	}
	if !slices.Equal(attempts, []string{"alice"}) {
		t.Fatalf("expected one persist attempt for alice, got %v", attempts)
	}

	saveErr = errors.New("checkpoint failed")
	if err := PersistAssignedIsolatedUser(t.Context(), "alice", runtime, read, save, logFn); !errors.Is(err, saveErr) {
		t.Fatalf("expected real persist error to propagate, got %v", err)
	}
}

func TestAssignedBlobSyncSkipsUnmountedAndUnassignedUsers(t *testing.T) {
	openclawDir := t.TempDir()
	for _, slug := range []string{"alice", "bob"} {
		if err := os.MkdirAll(filepath.Join(openclawDir, "customers", slug), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	runtime := NewRuntimeTracker()
	var (
		reads    int
		assigned []string
		readErr  error
		synced   []string
		failSlug string
		messages []string
	)
	read := func(context.Context) ([]string, error) {
		reads++
		return assigned, readErr
	}
	syncSlug := func(_ context.Context, slug string) error {
		synced = append(synced, slug)
		if slug == failSlug {
			return errors.New("storage failure")
		}
		return nil
	}
	logFn := func(msg string) { messages = append(messages, msg) }

	if err := SyncAssignedUserBlobs(t.Context(), openclawDir, runtime, read, syncSlug, logFn); err != nil {
		t.Fatalf("unexpected error while no users mounted: %v", err)
	}
	if reads != 0 || len(synced) != 0 {
		t.Fatalf("expected zero broker or sync calls while no users mounted, got reads=%d synced=%v", reads, synced)
	}

	runtime.MarkMounted("alice")
	if err := SyncAssignedUserBlobs(t.Context(), openclawDir, runtime, read, syncSlug, logFn); err != nil {
		t.Fatalf("unexpected error while unassigned: %v", err)
	}
	if reads != 1 || len(synced) != 0 {
		t.Fatalf("expected zero blob sync calls for unassigned user, got reads=%d synced=%v", reads, synced)
	}

	runtime.SetMountedUsers([]string{"alice", "bob", "missing"})
	assigned = []string{"alice", "missing"}
	if err := SyncAssignedUserBlobs(t.Context(), openclawDir, runtime, read, syncSlug, logFn); err != nil {
		t.Fatalf("unexpected error syncing assigned mounted users: %v", err)
	}
	if !slices.Equal(synced, []string{"alice"}) {
		t.Fatalf("expected only mounted assigned on-disk user alice to sync, got %v", synced)
	}

	synced = nil
	assigned = []string{"alice", "bob"}
	failSlug = "alice"
	if err := SyncAssignedUserBlobs(t.Context(), openclawDir, runtime, read, syncSlug, logFn); err != nil {
		t.Fatalf("expected per-slug error to log without failing peer sync, got %v", err)
	}
	if !slices.Equal(synced, []string{"alice", "bob"}) || len(messages) != 1 || !strings.Contains(messages[0], "alice: storage failure") {
		t.Fatalf("expected peer bob to continue after alice failure, got synced=%v messages=%v", synced, messages)
	}

	readErr = errors.New("broker unavailable")
	if err := SyncAssignedUserBlobs(t.Context(), openclawDir, runtime, read, syncSlug, logFn); err == nil || !strings.Contains(err.Error(), "assigned user read failed") {
		t.Fatalf("expected broker read failure error, got %v", err)
	}
}
