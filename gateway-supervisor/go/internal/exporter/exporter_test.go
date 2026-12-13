package exporter

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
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
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	}
}

func TestExporterOverNetPipe(t *testing.T) {
	hbDir := t.TempDir()
	openclawDir := t.TempDir()

	if err := heartbeat.WriteHeartbeat(hbDir, heartbeat.RunnerHeartbeat{
		Name:      "provisioner",
		Running:   true,
		StartedAt: 1000,
		Restarts:  1,
		Ts:        120,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "system_config.status.json"), []byte(`{"state":"dirty","rejectedCount":3}`), 0o600); err != nil {
		t.Fatal(err)
	}

	handler := NewHandler(Options{
		Dir:         hbDir,
		OpenClawDir: openclawDir,
		Now:         func() int64 { return 123 },
	})

	pl := newPipeListener()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	client := &http.Client{
		Transport: &http.Transport{DialContext: pl.DialContext},
	}

	resp, err := client.Get("http://pipe/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("/healthz = %d %q", resp.StatusCode, string(body))
	}

	mResp, err := client.Get("http://pipe/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mBodyBytes, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	mBody := string(mBodyBytes)
	if mResp.StatusCode != 200 || !strings.Contains(mResp.Header.Get("content-type"), "text/plain; version=0.0.4") {
		t.Fatalf("/metrics status/ct = %d %q", mResp.StatusCode, mResp.Header.Get("content-type"))
	}
	if !strings.Contains(mBody, `octogee_runner_up{runner="provisioner"} 1`) {
		t.Fatalf("missing runner metric: %s", mBody)
	}
	if !strings.Contains(mBody, `octogee_system_config_state{state="dirty"} 1`) {
		t.Fatalf("missing sysconfig metric: %s", mBody)
	}
	if !strings.Contains(mBody, `octogee_system_config_rejected_total 3`) {
		t.Fatalf("missing rejected metric: %s", mBody)
	}

	missResp, err := client.Get("http://pipe/missing")
	if err != nil {
		t.Fatal(err)
	}
	missBody, _ := io.ReadAll(missResp.Body)
	_ = missResp.Body.Close()
	if missResp.StatusCode != 404 || string(missBody) != "not found" {
		t.Fatalf("/missing = %d %q", missResp.StatusCode, string(missBody))
	}

	_ = sysconfig.StateClean
}
