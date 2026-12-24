package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnlyPrivateTESTListener(t *testing.T) {
	for _, v := range []struct {
		environment, listen string
		allowed             bool
	}{
		{"test", "127.0.0.1:9443", true},
		{"test", "10.1.1.1:9443", true},
		{"prod", "127.0.0.1:9443", false},
		{"test", "0.0.0.0:9443", false},
		{"test", "[::]:9443", false},
		{"test", "example.com:9443", false},
		{"test", "8.8.8.8:9443", false},
		{"test", "10.1.1.1:0", false},
	} {
		cfg := config{Environment: v.environment, Listen: v.listen}
		s, err := cfg.server(x509.NewCertPool(), http.NotFoundHandler())
		if (err == nil) != v.allowed {
			t.Fatalf("%+v err %v", v, err)
		}
		if err == nil && (s.TLSConfig.ClientAuth != tls.RequireAndVerifyClientCert || s.TLSConfig.MinVersion < tls.VersionTLS13 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0) {
			t.Fatal("listener lacks mutual TLS or deadlines")
		}
	}
}

func TestDatabaseRequiresVerifiedRemoteTLS(t *testing.T) {
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGDATABASE", "ambient")
	for _, v := range []struct {
		url string
		ok  bool
	}{
		{"postgresql://db.example.com/test", false},
		{"postgresql://db.example.com?sslmode=verify-full", false},
		{"postgresql://db.example.com/?sslmode=verify-full", false},
		{"postgresql://db.example.com/test?dbname=other&sslmode=verify-full", false},
		{"postgresql:///?host=/var/run/postgresql&sslmode=disable", false},
		{"postgresql://db.example.com/test?sslmode=disable", false},
		{"postgresql://db.example.com/test?sslmode=disable&sslmode=verify-full", false},
		{"postgresql://db.example.com/test?sslmode=require", false},
		{"postgresql://db.example.com/test?sslmode=verify-full", true},
		{"postgresql:///test?host=/var/run/postgresql&sslmode=disable", true},
	} {
		_, err := databaseConfig(v.url)
		if (err == nil) != v.ok {
			t.Fatalf("%s got %v", v.url, err)
		}
	}
}

func TestStartupFailsOnAmbiguousPinsBeforeOpeningResources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	pin := strings.Repeat("a", 64)
	cfg := `{"environment":"test","routes":{"node":{}},"clients":[{"role":"controller","sha256":"` + pin + `"},{"role":"verifier","sha256":"` + pin + `"}]}`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(path); err == nil {
		t.Fatal("ambiguous principals were accepted at startup")
	}
}

func TestMissingConfigNeedsNoWritableVolume(t *testing.T) {
	t.Setenv("POD_IP", "")
	dir := t.TempDir()
	if err := runController(t.Context(), filepath.Join(dir, "missing"), filepath.Join(dir, "absent-tmpfs")); err == nil || err.Error() != "cannot open configuration" {
		t.Fatal(err)
	}
}

func TestFailedStartupClearsKilledControllerSnapshots(t *testing.T) {
	tmp := t.TempDir()
	root, err := freshSnapshots(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tls.key"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tmp, "config")
	cfg := `{"environment":"test","routes":{"node":{}},"clients":[{"role":"controller","sha256":"` + strings.Repeat("a", 64) + `"}],"listen":"` + podListen + `"}`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runController(t.Context(), path, tmp); err == nil || err.Error() != "invalid client CA" {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("stale snapshot", err)
	}
}

func TestPodModeCannotUseLiteralAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(listen, fields string) error {
		cfg := `{"environment":"test","routes":{"node":{}},"clients":[{"role":"controller","sha256":"` + strings.Repeat("a", 64) + `"}],"listen":"` + listen + `"` + fields + `}`
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := readConfig(path)
		return err
	}
	const addr = "10.117.1.5:9443"
	t.Setenv("POD_IP", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if err := write(addr, ""); err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{`,"adminPins":{}`, `,"projectId":"example-test"`, `,"serverCA":"root.pem"`} {
		if write(addr, fields) == nil {
			t.Fatal("accepted pod fields with literal listener", fields)
		}
	}
	t.Setenv("POD_IP", "10.117.1.5")
	if write(addr, "") == nil {
		t.Fatal("accepted literal listener in pod")
	}
	if err := write(podListen, ""); err != nil {
		t.Fatal(err)
	}
}

func TestPodListenerRequiresDownwardPrivateIPv4(t *testing.T) {
	for _, ip := range []string{"", "127.0.0.1", "0.0.0.0", "169.254.169.254", "8.8.8.8", "[fd00::1]", "10.117.1.5:9443", "10.117.1.5"} {
		t.Setenv("POD_IP", ip)
		cfg := config{Environment: "test", Listen: "${POD_IP}:9443"}
		server, err := cfg.server(x509.NewCertPool(), http.NotFoundHandler())
		if ip == "10.117.1.5" {
			if err != nil || server.Addr != "10.117.1.5:9443" {
				t.Fatal(server, err)
			}
		} else if err == nil {
			t.Fatalf("unexpected listener on %q", ip)
		}
	}
}

func TestReadinessRequiresDatabaseAndRejectsRedirects(t *testing.T) {
	var healthy atomic.Bool
	mux := http.NewServeMux()
	mux.Handle("/ready", readyHandler(func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok || !healthy.Load() {
			return errors.New("internal detail")
		}
		return nil
	}))
	mux.Handle("/redirect", http.RedirectHandler("/ready", http.StatusTemporaryRedirect))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if checkReady(srv.URL+"/ready") == nil {
		t.Fatal("reported ready with an unavailable database")
	}
	healthy.Store(true)
	if err := checkReady(srv.URL + "/ready"); err != nil {
		t.Fatal(err)
	}
	if checkReady(srv.URL+"/redirect") == nil {
		t.Fatal("accepted a redirect")
	}
}

func TestPodDatabaseScope(t *testing.T) {
	const good = "postgresql://openshell_pool_app:fixture@/openshell_pool_test?host=/cloudsql/example-test:us-central1:octogee-platform-test&sslmode=disable"
	if _, err := (config{Listen: podListen, ProjectID: "example-test"}).database(good); err != nil {
		t.Fatalf("rejected dedicated TEST socket: %v", err)
	}
	for _, project := range []string{"", "example-prod", "other-test"} {
		if _, err := (config{Listen: podListen, ProjectID: project}).database(good); err == nil {
			t.Error("unexpected project accepted")
		}
	}
	for _, url := range []string{
		strings.Replace(good, "openshell_pool_test", "postgres", 1),
		strings.Replace(good, "openshell_pool_app", "postgres", 1),
		strings.Replace(good, "platform-test", "other", 1),
		strings.Replace(good, "platform-test&", "platform-test,/other&", 1),
		strings.Replace(good, "platform-test&", "platform-test,db.example&", 1),
		good + "&port=6543",
		good + "&options=-crole%3Dpostgres",
		"postgresql://openshell_pool_app@db.example/openshell_pool_test?sslmode=verify-full",
	} {
		if _, err := (config{Listen: podListen, ProjectID: "example-test"}).database(url); err == nil {
			t.Error("accepted a database outside the pod contract")
		}
	}
}

func TestFreshSnapshotsDiscardOnlyAbandonedControllerFiles(t *testing.T) {
	tmp := t.TempDir()
	root, err := freshSnapshots(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "stale"), filepath.Join(tmp, "other")} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := freshSnapshots(tmp); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) > 0 {
		t.Fatal(files, err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "other")); err != nil {
		t.Fatal(err)
	}
}

var _ = map[worker.Config]bool{}

func TestReadOneSecretGeneration(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "v1"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt", "admin-ca.crt"} {
		if err := os.WriteFile(filepath.Join(dir, "v1", name), []byte("v1"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("v1", filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	files, err := readBundle(dir)
	if err != nil || len(files) != 4 {
		t.Fatal(err)
	}
	for k, v := range files {
		if string(v) != "v1" {
			t.Fatal(k)
		}
	}
}

func TestPodCertificateReadiness(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(2), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(24 * time.Hour)}
	root.Subject.CommonName = "test root"
	issue := func(c, parent *x509.Certificate, signer *ecdsa.PrivateKey, k *ecdsa.PrivateKey) *x509.Certificate {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, c, parent, &k.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return leaf
	}
	root = issue(root, root, key, key)
	t.Run("serving projections rotate between keypair and CA", func(t *testing.T) {
		server, roots := t.TempDir(), t.TempDir()
		cfg := config{Listen: podListen, ServerCert: filepath.Join(server, "tls.crt"),
			ServerKey: filepath.Join(server, "tls.key"), ServerCA: filepath.Join(roots, "ca.crt"),
			clientRoots: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})}
		for _, dir := range []string{server, roots} {
			requireOK(t, os.Symlink("v1", filepath.Join(dir, "..data")))
			requireOK(t, os.Symlink("v2", filepath.Join(dir, "..next")))
		}
		for _, path := range []string{cfg.ServerCert, cfg.ServerKey, cfg.ServerCA} {
			requireOK(t, os.Symlink(filepath.Join("..data", filepath.Base(path)), path))
		}
		for i, version := range []string{"v1", "v2"} {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			requireOK(t, err)
			issuer := &x509.Certificate{SerialNumber: big.NewInt(int64(30 + i)), IsCA: true, BasicConstraintsValid: true,
				KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(2 * time.Hour)}
			ca := issue(issuer, issuer, k, k)
			leaf := issue(&x509.Certificate{SerialNumber: big.NewInt(int64(40 + i)), NotBefore: now, NotAfter: now.Add(time.Hour),
				DNSNames: []string{serviceDNS}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, ca, k, k)
			private, err := x509.MarshalECPrivateKey(k)
			requireOK(t, err)
			for path, der := range map[string][]byte{cfg.ServerCert: leaf.Raw, cfg.ServerKey: private, cfg.ServerCA: ca.Raw} {
				dir := filepath.Join(filepath.Dir(path), version)
				requireOK(t, os.MkdirAll(dir, 0700))
				kind := "CERTIFICATE"
				if path == cfg.ServerKey {
					kind = "EC PRIVATE KEY"
				}
				requireOK(t, os.WriteFile(filepath.Join(dir, filepath.Base(path)), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600))
			}
		}
		rotated := false
		pair, err := cfg.loadServingTLS(func(path string) (*os.File, error) {
			if path == cfg.ServerCA && !rotated {
				for _, dir := range []string{server, roots} {
					requireOK(t, os.Rename(filepath.Join(dir, "..next"), filepath.Join(dir, "..data")))
				}
				rotated = true
			}
			return os.Open(path)
		})
		requireOK(t, err)
		requireOK(t, cfg.validatePodTLS(pair, now))
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		requireOK(t, err)
		if !rotated || leaf.SerialNumber.Int64() != 41 {
			t.Fatal("did not reload the complete serving identity")
		}
	})
	t.Run("snapshot rotation and route expiry", func(t *testing.T) {
		cfg := config{Routes: map[string]worker.Config{}, AdminPins: map[string]string{}}
		encodedKey, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		mount := t.TempDir()
		for i, id := range []string{"first", "second"} {
			route := worker.Config{Gateway: "openshell", ClientTLSDir: filepath.Join(mount, id)}
			cfg.Routes[id] = route
			dir := filepath.Join(route.ClientTLSDir, "openshell/gateways/openshell/mtls")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			start := now.Add(-time.Hour)
			if id == "second" {
				start = now.Add(30 * time.Minute)
			}
			leaf := issue(&x509.Certificate{SerialNumber: big.NewInt(int64(10 + i)), NotBefore: start, NotAfter: now.Add(time.Duration(i+1) * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, root, key, key)
			cfg.AdminPins[id] = fmt.Sprintf("%x", sha256.Sum256(leaf.Raw))
			for name, raw := range map[string][]byte{"tls.crt": leaf.Raw, "ca.crt": root.Raw, "admin-ca.crt": root.Raw, "tls.key": encodedKey} {
				kind := "CERTIFICATE"
				if name == "tls.key" {
					kind = "EC PRIVATE KEY"
				}
				if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: raw}), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := cfg.snapshotRoutes(t.TempDir(), now); err != nil {
			t.Fatal(err)
		}
		if cfg.Routes["first"].ValidateCredentials(now) != nil || cfg.Routes["second"].ValidateCredentials(now) == nil ||
			cfg.Routes["second"].ValidateCredentials(now.Add(30*time.Minute)) != nil {
			t.Fatal("staged worker was not isolated until its validity window")
		}
		// Simulate Secret rotation between queuing and the first invocation.
		leaf := "openshell/gateways/openshell/mtls/tls.crt"
		replacement, err := os.ReadFile(filepath.Join(mount, "second", leaf))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mount, "first", leaf), replacement, 0600); err != nil {
			t.Fatal(err)
		}
		first := cfg.Routes["first"]
		snap, err := os.ReadFile(filepath.Join(first.ClientTLSDir, leaf))
		if err != nil || string(snap) == string(replacement) || first.ValidateCredentials(now) != nil {
			t.Fatal("queued route followed new Secret", err)
		}
		later := now.Add(90 * time.Minute)
		if first.ValidateCredentials(later) == nil || cfg.Routes["second"].ValidateCredentials(later) != nil {
			t.Fatal("expiry was not isolated")
		}
		cfg.ServerCA = filepath.Join(mount, "first", "openshell/gateways/openshell/mtls/ca.crt")
		cfg.ClientCA = filepath.Join(mount, "client.crt")
		cfg.serverRoots, err = os.ReadFile(cfg.ServerCA)
		if err != nil {
			t.Fatal(err)
		}
		short := *root
		short.NotAfter = now.Add(2 * time.Hour)
		shortRoot := issue(&short, &short, key, key)
		cfg.clientRoots = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: shortRoot.Raw})
		if err := os.WriteFile(cfg.ClientCA, cfg.serverRoots, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ServerCA, []byte("rotated"), 0600); err != nil {
			t.Fatal(err)
		}
		server := issue(&x509.Certificate{SerialNumber: big.NewInt(15), NotBefore: now, NotAfter: now.Add(3 * time.Hour), DNSNames: []string{serviceDNS}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, root, key, key)
		if err := cfg.validatePodTLS(tls.Certificate{Certificate: [][]byte{server.Raw}}, now.Add(150*time.Minute)); err == nil {
			t.Fatal("expired loaded roots accepted")
		}
		if err := cfg.validatePodTLS(tls.Certificate{Certificate: [][]byte{server.Raw}}, later); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("invalid route trust", func(t *testing.T) {
		dir := t.TempDir()
		client := issue(&x509.Certificate{SerialNumber: big.NewInt(23), NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(-time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, root, key, key)
		pair := tls.Certificate{Certificate: [][]byte{client.Raw}}
		write := func(file string, data []byte) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})
		write("admin-ca.crt", ca)
		write("ca.crt", append([]byte("-----BEGIN CERTIFICATE-----\nbroken\n"), ca...))
		if validateRouteFiles(dir, pair, now) == nil {
			t.Fatal("accepted malformed CA")
		}
		write("ca.crt", ca)
		if err := validateRouteFiles(dir, pair, now); err != nil {
			t.Fatal("expired but structurally valid route", err)
		}
		write("admin-ca.crt", append(append([]byte{}, ca...), []byte("# invalid suffix")...))
		if validateRouteFiles(dir, pair, now) == nil {
			t.Fatal("accepted trailing admin CA text")
		}
		write("admin-ca.crt", ca)
		future := *root
		future.NotBefore = now.Add(time.Hour)
		future.SerialNumber = big.NewInt(25)
		staged := issue(&future, &future, key, key)
		if err := validateRouteFiles(dir, tls.Certificate{Certificate: [][]byte{client.Raw, staged.Raw}}, now); err != nil {
			t.Fatal("historical chain lost during rotation", err)
		}
		current := issue(&x509.Certificate{SerialNumber: big.NewInt(24), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, root, key, key)
		if err := validateRouteFiles(dir, tls.Certificate{Certificate: [][]byte{current.Raw, staged.Raw}}, now); err != nil {
			t.Fatal("staged issuer prevented current route", err)
		}
		disjoint := issue(&x509.Certificate{SerialNumber: big.NewInt(26), NotBefore: now.Add(25 * time.Hour), NotAfter: now.Add(26 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, root, key, key)
		if validateRouteFiles(dir, tls.Certificate{Certificate: [][]byte{disjoint.Raw}}, now) == nil {
			t.Fatal("accepted a future leaf with no overlap with its issuer")
		}
		other := *root
		other.RawSubject = nil
		other.Subject.CommonName = "other"
		write("admin-ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issue(&other, &other, key, key).Raw}))
		if validateRouteFiles(dir, pair, now) == nil {
			t.Fatal("accepted unrelated admin CA")
		}
	})
	roots := x509.NewCertPool()
	roots.AddCert(root)
	issuer := *root
	issuer.Subject.CommonName = "test issuer"
	issuer.RawSubject = nil
	issuer.SerialNumber = big.NewInt(3)
	intermediateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer.SubjectKeyId = nil
	intermediate := issue(&issuer, root, key, intermediateKey)
	t.Run("repeated intermediates exceed TLS message limit", func(t *testing.T) {
		leaf := issue(&x509.Certificate{SerialNumber: big.NewInt(51), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			DNSNames: []string{serviceDNS}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}, intermediate, intermediateKey, key)
		encode := func(der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}) }
		ca := encode(root.Raw)
		dir := t.TempDir()
		cfg := config{Listen: podListen, ServerCert: filepath.Join(dir, "tls.crt"), ServerKey: filepath.Join(dir, "tls.key"), ServerCA: filepath.Join(dir, "ca.crt"), clientRoots: ca}
		private, err := x509.MarshalECPrivateKey(key)
		requireOK(t, err)
		requireOK(t, os.WriteFile(cfg.ServerKey, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}), 0600))
		requireOK(t, os.WriteFile(cfg.ServerCA, ca, 0600))
		requireOK(t, os.WriteFile(filepath.Join(dir, "admin-ca.crt"), ca, 0600))
		// Both chains verify to the same issuer. The extra copy crosses the
		// wire limit only when the per-certificate framing is included.
		copies := ((256 << 10) - 4 - 5 - len(leaf.Raw)) / (len(intermediate.Raw) + 5)
		chain := append(encode(leaf.Raw), bytes.Repeat(encode(intermediate.Raw), copies)...)
		requireOK(t, os.WriteFile(cfg.ServerCert, chain, 0600))
		pair, err := cfg.loadServingTLS(os.Open)
		requireOK(t, err)
		requireOK(t, cfg.validatePodTLS(pair, now))
		requireOK(t, validateRouteFiles(dir, pair, now))
		requireOK(t, os.WriteFile(cfg.ServerCert, append(chain, encode(intermediate.Raw)...), 0600))
		pair, err = tls.LoadX509KeyPair(cfg.ServerCert, cfg.ServerKey)
		requireOK(t, err)
		if cfg.validatePodTLS(pair, now) == nil {
			t.Error("oversized serving chain passed readiness")
		}
		if _, err := cfg.loadServingTLS(os.Open); err == nil {
			t.Error("loaded oversized serving chain")
		}
		if validateRouteFiles(dir, pair, now) == nil {
			t.Error("accepted oversized worker client chain")
		}
	})
	t.Run("unsupported TLS curve", func(t *testing.T) {
		unsupported, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := issue(&x509.Certificate{SerialNumber: big.NewInt(5), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), DNSNames: []string{serviceDNS}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, root, key, unsupported)
		if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: serviceDNS, CurrentTime: now}); err != nil {
			t.Fatal(err)
		}
		if validatePair(tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: unsupported}, roots, serviceDNS, x509.ExtKeyUsageServerAuth, now) == nil {
			t.Fatal("accepted unsupported TLS signing key")
		}
	})
	for _, tc := range []struct {
		name, host string
		usage      x509.ExtKeyUsage
		ok         bool
	}{
		{"usable", serviceDNS, x509.ExtKeyUsageServerAuth, true},
		{"missing SAN", "", x509.ExtKeyUsageServerAuth, false},
		{"wrong name", "other.test", x509.ExtKeyUsageServerAuth, false},
		{"client only", serviceDNS, x509.ExtKeyUsageClientAuth, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{tc.usage}}
			if tc.host != "" {
				c.DNSNames = []string{tc.host}
			}
			leaf := issue(c, intermediate, intermediateKey, key)
			pair := tls.Certificate{Certificate: [][]byte{leaf.Raw}}
			check := func(at time.Time) error { return validatePair(pair, roots, serviceDNS, x509.ExtKeyUsageServerAuth, at) }
			if check(now) == nil {
				t.Fatal("accepted missing intermediate")
			}
			pair.Certificate = append(pair.Certificate, intermediate.Raw)
			if err := check(now); (err == nil) != tc.ok {
				t.Fatal("wrong readiness result", err)
			}
			for _, at := range []time.Time{now.Add(-2 * time.Hour), now.Add(2 * time.Hour)} {
				if check(at) == nil {
					t.Fatal("ready outside serving validity")
				}
			}
		})
	}
}
