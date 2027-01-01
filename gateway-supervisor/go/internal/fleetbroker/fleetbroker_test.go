package fleetbroker

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "pipe"}
}

func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	}
}

func TestInternalFetchHeadersAndLoopbackGuard(t *testing.T) {
	dir := t.TempDir()
	saPath := filepath.Join(dir, "sa-token")
	if err := os.WriteFile(saPath, []byte("ksa-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := newPipeListener()
	var seenHeaders http.Header
	var seenPath string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenHeaders = r.Header.Clone()
			seenPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}
	env := map[string]string{
		"OCTOGEE_API_SA_TOKEN_PATH": saPath,
		"INTERNAL_SERVICE_KEY":      "internal-secret",
	}

	resp, err := InternalFetch(context.Background(), FetchOptions{
		Method:     http.MethodGet,
		URL:        "http://127.0.0.1:3001/internal/connectors/github/materialize",
		Headers:    map[string]string{InternalServiceKeyHeader: "spoofed"},
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if seenPath != "/internal/connectors/github/materialize" {
		t.Fatalf("path = %s", seenPath)
	}
	if seenHeaders.Get(K8sSATokenHeader) != "ksa-secret" {
		t.Fatalf("sa token = %q", seenHeaders.Get(K8sSATokenHeader))
	}
	if seenHeaders.Get(InternalServiceKeyHeader) != "internal-secret" {
		t.Fatalf("internal key = %q", seenHeaders.Get(InternalServiceKeyHeader))
	}

	resp2, err := InternalFetch(context.Background(), FetchOptions{
		Method:     http.MethodGet,
		URL:        "http://api.github.com/user",
		Headers:    map[string]string{InternalServiceKeyHeader: "spoofed"},
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if seenHeaders.Get(InternalServiceKeyHeader) != "" {
		t.Fatalf("expected internal key stripped on non-loopback origin, got %q", seenHeaders.Get(InternalServiceKeyHeader))
	}

	if err := os.Remove(saPath); err != nil {
		t.Fatal(err)
	}
	_, err = InternalFetch(context.Background(), FetchOptions{
		Method:                http.MethodGet,
		URL:                   "http://127.0.0.1:3001/x",
		RequireProjectedToken: true,
		LookupEnv:             func(k string) string { return env[k] },
		HTTPClient:            httpClient,
	})
	if err == nil || err.Error() != "projected service-account token unavailable" {
		t.Fatalf("expected missing token error, got %v", err)
	}
}

func TestInternalFetchDisallowRedirects(t *testing.T) {
	pl := newPipeListener()
	var requests []string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.URL.Path)
			http.Redirect(w, r, "http://127.0.0.1:3001/other", http.StatusFound)
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}
	_, err := InternalFetch(context.Background(), FetchOptions{
		URL:               "http://127.0.0.1:3001/start",
		DisallowRedirects: true,
		LookupEnv:         func(string) string { return "" },
		HTTPClient:        httpClient,
	})
	if err == nil || len(requests) != 1 {
		t.Fatalf("error = %v after %v, want the redirect refused", err, requests)
	}
}

func TestDefaultHTTPClientAllowsSlowHeadersWithinCallerTimeout(t *testing.T) {
	if defaultHTTPClient.Timeout != 0 {
		t.Fatalf("defaultHTTPClient.Timeout = %v, want 0 so caller context controls long RPCs", defaultHTTPClient.Timeout)
	}
	transport, ok := defaultHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("defaultHTTPClient.Transport = %T, want *http.Transport", defaultHTTPClient.Transport)
	}
	if transport.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0 so multi-minute RPCs are not cut off", transport.ResponseHeaderTimeout)
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", transport.IdleConnTimeout)
	}

	pl := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(40 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = pl.Close()
	})
	clonedTransport := transport.Clone()
	clonedTransport.DialContext = pl.DialContext
	client := &http.Client{
		Timeout:   defaultHTTPClient.Timeout,
		Transport: clonedTransport,
	}
	resp, err := InternalFetch(context.Background(), FetchOptions{
		URL:        "http://broker.local/slow-headers",
		Timeout:    250 * time.Millisecond,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("InternalFetch slow headers failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}
