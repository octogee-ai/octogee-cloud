package openclawcontrol

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestPerUserConfigWritesRequireTheNativeAdminScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scopes   string
		refused  bool
		identity string
	}{
		{"per-user member", `["operator.read","operator.write"]`, true, "per-user"},
		{"per-user admin", `["operator.read","operator.admin"]`, false, "per-user"},
		{"shared operator", `["operator.read"]`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var upstreamMethods []string
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					mu.Lock()
					upstreamMethods = append(upstreamMethods, req.Method)
					mu.Unlock()
					if req.Method == "connect" {
						_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":` + tc.scopes + `},"features":{"methods":["status","config.set"]}}}`)
						continue
					}
					_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{}}`)
				}
			})}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			env := map[string]string{"OPENCLAW_CONTROL_IDENTITY": tc.identity, "OPENCLAW_GATEWAY_TOKEN": "gateway-secret"}
			surf, err := NewSurface(SurfaceOptions{
				GatewayID:        "gw-1",
				RevisionID:       "gw-1",
				GatewayClass:     "isolated",
				AppOrigin:        "https://app.example.com",
				APIOrigin:        "https://api.example.com",
				UpstreamBase:     &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:           &fakeControlBroker{},
				Client:           &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:      upLn.DialContext,
				Getenv:           func(k string) string { return env[k] },
				LoadGatewayToken: func(context.Context, string) (string, error) { return "gw-secret-tok", nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			launch := httptest.NewRecorder()
			surf.HTTPHandler(2).ServeHTTP(launch, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launch.Code != http.StatusSeeOther {
				t.Fatalf("launch: %d %s", launch.Code, launch.Body)
			}
			cookie := strings.SplitN(launch.Header().Get("Set-Cookie"), ";", 2)[0]

			wsLn := ws.NewPipeListener()
			defer wsLn.Close()
			router := ws.NewUpgradeRouter()
			surf.AttachWSRoutes(router)
			wsSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !router.Dispatch(w, r) {
					http.NotFound(w, r)
				}
			})}
			go func() { _ = wsSrv.Serve(wsLn) }()
			defer wsSrv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{Headers: http.Header{"Origin": {"https://api.example.com"}, "Cookie": {cookie}}, DialContext: wsLn.DialContext})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Fatal(err)
			}
			_ = conn.WriteText(`{"type":"req","id":"c1","method":"connect","params":{}}`)
			if _, hello, err := conn.ReadMessage(); err != nil || !strings.Contains(string(hello), "hello-ok") {
				t.Fatalf("hello: %q %v", hello, err)
			}
			_ = conn.WriteText(`{"type":"req","id":"s1","method":"config.set","params":{"raw":"{}"}}`)
			_, reply, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			unavailable := strings.Contains(string(reply), "(method-unavailable)")
			mu.Lock()
			forwarded := strings.Contains(strings.Join(upstreamMethods, ","), "config.set")
			mu.Unlock()
			if tc.refused && (!unavailable || forwarded) {
				t.Fatalf("member config write not refused at the edge: reply %s forwarded %v", reply, forwarded)
			}
			if !tc.refused && unavailable {
				t.Fatalf("config write refused for an administrator: %s", reply)
			}
		})
	}
}
