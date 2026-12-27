package transferarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestRoundTripModeMtimeAndMultiMBStreaming(t *testing.T) {
	srcRoot := canonicalTempDir(t)
	dstRoot := canonicalTempDir(t)

	sub := filepath.Join(srcRoot, "customers", "alice", "nested")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	smallPath := filepath.Join(sub, "hello.txt")
	if err := os.WriteFile(smallPath, []byte("hello world\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 5, 1, 12, 30, 0, 0, time.UTC)
	if err := os.Chtimes(smallPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	largePayload := bytes.Repeat([]byte("0123456789abcdef"), 128*1024)
	largePath := filepath.Join(srcRoot, "customers", "alice", "large.bin")
	if err := os.WriteFile(largePath, largePayload, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(sub, "skip.wal"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	expStats, err := Export(context.Background(), &buf, ExportOptions{
		Root:    srcRoot,
		Sources: []Source{{Cwd: srcRoot, Path: "customers/alice"}},
		Exclude: func(rel string, _ os.FileInfo) bool {
			return strings.HasSuffix(rel, ".wal")
		},
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if expStats.Files != 2 || expStats.FileBytes != int64(len(largePayload)+len("hello world\n")) {
		t.Fatalf("unexpected export stats: %+v", expStats)
	}
	rawSum := sha256.Sum256(buf.Bytes())
	if expStats.SHA256 != hex.EncodeToString(rawSum[:]) {
		t.Fatalf("export sha256 mismatch: %s", expStats.SHA256)
	}

	resStats, err := Restore(context.Background(), bytes.NewReader(buf.Bytes()), RestoreOptions{
		DestDir:        dstRoot,
		ExpectedSHA256: expStats.SHA256,
	})
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if resStats.Files != 2 || resStats.Bytes != expStats.FileBytes || resStats.SHA256 != expStats.SHA256 {
		t.Fatalf("unexpected restore stats: %+v", resStats)
	}

	gotSmall, err := os.ReadFile(filepath.Join(dstRoot, "customers", "alice", "nested", "hello.txt"))
	if err != nil || string(gotSmall) != "hello world\n" {
		t.Fatalf("small file mismatch: %q, %v", gotSmall, err)
	}
	info, err := os.Stat(filepath.Join(dstRoot, "customers", "alice", "nested", "hello.txt"))
	if err != nil || info.Mode().Perm() != 0o640 || !info.ModTime().Equal(mtime) {
		t.Fatalf("mode/mtime mismatch: mode=%o mtime=%v err=%v", info.Mode().Perm(), info.ModTime(), err)
	}
	gotLarge, err := os.ReadFile(filepath.Join(dstRoot, "customers", "alice", "large.bin"))
	if err != nil || !bytes.Equal(gotLarge, largePayload) {
		t.Fatalf("large file mismatch: len=%d err=%v", len(gotLarge), err)
	}
	if _, err := os.Stat(filepath.Join(dstRoot, "customers", "alice", "nested", "skip.wal")); !os.IsNotExist(err) {
		t.Fatalf("excluded file should not exist, err=%v", err)
	}
}

func TestExportRejectsSymlinksAndTraversal(t *testing.T) {
	srcRoot := canonicalTempDir(t)
	userDir := filepath.Join(srcRoot, "customers", "alice")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(userDir, "link")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := Export(context.Background(), &buf, ExportOptions{
		Root:    srcRoot,
		Sources: []Source{{Cwd: srcRoot, Path: "customers/alice"}},
	}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}

	if _, err := Export(context.Background(), &buf, ExportOptions{
		Root:    srcRoot,
		Sources: []Source{{Cwd: srcRoot, Path: "../outside"}},
	}); err == nil {
		t.Fatal("expected traversal rejection")
	}
}

func makeRawTarZstd(t *testing.T, fn func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	fn(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRestoreRejectsTraversalSymlinksCorruptAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  tar.Header
		body []byte
	}{
		{
			name: "dotdot",
			hdr:  tar.Header{Name: "customers/../../escape.txt", Mode: 0o600, Size: 2, Typeflag: tar.TypeReg},
			body: []byte("hi"),
		},
		{
			name: "absolute",
			hdr:  tar.Header{Name: "/etc/evil", Mode: 0o600, Size: 2, Typeflag: tar.TypeReg},
			body: []byte("hi"),
		},
		{
			name: "symlink",
			hdr:  tar.Header{Name: "customers/link", Linkname: "/etc/passwd", Mode: 0o777, Typeflag: tar.TypeSymlink},
		},
		{
			name: "hardlink",
			hdr:  tar.Header{Name: "customers/hard", Linkname: "customers/other", Mode: 0o600, Typeflag: tar.TypeLink},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := makeRawTarZstd(t, func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tc.hdr)
				if len(tc.body) > 0 {
					_, _ = tw.Write(tc.body)
				}
			})
			dst := t.TempDir()
			if _, err := Restore(context.Background(), bytes.NewReader(archive), RestoreOptions{DestDir: dst}); err == nil {
				t.Fatalf("expected %s archive to be rejected", tc.name)
			}
		})
	}

	t.Run("corrupt-zstd", func(t *testing.T) {
		archive := makeRawTarZstd(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o600, Size: 5, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("hello"))
		})
		corrupt := append([]byte(nil), archive...)
		corrupt[len(corrupt)-1] ^= 0xff
		dst := t.TempDir()
		if _, err := Restore(context.Background(), bytes.NewReader(corrupt), RestoreOptions{DestDir: dst}); err == nil {
			t.Fatal("expected corrupt zstd stream error")
		}
	})

	t.Run("sha256-mismatch-and-byte-limit", func(t *testing.T) {
		archive := makeRawTarZstd(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o600, Size: 5, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("hello"))
		})
		dst := t.TempDir()
		if _, err := Restore(context.Background(), bytes.NewReader(archive), RestoreOptions{
			DestDir:        dst,
			ExpectedSHA256: strings.Repeat("0", 64),
		}); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch, got %v", err)
		}
		if _, err := Restore(context.Background(), bytes.NewReader(archive), RestoreOptions{
			DestDir:  dst,
			MaxBytes: 4,
		}); err == nil || !strings.Contains(err.Error(), "byte limit") {
			t.Fatalf("expected byte limit error, got %v", err)
		}
	})

	t.Run("symlink-parent-in-dest", func(t *testing.T) {
		outside := t.TempDir()
		dst := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dst, "escape")); err != nil {
			t.Fatal(err)
		}
		archive := makeRawTarZstd(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "escape/pwn.txt", Mode: 0o600, Size: 3, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("pwn"))
		})
		if _, err := Restore(context.Background(), bytes.NewReader(archive), RestoreOptions{DestDir: dst}); err == nil {
			t.Fatal("expected symlink parent rejection")
		}
		if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
			t.Fatal("file escaped through symlink parent")
		}
	})
}

func TestCopyBufferSizeZstdConcurrencyAndDeepDirectoryRestore(t *testing.T) {
	if CopyBufferSize != 256*1024 {
		t.Fatalf("CopyBufferSize = %d, want %d", CopyBufferSize, 256*1024)
	}
	if n := zstdConcurrency(); n < 1 || n > 4 {
		t.Fatalf("zstdConcurrency = %d, want in [1, 4]", n)
	}
	srcRoot := canonicalTempDir(t)
	dstRoot := canonicalTempDir(t)
	deep := filepath.Join(srcRoot, "customers", "alice", "a", "b", "c", "d")
	if err := os.MkdirAll(deep, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		name := fmt.Sprintf("file-%02d.txt", i)
		if err := os.WriteFile(filepath.Join(deep, name), []byte(fmt.Sprintf("payload-%02d", i)), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	expStats, err := Export(context.Background(), &buf, ExportOptions{
		Root:    srcRoot,
		Sources: []Source{{Cwd: srcRoot, Path: "customers/alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if expStats.Files != 32 {
		t.Fatalf("exported %d files, want 32", expStats.Files)
	}
	resStats, err := Restore(context.Background(), bytes.NewReader(buf.Bytes()), RestoreOptions{
		DestDir:        dstRoot,
		ExpectedSHA256: expStats.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resStats.Files != 32 || resStats.Bytes != expStats.FileBytes {
		t.Fatalf("restore stats mismatch: %+v vs %+v", resStats, expStats)
	}
	for i := range 32 {
		name := fmt.Sprintf("file-%02d.txt", i)
		got, err := os.ReadFile(filepath.Join(dstRoot, "customers", "alice", "a", "b", "c", "d", name))
		if err != nil || string(got) != fmt.Sprintf("payload-%02d", i) {
			t.Fatalf("%s mismatch: %q %v", name, got, err)
		}
	}
}
