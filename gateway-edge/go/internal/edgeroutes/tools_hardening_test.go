package edgeroutes

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestToolMediaFailsClosedOnInvalidProxyIdentityHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  string
	}{
		{name: "empty uid", uid: ""},
		{name: "header injection uid", uid: "uid-1\r\nX-Injected: yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamHits atomic.Int32
			ts := NewToolSurface(ToolSurfaceConfig{
				Getenv: func(k string) string {
					switch k {
					case "OPENCLAW_GATEWAY_URL":
						return "http://127.0.0.1:18789"
					case "API_PUBLIC_URL":
						return "https://api.example.com"
					default:
						return ""
					}
				},
				AuthMW: func(next http.Handler) http.Handler {
					return withAuthUID(tc.uid, next)
				},
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						upstreamHits.Add(1)
						return nil, errors.New("should not contact upstream")
					}),
				},
			})

			live := &liveToolSession{
				session: &ToolSession{
					Surface:    "browser",
					CanControl: true,
					Context: ToolConversation{
						UID:       tc.uid,
						GatewayID: "gw-alice",
					},
					Reauthorize: func(context.Context) (bool, error) { return true, nil },
				},
				active: true,
				media:  map[string]toolMediaEntry{},
			}
			ref, err := ts.registerMedia(live, "screenshot.png")
			if err != nil {
				t.Fatalf("registerMedia: %v", err)
			}

			req := httptest.NewRequest(http.MethodGet, "/__openclaw__/assistant-media?source="+ref, nil)
			req = WithGatewayID(req, "gw-alice")
			rec := httptest.NewRecorder()
			ts.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadGateway, rec.Body.String())
			}
			if upstreamHits.Load() != 0 {
				t.Fatalf("expected 0 upstream hits on invalid identity headers, got %d", upstreamHits.Load())
			}
		})
	}
}

func TestToolStreamFailsClosedOnInvalidProxyIdentityHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  string
	}{
		{name: "empty uid", uid: ""},
		{name: "header injection uid", uid: "uid-1\r\nX-Injected: yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamHits atomic.Int32
			ts := NewToolSurface(ToolSurfaceConfig{
				Getenv: func(k string) string {
					switch k {
					case "OPENCLAW_GATEWAY_URL":
						return "http://127.0.0.1:18789"
					case "API_PUBLIC_URL":
						return "https://api.example.com"
					default:
						return ""
					}
				},
				OpenStreamWS: func(ctx context.Context, rawURL string, headers http.Header) (*ws.Conn, error) {
					upstreamHits.Add(1)
					return nil, errors.New("should not dial upstream")
				},
			})

			live := &liveToolSession{
				session: &ToolSession{
					Surface: "computer",
					Context: ToolConversation{
						UID:       tc.uid,
						GatewayID: "gw-alice",
					},
				},
				active:       true,
				grants:       map[string]*streamGrant{},
				observations: map[string]time.Time{},
				streams:      map[*ws.Conn]bool{},
			}
			grant := &streamGrant{
				live:       live,
				path:       "/desktop/observe?token=abc",
				publicPath: "/tools/stream/ticket-1",
				ticket:     "ticket-1",
				kind:       "rfb",
				active:     true,
			}
			live.grants[grant.publicPath] = grant
			ts.streamTickets[grant.ticket] = grant

			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()
			srvConn := ws.NewConn(c1, true, 1024)
			cliConn := ws.NewConn(c2, false, 1024)

			done := make(chan struct{})
			go func() {
				defer close(done)
				ts.bridgeToolStream(srvConn, grant)
			}()

			_ = cliConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _, readErr := cliConn.ReadMessage()
			<-done

			var ce *ws.CloseError
			if !errors.As(readErr, &ce) || ce.Code != ws.CloseInternalServerErr || ce.Reason != "Tool stream unavailable" {
				t.Fatalf("ws close = %v, want CloseError(1011, Tool stream unavailable)", readErr)
			}
			if upstreamHits.Load() != 0 {
				t.Fatalf("expected 0 upstream WS dials on invalid identity headers, got %d", upstreamHits.Load())
			}
			if grant.active {
				t.Fatalf("expected grant to be retired on proxy identity error")
			}
		})
	}
}
