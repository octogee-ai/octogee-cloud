package chatproxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) waitFor(t *testing.T, want string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		out := b.String()
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, want) {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line containing %q in:\n%s", want, out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mmWSLoggingProxy(logs *lockedBuffer, openUpstream func(context.Context, string) (*ws.Conn, error)) *ChatProxy {
	return NewChatProxy(ProxyConfig{
		GatewayID:      "gw-1",
		MMInternalURL:  "http://mm.internal",
		Logger:         logging.NewLoggerWithWriters("gateway-edge", logging.LevelInfo, logs, logs),
		MMResolver:     func(context.Context, string) (string, error) { return "mm-u1", nil },
		OpenMMUpstream: openUpstream,
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return "https://app.example.com"
			}
			return ""
		},
	})
}

func TestMMWSUpgradeLogsARejectedOrigin(t *testing.T) {
	logs := &lockedBuffer{}
	proxy := mmWSLoggingProxy(logs, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/api/v4/websocket", nil)
	req.Header.Set("Origin", "https://elsewhere.example.com")
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()

	if !proxy.HandleWSUpgrade(rec, req) || rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	line := logs.waitFor(t, "[mm-proxy/ws] rejected origin=https://elsewhere.example.com")
	if !strings.Contains(line, `"WARNING"`) {
		t.Fatalf("rejected origin logged at the wrong level: %s", line)
	}
}

func TestMMWSUpgradeLogsAndRefusesAnInvalidHandshake(t *testing.T) {
	logs := &lockedBuffer{}
	proxy := mmWSLoggingProxy(logs, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/api/v4/websocket", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "not-a-key")
	rec := httptest.NewRecorder()

	if !proxy.HandleWSUpgrade(rec, req) || rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	line := logs.waitFor(t, "[mm-proxy/ws] upgrade failed")
	if !strings.Contains(line, `"WARNING"`) {
		t.Fatalf("upgrade failure logged at the wrong level: %s", line)
	}
}

func TestMMWSBridgeLogsAnUpstreamProtocolError(t *testing.T) {
	browserLn := ws.NewPipeListener()
	defer browserLn.Close()
	upLn := ws.NewPipeListener()
	defer upLn.Close()

	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
			ws.ComputeAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n")
		_, _ = rw.Write([]byte{0xC1, 0x00})
		_ = rw.Flush()
		_, _ = rw.ReadByte()
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	logs := &lockedBuffer{}
	proxy := mmWSLoggingProxy(logs, func(ctx context.Context, url string) (*ws.Conn, error) {
		c, _, err := ws.Dial(ctx, url, ws.DialOptions{DialContext: upLn.DialContext})
		return c, err
	})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !proxy.HandleWSUpgrade(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(browserLn) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/v4/websocket", DialOpts(http.Header{"Origin": []string{"https://app.example.com"}}, browserLn))
	if err != nil {
		t.Fatalf("dial mm proxy: %v", err)
	}
	defer client.Close()
	if err := client.WriteText(`{"seq":1,"action":"authentication_challenge","data":{"token":"mm-tok-1"}}`); err != nil {
		t.Fatal(err)
	}

	line := logs.waitFor(t, "[mm-proxy/ws] upstream error")
	if !strings.Contains(line, `"WARNING"`) {
		t.Fatalf("upstream error logged at the wrong level: %s", line)
	}
	if strings.Contains(logs.String(), "mm-tok-1") {
		t.Fatal("bridge logs carry frame content")
	}
}
