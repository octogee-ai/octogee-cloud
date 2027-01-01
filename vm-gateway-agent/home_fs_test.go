package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestHomeFsFreeBytes(t *testing.T) {
	fsImpl := &osHomeFs{
		stateRoot: "/srv/octogee",
		statfsFn: func(path string, buf *syscall.Statfs_t) error {
			if path != "/srv/octogee" {
				t.Fatalf("unexpected path %q", path)
			}
			buf.Bsize = 4096
			buf.Blocks = 100
			buf.Bfree = 7
			buf.Bavail = 3
			return nil
		},
	}
	got, err := fsImpl.FreeBytes("/srv/octogee")
	if err != nil {
		t.Fatalf("FreeBytes: %v", err)
	}
	if got != 3*4096 {
		t.Fatalf("got %d, want %d", got, 3*4096)
	}
}

func TestHomeFsReplaceDirectoryRollback(t *testing.T) {
	for _, failure := range []string{"installation", "rollback", "concurrent-target"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "source")
			target := filepath.Join(root, "target")
			if err := os.MkdirAll(source, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "file"), []byte("old checkpoint"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, "file"), []byte("newer local state"), 0o644); err != nil {
				t.Fatal(err)
			}

			fsImpl := CreateHomeFs(root).(*osHomeFs)
			fsImpl.renameFn = func(from, to string) error {
				if strings.HasSuffix(from, "/stage") {
					if failure == "concurrent-target" {
						if err := os.MkdirAll(target, 0o755); err != nil {
							return err
						}
						if err := os.WriteFile(filepath.Join(target, "concurrent"), []byte("preserve concurrent work"), 0o644); err != nil {
							return err
						}
					}
					return errors.New("injected installation failure")
				}
				if failure == "rollback" && strings.HasSuffix(from, "/backup") {
					return errors.New("injected rollback failure")
				}
				return os.Rename(from, to)
			}

			err := fsImpl.ReplaceDirectory(source, target)
			if err == nil {
				t.Fatal("expected error")
			}
			if failure == "installation" && !strings.Contains(err.Error(), "installation failure") {
				t.Fatalf("unexpected error: %v", err)
			}
			if failure != "installation" && !strings.Contains(err.Error(), "backup retained") {
				t.Fatalf("unexpected error: %v", err)
			}

			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			var temporary []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".octogee-restore-") {
					temporary = append(temporary, e.Name())
				}
			}

			if failure == "installation" {
				b, err := os.ReadFile(filepath.Join(target, "file"))
				if err != nil || string(b) != "newer local state" {
					t.Fatalf("target file = %q, %v", string(b), err)
				}
				if len(temporary) != 0 {
					t.Fatalf("expected no temporary dirs, got %v", temporary)
				}
			} else {
				if len(temporary) != 1 {
					t.Fatalf("expected 1 temporary dir, got %v", temporary)
				}
				b, err := os.ReadFile(filepath.Join(root, temporary[0], "backup", "file"))
				if err != nil || string(b) != "newer local state" {
					t.Fatalf("backup file = %q, %v", string(b), err)
				}
				if failure == "concurrent-target" {
					c, err := os.ReadFile(filepath.Join(target, "concurrent"))
					if err != nil || string(c) != "preserve concurrent work" {
						t.Fatalf("concurrent file = %q, %v", string(c), err)
					}
				}
			}
		})
	}
}

func TestHomeFsReplaceDirectoryContentsPreservesToolsAndPermissions(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(root, "restored")
	live := filepath.Join(root, "live-home")
	osTools := filepath.Join(root, "os-tools")
	if err := os.MkdirAll(staged, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(osTools, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(osTools, "node"), []byte("image binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	beforeInodes := make([]uint64, len(HomeDesktopToolPaths))
	for i, name := range HomeDesktopToolPaths {
		link := filepath.Join(live, name)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(osTools, link); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		beforeInodes[i] = info.Sys().(*syscall.Stat_t).Ino
	}

	for _, name := range []string{".codex/auth.json", ".config/mise/config.toml", ".config/octogee-chromium/Default/Cookies"} {
		p := filepath.Join(staged, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("restored user context"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := CreateHomeFs(root).ReplaceDirectoryContents(staged, live, HomeDesktopToolPaths, nil); err != nil {
		t.Fatalf("ReplaceDirectoryContents: %v", err)
	}
	for i, name := range HomeDesktopToolPaths {
		link := filepath.Join(live, name)
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if info.Sys().(*syscall.Stat_t).Ino != beforeInodes[i] {
			t.Fatalf("symlink %s inode changed", name)
		}
		target, err := os.Readlink(link)
		if err != nil || target != osTools {
			t.Fatalf("readlink %s = %q, %v", name, target, err)
		}
	}
	for _, name := range []string{".codex/auth.json", ".config/mise/config.toml", ".config/octogee-chromium/Default/Cookies"} {
		b, err := os.ReadFile(filepath.Join(live, name))
		if err != nil || string(b) != "restored user context" {
			t.Fatalf("read %s = %q, %v", name, string(b), err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(osTools, "node")); err != nil || string(b) != "image binary" {
		t.Fatalf("osTools modified: %q, %v", string(b), err)
	}
}

func TestHomeFsReplaceDirectoryContentsMetadataModes(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(root, "metadata-source")
	live := filepath.Join(root, "metadata-target")
	tools := filepath.Join(root, "metadata-tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range HomeDesktopToolPaths {
		link := filepath.Join(live, name)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tools, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(staged, ".cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, ".cache", "user-context"), []byte("retained user context"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staged, 0o710); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(staged, ".cache"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := CreateHomeFs(root).ReplaceDirectoryContents(staged, live, HomeDesktopToolPaths, nil); err != nil {
		t.Fatalf("ReplaceDirectoryContents: %v", err)
	}
	liveInfo, _ := os.Lstat(live)
	if liveInfo.Mode().Perm() != 0o710 {
		t.Fatalf("live mode = %#o, want 0710", liveInfo.Mode().Perm())
	}
	cacheInfo, _ := os.Lstat(filepath.Join(live, ".cache"))
	if cacheInfo.Mode().Perm() != 0o750 {
		t.Fatalf(".cache mode = %#o, want 0750", cacheInfo.Mode().Perm())
	}
	b, _ := os.ReadFile(filepath.Join(live, ".cache", "user-context"))
	if string(b) != "retained user context" {
		t.Fatalf("user-context = %q", string(b))
	}
	for _, name := range HomeDesktopToolPaths {
		target, _ := os.Readlink(filepath.Join(live, name))
		if target != tools {
			t.Fatalf("symlink %s = %q, want %q", name, target, tools)
		}
	}
}

func TestHomeFsRetainToolStorage(t *testing.T) {
	root := t.TempDir()
	desktopDir := filepath.Join(root, "desktop-home")
	miseFile := filepath.Join(desktopDir, ".local/share/mise/installs/node/bin/node")
	if err := os.MkdirAll(filepath.Dir(miseFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(miseFile, []byte("rebuildable bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	fsImpl := CreateHomeFs(root)
	retained := filepath.Join(desktopDir, ".config/octogee/mise-retained")
	if err := fsImpl.RetainToolStorage(filepath.Join(desktopDir, ".local/share/mise"), retained); err != nil {
		t.Fatalf("RetainToolStorage: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(retained, "installs/node/bin/node")); err != nil || string(b) != "rebuildable bytes" {
		t.Fatalf("retained node = %q, %v", string(b), err)
	}

	if err := os.Symlink("/untrusted/archive/tool-link", filepath.Join(desktopDir, ".local/share/mise")); err != nil {
		t.Fatal(err)
	}
	if err := fsImpl.RetainToolStorage(filepath.Join(desktopDir, ".local/share/mise"), retained); err != nil {
		t.Fatalf("RetainToolStorage symlink: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(retained, "installs/node/bin/node")); err != nil || string(b) != "rebuildable bytes" {
		t.Fatalf("retained node after symlink = %q, %v", string(b), err)
	}

	if err := fsImpl.RetainToolStorage(filepath.Join(desktopDir, ".local/share/mise"), filepath.Join(root, "unrelated")); err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("expected path error, got %v", err)
	}
}

func TestHomeFsReplaceDirectoryContentsSSHPreservation(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, ".ssh"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".ssh", "authorized_keys"), []byte("current key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "user.txt"), []byte("restored"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".ssh", "authorized_keys"), []byte("revoked archived key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".ssh", "config"), []byte("user config\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(filepath.Join(target, ".ssh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateHomeFs(root).ReplaceDirectoryContents(source, target, HomeMetadataAuthorization, HomeMetadataAuthorization); err != nil {
		t.Fatalf("ReplaceDirectoryContents: %v", err)
	}
	after, err := os.Stat(filepath.Join(target, ".ssh"))
	if err != nil {
		t.Fatal(err)
	}
	if after.Sys().(*syscall.Stat_t).Ino != before.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("expected .ssh directory inode to be preserved")
	}
	if after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("expected .ssh mode preserved (%#o vs %#o)", after.Mode().Perm(), before.Mode().Perm())
	}
	ak, err := os.ReadFile(filepath.Join(target, ".ssh", "authorized_keys"))
	if err != nil || string(ak) != "current key\n" {
		t.Fatalf("authorized_keys = %q, %v", string(ak), err)
	}
	cfg, err := os.ReadFile(filepath.Join(target, ".ssh", "config"))
	if err != nil || string(cfg) != "user config\n" {
		t.Fatalf("ssh config = %q, %v", string(cfg), err)
	}
}

func TestHomeFsReplaceDirectoryContentsRootSSHOwnership(t *testing.T) {
	if os.Geteuid() != 0 || runtime.GOOS != "linux" {
		t.Skip("requires Linux root uid for chown(1000, 1000)")
	}
	for _, archiveHasSSH := range []bool{false, true} {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		source := filepath.Join(root, "source")
		target := filepath.Join(root, "target")
		_ = os.MkdirAll(source, 0o755)
		_ = os.MkdirAll(target, 0o755)
		_ = os.Chown(source, 1000, 1000)
		_ = os.Chown(target, 1000, 1000)
		if archiveHasSSH {
			_ = os.MkdirAll(filepath.Join(source, ".ssh"), 0o700)
			_ = os.Chown(filepath.Join(source, ".ssh"), 1000, 1000)
			_ = os.WriteFile(filepath.Join(source, ".ssh", "config"), []byte("user config\n"), 0o600)
			_ = os.WriteFile(filepath.Join(source, ".ssh", "authorized_keys"), []byte("revoked\n"), 0o600)
		}
		if err := CreateHomeFs(root).ReplaceDirectoryContents(source, target, HomeMetadataAuthorization, HomeMetadataAuthorization); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(target, ".ssh"))
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Uid != 1000 || st.Gid != 1000 || info.Mode().Perm() != 0o700 {
			t.Fatalf("unexpected ssh dir stat: uid=%d gid=%d mode=%#o", st.Uid, st.Gid, info.Mode().Perm())
		}
	}
}

func TestHomeFsUploadAndSaveResponseAndTarHelpers(t *testing.T) {
	root := t.TempDir()
	fsImpl := CreateHomeFs(root)
	p := filepath.Join(root, "archive.tar.gz")
	if err := os.WriteFile(p, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, size, err := fsImpl.UploadBody(p)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if size != 11 || string(body) != "hello world" {
		t.Fatalf("UploadBody = (%q, %d)", string(body), size)
	}

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	_ = tw.WriteHeader(&tar.Header{Name: "data/hello", Mode: 0o644, Size: 5})
	_, _ = tw.Write([]byte("world"))
	_ = tw.Close()
	_ = gw.Close()
	resp := jsonResponse(200, nil)
	resp.Body = io.NopCloser(bytes.NewReader(buf.Bytes()))
	dest := filepath.Join(root, "saved.tar.gz")
	if err := fsImpl.SaveResponse(resp, dest); err != nil {
		t.Fatal(err)
	}
	gotSize, err := fsImpl.FileSize(dest)
	if err != nil || gotSize != int64(buf.Len()) {
		t.Fatalf("saved size = %d (%v), want %d", gotSize, err, buf.Len())
	}
	sum, err := fsImpl.SHA256(dest)
	if want := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())); err != nil || sum != want {
		t.Fatalf("sha256 = %q, %v, want %q", sum, err, want)
	}
}

func TestHomeFsReplaceDirectoryUsesAtomicRenameAndFallsBackOnEXDEV(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "data.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	fsImpl := CreateHomeFs(root).(*osHomeFs)
	copyCalls := 0
	fsImpl.copyDirFn = func(src, dst string) error {
		copyCalls++
		return os.Rename(src, dst)
	}
	if err := fsImpl.ReplaceDirectory(source, target); err != nil {
		t.Fatalf("ReplaceDirectory same-fs: %v", err)
	}
	if copyCalls != 0 {
		t.Fatalf("expected atomic rename without copyDirFn, got %d copy calls", copyCalls)
	}
	if got, err := os.ReadFile(filepath.Join(target, "data.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("target data = %q, %v", string(got), err)
	}

	source2 := filepath.Join(root, "source2")
	target2 := filepath.Join(root, "target2")
	if err := os.MkdirAll(source2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source2, "data.txt"), []byte("cross-fs"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsImpl2 := CreateHomeFs(root).(*osHomeFs)
	copyCalls2 := 0
	fsImpl2.renameFn = func(from, to string) error {
		if from == source2 {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
		return os.Rename(from, to)
	}
	fsImpl2.copyDirFn = func(src, dst string) error {
		copyCalls2++
		return os.Rename(src, dst)
	}
	if err := fsImpl2.ReplaceDirectory(source2, target2); err != nil {
		t.Fatalf("ReplaceDirectory EXDEV fallback: %v", err)
	}
	if copyCalls2 != 1 {
		t.Fatalf("expected EXDEV fallback to invoke copyDirFn once, got %d", copyCalls2)
	}
	if got, err := os.ReadFile(filepath.Join(target2, "data.txt")); err != nil || string(got) != "cross-fs" {
		t.Fatalf("target2 data = %q, %v", string(got), err)
	}
}

func TestHomeFsSaveResponseWithHash(t *testing.T) {
	root := t.TempDir()
	fsImpl := CreateHomeFs(root).(*osHomeFs)
	payload := []byte("streaming checkpoint bytes")
	wantSum := sha256.Sum256(payload)
	resp := jsonResponse(200, nil)
	resp.Body = io.NopCloser(bytes.NewReader(payload))
	dest := filepath.Join(root, "streamed.tar.gz")
	size, gotHex, err := fsImpl.SaveResponseWithHash(resp, dest)
	if err != nil {
		t.Fatalf("SaveResponseWithHash: %v", err)
	}
	if size != int64(len(payload)) || gotHex != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("got (%d, %q), want (%d, %q)", size, gotHex, len(payload), hex.EncodeToString(wantSum[:]))
	}
}
