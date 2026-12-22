package main

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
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

// Validate the material actually loaded by the pod. The client CA is
// independent. The last supplied issuer anchors this consistency check,
// while each client still verifies its own trust root and pin.
func validateServingChain(chain []*x509.Certificate, now time.Time) error {
	if len(chain) == 0 || (chain[0].KeyUsage != 0 && chain[0].KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return errors.New("missing TLS signing certificate")
	}
	opts := x509.VerifyOptions{DNSName: serviceDNS, CurrentTime: now, Roots: x509.NewCertPool(), Intermediates: x509.NewCertPool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	opts.Roots.AddCert(chain[len(chain)-1])
	for i := 1; i < len(chain)-1; i++ {
		opts.Intermediates.AddCert(chain[i])
	}
	if _, err := chain[0].Verify(opts); err != nil {
		return errors.New("invalid TEST service certificate or issuer")
	}
	return nil
}
