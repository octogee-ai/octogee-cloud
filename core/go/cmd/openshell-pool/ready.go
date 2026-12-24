package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	trust "github.com/octogee-ai/octogee-cloud/core/go/openshelltrust"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Only available on pod loopback, after initialization. Never expose a
// plaintext health endpoint on the client-facing mTLS listener.
const readinessAddr = "127.0.0.1:9444"

func readyHandler(ping func(context.Context) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/ready" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func checkReady(endpoint string) error {
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(endpoint)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("pool is not ready")
	}
	return nil
}

const serviceDNS = "openshell-pool.octogee-openshell-test.svc"

// Trust anchors are operator inputs. Never infer them from the peer chain.
func trustRoots(path string, now time.Time) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("missing trust bundle")
	}
	return trust.ParseRoots(data, now)
}

// Go limits Certificate message bodies to 256 KiB. These TLS 1.3
// handshakes use an empty request context and no TLS entry extensions.
// Count every DER entry as sent, including duplicates ignored by Verify.
func fitsPEMChain(chain [][]byte) bool {
	remaining := (256 << 10) - 1 - 3 // context length and certificate list length
	for _, der := range chain {
		remaining -= 3 + 2 // certificate length and empty extension list length
		if len(der) > remaining {
			return false
		}
		remaining -= len(der)
	}
	return len(chain) > 0
}

func validatePair(pair tls.Certificate, roots *x509.CertPool, host string, usage x509.ExtKeyUsage, now time.Time) error {
	invalid := errors.New("invalid TEST certificate chain")
	if !fitsPEMChain(pair.Certificate) || roots == nil {
		return invalid
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.IsCA || (leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return invalid
	}
	// X.509 validation alone accepts curves unavailable for TLS 1.3.
	if pub, ok := leaf.PublicKey.(*ecdsa.PublicKey); ok {
		switch pub.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
		default:
			return invalid
		}
	}
	opts := x509.VerifyOptions{DNSName: host, CurrentTime: now, Roots: roots, Intermediates: x509.NewCertPool(), KeyUsages: []x509.ExtKeyUsage{usage}}
	for _, der := range pair.Certificate[1:] {
		ca, err := x509.ParseCertificate(der)
		if err != nil {
			return invalid
		}
		opts.Intermediates.AddCert(ca)
	}
	if _, err := leaf.Verify(opts); err != nil {
		return invalid
	}
	return nil
}

// The chart projects the serving keypair and its roots from separate
// Secrets. Keep every file open until all three paths have been checked.
// Atomic symlink swaps cannot recycle an inode while we still hold it.
func servingFiles(open func(string) (*os.File, error), paths ...string) ([][]byte, error) {
	files := make([]*os.File, len(paths))
	for i, path := range paths {
		f, err := open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		files[i] = f
	}
	data := make([][]byte, len(paths))
	for i, f := range files {
		pinned, err := f.Stat()
		if err != nil || !pinned.Mode().IsRegular() {
			return nil, errors.New("invalid serving file")
		}
		current, err := os.Stat(paths[i])
		if err != nil {
			return nil, err
		}
		if !os.SameFile(current, pinned) {
			return nil, os.ErrNotExist // previous generation was withdrawn
		}
		data[i], err = io.ReadAll(f)
		if err != nil {
			return nil, err
		}
	}
	return data, nil
}

func (c *config) loadServingTLS(open func(string) (*os.File, error)) (tls.Certificate, error) {
	paths := []string{c.ServerCert, c.ServerKey}
	if c.Listen == podListen {
		paths = append(paths, c.ServerCA)
	}
	for range 3 {
		files, err := servingFiles(open, paths...)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			break
		}
		pair, err := tls.X509KeyPair(files[0], files[1])
		if err != nil || !fitsPEMChain(pair.Certificate) {
			return tls.Certificate{}, errors.New("invalid server key pair")
		}
		if c.Listen == podListen {
			c.serverRoots = files[2]
		}
		return pair, nil
	}
	return tls.Certificate{}, errors.New("invalid serving credentials")
}

// Readiness covers the shared serving identity only.
func (c config) validatePodTLS(server tls.Certificate, now time.Time) error {
	roots, err := trust.ParseRoots(c.serverRoots, now)
	if err != nil || validatePair(server, roots, serviceDNS, x509.ExtKeyUsageServerAuth, now) != nil {
		return errors.New("invalid pod serving identity")
	}
	if _, err := trust.ParseRoots(c.clientRoots, now); err != nil {
		return errors.New("invalid controller client CA")
	}
	return nil
}

// Only PID 1 calls this on the controller's private tmpfs. A container
// restart keeps the pod volume, including files left by SIGKILL.
const snapshotDirectory = "openshell-controller-credentials"

func clearSnapshots(tmp string) error {
	return os.RemoveAll(filepath.Join(tmp, snapshotDirectory))
}

func freshSnapshots(tmp string) (string, error) {
	root := filepath.Join(tmp, snapshotDirectory)
	if err := clearSnapshots(tmp); err != nil {
		return "", err
	}
	return root, os.Mkdir(root, 0700)
}

// A staged or expired route still needs a chain with overlapping validity.
// Each invocation independently verifies the current time.
func validateRouteFiles(dir string, pair tls.Certificate, now time.Time) error {
	// This constraint cannot change across staged validity windows.
	if !fitsPEMChain(pair.Certificate) {
		return errors.New("invalid worker admin certificate message size")
	}
	if _, err := trustRoots(filepath.Join(dir, "ca.crt"), time.Time{}); err != nil {
		return err
	}
	bundle, err := os.ReadFile(filepath.Join(dir, "admin-ca.crt"))
	if err != nil {
		return err
	}
	roots, err := trust.ParseRoots(bundle, time.Time{})
	if err != nil {
		return err
	}
	// Try the expected current path before checking other validity windows.
	if validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, now) == nil {
		return nil
	}
	// A path first becomes valid at one of its members' start times.
	// Alternative intermediates do not constrain that path.
	for _, der := range pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		if validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, cert.NotBefore) == nil {
			return nil
		}
	}
	for len(bytes.TrimSpace(bundle)) > 0 {
		block, rest := pem.Decode(bundle)
		if block == nil {
			return errors.New("invalid admin CA bundle")
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return err
		}
		if validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, ca.NotBefore) == nil {
			return nil
		}
		bundle = rest
	}
	return errors.New("invalid worker admin chain")
}

// Kubernetes publishes a whole Secret via one ..data symlink. Open its
// target once per attempt. Plain fixture directories must use regular files.
func readBundle(src string) (map[string][]byte, error) {
	dir := filepath.Join(src, "..data")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		dir = src
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := map[string][]byte{}
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt", "admin-ca.crt"} {
		st, err := root.Lstat(name)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, errors.New("invalid credential file")
		}
		files[name], err = root.ReadFile(name)
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func copyBundle(src, dst string) error {
	for range 3 {
		files, err := readBundle(src)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(dst, name), data, 0400); err != nil {
				return err
			}
		}
		return nil
	}
	return os.ErrNotExist
}

// A mounted Secret may change between CLI calls. Snapshot it into a
// private pod tmpfs and validate exactly the files the CLI will open.
// New versions require a controller restart.
func (c config) snapshotRoutes(root string, now time.Time) error {
	if len(c.AdminPins) != len(c.Routes) {
		return errors.New("missing worker admin pins")
	}
	seen := make(map[string]bool, len(c.Routes))
	for id, route := range c.Routes {
		if route.Gateway != "openshell" {
			return errors.New("invalid worker gateway")
		}
		base, err := os.MkdirTemp(root, "route-")
		if err != nil {
			return errors.New("cannot isolate worker identity")
		}
		sub := filepath.Join("openshell", "gateways", route.Gateway, "mtls")
		dir := filepath.Join(base, sub)
		if os.MkdirAll(dir, 0700) != nil || os.MkdirAll(filepath.Join(base, "openshell", "known_hosts"), 0700) != nil {
			return errors.New("cannot create worker identity directory")
		}
		if err := copyBundle(filepath.Join(route.ClientTLSDir, sub), dir); err != nil {
			return errors.New("cannot snapshot worker credentials")
		}

		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil || len(pair.Certificate) == 0 {
			return errors.New("invalid worker admin identity")
		}
		sum := sha256.Sum256(pair.Certificate[0])
		pin := hex.EncodeToString(sum[:])
		if pin != c.AdminPins[id] || seen[pin] {
			return errors.New("worker admin pin mismatch")
		}
		if err := validateRouteFiles(dir, pair, now); err != nil {
			return err
		}
		seen[pin] = true
		route.ClientTLSDir = base
		check := func(at time.Time) error {
			if _, err := trustRoots(filepath.Join(dir, "ca.crt"), at); err != nil {
				return err
			}
			issuers, err := trustRoots(filepath.Join(dir, "admin-ca.crt"), at)
			if err != nil {
				return err
			}
			current, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
			if err != nil || len(current.Certificate) == 0 || !bytes.Equal(pair.Certificate[0], current.Certificate[0]) {
				return errors.New("worker identity changed")
			}
			return validatePair(current, issuers, "", x509.ExtKeyUsageClientAuth, at)
		}
		route.CredentialCheck = &check
		if err := route.ValidateCredentials(now); err != nil {
			slog.Warn("worker route unavailable", "worker", id)
		}
		c.Routes[id] = route
	}
	return nil
}
