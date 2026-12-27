package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestServerDrainFlipsHealthRefusesUpgradesAndSendsGoingAway(t *testing.T) {
	srv, err := New(Config{
		Getenv: func(k string) string {
			switch k {
			case "PUBLIC_APP_ORIGINS":
				return "https://app.example.com"
			case "GATEWAY_ID":
				return "gw-1"
			}
			return ""
		},
		DisableBackgroundBoot: true,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srv.Close()

	connected := make(chan struct{})
	srv.WSRouter().Add(ws.Route{
		Match: func(pathname string) bool { return pathname == "/ws/drain-test" },
		OnUpgrade: func(conn *ws.Conn, _ *http.Request, _ string) {
			close(connected)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		},
	})

	ln := ws.NewPipeListener()
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv.Handler()}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	// 1. Healthy before drain.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 before drain, got %d", rec.Code)
	}

	// 2. Connect an active WebSocket client.
	cli, resp, err := ws.Dial(t.Context(), "ws://pipe.local/ws/drain-test", ws.DialOptions{
		DialContext: ln.DialContext,
	})
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("ws.Dial failed: resp=%v err=%v", resp, err)
	}
	defer cli.Close()
	<-connected

	clientReadErr := make(chan error, 1)
	go func() {
		_, _, err := cli.ReadMessage()
		clientReadErr <- err
	}()

	// 3. Trigger drain.
	drainCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	srv.Drain(drainCtx)

	var ce *ws.CloseError
	select {
	case err := <-clientReadErr:
		if !errors.As(err, &ce) || ce.Code != ws.CloseGoingAway {
			t.Fatalf("expected CloseGoingAway (1001) on active WS, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 1001 Going Away")
	}

	// 4. Health returns 503 draining and new WS upgrades are rejected with 503 + Retry-After.
	for _, p := range []string{"/health", "/api/health"} {
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s while draining = %d, want 503", p, rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["status"] != "draining" {
			t.Fatalf("unexpected %s body while draining: %s", p, rec.Body.String())
		}
	}

	wsRec := httptest.NewRecorder()
	wsReq := httptest.NewRequest(http.MethodGet, "/ws/drain-test", nil)
	wsReq.Header.Set("Connection", "Upgrade")
	wsReq.Header.Set("Upgrade", "websocket")
	srv.Handler().ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusServiceUnavailable || wsRec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 503 with Retry-After for WS upgrade during drain, got %d header=%v", wsRec.Code, wsRec.Header())
	}
}
