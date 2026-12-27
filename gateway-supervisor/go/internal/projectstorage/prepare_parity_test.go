package projectstorage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func mountedAnywhere(string, string) error { return nil }

func newStorageLayout(t *testing.T) (home, projects string) {
	t.Helper()
	root := t.TempDir()
	home = filepath.Join(root, "home")
	projects = filepath.Join(root, "projects")
	for _, dir := range []string{filepath.Join(home, ".openclaw/customers/alice/projects"), projects} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home, projects
}

func writeHomeGeneration(t *testing.T, home, raw string) {
	t.Helper()
	marker := filepath.Join(home, ".openclaw/project-storage/alice.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareUserProjectStorageFailsOnACorruptHomeGeneration(t *testing.T) {
	home, projects := newStorageLayout(t)
	writeHomeGeneration(t, home, "{not json")

	if err := PrepareUserProjectStorage(home, projects, "alice", mountedAnywhere); err == nil {
		t.Fatal("a corrupt home generation marker must stop project storage preparation")
	}
	if _, err := os.Stat(filepath.Join(projects, ".octogee-storage.json")); !os.IsNotExist(err) {
		t.Fatal("no storage marker may be written after a corrupt home generation")
	}
}

func TestPrepareUserProjectStorageRetainsMetadataForANonStringHomeGeneration(t *testing.T) {
	home, projects := newStorageLayout(t)
	writeHomeGeneration(t, home, "42")
	metadata := filepath.Join(home, ".openclaw/git-metadata/alice/projects")
	if err := os.MkdirAll(metadata, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := PrepareUserProjectStorage(home, projects, "alice", mountedAnywhere); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(metadata); !os.IsNotExist(err) {
		t.Fatal("an existing home generation must move the project Git metadata into history")
	}
}

func TestPrepareUserProjectStorageReportsAFingerprintWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory")
	}
	home, projects := newStorageLayout(t)
	openclaw := filepath.Join(home, ".openclaw")
	if err := os.WriteFile(filepath.Join(openclaw, "applied-fingerprints.json"), []byte(`{"alice":"fp","bob":"fp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(openclaw, "project-storage"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareUserProjectStorage(home, projects, "alice", mountedAnywhere); err != nil {
		t.Fatalf("the layout must prepare while its fingerprint file is writable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(openclaw, "applied-fingerprints.json"), []byte(`{"alice":"fp","bob":"fp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openclaw, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(openclaw, 0o755) })

	if err := PrepareUserProjectStorage(home, projects, "alice", mountedAnywhere); err == nil {
		t.Fatal("a fingerprint file that cannot be rewritten must fail project storage preparation")
	}
}

func TestPrepareUserProjectStorageSkipsNonRegularFilesWhenImporting(t *testing.T) {
	home, projects := newStorageLayout(t)
	demo := filepath.Join(home, ".openclaw/customers/alice/projects/demo")
	if err := os.MkdirAll(demo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(demo, "notes.txt"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(demo, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- PrepareUserProjectStorage(home, projects, "alice", mountedAnywhere) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("importing a project with a FIFO did not finish")
	}
	if got, err := os.ReadFile(filepath.Join(projects, "projects/demo/notes.txt")); err != nil || string(got) != "kept" {
		t.Fatalf("regular file not imported: %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(projects, "projects/demo/pipe")); !os.IsNotExist(err) {
		t.Fatal("a FIFO must not be imported")
	}
}
