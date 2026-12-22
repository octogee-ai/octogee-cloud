package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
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
	for i, role := range []string{"controller", "reporter"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 1)), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		leaf.Subject.CommonName = role
		der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		roots.AddCert(parsed)
		certs[role] = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
		p := service.Principal{Role: role, SHA256: fmt.Sprintf("%x", sha256.Sum256(der))}
		if role == "reporter" {
			p.TenantID = "owner"
		}
		cfg.Clients = append(cfg.Clients, p)
	}
	h, err := service.NewHandler(admissionBackend{}, cfg.Clients)
	if err != nil {
		t.Fatal(err)
	}
	server, err := cfg.server(roots, h)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(h)
	s.TLS = server.TLSConfig
	s.Config.ConnState = server.ConnState
	// httptest clones its config and supplies a default certificate there.
	fixture := httptest.NewTLSServer(nil)
	s.TLS.Certificates = fixture.TLS.Certificates
	fixture.Close()
	s.StartTLS()
	defer s.Close()
	request := func(role string) error {
		tr := s.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig.Certificates = []tls.Certificate{certs[role]}
		t.Cleanup(tr.CloseIdleConnections)
		client := http.Client{Transport: tr, Timeout: 3 * time.Second}
		path, body := "report", `{"tenantId":"owner","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`
		if role == "controller" {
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
	for range maxPerPin {
		if err := request("reporter"); err != nil {
			t.Fatal(err)
		}
	}
	if err := request("reporter"); err == nil {
		t.Fatal("excess persistent reporting connection admitted")
	}
	if err := request("controller"); err != nil {
		t.Fatal("renewal rejected", err)
	}
}

func TestRotationSharesRoleBudgetAndReleasesOnClose(t *testing.T) {
	first, second := strings.Repeat("a", 32), strings.Repeat("b", 32)
	l := newConnectionLimits([]service.Principal{
		{Role: "reporter", SHA256: fmt.Sprintf("%x", first)},
		{Role: "reporter", SHA256: fmt.Sprintf("%x", second)},
	})
	open := func() net.Conn {
		c, peer := net.Pipe()
		t.Cleanup(func() { c.Close(); peer.Close() })
		l.state(c, http.StateNew)
		return c
	}
	var previous net.Conn
	for range maxPerPin {
		previous = open()
		if err := l.admit(previous, first); err != nil {
			t.Fatal(err)
		}
	}
	next := open()
	if l.admit(next, second) == nil {
		t.Fatal("rotation bypassed role budget")
	}
	l.state(previous, http.StateClosed)
	if err := l.admit(next, second); err != nil {
		t.Fatal("closed connection kept a slot", err)
	}
}
