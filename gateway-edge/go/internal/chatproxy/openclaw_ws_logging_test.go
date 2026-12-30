package chatproxy

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const ocWSTestPath = "/api/g/gw-1/api/openclaw/ws/11111111-1111-4111-8111-111111111111"

type revisionUnavailableBroker struct{ fakeBroker }

func (*revisionUnavailableBroker) RedeemOpenClawWS(context.Context, string, string) (RedeemOutcome, error) {
	return RedeemOutcome{Kind: "revision-unavailable", Reason: "rolling"}, nil
}

func openClawWSLoggingProxyAtLevel(logs *lockedBuffer, level logging.Level, edgeMetrics *metrics.EdgeMetrics, broker RuntimeBroker, upstream func(context.Context, string) (*ws.Conn, bool, error)) *ChatProxy {
	return NewChatProxy(ProxyConfig{
		GatewayID:      "gw-1",
		MMInternalURL:  "http://mm.internal",
		Logger:         logging.NewLoggerWithWriters("gateway-edge", level, logs, logs),
		Metrics:        edgeMetrics,
		RuntimeBroker:  broker,
		OpenOCUpstream: upstream,
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return "https://app.example.com"
			}
			return ""
		},
	})
}

func openClawWSLoggingProxy(logs *lockedBuffer, broker RuntimeBroker, upstream func(context.Context, string) (*ws.Conn, bool, error)) *ChatProxy {
	return openClawWSLoggingProxyAtLevel(logs, logging.LevelInfo, nil, broker, upstream)
}

func openClawWSUpgradeRequest(path, origin string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return req
}

func TestOpenClawWSUpgradeLogsRefusalsBeforeTheUpstream(t *testing.T) {
	alice := &RedeemedOpenClawWS{UID: "u-alice", GatewayID: "gw-1", ExpectedAgentID: "octogee-alice-coach"}
	cases := []struct {
		name   string
		broker RuntimeBroker
		req    *http.Request
		status int
		line   string
		level  string
	}{
		{"rejected origin", &fakeBroker{redeemed: alice}, openClawWSUpgradeRequest(ocWSTestPath, "https://elsewhere.example.com"), http.StatusForbidden, "[proxy] OC WS: rejected origin=https://elsewhere.example.com", "WARNING"},
		{"no ticket", &fakeBroker{redeemed: alice}, openClawWSUpgradeRequest("/api/g/gw-1/api/openclaw/ws/not-a-ticket", "https://app.example.com"), http.StatusUnauthorized, "[proxy] OC WS: no ticket", "WARNING"},
		{"revision unavailable", &revisionUnavailableBroker{}, openClawWSUpgradeRequest(ocWSTestPath, "https://app.example.com"), http.StatusServiceUnavailable, "[proxy] OC WS: revision unavailable (rolling) — refusing with retryable 503", "WARNING"},
		{"another gateway", &fakeBroker{redeemed: &RedeemedOpenClawWS{UID: "u-alice", GatewayID: "gw-2"}}, openClawWSUpgradeRequest(ocWSTestPath, "https://app.example.com"), http.StatusForbidden, "[proxy] OC WS: redeemed gateway does not match the local gateway", "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			proxy := openClawWSLoggingProxy(logs, tc.broker, nil)
			rec := httptest.NewRecorder()
			if !proxy.HandleWSUpgrade(rec, tc.req) || rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			line := logs.waitFor(t, tc.line)
			if !strings.Contains(line, `"`+tc.level+`"`) {
				t.Fatalf("logged at the wrong level, want %s: %s", tc.level, line)
			}
		})
	}
}

func readUntilClosed(c *ws.Conn) {
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
	}
}

func startOpenClawWSLoggingEdge(t *testing.T, logs *lockedBuffer) *ws.PipeListener {
	t.Helper()
	return startOpenClawWSLoggingEdgeWithUpstream(t, logs, readUntilClosed)
}

func startOpenClawWSLoggingEdgeWithUpstream(t *testing.T, logs *lockedBuffer, upstream func(*ws.Conn)) *ws.PipeListener {
	t.Helper()
	ln, _ := startOpenClawWSLoggingEdgeWithUpstreamAtLevel(t, logs, logging.LevelInfo, upstream)
	return ln
}

func startOpenClawWSLoggingEdgeWithUpstreamAtLevel(t *testing.T, logs *lockedBuffer, level logging.Level, upstream func(*ws.Conn)) (*ws.PipeListener, *metrics.EdgeMetrics) {
	t.Helper()
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		upstream(c)
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })

	edgeMetrics := metrics.NewEdgeMetrics()
	proxy := openClawWSLoggingProxyAtLevel(logs, level, edgeMetrics, &fakeBroker{redeemed: &RedeemedOpenClawWS{UID: "u-alice", GatewayID: "gw-1", ExpectedAgentID: "octogee-alice-coach"}},
		func(ctx context.Context, gatewayID string) (*ws.Conn, bool, error) {
			c, _, err := ws.Dial(ctx, "ws://127.0.0.1:18789/", ws.DialOptions{DialContext: upLn.DialContext})
			return c, false, err
		})
	browserLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = browserLn.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !proxy.HandleWSUpgrade(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(browserLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	return browserLn, edgeMetrics
}

func TestOpenClawWSUpgradeLogsAndRefusesAnInvalidHandshake(t *testing.T) {
	logs := &lockedBuffer{}
	browserLn := startOpenClawWSLoggingEdge(t, logs)
	conn, err := browserLn.DialContext(context.Background(), "tcp", "pipe.local")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("GET " + ocWSTestPath + " HTTP/1.1\r\nHost: pipe.local\r\nOrigin: https://app.example.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: not-a-key\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	line := logs.waitFor(t, "[proxy] OC WS: upgrade failed")
	if !strings.Contains(line, `"WARNING"`) {
		t.Fatalf("upgrade failure logged at the wrong level: %s", line)
	}
}

func TestOpenClawWSBridgeLogsADroppedInboundFrameWithoutItsContent(t *testing.T) {
	logs := &lockedBuffer{}
	browserLn := startOpenClawWSLoggingEdge(t, logs)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := ws.Dial(ctx, "ws://pipe.local"+ocWSTestPath, DialOpts(http.Header{"Origin": []string{"https://app.example.com"}}, browserLn))
	if err != nil {
		t.Fatalf("dial openclaw ws: %v", err)
	}
	defer client.Close()
	if err := client.WriteText(`{"type":"req","id":"1","method":"exec.eval","params":{"code":"frame-content-marker"}}`); err != nil {
		t.Fatal(err)
	}

	line := logs.waitFor(t, "[proxy] OC WS: dropped inbound frame uid=u-alice reason=")
	if !strings.Contains(line, `"WARNING"`) {
		t.Fatalf("dropped frame logged at the wrong level: %s", line)
	}
	if strings.Contains(logs.String(), "frame-content-marker") {
		t.Fatal("proxy logs carry frame content")
	}
}

func TestOpenClawWSBridgeLogsFilteredFramesWhenTheConnectionEnds(t *testing.T) {
	sendFiltered := func(c *ws.Conn) {
		_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-other-coach:main","runId":"r-other"}}`)
		_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-other-coach:main","runId":"r-other"}}`)
	}

	t.Run("debug level emits filtered frame summary", func(t *testing.T) {
		logs := &lockedBuffer{}
		browserLn, _ := startOpenClawWSLoggingEdgeWithUpstreamAtLevel(t, logs, logging.LevelDebug, sendFiltered)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, _, err := ws.Dial(ctx, "ws://pipe.local"+ocWSTestPath, DialOpts(http.Header{"Origin": []string{"https://app.example.com"}}, browserLn))
		if err != nil {
			t.Fatalf("dial openclaw ws: %v", err)
		}
		defer client.Close()

		line := logs.waitFor(t, "[proxy] OC WS fan-out filtered frames uid=u-alice window=60000ms counts=")
		if !strings.Contains(line, `"DEBUG"`) || !strings.Contains(line, "=2 (correct per-user routing, not lost messages)") {
			t.Fatalf("filtered frame summary: %s", line)
		}
	})

	t.Run("info level suppresses routine filtered frame summary", func(t *testing.T) {
		logs := &lockedBuffer{}
		browserLn, edgeMetrics := startOpenClawWSLoggingEdgeWithUpstreamAtLevel(t, logs, logging.LevelInfo, func(c *ws.Conn) {
			sendFiltered(c)
			// Send a frame for Alice's own session to prove the filtered frames above were processed.
			_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-alice-coach:main","runId":"r-alice"}}`)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, _, err := ws.Dial(ctx, "ws://pipe.local"+ocWSTestPath, DialOpts(http.Header{"Origin": []string{"https://app.example.com"}}, browserLn))
		if err != nil {
			t.Fatalf("dial openclaw ws: %v", err)
		}
		_, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read forwarded frame: %v", err)
		}
		if !strings.Contains(string(data), "r-alice") {
			t.Fatalf("unexpected forwarded frame: %s", string(data))
		}
		// Trigger a known WARNING log on the bridge, then close and wait until
		// bridgeOpenClawWS finishes wg.Wait() (including its deferred logFiltered)
		// and decrements OCWsConnectionsActive back to 0.
		if err := client.WriteText(`{"type":"req","id":"1","method":"exec.eval","params":{"code":"sentinel"}}`); err != nil {
			t.Fatal(err)
		}
		_ = logs.waitFor(t, "[proxy] OC WS: dropped inbound frame uid=u-alice reason=")
		_ = client.Close()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(edgeMetrics.Registry.Render(), "chat_proxy_openclaw_ws_connections_active 0\n") {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for bridge teardown; metrics:\n%s", edgeMetrics.Registry.Render())
			}
			time.Sleep(5 * time.Millisecond)
		}
		if strings.Contains(logs.String(), "[proxy] OC WS fan-out filtered frames") {
			t.Fatalf("expected filtered frames to stay off INFO, got: %s", logs.String())
		}
	})
}
