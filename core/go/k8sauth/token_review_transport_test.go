package k8sauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type tokenReviewServer struct {
	server     *httptest.Server
	handshakes atomic.Int64
}

func startTokenReviewServer(t *testing.T) *tokenReviewServer {
	t.Helper()
	s := &tokenReviewServer{}
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": map[string]any{
				"authenticated": true,
				"audiences":     []any{TenantBindingAudience},
				"user":          map[string]any{"username": "system:serviceaccount:octogee:gw-a"},
			},
		})
	}))
	s.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.handshakes.Add(1)
		}
	}
	s.server.StartTLS()
	t.Cleanup(s.server.Close)
	return s
}

func (s *tokenReviewServer) caPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.server.Certificate().Raw})
}

func (s *tokenReviewServer) port(t *testing.T) string {
	t.Helper()
	_, port, err := net.SplitHostPort(s.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func distinctServiceAccountJWT(i int) string {
	return "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzeXN0ZW0ifQ.sig" + strconv.Itoa(i)
}

func TestKubernetesTokenReviewerReusesOneConnectionAcrossCacheMisses(t *testing.T) {
	srv := startTokenReviewServer(t)
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenPath, []byte("reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, srv.caPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewer := NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		APIHost: "127.0.0.1", APIPort: srv.port(t), ReviewerTokenPath: tokenPath, CAPath: caPath,
	})
	for i := range 20 {
		res, err := reviewer.Review(context.Background(), distinctServiceAccountJWT(i))
		if err != nil || !res.Authenticated {
			t.Fatalf("review %d: %+v %v", i, res, err)
		}
	}
	if got := srv.handshakes.Load(); got != 1 {
		t.Fatalf("20 cache misses opened %d connections, want 1", got)
	}
}

func unrelatedCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rotated-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestKubernetesTokenReviewerTrustsRotatedCAOnNextReview(t *testing.T) {
	first := startTokenReviewServer(t)
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenPath, []byte("reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, first.caPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewer := NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		APIHost: "127.0.0.1", APIPort: first.port(t), ReviewerTokenPath: tokenPath, CAPath: caPath,
	})
	if _, err := reviewer.Review(context.Background(), distinctServiceAccountJWT(0)); err != nil {
		t.Fatalf("review under first CA: %v", err)
	}
	if err := os.WriteFile(caPath, unrelatedCAPEM(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewer.Review(context.Background(), distinctServiceAccountJWT(1)); err == nil {
		t.Fatal("review against a server the rotated CA does not sign succeeded")
	}
}

func newLocalTokenReviewer(t *testing.T, srv *tokenReviewServer) *KubernetesTokenReviewer {
	t.Helper()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenPath, []byte("reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, srv.caPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewKubernetesTokenReviewer(KubernetesTokenReviewerOptions{
		APIHost: "127.0.0.1", APIPort: srv.port(t), ReviewerTokenPath: tokenPath, CAPath: caPath,
	})
}

func TestKubernetesTokenReviewerRetriesAReviewDroppedOnAReusedConnection(t *testing.T) {
	srv := startTokenReviewServer(t)
	var requests atomic.Int64
	answer := srv.server.Config.Handler
	srv.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		answer.ServeHTTP(w, r)
	})
	reviewer := newLocalTokenReviewer(t, srv)
	if _, err := reviewer.Review(context.Background(), distinctServiceAccountJWT(0)); err != nil {
		t.Fatalf("first review: %v", err)
	}
	res, err := reviewer.Review(context.Background(), distinctServiceAccountJWT(1))
	if err != nil || !res.Authenticated {
		t.Fatalf("review whose reused connection dropped it: %+v %v", res, err)
	}
}

func TestKubernetesTokenReviewerDropsIdleConnectionsLikeTheDefaultTransport(t *testing.T) {
	srv := startTokenReviewServer(t)
	reviewer := newLocalTokenReviewer(t, srv)
	tr, ok := reviewer.clientForCA(string(srv.caPEM())).Transport.(*http.Transport)
	if !ok {
		t.Fatal("token review client does not use *http.Transport")
	}
	want := http.DefaultTransport.(*http.Transport).IdleConnTimeout
	if tr.IdleConnTimeout != want {
		t.Fatalf("idle connections are kept for %s, want %s", tr.IdleConnTimeout, want)
	}
}
