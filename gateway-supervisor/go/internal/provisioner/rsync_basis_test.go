package provisioner

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func basisTarget(t *testing.T) *MigrationHTTPState {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		if k == "POD_UID" {
			return "pod-dst"
		}
		return ""
	}
	return &MigrationHTTPState{GatewayID: "dst", OpenClawDir: root, LookupEnv: env}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		file := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func recordPreCopy(t *testing.T, m *MigrationHTTPState, scope transferScope) preCopyProof {
	t.Helper()
	proof, err := m.preCopyReceipt(t.Context(), m.OpenClawDir, scope)
	if err != nil {
		t.Fatal(err)
	}
	file, err := publicationFile(m.OpenClawDir, scope.slug, "pre.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeReceipt(file, proof); err != nil {
		t.Fatal(err)
	}
	return proof
}

func finalRequest(migration string) transferRequest {
	return transferRequest{transferScope: transferScope{migration, "alice", "final"}, attemptID: "attempt", body: map[string]any{"transferUser": "fixture", "transferKey": "fixture"}}
}

func TestFinalReceiveLinksOnlyItsOwnPreCopy(t *testing.T) {
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	for _, tc := range []struct {
		name, receipt string
		linked        bool
	}{{"own pre-copy", "mig", true}, {"another move's pre-copy", "other", false}, {"no pre-copy receipt", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			m := basisTarget(t)
			root := m.OpenClawDir
			writeTree(t, root, map[string]string{"customers/alice/notes/a.md": "a", "git-metadata/alice/workspace.git/HEAD": "ref", "customers/bob/b.md": "b"})
			if err := os.Symlink("/etc", filepath.Join(root, "customers/alice/link")); err != nil {
				t.Fatal(err)
			}
			if tc.receipt != "" {
				if err := os.Remove(filepath.Join(root, "customers/alice/link")); err != nil {
					t.Fatal(err)
				}
				recordPreCopy(t, m, transferScope{tc.receipt, "alice", "pre"})
				if err := os.Symlink("/etc", filepath.Join(root, "customers/alice/link")); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.startReceive(finalRequest("mig"), bind, bind.Addr()); err != nil {
				t.Fatal(err)
			}
			s := m.receiving
			if filepath.Dir(s.stage) != root || !strings.HasPrefix(filepath.Base(s.stage), ".migration-receive-") {
				t.Fatal("final stage is not beside the pre-copy", s.stage)
			}
			basis := filepath.Join(s.stage, sourcetransferstage.ReceiveBasis)
			var linked []string
			err := filepath.WalkDir(basis, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(basis, path)
				linked = append(linked, rel)
				a, err := os.Lstat(path)
				if err != nil {
					return err
				}
				b, err := os.Lstat(filepath.Join(root, rel))
				if err != nil || !os.SameFile(a, b) {
					t.Errorf("%s is not the pre-copy file", rel)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := "[]"
			if tc.linked {
				want = "[customers/alice/notes/a.md git-metadata/alice/workspace.git/HEAD]"
			}
			if fmt.Sprint(linked) != want {
				t.Fatalf("basis %v, want %s", linked, want)
			}
			s.close()
			if _, err := os.Lstat(s.stage); !os.IsNotExist(err) {
				t.Fatal("closed session left its stage", err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "customers/alice/notes/a.md")); err != nil || string(data) != "a" {
				t.Fatal("closing the session changed the pre-copy", err)
			}
		})
	}
}

type countingProxy struct {
	addr     netip.AddrPort
	received atomic.Int64
}

func newCountingProxy(t *testing.T, target netip.AddrPort) *countingProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	p := &countingProxy{addr: l.Addr().(*net.TCPAddr).AddrPort()}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target.String())
			if err != nil {
				_ = in.Close()
				continue
			}
			go func() {
				n, _ := io.Copy(out, in)
				p.received.Add(n)
				_ = out.(*net.TCPConn).CloseWrite()
			}()
			go func() {
				_, _ = io.Copy(in, out)
				_ = in.Close()
			}()
		}
	}()
	return p
}

func syntheticHome(t *testing.T, root string, files, size int) int64 {
	t.Helper()
	var total int64
	buf := make([]byte, size)
	for i := range files {
		if _, err := rand.Read(buf); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "customers/alice/workspace", fmt.Sprintf("d%02d", i%10), fmt.Sprintf("f%04d.bin", i))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, buf, 0600); err != nil {
			t.Fatal(err)
		}
		total += int64(size)
	}
	writeTree(t, root, map[string]string{"git-metadata/alice/workspace.git/HEAD": "ref: refs/heads/main"})
	return total
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		dst := filepath.Join(to, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(dst, info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(dst, info.ModTime(), info.ModTime())
	})
	if err != nil {
		t.Fatal(err)
	}
}

func fileTimes(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	for _, rel := range []string{"customers/alice", "git-metadata/alice"} {
		err := filepath.WalkDir(filepath.Join(root, rel), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, "%s %d\n", name, info.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

func sameTree(t *testing.T, a, b string) {
	t.Helper()
	for _, rel := range []string{"customers/alice", "git-metadata/alice"} {
		x, errA := treeDigest(t.Context(), a, filepath.Join(a, rel))
		y, errB := treeDigest(t.Context(), b, filepath.Join(b, rel))
		if errA != nil || errB != nil || x != y {
			t.Fatalf("%s differs: %v %v", rel, errA, errB)
		}
	}
	if fileTimes(t, a) != fileTimes(t, b) {
		t.Fatal("modification times differ")
	}
}

func TestFinalTransferSendsOnlyWhatChangedSincePreCopy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	src, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := syntheticHome(t, src, 400, 64<<10)
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	cred := transferCredentials{"fixture", "fixture"}
	sources := []sourcetransferstage.TransferSource{{Cwd: src, Path: "customers/alice"}, {Cwd: src, Path: "git-metadata/alice"}}
	final := func(t *testing.T, m *MigrationHTTPState, interrupt bool) (*rsyncImportSession, int64, time.Duration) {
		t.Helper()
		if err := m.startReceive(finalRequest("mig"), bind, bind.Addr()); err != nil {
			t.Fatal(err)
		}
		s := m.receiving
		t.Cleanup(s.close)
		if interrupt {
			interruptTransfer(t, s.listener)
			<-s.listener.done
			return s, 0, 0
		}
		proxy := newCountingProxy(t, s.listener.addr)
		start := time.Now()
		d := transferDestination{"127.0.0.1", int(proxy.addr.Port()), s.listener.cert, cred}
		if err := d.push(ctx, "final", sources); err != nil {
			t.Fatal(err)
		}
		<-s.listener.done
		if s.listener.err != nil {
			t.Fatal(s.listener.err)
		}
		elapsed := time.Since(start)
		if err := os.RemoveAll(filepath.Join(s.stage, sourcetransferstage.ReceiveBasis)); err != nil {
			t.Fatal(err)
		}
		sameTree(t, src, s.stage)
		err := filepath.WalkDir(s.stage, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err == nil && info.Sys().(*syscall.Stat_t).Nlink != 1 {
				t.Errorf("%s shares an inode", path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return s, proxy.received.Load(), elapsed
	}
	preCopy := func(t *testing.T) (*MigrationHTTPState, string) {
		t.Helper()
		m := basisTarget(t)
		copyTree(t, filepath.Join(src, "customers/alice"), filepath.Join(m.OpenClawDir, "customers/alice"))
		copyTree(t, filepath.Join(src, "git-metadata/alice"), filepath.Join(m.OpenClawDir, "git-metadata/alice"))
		proof := recordPreCopy(t, m, transferScope{"mig", "alice", "pre"})
		return m, proof.Workspace + proof.Git + fileTimes(t, m.OpenClawDir)
	}
	unchanged := func(t *testing.T, m *MigrationHTTPState, want string) {
		t.Helper()
		proof, err := m.preCopyReceipt(ctx, m.OpenClawDir, transferScope{"mig", "alice", "pre"})
		if err != nil || proof.Workspace+proof.Git+fileTimes(t, m.OpenClawDir) != want {
			t.Fatal("final transfer changed the pre-copy", err)
		}
	}

	m, before := preCopy(t)
	cold := basisTarget(t)
	workspace := filepath.Join(src, "customers/alice/workspace")
	for i := 0; i < 4; i++ {
		file := filepath.Join(workspace, fmt.Sprintf("d%02d", i%10), fmt.Sprintf("f%04d.bin", i))
		f, err := os.OpenFile(file, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte(strings.Repeat("x", 4096)), 8192); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(workspace, "d04/f0004.bin"), 0640); err != nil {
		t.Fatal(err)
	}
	touched := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(workspace, "d07/f0007.bin"), touched, touched); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(workspace, "d05/f0005.bin")); err != nil {
		t.Fatal(err)
	}
	replaced := filepath.Join(workspace, "d06/f0006.bin")
	if err := os.Remove(replaced); err != nil {
		t.Fatal(err)
	}
	writeTree(t, src, map[string]string{"customers/alice/workspace/d06/f0006.bin/inner.md": "now a directory", "customers/alice/new.md": "new"})

	_, full, fullTime := final(t, cold, false)
	t.Run("an interrupted final transfer leaves the pre-copy intact", func(t *testing.T) {
		final(t, m, true)
		unchanged(t, m, before)
	})
	_, delta, deltaTime := final(t, m, false)
	unchanged(t, m, before)
	t.Logf("home %d bytes; final without a basis received %d bytes in %v; with the pre-copy %d bytes in %v", home, full, fullTime, delta, deltaTime)
	if full*10 < home*9 || delta*20 > home {
		t.Fatalf("final transfer received %d bytes with a basis and %d without, for a %d byte home", delta, full, home)
	}
	t.Run("a repeated final transfer gives the same result", func(t *testing.T) {
		_, again, _ := final(t, m, false)
		if again*20 > home {
			t.Fatal("repeat resent unchanged files", again)
		}
		unchanged(t, m, before)
	})
}

func TestFinalReceiveRemovesAStageLeftByACrash(t *testing.T) {
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	m := basisTarget(t)
	root := m.OpenClawDir
	writeTree(t, root, map[string]string{"customers/alice/notes/a.md": "a", ".migration-receive-crashed/customers/alice/partial": "partial"})
	if err := os.Link(filepath.Join(root, "customers/alice/notes/a.md"), filepath.Join(root, ".migration-receive-crashed/customers/alice/a.md")); err != nil {
		t.Fatal(err)
	}
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	if err := m.startReceive(finalRequest("mig"), bind, bind.Addr()); err != nil {
		t.Fatal(err)
	}
	defer m.receiving.close()
	if _, err := os.Lstat(filepath.Join(root, ".migration-receive-crashed")); !os.IsNotExist(err) {
		t.Fatal("a stage left by a crash survived the next final attempt", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "customers/alice/notes/a.md")); err != nil || string(data) != "a" {
		t.Fatal("removing the stale stage changed the pre-copy", err)
	}
	if _, err := os.Stat(m.receiving.stage); err != nil {
		t.Fatal(err)
	}
}
