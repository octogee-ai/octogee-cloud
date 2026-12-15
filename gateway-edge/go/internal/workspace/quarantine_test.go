package workspace

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type quarantineFixture struct {
	parent, dest, staging, quarantine string
}

func newQuarantineFixture(t *testing.T, files map[string]string) quarantineFixture {
	t.Helper()
	parent := t.TempDir()
	f := quarantineFixture{
		parent:     parent,
		dest:       filepath.Join(parent, "site"),
		staging:    filepath.Join(parent, ".site-staging"),
		quarantine: filepath.Join(t.TempDir(), "site-1"),
	}
	files[filepath.Join(".site-staging", "fresh.txt")] = "fresh"
	for rel, body := range files {
		path := filepath.Join(parent, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func crossDeviceInto(t *testing.T, quarantine string) {
	t.Helper()
	renameCheckout = func(oldpath, newpath string) error {
		if newpath == quarantine {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() { renameCheckout = os.Rename; copyCheckoutFile = copyRegularCheckoutFile })
}

func retiredSiblings(t *testing.T, parent string) []string {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	var retired []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".site-retired-") {
			retired = append(retired, filepath.Join(parent, entry.Name()))
		}
	}
	return retired
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Fatalf("%s = %q %v, want %q", path, data, err, want)
	}
}

func TestQuarantineMovesACheckoutAcrossFilesystems(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "src", "main.go"): "package main\n"})
	if err := os.MkdirAll(filepath.Join(f.dest, "src", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(f.dest, "link")); err != nil {
		t.Fatal(err)
	}
	crossDeviceInto(t, f.quarantine)

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("cross-filesystem quarantine failed: %v", err)
	}
	assertFile(t, filepath.Join(f.dest, "fresh.txt"), "fresh")
	assertFile(t, filepath.Join(f.quarantine, "src", "main.go"), "package main\n")
	if st, err := os.Lstat(filepath.Join(f.quarantine, "src", "main.go")); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("file mode not kept: %v %v", st, err)
	}
	if st, err := os.Lstat(filepath.Join(f.quarantine, "src", "empty")); err != nil || !st.IsDir() {
		t.Fatalf("empty directory not copied: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(f.quarantine, "link")); err != nil || link != "../outside" {
		t.Fatalf("symlink must be copied verbatim: %q %v", link, err)
	}
	if retired := retiredSiblings(t, f.parent); len(retired) != 0 {
		t.Fatalf("the retired checkout must be removed after the copy: %v", retired)
	}
}

func TestQuarantineKeepsAFileWrittenDuringTheCopy(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "a", "old.txt"): "old"})
	crossDeviceInto(t, f.quarantine)
	wrote := false
	copyCheckoutFile = func(ctx context.Context, source, target string, info fs.FileInfo) error {
		if !wrote {
			wrote = true
			if err := os.WriteFile(filepath.Join(filepath.Dir(source), "late.txt"), []byte("late"), 0o600); err != nil {
				return err
			}
		}
		return copyRegularCheckoutFile(ctx, source, target, info)
	}

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	assertFile(t, filepath.Join(f.quarantine, "a", "late.txt"), "late")
	assertFile(t, filepath.Join(f.quarantine, "a", "old.txt"), "old")
	assertFile(t, filepath.Join(f.dest, "fresh.txt"), "fresh")
	if retired := retiredSiblings(t, f.parent); len(retired) != 0 {
		t.Fatalf("the retired checkout must be removed after the copy: %v", retired)
	}
}

func TestQuarantineFollowsTypeChangesAndDeletionsDuringTheCopy(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{
		filepath.Join("site", "a", "old.txt"): "old",
		filepath.Join("site", "b.txt"):        "file",
		filepath.Join("site", "d.txt"):        "deleted",
		filepath.Join("site", "z.txt"):        "last",
	})
	crossDeviceInto(t, f.quarantine)
	changed := false
	copyCheckoutFile = func(ctx context.Context, source, target string, info fs.FileInfo) error {
		if !changed && filepath.Base(source) == "z.txt" {
			changed = true
			retired := filepath.Dir(source)
			for _, step := range []error{
				os.RemoveAll(filepath.Join(retired, "a")),
				os.WriteFile(filepath.Join(retired, "a"), []byte("now a file"), 0o600),
				os.Remove(filepath.Join(retired, "b.txt")),
				os.MkdirAll(filepath.Join(retired, "b.txt"), 0o700),
				os.WriteFile(filepath.Join(retired, "b.txt", "inner.txt"), []byte("inner"), 0o600),
				os.Remove(filepath.Join(retired, "d.txt")),
			} {
				if step != nil {
					return step
				}
			}
		}
		return copyRegularCheckoutFile(ctx, source, target, info)
	}

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	assertFile(t, filepath.Join(f.quarantine, "a"), "now a file")
	assertFile(t, filepath.Join(f.quarantine, "b.txt", "inner.txt"), "inner")
	assertFile(t, filepath.Join(f.quarantine, "z.txt"), "last")
	if _, err := os.Lstat(filepath.Join(f.quarantine, "d.txt")); !os.IsNotExist(err) {
		t.Fatalf("a file deleted during the copy must not stay in quarantine: %v", err)
	}
	if retired := retiredSiblings(t, f.parent); len(retired) != 0 {
		t.Fatalf("the previous checkout must be removed after the copy: %v", retired)
	}
}

func TestACopyFailureAfterTheSwapSucceedsAndKeepsThePreviousCheckout(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "keep.txt"): "work"})
	crossDeviceInto(t, f.quarantine)
	copyCheckoutFile = func(context.Context, string, string, fs.FileInfo) error {
		return errors.New("copy failed")
	}

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("once the new checkout is in place the replacement must succeed: %v", err)
	}
	assertFile(t, filepath.Join(f.dest, "fresh.txt"), "fresh")
	if _, err := os.Lstat(f.quarantine); !os.IsNotExist(err) {
		t.Fatalf("a partial quarantine must be removed: %v", err)
	}
	retired := retiredSiblings(t, f.parent)
	if len(retired) != 1 {
		t.Fatalf("the previous checkout must survive a failed copy: %v", retired)
	}
	assertFile(t, filepath.Join(retired[0], "keep.txt"), "work")
}

func TestACancelledCopyAfterTheSwapSucceedsAndKeepsThePreviousCheckout(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "keep.txt"): "work"})
	crossDeviceInto(t, f.quarantine)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := replaceQuarantinedCheckout(ctx, nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("once the new checkout is in place the replacement must succeed: %v", err)
	}
	if _, err := os.Lstat(f.quarantine); !os.IsNotExist(err) {
		t.Fatalf("a partial quarantine must be removed: %v", err)
	}
	retired := retiredSiblings(t, f.parent)
	if len(retired) != 1 {
		t.Fatalf("the previous checkout must survive a cancelled copy: %v", retired)
	}
	assertFile(t, filepath.Join(retired[0], "keep.txt"), "work")
}

func TestQuarantineSkipsSocketsAndPipes(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "keep.txt"): "work"})
	if err := syscall.Mkfifo(filepath.Join(f.dest, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("", "q")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	listener, err := net.Listen("unix", filepath.Join(socketDir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := os.Rename(filepath.Join(socketDir, "s"), filepath.Join(f.dest, "socket")); err != nil {
		t.Fatal(err)
	}
	crossDeviceInto(t, f.quarantine)

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	assertFile(t, filepath.Join(f.quarantine, "keep.txt"), "work")
	for _, name := range []string{"pipe", "socket"} {
		if _, err := os.Lstat(filepath.Join(f.quarantine, name)); !os.IsNotExist(err) {
			t.Fatalf("%s must be skipped: %v", name, err)
		}
	}
	if retired := retiredSiblings(t, f.parent); len(retired) != 0 {
		t.Fatalf("the previous checkout must be removed after the copy: %v", retired)
	}
}

func TestAFailedSwapAndRestoreNamesThePreviousCheckout(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "keep.txt"): "work"})
	renameCheckout = func(oldpath, newpath string) error {
		if newpath == f.quarantine || newpath == f.dest {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() { renameCheckout = os.Rename })

	err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine)
	retired := retiredSiblings(t, f.parent)
	if err == nil || len(retired) != 1 || !strings.Contains(err.Error(), retired[0]) {
		t.Fatalf("the error must name the previous checkout %v: %v", retired, err)
	}
	assertFile(t, filepath.Join(retired[0], "keep.txt"), "work")
}

func TestALeftoverPreviousCheckoutIsQuarantinedOnTheNextAttempt(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{
		filepath.Join("site", "keep.txt"):                          "new",
		filepath.Join(".site-retired-0123456789abcdef", "old.txt"): "old",
	})
	quarantineDir := t.TempDir()
	earlier := filepath.Join(quarantineDir, "site-0123456789abcdef")
	for name, body := range map[string]string{"old.txt": "old", "removed-later.txt": "only copy"} {
		if err := os.MkdirAll(earlier, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(earlier, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	settleRetiredCheckouts(context.Background(), nil, f.dest, quarantineDir)
	if retired := retiredSiblings(t, f.parent); len(retired) != 0 {
		t.Fatalf("the leftover previous checkout must be removed: %v", retired)
	}
	assertFile(t, filepath.Join(earlier, "removed-later.txt"), "only copy")
	entries, err := os.ReadDir(quarantineDir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("the leftover must be quarantined beside the earlier quarantine: %v %v", entries, err)
	}
	for _, entry := range entries {
		assertFile(t, filepath.Join(quarantineDir, entry.Name(), "old.txt"), "old")
	}
	assertFile(t, filepath.Join(f.dest, "keep.txt"), "new")
}

func TestQuarantineDoesNotCopyOnOtherRenameErrors(t *testing.T) {
	f := newQuarantineFixture(t, map[string]string{filepath.Join("site", "keep.txt"): "work"})
	renameCheckout = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EACCES}
	}
	t.Cleanup(func() { renameCheckout = os.Rename })

	if err := replaceQuarantinedCheckout(context.Background(), nil, f.dest, f.staging, f.quarantine); err == nil {
		t.Fatal("a non-cross-device rename error must be returned")
	}
	if _, err := os.Lstat(f.quarantine); !os.IsNotExist(err) {
		t.Fatalf("target must not be created: %v", err)
	}
	assertFile(t, filepath.Join(f.dest, "keep.txt"), "work")
	assertFile(t, filepath.Join(f.staging, "fresh.txt"), "fresh")
}
