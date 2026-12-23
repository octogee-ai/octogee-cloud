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
	pool := x509.NewCertPool()
	for len(bytes.TrimSpace(data)) > 0 {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("invalid CA bundle")
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !ca.IsCA || (ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0) {
			return nil, errors.New("invalid trust anchor")
		}
		if !now.Before(ca.NotBefore) && now.Before(ca.NotAfter) {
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

// Validate the loaded serving identity and the same versioned route files
// that each CLI invocation will open. Keep probes local to the pod.
func (c config) validatePodTLS(server tls.Certificate, now time.Time) error {
	roots, err := trustRoots(c.ServerCA, now)
	if err != nil || validatePair(server, roots, serviceDNS, x509.ExtKeyUsageServerAuth, now) != nil {
		return errors.New("invalid pod serving identity")
	}
	if _, err := trustRoots(c.ClientCA, now); err != nil {
		return errors.New("invalid controller client CA")
	}
	if len(c.AdminPins) != len(c.Routes) {
		return errors.New("missing worker admin pins")
	}
	seen := make(map[string]bool, len(c.Routes))
	for id, route := range c.Routes {
		dir := filepath.Join(route.ClientTLSDir, "openshell", "gateways", route.Gateway, "mtls")
		if _, err := trustRoots(filepath.Join(dir, "ca.crt"), now); err != nil {
			return errors.New("invalid worker server CA")
		}
		issuers, err := trustRoots(filepath.Join(dir, "admin-ca.crt"), now)
		if err != nil {
			return errors.New("invalid worker admin CA")
		}
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil || validatePair(pair, issuers, "", x509.ExtKeyUsageClientAuth, now) != nil {
			return errors.New("invalid worker admin identity")
		}
		sum := sha256.Sum256(pair.Certificate[0])
		pin := hex.EncodeToString(sum[:])
		if pin != c.AdminPins[id] || seen[pin] {
			return errors.New("worker admin pin mismatch")
		}
		seen[pin] = true
	}
	return nil
}
