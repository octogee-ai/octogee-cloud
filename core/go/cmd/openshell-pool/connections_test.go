package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type admissionBackend struct{ service.API }

func (admissionBackend) Command(_ context.Context, c pool.Command) (pool.Result, error) {
	if c.Op != "renew" {
		return pool.Result{}, pool.ErrInvalid
	}
	return pool.Result{}, nil
}
func (admissionBackend) Report(context.Context, usage.Query) (usage.Report, error) {
	return usage.Report{}, nil
}

func TestReportConnectionsLeaveRenewalCapacity(t *testing.T) {
	roots := x509.NewCertPool()
	cfg := config{Environment: "test", Listen: "127.0.0.1:9443"}
	certs := map[string]tls.Certificate{}
	for i, role := range []string{"controller", "reporter", "reporter2", "controller2"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		requireOK(t, err)
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 1)), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		leaf.Subject.CommonName = role
		der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
		requireOK(t, err)
		parsed, err := x509.ParseCertificate(der)
		requireOK(t, err)
		roots.AddCert(parsed)
		certs[role] = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
		p := service.Principal{Role: strings.TrimSuffix(role, "2"), SHA256: fmt.Sprintf("%x", sha256.Sum256(der))}
		if p.Role == "reporter" {
			p.TenantID = role
		}
		cfg.Clients = append(cfg.Clients, p)
	}
	h, err := service.NewHandler(admissionBackend{}, cfg.Clients)
	requireOK(t, err)
	server, err := cfg.server(roots, h)
	requireOK(t, err)
	s := httptest.NewUnstartedServer(server.Handler)
	s.TLS = server.TLSConfig
	s.Config.ErrorLog = server.ErrorLog
	s.Config.ConnState = server.ConnState
	s.Config.ConnContext = server.ConnContext
	// httptest clones its config and supplies a default certificate there.
	fixture := httptest.NewTLSServer(nil)
	s.TLS.Certificates = fixture.TLS.Certificates
	fixture.Close()
	s.StartTLS()
	defer s.Close()
	if os.Getenv("OPENSHELL_TEST_STUCK_CLEANUP") == "handshake" {
		for range maxSockets + 2 {
			raw, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
			requireOK(t, err)
			requireOK(t, raw.SetDeadline(time.Now().Add(time.Second)))
			_, _ = raw.Write([]byte("bad TLS"))
			_, err = raw.Read(make([]byte, 1))
			raw.Close()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("failed handshake retained socket")
			}
		}
	}
	request := func(role string) error {
		tr := s.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig.Certificates = []tls.Certificate{certs[role]}
		t.Cleanup(tr.CloseIdleConnections)
		client := http.Client{Transport: tr, Timeout: 3 * time.Second}
		path, body := "report", `{"tenantId":"owner","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`
		body = strings.Replace(body, "owner", role, 1)
		if strings.HasPrefix(role, "controller") {
			path, body = "command", `{"op":"renew"}`
		}
		res, err := client.Post(s.URL+"/v1/"+path, "application/json", strings.NewReader(body))
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			return err
		}
		if res.StatusCode != 200 {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	}
	for range maxPerReporter {
		requireOK(t, request("reporter"))
	}
	if err := request("reporter"); err == nil {
		t.Fatal("excess persistent reporting connection admitted")
	}
	if err := request("reporter2"); err != nil {
		t.Fatal("unrelated tenant rejected", err)
	}
	// An idle TLS client sends no HTTP bytes. With the reporter budget
	// full, the server must close it before the first-request timeout.
	idle := s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	idle.Certificates = []tls.Certificate{certs["reporter"]}
	for range maxSockets {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", s.Listener.Addr().String(), idle)
		requireOK(t, err)
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1))
		c.Close()
		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("idle TLS connection kept a slot", err)
		}
	}
	for range maxPerPin {
		if err := request("controller"); err != nil {
			t.Fatal("renewal rejected", err)
		}
	}
	if err := request("controller"); err == nil {
		t.Fatal("excess controller connection admitted")
	}
	if err := request("controller2"); err != nil {
		t.Fatal("second controller rejected", err)
	}
}

func TestRotationSharesRoleBudgetAndReleasesOnClose(t *testing.T) {
	first, second, third := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	l := newConnectionLimits([]service.Principal{
		{Role: "reporter", TenantID: "a", SHA256: fmt.Sprintf("%x", first)},
		{Role: "reporter", TenantID: "b", SHA256: fmt.Sprintf("%x", second)},
		{Role: "reporter", TenantID: "c", SHA256: fmt.Sprintf("%x", third)},
	})
	open := func() net.Conn {
		c, peer := net.Pipe()
		t.Cleanup(func() { l.state(c, http.StateClosed); c.Close(); peer.Close() })
		l.state(c, http.StateNew)
		return c
	}
	var previous net.Conn
	for _, pin := range []string{first, second} {
		for range maxPerReporter {
			previous = open()
			requireOK(t, l.admit(previous, pin, time.Now().Add(time.Hour)))
		}
	}
	next := open()
	if l.admit(next, third, time.Now().Add(time.Hour)) == nil {
		t.Fatal("rotation bypassed role budget")
	}
	l.state(previous, http.StateClosed)
	if l.admit(next, third, time.Now().Add(time.Hour)) == nil {
		t.Fatal("rejected session acquired released slot")
	}
	next = open()
	if err := l.admit(next, third, time.Now().Add(time.Hour)); err != nil {
		t.Fatal("closed connection kept a slot", err)
	}
	l.expireFirst(next, l.sockets[next])
	if l.beginRequest(next) {
		t.Fatal("expired first request dispatched")
	}

}

func TestOwnerComponentsRemainDistinct(t *testing.T) {
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	l := newConnectionLimits([]service.Principal{
		{Role: "worker", TenantID: "a", WorkerID: "bc", SHA256: fmt.Sprintf("%x", a)},
		{Role: "worker", TenantID: "ab", WorkerID: "c", SHA256: fmt.Sprintf("%x", b)},
	})
	if l.owners[a] == l.owners[b] {
		t.Fatal("owner component collision")
	}
}

func TestWorkerRotationPreservesOtherWorkers(t *testing.T) {
	var clients []service.Principal
	var keys []string
	for i, id := range []string{"worker", "worker", "other"} {
		key := strings.Repeat(string(rune('a'+i)), 32)
		clients = append(clients, service.Principal{Role: "worker", WorkerID: id, SHA256: fmt.Sprintf("%x", key)})
		keys = append(keys, key)
	}
	l := newConnectionLimits(clients)
	admit := func(key string) error {
		c, peer := net.Pipe()
		t.Cleanup(func() { l.state(c, http.StateClosed); c.Close(); peer.Close() })
		l.state(c, http.StateNew)
		return l.admit(c, key, time.Now().Add(time.Hour))
	}
	for i := range maxPerPin {
		requireOK(t, admit(keys[i%2]))
	}
	if admit(keys[1]) == nil {
		t.Fatal("worker evaded cap during rotation")
	}
	requireOK(t, admit(keys[2]))
}

func TestIdentityBudgetStartsAfterHandshakeAndExpires(t *testing.T) {
	peer := &x509.Certificate{Raw: []byte("verifier"), NotAfter: time.Now().Add(time.Hour)}
	issuer := &x509.Certificate{NotAfter: time.Now().Add(300 * time.Millisecond)}
	pin := fmt.Sprintf("%x", sha256.Sum256(peer.Raw))
	replacement := strings.Repeat("r", 32)
	l := newConnectionLimits([]service.Principal{{SHA256: pin, Role: "verifier"}, {SHA256: fmt.Sprintf("%x", replacement), Role: "verifier"}})
	state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{peer}, VerifiedChains: [][]*x509.Certificate{{peer, issuer}}}
	open := func() (net.Conn, net.Conn) {
		c, other := net.Pipe()
		t.Cleanup(func() { l.state(c, http.StateClosed); c.Close(); other.Close() })
		l.state(c, http.StateNew)
		return c, other
	}
	c, _ := open()
	if err := l.authenticate(c, state); err == nil || l.sockets[c].pin != "" {
		t.Fatal("charged quota before key proof")
	}
	state.HandshakeComplete = true
	var first, reader net.Conn
	for range maxPerPin {
		conn, peer := open()
		if first == nil {
			first, reader = conn, peer
		}
		requireOK(t, l.authenticate(conn, state))
	}
	if err := l.admit(c, replacement, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("exceeded verifier budget")
	}
	reader.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := reader.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("idle connection survived issuer expiry", err)
	}
	if l.beginRequest(first) {
		t.Fatal("expired lease remained dispatchable")
	}
	l.state(first, http.StateClosed)
	c, _ = open()
	if err := l.admit(c, replacement, time.Now().Add(time.Hour)); err != nil {
		t.Fatal("replacement blocked after expiry", err)
	}
}

func requireOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
