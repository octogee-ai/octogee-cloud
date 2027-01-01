//go:build darwin || linux

package openshellproducer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestLiveOverflowUID(t *testing.T) {
	t.Parallel()
	for _, uid := range []uint32{0, 59243, 65534, ^uint32(0)} {
		if ValidPeerUID(uid) {
			t.Fatalf("admitted reserved identity %d", uid)
		}
	}
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/sys/kernel/overflowuid")
		if err != nil {
			t.Fatal(err)
		}
		overflow, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32)
		if err != nil || ValidPeerUID(uint32(overflow)) {
			t.Fatal("unsafe live peer configuration", err)
		}
	}
	// Exercise a changed setting without touching the host kernel.
	path := t.TempDir() + "/overflowuid"
	if mappedUID(59244, path) {
		t.Fatal("accepted UID without a kernel setting")
	}
	for _, value := range []string{"65534\n", "59244\n", "", "-1", "4294967296", "1\n2", "0001", "59245"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if mappedUID(59244, path) != (value == "65534\n" || value == "59245") {
			t.Fatalf("incorrect overflow check for %q", value)
		}
	}
}

func TestStagedRootRotation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(2 * time.Minute)}
	issue := func(c *x509.Certificate) []byte {
		der, err := x509.CreateCertificate(rand.Reader, c, root, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	encode := func() []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issue(root)}) }
	roots := encode()
	root.SerialNumber = big.NewInt(2)
	root.NotBefore, root.NotAfter = now.Add(time.Minute), now.Add(time.Hour)
	roots = append(roots, encode()...)
	der := issue(&x509.Certificate{SerialNumber: big.NewInt(3), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), DNSNames: []string{poolHost}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	_, _, client, _ := testCredentials(t)
	sender, err := NewSender("node", roots, client, fmt.Sprintf("%x", sha256.Sum256(der)))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	cfg := sender.transport.TLSClientConfig
	for _, at := range []time.Time{now, now.Add(3 * time.Minute)} {
		chains, err := leaf.Verify(x509.VerifyOptions{Roots: cfg.RootCAs, CurrentTime: at, DNSName: cfg.ServerName})
		if err != nil || cfg.VerifyConnection(tls.ConnectionState{VerifiedChains: chains, PeerCertificates: []*x509.Certificate{leaf}}) != nil {
			t.Fatal(at, err)
		}
	}
}

func TestLeafInTrustBundle(t *testing.T) {
	t.Parallel()
	_, server, cert, pin := testCredentials(t)
	other, _, _, _ := testCredentials(t)
	bundle := append(other, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Leaf.Raw})...)
	if _, err := NewSender("node", bundle, cert, pin); err == nil {
		t.Fatal("trusted leaf as CA")
	}
}

func testCredentials(t testing.TB) ([]byte, tls.Certificate, tls.Certificate, string) {
	t.Helper()
	issue := func(serial int64, parent *tls.Certificate, kind x509.ExtKeyUsage) tls.Certificate {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature}
		issuer, key := cert, private
		if parent == nil {
			cert.IsCA = true
			cert.KeyUsage |= x509.KeyUsageCertSign
		} else {
			issuer, key = parent.Leaf, parent.PrivateKey.(ed25519.PrivateKey)
			cert.ExtKeyUsage = []x509.ExtKeyUsage{kind}
			if kind == x509.ExtKeyUsageServerAuth {
				cert.DNSNames = []string{poolHost}
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, issuer, public, key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private, Leaf: leaf}
	}
	ca := issue(1, nil, 0)
	server := issue(2, &ca, x509.ExtKeyUsageServerAuth)
	client := issue(3, &ca, x509.ExtKeyUsageClientAuth)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Leaf.Raw}), server, client, fmt.Sprintf("%x", sha256.Sum256(server.Leaf.Raw))
}

func testDial(s *Sender, addr string) {
	s.transport.DialContext = func(ctx context.Context, network, dst string) (net.Conn, error) {
		if dst != poolHost+":9443" {
			return nil, errors.New("unexpected destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
}

func observation(seq int64) usage.Event {
	return usage.Event{Version: 1, Environment: "test", WorkerID: "node", BootID: "boot", TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 3, AttemptID: fmt.Sprint(seq), Kind: usage.AllocationStart, UnixMS: 100000 + seq, MonotonicMS: seq, Sequence: seq}
}
func privateDir(t testing.TB) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeliveryAndAmbiguousReply(t *testing.T) {
	t.Parallel()
	ca, server, cert, pin := testCredentials(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	deliveries := make(chan []usage.Event, 8)
	replies := make(chan int, 8)
	for _, status := range []int{307, 503, 204, 409, 204} {
		replies <- status
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.String() != "/v1/collect" || r.Host != poolHost+":9443" || r.Header.Get("Content-Type") != "application/json" || !r.TLS.PeerCertificates[0].Equal(cert.Leaf) {
			t.Error("unexpected request")
		}
		var rows []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil {
			t.Error(err)
		}
		deliveries <- rows
		w.Header().Set("Location", "https://"+poolHost+":9443/forward")
		select {
		case status := <-replies:
			w.WriteHeader(status)
		default:
			t.Error("unexpected retry")
			w.WriteHeader(500)
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{server}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	defer srv.Close()
	dir := privateDir(t)
	a, b := []usage.Event{observation(1), observation(2)}, []usage.Event{observation(3)}
	for i := range 5 {
		j, err := Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			for _, batch := range [][]usage.Event{a, b, a} {
				if err := j.Append(batch); err != nil {
					t.Fatal(err)
				}
			}
		}
		if i == 4 {
			if err := j.Append(b); err != nil {
				t.Fatal(err)
			}
		}
		selected := pin
		if i == 0 {
			selected = strings.Repeat("0", 64)
		}
		s, err := NewSender("node", ca, cert, selected)
		if err != nil {
			t.Fatal(err)
		}
		testDial(s, srv.Listener.Addr().String())
		count, err := j.Flush(t.Context(), s)
		s.Close()
		if count != []int{0, 0, 0, 2, 1}[i] || (err == nil) != (i == 4) {
			t.Fatalf("%d: %d, %v", i, count, err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if len(deliveries) != 5 {
		t.Fatal(len(deliveries))
	}
	for _, want := range [][]usage.Event{a, a, a, b, b} {
		if got := <-deliveries; !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected sequence: %+v", got)
		}
	}
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.Append(b); err != nil {
		t.Fatal(err)
	}
	if err := j.Append([]usage.Event{observation(4)}); err != nil {
		t.Fatal(err)
	}
}

func TestJournalIntegrity(t *testing.T) {
	t.Parallel()
	d := privateDir(t)
	j, err := Open(d, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(d, "node", "boot"); err == nil {
		t.Fatal("concurrent writer")
	}
	oversized := make([]usage.Event, 257)
	for i := range oversized {
		oversized[i] = observation(int64(i + 1))
	}
	if err := j.Append(oversized); !errors.Is(err, errInvalid) {
		t.Fatal("oversized batch")
	}
	if err := j.Append([]usage.Event{observation(1), observation(3)}); err == nil {
		t.Fatal("partial gap")
	}
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*usage.Event){
		func(e *usage.Event) { e.WorkerID = "other" }, func(e *usage.Event) { e.Environment = "prod" }, func(e *usage.Event) { e.BootID = "different" },
		func(e *usage.Event) { e.Sequence = 3 }, func(e *usage.Event) { e.Sequence = 1 }, func(e *usage.Event) { e.MonotonicMS = 0 },
	} {
		event := observation(2)
		mutate(&event)
		if j.Append([]usage.Event{event}) == nil {
			t.Fatal("accepted invalid event")
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(d, "node", "another"); err == nil {
		t.Fatal("rebound boot")
	}
	files, err := os.ReadDir(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(d+"/"+f.Name(), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(d, "node", "boot"); err == nil {
		t.Fatal("silent corruption")
	}
}

func BenchmarkAppend256(b *testing.B) {
	var j *Journal
	var seq int64
	batch := make([]usage.Event, 256)
	for b.Loop() {
		if seq%32768 == 0 {
			if j != nil {
				j.Close()
			}
			var err error
			j, err = Open(privateDir(b), "node", "boot")
			if err != nil {
				b.Fatal(err)
			}
			seq = 0
		}
		for i := range batch {
			seq++
			batch[i] = observation(seq)
		}
		if err := j.Append(batch); err != nil {
			b.Fatal(err)
		}
	}
	if j != nil {
		j.Close()
	}
}

func TestInterruptedInitialCheckpoint(t *testing.T) {
	t.Parallel()
	for _, size := range []int64{0, 17, -1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			t.Parallel()
			dir := privateDir(t)
			j, err := Open(dir, "node", "boot")
			if err != nil {
				t.Fatal(err)
			}
			batch := []usage.Event{observation(1)}
			j.persist = func(name string, body []byte) error {
				if name != checkpoint {
					t.Fatal(name)
				}
				// Stop the real writer just before its rename.
				if err := j.writeAtomic(staging, body); err != nil {
					t.Fatal(err)
				}
				return os.ErrClosed
			}
			if err := j.Append(batch); !errors.Is(err, errStorage) {
				t.Fatal(err)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatal(entries, err)
			}
			if size >= 0 {
				if err := os.Truncate(dir+"/"+entries[0].Name(), size); err != nil {
					t.Fatal(err)
				}
			}
			if other, err := Open(dir, "node", "other"); err == nil {
				other.Close()
				t.Fatal("foreign boot claimed interrupted checkpoint")
			}
			j, err = Open(dir, "node", "boot")
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			if err := j.Append(batch); err != nil {
				t.Fatal(err)
			}
			sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
			if n, err := j.Flush(t.Context(), sender); n != 1 || err != nil {
				t.Fatal(n, err)
			}
		})
	}
}

func TestFirstAppendCrashBeforeTailCommit(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	batch := []usage.Event{observation(1)}
	c := cursor{First: 1}
	saved := false
	j.persist = func(name string, data []byte) error {
		if name == checkpoint && saved {
			return os.ErrClosed
		}
		err := j.writeAtomic(name, data)
		if name == c.file() && err == nil {
			saved = true
		}
		return err
	}
	if err := j.Append(batch); !errors.Is(err, errStorage) || !saved || j.Close() != nil {
		t.Fatal("simulate first append interruption", err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append(batch); err != nil {
		t.Fatal(err)
	}
	if err := j.root.Remove(c.file()); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(dir, "node", "boot"); !errors.Is(err, errStorage) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatal("accepted loss after exact retry", err)
	}
}

func TestPressureDoesNotOverwriteEvidence(t *testing.T) {
	t.Parallel()
	d := privateDir(t)
	j, err := Open(d, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	for seq := int64(1); seq <= 128; seq++ {
		if err := j.Append([]usage.Event{observation(seq)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(d, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if !errors.Is(j.Append([]usage.Event{observation(129)}), ErrFull) {
		t.Fatal("overwrote queued evidence")
	}
	if err := j.Append([]usage.Event{observation(1)}); err != nil {
		t.Fatal("lost first receipt", err)
	}
	if n, err := j.Flush(t.Context(), &Sender{worker: "another"}); n != 0 || err == nil {
		t.Fatal("accepted alternate sender")
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(d, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	seen := make(chan int64, 129)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var batch []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch) != 1 {
			w.WriteHeader(400)
			return
		}
		select {
		case seen <- batch[0].Sequence:
			w.WriteHeader(204)
		default:
			w.WriteHeader(409)
		}
	})
	if n, err := j.Flush(t.Context(), sender); n != 128 || err != nil || len(seen) != 128 {
		t.Fatal("incomplete pressure recovery", n, err, len(seen))
	}
	for i := range 128 {
		if got := <-seen; got != int64(i+1) {
			t.Fatal("out of order", i+1, got)
		}
	}
}

func TestInvalidBootIDLeavesNoCheckpoint(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	if bad, err := Open(dir, "node", "boot\xff"); !errors.Is(err, errInvalid) {
		if bad != nil {
			bad.Close()
		}
		t.Fatal("invalid UTF-8 boot ID was accepted", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("created a lossy checkpoint", err, entries)
	}
	for range 2 {
		j, err := Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReopenInterruptedStagingAndAcknowledgedDuplicate(t *testing.T) {
	t.Parallel()
	dir := privateDir(t)
	j, err := Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	a, b := []usage.Event{observation(1)}, []usage.Event{observation(2)}
	if err := j.Append(a); err != nil {
		t.Fatal(err)
	}
	name := dir + "/" + cursor{First: 1}.file()
	duplicate, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	sent := make(chan int64, 3)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var rows []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 {
			t.Error("invalid request")
			return
		}
		sent <- rows[0].Sequence
		w.WriteHeader(http.StatusNoContent)
	})
	if n, err := j.Flush(t.Context(), sender); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := j.Append(b); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted write and the last acknowledged unlink lost on crash.
	if err := os.WriteFile(name, duplicate, 0600); err != nil {
		t.Fatal(err)
	}
	// A visible but unsynced checkpoint must not authorize an unlink if
	// recovery itself is interrupted before the directory barrier.
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	disk, e := root.Open(".")
	if e != nil {
		t.Fatal(e)
	}
	retry := &Journal{mu: make(chan struct{}, 1), root: root, lock: disk, ack: j.ack}
	barrier := false
	e = retry.recover(func() error { barrier = true; return errStorage })
	if !barrier || !errors.Is(e, errStorage) {
		t.Fatal("missed checkpoint barrier", e)
	}
	if _, e = os.Stat(name); e != nil {
		t.Fatal("removed original before checkpoint sync", e)
	}
	if e = retry.Close(); e != nil {
		t.Fatal(e)
	}
	if err := os.WriteFile(dir+"/"+staging, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	j, err = Open(dir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, file := range []string{name, dir + "/" + staging} {
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("orphan not cleaned up", err)
		}
	}
	if n, err := j.Flush(t.Context(), sender); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if len(sent) != 2 || <-sent != 1 || <-sent != 2 {
		t.Fatal("lost pending batch or replayed acknowledged one")
	}
}

func TestRejectedOpenPreservesStaging(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"alone", "foreign", "identity", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			dir := privateDir(t)
			boot := "boot"
			if scenario == "identity" || scenario == "unknown" {
				j, err := Open(dir, "node", boot)
				if err != nil {
					t.Fatal(err)
				}
				if err = j.Append([]usage.Event{observation(1)}); err != nil {
					t.Fatal(err)
				}
				if err = j.Close(); err != nil {
					t.Fatal(err)
				}
				if scenario == "identity" {
					boot = "other"
				}
			}
			if scenario == "foreign" || scenario == "unknown" {
				if err := os.WriteFile(dir+"/foreign", []byte("mine"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := dir + "/" + staging
			if err := os.WriteFile(path, []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			if j, err := Open(dir, "node", boot); err == nil {
				j.Close()
				t.Fatal("opened unverified directory")
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "retained" {
				t.Fatal("lost staging", err)
			}
		})
	}
}
