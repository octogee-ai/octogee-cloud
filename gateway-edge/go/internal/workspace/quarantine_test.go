package workspace

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestQuarantineMovesACheckoutAcrossFilesystems(t *testing.T) {
	source := filepath.Join(t.TempDir(), "site")
	if err := os.MkdirAll(filepath.Join(source, "src", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "src", "main.go"), []byte("package main\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "quarantine", "site-1")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	renameCheckout = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { renameCheckout = os.Rename })

	if err := quarantineCheckout(source, target); err != nil {
		t.Fatalf("cross-filesystem quarantine failed: %v", err)
	}
	if _, err := os.Lstat(source); !os.IsNotExist(err) {
		t.Fatalf("source must be removed after the copy: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(target, "src", "main.go"))
	if err != nil || string(data) != "package main\n" {
		t.Fatalf("file not copied: %q %v", data, err)
	}
	if st, err := os.Lstat(filepath.Join(target, "src", "main.go")); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("file mode not kept: %v %v", st, err)
	}
	if st, err := os.Lstat(filepath.Join(target, "src", "empty")); err != nil || !st.IsDir() {
		t.Fatalf("empty directory not copied: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(target, "link")); err != nil || link != "../outside" {
		t.Fatalf("symlink must be copied verbatim: %q %v", link, err)
	}
}

func TestQuarantineCopyFailureKeepsTheSource(t *testing.T) {
	source := filepath.Join(t.TempDir(), "site")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "keep.txt"), []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "missing-parent", "site-1")
	renameCheckout = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { renameCheckout = os.Rename })

	if err := quarantineCheckout(source, target); err == nil {
		t.Fatal("a failed copy must fail the quarantine")
	}
	if data, err := os.ReadFile(filepath.Join(source, "keep.txt")); err != nil || string(data) != "work" {
		t.Fatalf("source must survive a failed copy: %q %v", data, err)
	}
}

func TestQuarantineDoesNotCopyOnOtherRenameErrors(t *testing.T) {
	source := filepath.Join(t.TempDir(), "site")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "site-1")
	renameCheckout = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EACCES}
	}
	t.Cleanup(func() { renameCheckout = os.Rename })

	if err := quarantineCheckout(source, target); err == nil {
		t.Fatal("a non-cross-device rename error must be returned")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("target must not be created: %v", err)
	}
}
