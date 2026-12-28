package platformstate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

type testAuthority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func issue(t *testing.T, template, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if signer == nil {
		parent, signer = template, key
	}
	template.SerialNumber = big.NewInt(time.Now().UnixNano())
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	return key, der
}

func newAuthority(t *testing.T) testAuthority {
	t.Helper()
	key, der := issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "test ca"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testAuthority{cert, key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

func (a testAuthority) server(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	leaf := &x509.Certificate{Subject: pkix.Name{CommonName: "database"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			leaf.IPAddresses = append(leaf.IPAddresses, ip)
		} else {
			leaf.DNSNames = append(leaf.DNSNames, name)
		}
	}
	key, der := issue(t, leaf, a.cert, a.key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func handshake(t *testing.T, client *tls.Config, server tls.Certificate) error {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{server}})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_ = conn.(*tls.Conn).Handshake()
			conn.Close()
		}
	}()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", listener.Addr().String(), client)
	if err == nil {
		conn.Close()
	}
	return err
}

func TestDatabaseTLSModes(t *testing.T) {
	t.Setenv("PGHOST", "localhost")
	trusted, stranger := newAuthority(t), newAuthority(t)
	const host = "10.0.0.5"
	for name, test := range map[string]struct {
		mode     SSLMode
		ca       string
		identity string
		server   tls.Certificate
		refusal  string
	}{
		"require accepts any certificate":              {mode: SSLRequire, server: stranger.server(t, "elsewhere")},
		"verify-ca ignores the name":                   {mode: SSLVerifyCA, ca: trusted.pem, server: trusted.server(t, "elsewhere")},
		"verify-ca refuses another authority":          {mode: SSLVerifyCA, ca: trusted.pem, server: stranger.server(t, host), refusal: "unknown authority"},
		"verify-full matches an IP address":            {mode: SSLVerifyFull, ca: trusted.pem, server: trusted.server(t, host)},
		"verify-full refuses another address":          {mode: SSLVerifyFull, ca: trusted.pem, server: trusted.server(t, "10.0.0.6"), refusal: "10.0.0.5"},
		"verify-full refuses another authority":        {mode: SSLVerifyFull, ca: trusted.pem, server: stranger.server(t, host), refusal: "unknown authority"},
		"verify-full defaults to the system roots":     {mode: SSLVerifyFull, server: trusted.server(t, host), refusal: "certificate"},
		"a tunnel keeps the original DNS identity":     {mode: SSLVerifyFull, ca: trusted.pem, identity: "db.internal", server: trusted.server(t, "db.internal")},
		"a tunnel refuses the address as the identity": {mode: SSLVerifyFull, ca: trusted.pem, identity: "db.internal", server: trusted.server(t, host), refusal: "db.internal"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := DatabaseSettings{Host: host, Database: "platform", User: "app", Password: "secret", SSLMode: test.mode, CACertificate: test.ca, TLSServerIdentity: test.identity}
			config, err := settings.PoolConfig("test")
			if err != nil {
				t.Fatal(err)
			}
			if len(config.ConnConfig.Fallbacks) != 0 {
				t.Errorf("falls back to %+v", config.ConnConfig.Fallbacks[0])
			}
			err = handshake(t, config.ConnConfig.TLSConfig, test.server)
			if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
				t.Errorf("handshake: %v, want refusal %q", err, test.refusal)
			}
		})
	}
	for _, settings := range []DatabaseSettings{{Host: host, SSLMode: SSLDisable}, {Host: "/var/run/postgresql", SSLMode: SSLVerifyFull}} {
		config, err := settings.PoolConfig("test")
		if err != nil || config.ConnConfig.TLSConfig != nil || len(config.ConnConfig.Fallbacks) != 0 {
			t.Errorf("%s over %s: %+v, %v", settings.SSLMode, settings.Host, config, err)
		}
	}
	if _, err := (DatabaseSettings{Host: host, SSLMode: SSLVerifyFull, CACertificate: "not a certificate"}).PoolConfig("test"); err == nil {
		t.Error("accepted an unreadable CA")
	}
}
