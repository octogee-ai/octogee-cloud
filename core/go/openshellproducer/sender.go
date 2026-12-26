//go:build darwin || linux

package openshellproducer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	trust "github.com/octogee-ai/octogee-cloud/core/go/openshelltrust"
	"net"
	"net/http"
	"time"
)

const poolHost = "openshell-pool.octogee-openshell-test.svc"

// ValidPeerUID excludes root, the worker/gateway service account and the
// overflow identity shared by otherwise unmapped peers.
func ValidPeerUID(uid uint32) bool {
	return uid != 0 && uid != 59243 && uid != 65534
}

type Sender struct {
	transport *http.Transport
	worker    string
}

// NewSender admits one worker credential and one pinned TEST service.
// Leaf pinning complements normal private CA, SAN and validity checks.
func NewSender(workerID string, caPEM []byte, cert tls.Certificate, serverSHA256 string) (*Sender, error) {
	pool, trustErr := trust.ParseRoots(caPEM, time.Time{})
	pin, err := hex.DecodeString(serverSHA256)
	if !workerIDPattern.MatchString(workerID) || trustErr != nil || len(cert.Certificate) == 0 || cert.PrivateKey == nil || err != nil || len(pin) != sha256.Size || hex.EncodeToString(pin) != serverSHA256 {
		return nil, errors.New("invalid TEST meter identity or trust")
	}
	// A canceled request can leave a dial completing in the background.
	// Bound both stages so it cannot monopolize the only connection slot.
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 4 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, ServerName: poolHost, RootCAs: pool, Certificates: []tls.Certificate{cert},
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.VerifiedChains) == 0 || sha256.Sum256(cs.PeerCertificates[0].Raw) != [sha256.Size]byte(pin) {
					return errors.New("unexpected TEST pool certificate")
				}
				return nil
			},
		},
		DisableCompression: true, MaxResponseHeaderBytes: 8192, MaxConnsPerHost: 1, DisableKeepAlives: true,
	}
	return &Sender{transport: tr, worker: workerID}, nil
}

func (s *Sender) Close() { s.transport.CloseIdleConnections() }

func (s *Sender) send(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+poolHost+":9443/v1/collect", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Direct RoundTrip never follows redirects. No environment proxy,
	// cookies, ambient authentication or server-provided log messages.
	response, err := s.transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("TEST meter delivery unconfirmed")
	}
	defer response.Body.Close()
	// A response can win the transport race with cancellation. Only a
	// definitive acknowledgment takes precedence over the caller's error.
	if response.StatusCode != http.StatusNoContent {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("TEST meter did not acknowledge the batch")
	}
	return nil
}
