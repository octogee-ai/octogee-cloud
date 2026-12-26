package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func readServerWSCloseFrame(t *testing.T, r *bufio.Reader) (uint16, string) {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read WS frame header: %v", err)
	}
	fin := (hdr[0] & 0x80) != 0
	op := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	plen := int(hdr[1] & 0x7f)
	if !fin || op != 0x8 || masked {
		t.Fatalf("expected unmasked FIN close frame (0x8), got fin=%v op=0x%x masked=%v", fin, op, masked)
	}
	payload := make([]byte, plen)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatalf("read WS close payload: %v", err)
	}
	if len(payload) < 2 {
		t.Fatalf("expected 2-byte close status code, got %d bytes", len(payload))
	}
	return binary.BigEndian.Uint16(payload[:2]), string(payload[2:])
}

func TestRouterDrainFlipsHealthAndSendsWebSocketGoingAway(t *testing.T) {
	pn := newPipeNetwork(t)

	upstreamReady := make(chan struct{})
	upstreamClosed := make(chan struct{})
	upstreamAddr := pn.serve("gw-drain.test.svc.cluster.local:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, "hijack failed", http.StatusInternalServerError)
			return
		}
		defer func() {
			_ = conn.Close()
			close(upstreamClosed)
		}()
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")))
		close(upstreamReady)
		_, _ = io.Copy(io.Discard, conn)
	}))

	router := NewRouter(RouterOptions{
		Namespace:   "test",
		DialContext: pn.dialContext,
		TargetOriginForGateway: func(_, _ string) string {
			return "http://" + upstreamAddr
		},
	})
	routerAddr := pn.serve("gateway-router.test.svc.cluster.local:3001", router)

	// 1. Healthy before drain.
	healthRec := httptest.NewRecorder()
	router.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("expected 200 /health before drain, got %d", healthRec.Code)
	}

	// 2. Establish an active WebSocket tunnel through router.
	clientConn, err := pn.dialContext(t.Context(), "tcp", routerAddr)
	if err != nil {
		t.Fatalf("dial router: %v", err)
	}
	defer clientConn.Close()

	wsKey := base64.StdEncoding.EncodeToString(make([]byte, 16))
	_, err = fmt.Fprintf(clientConn,
		"GET /g/gw-drain/api/v4/websocket HTTP/1.1\r\n"+
			"Host: api.example.test\r\n"+
			"Connection: Upgrade\r\n"+
			"Upgrade: websocket\r\n"+
			"Sec-WebSocket-Version: 13\r\n"+
			"Sec-WebSocket-Key: %s\r\n\r\n", wsKey)
	if err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	br := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", resp.StatusCode)
	}
	<-upstreamReady

	// Wait briefly until router registers the active WebSocket proxy.
	deadline := time.Now().Add(2 * time.Second)
	for router.ActiveWebSockets() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if router.ActiveWebSockets() != 1 {
		t.Fatalf("expected 1 active WebSocket, got %d", router.ActiveWebSockets())
	}

	// 3. Initiate graceful drain.
	drainCtx, cancelDrain := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelDrain()
	drainDone := make(chan struct{})
	go func() {
		router.Drain(drainCtx)
		close(drainDone)
	}()

	// 4. Client must receive RFC 6455 1001 Going Away frame.
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	code, reason := readServerWSCloseFrame(t, br)
	if code != 1001 {
		t.Fatalf("expected WebSocket close code 1001 Going Away, got %d (reason=%q)", code, reason)
	}
	_ = clientConn.Close()

	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("router.Drain did not finish after client closed")
	}
	if router.ActiveWebSockets() != 0 {
		t.Fatalf("expected 0 active WebSockets after drain, got %d", router.ActiveWebSockets())
	}

	// 5. /health reports 503 draining and new WS upgrades are rejected with 503.
	healthRec = httptest.NewRecorder()
	router.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 /health while draining, got %d", healthRec.Code)
	}
	var payload map[string]string
	if err := json.Unmarshal(healthRec.Body.Bytes(), &payload); err != nil || payload["status"] != "draining" {
		t.Fatalf("unexpected draining /health body: %s", healthRec.Body.String())
	}

	wsRec := httptest.NewRecorder()
	wsReq := httptest.NewRequest(http.MethodGet, "/g/gw-drain/api/v4/websocket", nil)
	wsReq.Header.Set("Connection", "Upgrade")
	wsReq.Header.Set("Upgrade", "websocket")
	router.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for new WS upgrade while draining, got %d", wsRec.Code)
	}
	if strings.TrimSpace(wsRec.Header().Get("Retry-After")) == "" {
		t.Fatalf("expected Retry-After header on draining WS refusal")
	}
}
