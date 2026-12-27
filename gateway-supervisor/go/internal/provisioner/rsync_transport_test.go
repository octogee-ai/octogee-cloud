package provisioner

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"

	"strconv"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func interruptTransfer(t *testing.T, receiver *transferListener) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(receiver.cert))
	c, err := tls.Dial("tcp", receiver.addr.String(), &tls.Config{RootCAs: roots, ServerName: migrationServerName, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(c).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	select {
	case <-receiver.done:
	case <-time.After(10 * time.Second):
		t.Fatal("receiver did not notice the dropped connection")
	}
}

func TestNativeRsyncTypeScriptPeer(t *testing.T) {
	peer := os.Getenv("OCTOGEE_RSYNC_TS_PEER")
	if peer == "" {
		t.Skip("bundle __tests__/fixtures/rsync-peer.ts to run the cross-runtime proof")
	}
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	cred := transferCredentials{"fixture", "fixture"}
	root := t.TempDir()
	rel := "customers/alice"
	stage := t.TempDir()
	filename := filepath.Join(rel, "fixture")
	file := filepath.Join(root, filename)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1750000000, 0)
	write := func(dir, content string) {
		p := filepath.Join(dir, filename)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "first")
	write(stage, "stale")
	t.Run("TS-to-Go", func(t *testing.T) {
		tmp := t.TempDir()
		l, err := openTransfer(tmp, stage, bind, bind.Addr(), cred)
		if err != nil {
			t.Fatal(err)
		}
		defer l.stop()
		if err := os.WriteFile(filepath.Join(tmp, "target.crt"), []byte(l.cert), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "node", peer, "send", tmp, root, strconv.Itoa(int(l.addr.Port()))).CombinedOutput(); err != nil {
			t.Fatalf("TS sender: %v %s", err, out)
		}
		select {
		case <-ctx.Done():
			t.Fatal("receive timeout")
		case <-l.done:
		}
		if l.err != nil {
			t.Fatal(l.err)
		}
		if data, err := os.ReadFile(filepath.Join(stage, filename)); err != nil || string(data) != "first" {
			t.Fatal("same-size TS edit missed", err)
		}
	})
	t.Run("Go-to-TS", func(t *testing.T) {
		write(root, "later")
		obsolete := filepath.Join(stage, rel, "obsolete")
		if err := os.WriteFile(obsolete, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", peer, "receive", t.TempDir(), stage)
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = in.Close()
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
		}()
		var ready struct {
			Port int
			Cert string
		}
		if err := json.NewDecoder(out).Decode(&ready); err != nil {
			t.Fatal(err)
		}
		dest := transferDestination{bind.Addr().String(), ready.Port, ready.Cert, cred}
		if err := dest.push(ctx, "final", []sourcetransferstage.TransferSource{{Cwd: root, Path: rel}}); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(stage, filename)); err != nil || string(data) != "later" {
			t.Fatal("same-size Go edit missed", err)
		}
		if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
			t.Fatal("deleted file survived final transfer")
		}
	})
}

func TestImportRetrySucceedsOnceTheTransferPortIsFree(t *testing.T) {
	f := newRetryFixture(t, false, "applied", "attempt-1", false, false, true)
	var logged []string
	f.target.Log = func(line string) { logged = append(logged, line) }
	held, err := net.Listen("tcp", "127.0.0.1:"+f.port)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	refused := f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 500)
	if refused["error"] != "prepare-rsync-import failed" {
		t.Fatal("the answer to the controller changed", refused)
	}
	want := "[native-sync] prepare-listener failed: listen tcp 127.0.0.1:" + f.port + ": bind: address already in use"
	if len(logged) != 1 || logged[0] != want {
		t.Fatalf("logged %q, want %q", logged, want)
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 3, "attempt-3"), 200)
}

func TestRsyncGreetingIsProbedAgainAfterAFailure(t *testing.T) {
	probes := 0
	cache := &rsyncGreetingCache{probe: func() (rsyncGreeting, error) {
		probes++
		if probes == 1 {
			return rsyncGreeting{}, errors.New("rsync did not start in time")
		}
		return rsyncGreeting{line: "@RSYNCD: 31.0 sha256\n", proto: 31, digests: []string{"sha256"}}, nil
	}}
	if _, _, _, err := cache.get(); err == nil {
		t.Fatal("want the first probe's error")
	}
	for range 3 {
		if line, proto, _, err := cache.get(); err != nil || proto != 31 || line != "@RSYNCD: 31.0 sha256\n" {
			t.Fatal("the failed probe was kept", line, proto, err)
		}
	}
	if probes != 2 {
		t.Fatal("a known greeting was probed again", probes)
	}
}
