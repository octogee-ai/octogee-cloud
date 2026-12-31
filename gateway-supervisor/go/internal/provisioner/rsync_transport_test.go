package provisioner

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"

	"testing"
	"time"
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
