package openclawcontrol

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestMobileDesktopTicketsRedeemOnlyForTheirEnrollmentBeforeExpiry(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	tickets := NewDesktopObserverTickets(func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	upLn := ws.NewPipeListener()
	defer upLn.Close()
	dialed := make(chan string, 1)
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		dialed <- r.URL.RequestURI()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()
	surf, err := NewSurface(SurfaceOptions{
		GatewayID: "gw-1", RevisionID: "gw-1", GatewayClass: "isolated",
		AppOrigin: "https://app.example.com", APIOrigin: "https://api.example.com",
		UpstreamBase:   &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:         &fakeControlBroker{},
		DialContext:    upLn.DialContext,
		DesktopTickets: tickets,
		Getenv:         func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	own := Session{SessionID: "enrollment-a", UID: "owner", GatewayID: "gw-1", RevisionID: "gw-1"}
	other := Session{SessionID: "enrollment-b", UID: "owner", GatewayID: "gw-1", RevisionID: "gw-1"}
	grant := func() string {
		frame, err := tickets.Project(map[string]any{"type": "res", "ok": true, "payload": map[string]any{
			"transport": "rfb", "wsPath": "/desktop/observe?token=native", "expiresAtMs": float64(now.Add(time.Minute).UnixMilli()),
		}}, own)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimPrefix(frame["payload"].(map[string]any)["wsPath"].(string), "/g/gw-1/openclaw")
	}
	redeem := func(sess Session, path string) (string, string) {
		ln := ws.NewPipeListener()
		defer ln.Close()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err == nil {
				surf.BridgeMobileDesktop(c, sess, path, func(context.Context) bool { return true })
			}
		})}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c, _, err := ws.Dial(ctx, "ws://pipe.local/", ws.DialOptions{DialContext: ln.DialContext})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		reasons := make(chan string, 1)
		go func() { reasons <- closeReason(t, c) }()
		select {
		case upstream := <-dialed:
			return upstream, ""
		case reason := <-reasons:
			return "", reason
		}
	}

	path := grant()
	if _, reason := redeem(other, path); reason != "invalid-mobile-auxiliary" {
		t.Fatalf("another enrollment's redemption closed with %q", reason)
	}
	if upstream, reason := redeem(own, path); upstream != "/desktop/observe?token=native" {
		t.Fatalf("own redemption after another enrollment's attempt reached %q, closed with %q", upstream, reason)
	}

	path = grant()
	mu.Lock()
	now = now.Add(31 * time.Second)
	mu.Unlock()
	if _, reason := redeem(own, path); reason != "invalid-mobile-auxiliary" {
		t.Fatalf("expired ticket closed with %q", reason)
	}
}
