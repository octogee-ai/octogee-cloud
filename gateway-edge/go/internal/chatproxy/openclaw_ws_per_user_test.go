package chatproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestOpenClawWSReachesAPerUserGatewayAsTheEdgeService(t *testing.T) {
	podAddress := openclawrpc.PodClientAddress()
	if podAddress == "" {
		t.Skip("no non-loopback IPv4 address on this host")
	}
	identities := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identities <- r.Header.Clone()
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct{ ID, Method string }
			_ = json.Unmarshal(data, &req)
			if req.Method == "connect" {
				_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok"}}`)
				_ = c.WriteText(`{"type":"event","event":"agent","payload":{"sessionKey":"agent:octogee-alice-coach:main","runId":"r-alice"}}`)
			}
		}
	}))
	defer upstream.Close()

	env := map[string]string{
		"OCTOGEE_ALLOWED_WS_ORIGINS": "https://app.example.com",
		"OPENCLAW_CONTROL_IDENTITY":  "per-user",
		"GATEWAY_ID":                 "gw-1",
		"API_PUBLIC_URL":             "https://api.example.com",
	}
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:          "gw-1",
		MMInternalURL:      "http://mm.internal",
		OpenClawGatewayURL: upstream.URL,
		RuntimeBroker: &fakeBroker{redeemed: &RedeemedOpenClawWS{
			UID:             "u-alice",
			GatewayID:       "gw-1",
			GatewayURL:      upstream.URL,
			ExpectedAgentID: "octogee-alice-coach",
		}},
		Getenv: func(k string) string { return env[k] },
	})
	browserLn := ws.NewPipeListener()
	defer browserLn.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !proxy.HandleWSUpgrade(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(browserLn) }()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/openclaw/ws/11111111-1111-4111-8111-111111111111", DialOpts(http.Header{"Origin": {"https://app.example.com"}}, browserLn))
	if err != nil {
		t.Fatalf("dial openclaw ws: %v", err)
	}
	defer client.Close()
	_, data, err := client.ReadMessage()
	if err != nil || !strings.Contains(string(data), "r-alice") {
		t.Fatalf("expected the agent frame, got %q err=%v", data, err)
	}
	identity := <-identities
	if identity.Get(openclawrpc.OpenClawProxyUserHeader) != openclawrpc.OpenClawEdgeServiceIdentity || identity.Get("X-Forwarded-For") != podAddress {
		t.Fatalf("upstream identity %v", identity)
	}
}
