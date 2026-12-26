// Package openshelltrust reads the private controller and meter CA bundles.
package openshelltrust

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"
)

// ParseRoots rejects leaves in trust bundles. A zero time allows an
// offline historical chain check. TLS handshakes verify current validity.
func ParseRoots(data []byte, now time.Time) (*x509.CertPool, error) {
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
