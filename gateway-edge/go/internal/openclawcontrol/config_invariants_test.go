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
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/configinvariants"
)

func TestDashboardConfigWritesKeepThePlatformWiring(t *testing.T) {
	env := map[string]string{
		"GATEWAY_CLASS":          "isolated",
		"GATEWAY_ID":             "gw-1",
		"API_PUBLIC_URL":         "https://api.example.com",
		"OPENCLAW_DIR":           t.TempDir(),
		"OPENCLAW_GATEWAY_TOKEN": "gateway-secret",
	}
	getenv := func(k string) string { return env[k] }
	valid := map[string]any{"agents": map[string]any{"defaults": map[string]any{"timeoutSeconds": float64(30)}}}
	if err := configinvariants.Reconcile(valid, getenv); err != nil {
		t.Fatal(err)
	}
	rewired := func(path string, value any) map[string]any {
		raw, _ := json.Marshal(valid)
		var config map[string]any
		_ = json.Unmarshal(raw, &config)
		parts := strings.Split(path, ".")
		node := config
		for _, part := range parts[:len(parts)-1] {
			node = node[part].(map[string]any)
		}
		node[parts[len(parts)-1]] = value
		return config
	}

	for _, tc := range []struct {
		name    string
		config  map[string]any
		refused bool
	}{
		{"owner edit", valid, false},
		{"plugin broker", rewired("plugins.entries.octogee-access-tools.config.brokerUrl", "http://127.0.0.1:9999"), true},
		{"plugin token", rewired("plugins.entries.octogee-access-tools.config.tokenPath", "/home/node/user-file"), true},
		{"gateway bind", rewired("gateway.bind", "loopback"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forwarded := dashboardConfigSet(t, getenv, tc.config)
			if forwarded == tc.refused {
				t.Fatalf("forwarded %v, want refused %v", forwarded, tc.refused)
			}
		})
	}
}

func dashboardConfigSet(t *testing.T, getenv func(string) string, config map[string]any) bool {
	t.Helper()
	var mu sync.Mutex
	forwarded := false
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
			if req.Method == "connect" {
				_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.admin"]},"features":{"methods":["config.set"]}}}`)
				continue
			}
			mu.Lock()
			forwarded = forwarded || req.Method == "config.set"
			mu.Unlock()
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{}}`)
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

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
		Getenv:           getenv,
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
	raw, _ := json.Marshal(config)
	frame, _ := json.Marshal(map[string]any{"type": "req", "id": "s1", "method": "config.set", "params": map[string]any{"raw": string(raw)}})
	_ = conn.WriteText(string(frame))
	_, reply, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !forwarded && !strings.Contains(string(reply), "(platform-invariant)") {
		t.Fatalf("refused for another reason: %s", reply)
	}
	return forwarded
}
