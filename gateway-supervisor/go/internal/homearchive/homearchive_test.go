package homearchive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestArchiveAndExtractRoundTripWithExclusions(t *testing.T) {
	srcHome := t.TempDir()

	// Files that MUST be archived and restored.
	mustKeep := map[string]string{
		".bashrc":                               "export FOO=bar\n",
		".openclaw/system_config/openclaw.json": `{"gateway":"ok"}`,
		".openclaw/state/openclaw.sqlite":       "sqlite-bytes-v1",
		"projects/demo/main.go":                 "package main\n",
		"projects/demo/node_modules/pkg/a.js":   "module.exports = 1;\n",
	}
	for rel, content := range mustKeep {
		p := filepath.Join(srcHome, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Transient caches & ephemeral secrets that MUST be excluded.
	mustExclude := []string{
		".cache/pip/wheel.whl",
		".npm-cache/_cacache/index",
		"projects/demo/node_modules/.cache/babel.json",
		"work/cache/toolchains/big.bin",
		".openclaw/secrets/mattermost-accounts.json",
		".openclaw/secrets/projected-token",
		".openclaw/prestop-finished",
	}
	for _, rel := range mustExclude {
		p := filepath.Join(srcHome, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("excluded"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Create a unix socket and a named pipe — both must be skipped without error.
	sockPath := filepath.Join(srcHome, "agent.sock")
	if ln, err := net.Listen("unix", sockPath); err == nil {
		defer ln.Close()
	}
	fifoPath := filepath.Join(srcHome, "events.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	// Upload via HTTP PUT and download via HTTP GET using an in-memory transport.
	var stored []byte
	var gotContentType string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Method {
			case http.MethodPut:
				gotContentType = r.Header.Get("Content-Type")
				b, err := io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil {
					return nil, err
				}
				stored = b
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			case http.MethodGet:
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/zstd")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(stored)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusMethodNotAllowed,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("method not allowed")),
				}, nil
			}
		}),
	}

	res, err := UploadHomeArchive(context.Background(), srcHome, "https://storage.example/snap.tar.zst", client)
	if err != nil {
		t.Fatalf("UploadHomeArchive: %v", err)
	}
	if res.SizeBytes != int64(len(stored)) || res.SizeBytes == 0 {
		t.Fatalf("sizeBytes = %d, uploaded len = %d", res.SizeBytes, len(stored))
	}
	sum := sha256.Sum256(stored)
	wantSHA := hex.EncodeToString(sum[:])
	if res.SHA256 != wantSHA {
		t.Fatalf("sha256 = %q, want %q", res.SHA256, wantSHA)
	}
	if gotContentType != "application/zstd" {
		t.Fatalf("content-type = %q, want application/zstd", gotContentType)
	}

	// Seed destination with stale SQLite -wal and -shm files to verify cleanup.
	dstHome := t.TempDir()
	staleDir := filepath.Join(dstHome, ".openclaw", "state")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(staleDir, "openclaw.sqlite-wal")
	shmPath := filepath.Join(staleDir, "openclaw.sqlite-shm")
	if err := os.WriteFile(walPath, []byte("stale-wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shmPath, []byte("stale-shm"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := DownloadAndExtractHomeArchive(context.Background(), "https://storage.example/snap.tar.zst", dstHome, client); err != nil {
		t.Fatalf("DownloadAndExtractHomeArchive: %v", err)
	}

	for rel, want := range mustKeep {
		got, err := os.ReadFile(filepath.Join(dstHome, rel))
		if err != nil {
			t.Fatalf("expected restored file %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("restored %s = %q, want %q", rel, string(got), want)
		}
	}
	for _, rel := range mustExclude {
		if _, err := os.Lstat(filepath.Join(dstHome, rel)); !os.IsNotExist(err) {
			t.Fatalf("expected excluded path %s to be absent, err=%v", rel, err)
		}
	}
	for _, stale := range []string{walPath, shmPath} {
		if _, err := os.Lstat(stale); !os.IsNotExist(err) {
			t.Fatalf("expected stale sqlite journal %s to be removed, err=%v", stale, err)
		}
	}
}

func makeRawTarZst(t *testing.T, writeFn func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	writeFn(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractRejectsPathTraversalAndEscapeSymlinks(t *testing.T) {
	cases := []struct {
		name  string
		write func(tw *tar.Writer)
	}{
		{
			name: "dotdot-escape",
			write: func(tw *tar.Writer) {
				body := []byte("pwned")
				_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write(body)
			},
		},
		{
			name: "absolute-path",
			write: func(tw *tar.Writer) {
				body := []byte("pwned")
				_ = tw.WriteHeader(&tar.Header{Name: "/etc/escape.txt", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write(body)
			},
		},
		{
			name: "nested-dotdot-escape",
			write: func(tw *tar.Writer) {
				body := []byte("pwned")
				_ = tw.WriteHeader(&tar.Header{Name: "a/b/../../../escape.txt", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write(body)
			},
		},
		{
			name: "symlink-escape-absolute",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "badlink", Linkname: "/etc/passwd", Mode: 0o777, Typeflag: tar.TypeSymlink})
			},
		},
		{
			name: "symlink-escape-relative",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "sub/badlink", Linkname: "../../outside", Mode: 0o777, Typeflag: tar.TypeSymlink})
			},
		},
		{
			name: "write-through-symlink-dir",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "sub", Linkname: ".", Mode: 0o777, Typeflag: tar.TypeSymlink})
				body := []byte("via-symlink")
				_ = tw.WriteHeader(&tar.Header{Name: "sub/file.txt", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write(body)
			},
		},
		{
			name: "hardlink-escape",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "hl", Linkname: "../outside", Typeflag: tar.TypeLink})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "home")
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			archive := makeRawTarZst(t, tc.write)
			err := ExtractHomeArchive(context.Background(), bytes.NewReader(archive), dest)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if _, statErr := os.Lstat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("escape file was created outside dest!")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestUploadRejectsInvalidScheme(t *testing.T) {
	_, err := UploadHomeArchive(context.Background(), t.TempDir(), "file:///tmp/out.tar.zst", nil)
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Fatalf("expected scheme error, got %v", err)
	}
}
