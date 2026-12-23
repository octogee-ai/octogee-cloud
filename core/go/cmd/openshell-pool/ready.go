package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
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
	return parseRoots(data, now)
}

func parseRoots(data []byte, now time.Time) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	for len(bytes.TrimSpace(data)) > 0 {
		if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("invalid CA prefix")
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("invalid CA bundle")
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !ca.IsCA || (ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0) {
			return nil, errors.New("invalid trust anchor")
		}
		if now.IsZero() || (!now.Before(ca.NotBefore) && now.Before(ca.NotAfter)) {
			pool.AddCert(ca)
		}
		data = rest
	}
	if len(pool.Subjects()) == 0 {
		return nil, errors.New("no current trust anchor")
	}
	return pool, nil
}

func validatePair(pair tls.Certificate, roots *x509.CertPool, host string, usage x509.ExtKeyUsage, now time.Time) error {
	invalid := errors.New("invalid TEST certificate chain")
	if len(pair.Certificate) == 0 || roots == nil {
		return invalid
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.IsCA || (leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return invalid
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

// Readiness covers the shared serving identity only.
func (c config) validatePodTLS(server tls.Certificate, now time.Time) error {
	roots, err := parseRoots(c.serverRoots, now)
	if err != nil || validatePair(server, roots, serviceDNS, x509.ExtKeyUsageServerAuth, now) != nil {
		return errors.New("invalid pod serving identity")
	}
	if _, err := parseRoots(c.clientRoots, now); err != nil {
		return errors.New("invalid controller client CA")
	}
	return nil
}

// Only PID 1 calls this on the controller's private tmpfs. A container
// restart keeps the pod volume, including files left by SIGKILL.
func freshSnapshots(tmp string) (string, error) {
	root := filepath.Join(tmp, "openshell-controller-credentials")
	if err := os.RemoveAll(root); err != nil {
		return "", err
	}
	return root, os.Mkdir(root, 0700)
}

// Verify structural trust even for an expired route. Accept only chains
// that were valid at some point, never mismatched issuers or key usages.
func validateRouteFiles(dir string, pair tls.Certificate, now time.Time) error {
	if _, err := trustRoots(filepath.Join(dir, "ca.crt"), time.Time{}); err != nil {
		return err
	}
	bundle, err := os.ReadFile(filepath.Join(dir, "admin-ca.crt"))
	if err != nil {
		return err
	}
	roots, err := parseRoots(bundle, time.Time{})
	if err != nil {
		return err
	}
	// A staged issuer may not be valid yet. Prefer a working current
	// path before testing whether an expired route was once trusted.
	if validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, now) == nil {
		return nil
	}
	var at time.Time
	for _, der := range pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		if cert.NotBefore.After(at) {
			at = cert.NotBefore
		}
	}
	if !at.After(now) && validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, at) == nil {
		return nil
	}
	for len(bytes.TrimSpace(bundle)) > 0 {
		block, rest := pem.Decode(bundle)
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return err
		}
		if !ca.NotBefore.After(now) && validatePair(pair, roots, "", x509.ExtKeyUsageClientAuth, ca.NotBefore) == nil {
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
