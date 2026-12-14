package pgstore

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

func databaseCertificate(t *testing.T, names ...string) (tls.Certificate, string) {
	t.Helper()
	now := time.Now()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	ca, err := x509.CreateCertificate(rand.Reader, root, root, public, private)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: root.NotBefore, NotAfter: root.NotAfter}
	der, err := x509.CreateCertificate(rand.Reader, leaf, root, pub, private)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}))
}

// Exercise the actual pgx startup exchange entirely in memory. The address
// selects the transport, while the configured DNS name identifies the server.
func TestPoolServerIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cert, ca := databaseCertificate(t, "db.example.test")
	instance, instanceCA := databaseCertificate(t)
	_, otherCA := databaseCertificate(t)
	for _, tc := range []struct{ name, mode, identity, root, want string }{
		{"DNS over IP", "verify-full", "db.example.test", ca, ""},
		{"instance CA without SAN", "require", "", instanceCA, ""},
		{"other instance CA", "require", "", otherCA, "ca"},
		{"IP without IP SAN", "verify-full", "", ca, "name"},
		{"other identity", "verify-full", "other.example.test", ca, "name"},
		{"untrusted CA", "verify-full", "db.example.test", otherCA, "ca"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"PLATFORM_DB_HOST": "192.0.2.1", "PLATFORM_DB_NAME": "local", "PLATFORM_DB_USER": "fixture", "PLATFORM_DB_PASSWORD": "fixture", "PLATFORM_DB_SSLMODE": tc.mode, "PLATFORM_DB_TLS_SERVER_IDENTITY": tc.identity, "PLATFORM_DB_CA_CERT": tc.root}
			serverCert := cert
			if tc.mode == "require" {
				serverCert = instance
				delete(env, "PLATFORM_DB_CA_CERT")
				env["LLM_BROKER_PLATFORM_DB_CA_FILE"] = instanceCAPath
			}
			settings, err := DatabaseSettingsFromEnvironment(func(key string) string { return env[key] })
			if err != nil {
				t.Fatal(err)
			}
			if tc.mode == "require" {
				if settings.instanceCAFile != instanceCAPath {
					t.Fatal("missing instance CA")
				}
				settings.instanceCAFile = filepath.Join(t.TempDir(), "ca.crt")
				if err := os.WriteFile(settings.instanceCAFile, []byte(tc.root), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			pool, err := NewPool(ctx, settings, "llm-broker")
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			cfg := pool.Config().ConnConfig.Config
			if cfg.TLSConfig == nil || (cfg.TLSConfig.InsecureSkipVerify && (tc.mode == "verify-full" || cfg.TLSConfig.VerifyPeerCertificate == nil)) || len(cfg.Fallbacks) != 0 {
				t.Fatal("expected only verified TLS")
			}
			cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != "192.0.2.1:5432" {
					t.Errorf("dial address = %s", address)
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					deadline, _ := ctx.Deadline()
					server.SetDeadline(deadline)
					start, err := pgproto3.NewBackend(server, server).ReceiveStartupMessage()
					if _, ok := start.(*pgproto3.SSLRequest); err != nil || !ok {
						return
					}
					if _, err := server.Write([]byte{'S'}); err != nil {
						return
					}
					secure := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12})
					if err := secure.Handshake(); err != nil {
						return
					}
					backend := pgproto3.NewBackend(secure, secure)
					if _, err := backend.ReceiveStartupMessage(); err != nil {
						return
					}
					backend.Send(&pgproto3.AuthenticationOk{})
					backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					if backend.Flush() == nil {
						_, _ = backend.Receive()
					}
				}()
				return client, nil
			}
			conn, err := pgconn.ConnectConfig(ctx, &cfg)
			if conn != nil {
				defer conn.Close(ctx)
			}
			var name x509.HostnameError
			var untrusted x509.UnknownAuthorityError
			switch tc.want {
			case "name":
				if !errors.As(err, &name) {
					t.Fatalf("want hostname error, got %v", err)
				}
			case "ca":
				if !errors.As(err, &untrusted) {
					t.Fatalf("want trust error, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestInstanceCARejectsConflicts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	env := map[string]string{"PLATFORM_DB_HOST": "192.0.2.1", "PLATFORM_DB_NAME": "local", "PLATFORM_DB_USER": "fixture", "PLATFORM_DB_PASSWORD": "fixture", "PLATFORM_DB_SSLMODE": "require", "LLM_BROKER_PLATFORM_DB_CA_FILE": instanceCAPath}
	for _, bad := range [][2]string{{"PLATFORM_DB_HOST", "db.example.test"}, {"PLATFORM_DB_SSLMODE", "disable"}, {"PLATFORM_DB_SSLMODE", "verify-full"}, {"PLATFORM_DB_CA_CERT", "conflicting"}, {"PLATFORM_DB_TLS_SERVER_IDENTITY", "db.example.test"}, {"LLM_BROKER_PLATFORM_DB_CA_FILE", "system"}} {
		if _, err := DatabaseSettingsFromEnvironment(func(key string) string {
			if key == bad[0] {
				return bad[1]
			}
			return env[key]
		}); err == nil {
			t.Errorf("accepted unexpected %s=%s", bad[0], bad[1])
		}
	}
	settings, err := DatabaseSettingsFromEnvironment(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	settings.instanceCAFile = filepath.Join(t.TempDir(), "ca.crt")
	_, one := databaseCertificate(t)
	_, two := databaseCertificate(t)
	for _, contents := range []string{"", "invalid", one + two} {
		if contents != "" {
			if err := os.WriteFile(settings.instanceCAFile, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if pool, err := NewPool(t.Context(), settings, "llm-broker"); err == nil {
			pool.Close()
			t.Fatal("accepted absent, invalid or multiple trust anchors")
		}
	}
}
