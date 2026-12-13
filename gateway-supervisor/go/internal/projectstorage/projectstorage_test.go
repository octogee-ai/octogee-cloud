package projectstorage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanUserProjectPlaceholders(t *testing.T) {
	openclawDir := t.TempDir()
	projects := filepath.Join(openclawDir, "customers/alice/projects")
	if err := os.MkdirAll(filepath.Join(projects, "empty1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projects, "emptygit/.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projects, "kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, "kept/file.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projects, ".octogee-state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projects, "stated"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, ".octogee-state/stated.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := CleanUserProjectPlaceholders(openclawDir, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projects, "empty1")); !os.IsNotExist(err) {
		t.Fatal("expected empty1 removed")
	}
	if _, err := os.Stat(filepath.Join(projects, "emptygit")); !os.IsNotExist(err) {
		t.Fatal("expected emptygit removed")
	}
	if _, err := os.Stat(filepath.Join(projects, "kept/file.txt")); err != nil {
		t.Fatal("expected kept preserved")
	}
	if _, err := os.Stat(filepath.Join(projects, "stated")); err != nil {
		t.Fatal("expected stated preserved")
	}

	// Symlink ancestor rejection
	root2 := t.TempDir()
	foreign := filepath.Join(root2, "foreign")
	if err := os.MkdirAll(filepath.Join(foreign, "alice/projects/demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(root2, "customers")); err != nil {
		t.Fatal(err)
	}
	if err := CleanUserProjectPlaceholders(root2, "alice"); err == nil {
		t.Fatal("expected error for symlink ancestor")
	}
}

func TestPrepareUserProjectStorage(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	projects := filepath.Join(root, "projects")
	source := filepath.Join(home, ".openclaw/customers/alice/projects/demo")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projects, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "unsaved.txt"), []byte("dirty"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".openclaw/customers/alice/projects/empty/.git"), 0o755); err != nil {
		t.Fatal(err)
	}

	mounted := func(string, string) error { return nil }
	if err := PrepareUserProjectStorage(home, projects, "alice", mounted); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(projects, "projects/demo/unsaved.txt"))
	if err != nil || string(got) != "dirty" {
		t.Fatalf("unexpected imported file: %q %v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(projects, "projects/empty")); !os.IsNotExist(err) {
		t.Fatal("expected empty placeholder removed from imported projects")
	}
	preserved, err := os.ReadFile(filepath.Join(home, ".openclaw/project-imports/alice/demo/unsaved.txt"))
	if err != nil || string(preserved) != "dirty" {
		t.Fatalf("expected preserved home import, got %q %v", string(preserved), err)
	}

	markerRaw, err := os.ReadFile(filepath.Join(projects, ".octogee-storage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st storageState
	if err := json.Unmarshal(markerRaw, &st); err != nil || st.Status != "ready" || st.Slug != "alice" {
		t.Fatalf("unexpected storage state: %+v %v", st, err)
	}

	// Same-filesystem check fails when checkMount is nil
	if err := PrepareUserProjectStorage(home, projects, "alice", nil); err == nil {
		t.Fatal("expected same-filesystem error")
	}
}
