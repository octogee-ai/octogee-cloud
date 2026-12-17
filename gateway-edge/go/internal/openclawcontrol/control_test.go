package openclawcontrol

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/configinvariants"
)

func TestControlPathAllowlistAndPolicyRPC(t *testing.T) {
	if !IsOpenClawControlHTTPResource("/api/g/gw-1/openclaw/chat?session=agent:octogee-a-coach:main", "gw-1") {
		t.Fatalf("expected chat session selector allowed")
	}
	if IsOpenClawControlHTTPResource("/api/g/gw-1/openclaw/chat?token=leak", "gw-1") {
		t.Fatalf("expected sensitive query param rejected")
	}
	if IsOpenClawControlHTTPResource("/api/g/gw-1/openclaw/../secret", "gw-1") {
		t.Fatalf("expected path traversal rejected")
	}

	invariantEnv := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw-1", "API_PUBLIC_URL": "https://api.example.com", "OPENCLAW_DIR": t.TempDir()}
	current := map[string]any{}
	if err := configinvariants.Reconcile(current, func(k string) string { return invariantEnv[k] }); err != nil {
		t.Fatal(err)
	}
	ctx := RpcPolicyContext{
		InstalledMethods: map[string]bool{"config.patch": true},
		InvariantEnv:     func(k string) string { return invariantEnv[k] },
		CurrentConfig:    &ConfigSnapshot{Hash: "h1", Raw: current},
	}

	okDec := EvaluateOpenClawControlRPC(map[string]any{
		"type":   "req",
		"id":     "1",
		"method": "config.patch",
		"params": map[string]any{
			"raw": `{/* comment */ ui: { theme: 'dark', },}`,
		},
	}, ctx, true)
	if !okDec.Allowed || okDec.Category != CategoryConfigMutation {
		t.Fatalf("expected JSON5 config patch allowed, got %+v", okDec)
	}

	badDec := EvaluateOpenClawControlRPC(map[string]any{
		"type":   "req",
		"id":     "2",
		"method": "config.patch",
		"params": map[string]any{
			"raw": `{"gateway":{"auth":{"token":"forged"}}}`,
		},
	}, ctx, true)
	if badDec.Allowed || badDec.Reason != "platform-invariant" {
		t.Fatalf("expected platform-invariant violation, got %+v", badDec)
	}
}

func TestControlSurfaceIsolatedEnforcementLaunchAssetAndWS(t *testing.T) {
	sharedSurf, err := NewSurface(SurfaceOptions{
		GatewayID:    "gw-shared",
		RevisionID:   "gw-shared",
		GatewayClass: "shared",
		AppOrigin:    "https://app.example.com",
		APIOrigin:    "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	sharedSurf.HTTPHandler(2).ServeHTTP(rec, httptest.NewRequest("GET", "/api/g/gw-shared/openclaw/new", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected shared gateway denied with 403, got %d", rec.Code)
	}

	upLn := ws.NewPipeListener()
	defer upLn.Close()
	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/g/gw-1/openclaw/assets/") {
				w.Header().Set("Content-Type", "application/javascript")
				_, _ = w.Write([]byte("console.log('gw-secret-tok');"))
				return
			}
			if r.URL.Path == "/desktop/observe" {
				c, err := ws.Accept(w, r, ws.AcceptOptions{})
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.WriteBinary([]byte("RFB 003.008\n"))
				_, data, err := c.ReadMessage()
				if err == nil {
					_ = c.WriteBinary(data)
				}
				return
			}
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
				var req struct {
					ID     string `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(data, &req)
				switch req.Method {
				case "connect":
					_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.read"],"deviceToken":"secret-dev"},"features":{"methods":["status","desktop.observe"]}}}`)
				case "desktop.observe":
					_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"transport":"rfb","wsPath":"/desktop/observe?token=vnc123","expiresAtMs":4102444800000}}`)
				}
			}
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	upClient := &http.Client{
		Transport: &http.Transport{DialContext: upLn.DialContext},
	}
	broker := &fakeControlBroker{}
	m := metrics.NewEdgeMetrics()
	surf, err := NewSurface(SurfaceOptions{
		GatewayID:    "gw-1",
		RevisionID:   "gw-1",
		GatewayClass: "isolated",
		AppOrigin:    "https://app.example.com",
		APIOrigin:    "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:       broker,
		Client:       upClient,
		DialContext:  upLn.DialContext,
		Metrics:      m,
		LoadGatewayToken: func(ctx context.Context, gatewayID string) (string, error) {
			return "gw-secret-tok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := surf.HTTPHandler(2)
	launchReq := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil)
	launchRec := httptest.NewRecorder()
	h.ServeHTTP(launchRec, launchReq)
	if launchRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 launch redirect, got %d body=%s", launchRec.Code, launchRec.Body.String())
	}
	cookie := launchRec.Header().Get("Set-Cookie")
	cookiePair := strings.SplitN(cookie, ";", 2)[0]

	assetReq := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/assets/app.js", nil)
	assetReq.Header.Set("Cookie", cookiePair)
	assetRec := httptest.NewRecorder()
	h.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != http.StatusOK || strings.Contains(assetRec.Body.String(), "gw-secret-tok") {
		t.Fatalf("expected 200 scrubbed asset, code=%d body=%s", assetRec.Code, assetRec.Body.String())
	}

	wsLn := ws.NewPipeListener()
	defer wsLn.Close()
	wsRouter := ws.NewUpgradeRouter()
	surf.AttachWSRoutes(wsRouter)
	wsSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !wsRouter.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = wsSrv.Serve(wsLn) }()
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{
		"Origin": []string{"https://api.example.com"},
		"Cookie": []string{cookiePair},
	}
	ctrlConn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{Headers: hdr, DialContext: wsLn.DialContext})
	if err != nil {
		t.Fatalf("dial control ws: %v", err)
	}
	defer ctrlConn.Close()

	_, challengeData, err := ctrlConn.ReadMessage()
	if err != nil || !strings.Contains(string(challengeData), "connect.challenge") {
		t.Fatalf("expected connect.challenge, got %q err=%v", challengeData, err)
	}
	_ = ctrlConn.WriteText(`{"type":"req","id":"c1","method":"connect","params":{}}`)
	_, helloData, err := ctrlConn.ReadMessage()
	if err != nil || !strings.Contains(string(helloData), "hello-ok") || strings.Contains(string(helloData), "secret-dev") {
		t.Fatalf("expected sanitized hello-ok, got %q err=%v", helloData, err)
	}

	_ = ctrlConn.WriteText(`{"type":"req","id":"d1","method":"desktop.observe","params":{}}`)
	_, deskResp, err := ctrlConn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var deskFrame struct {
		Payload struct {
			WsPath string `json:"wsPath"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(deskResp, &deskFrame)
	if !strings.HasPrefix(deskFrame.Payload.WsPath, "/g/gw-1/openclaw/desktop/observe?token=") {
		t.Fatalf("unexpected projected wsPath %q", deskFrame.Payload.WsPath)
	}
	obsURL := strings.Replace(deskFrame.Payload.WsPath, "/g/gw-1", "", 1)
	vncConn, _, err := ws.Dial(ctx, "ws://pipe.local"+obsURL, ws.DialOptions{Headers: hdr, DialContext: wsLn.DialContext})
	if err != nil {
		t.Fatalf("dial desktop observe: %v", err)
	}
	defer vncConn.Close()
	_, rfbBanner, err := vncConn.ReadMessage()
	if err != nil || string(rfbBanner) != "RFB 003.008\n" {
		t.Fatalf("expected RFB banner, got %q err=%v", rfbBanner, err)
	}
}

func TestCapabilityHeartbeatAndMutationLease(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "system_config.status.json"), []byte(`{"openclawVersion":"1.2.3","openclawForkSha":"deadbeef"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, err := StartCapabilityHeartbeat(func(k string) string {
		switch k {
		case "OPENCLAW_DASHBOARD_BRIDGE_ENABLED":
			return "true"
		case "OPENCLAW_DIR":
			return dir
		case "GATEWAY_REVISION_ID":
			return "gw-1"
		}
		return ""
	}, 20*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "dashboard_bridge.capability.json"))
	stop()
	if err != nil || !strings.Contains(string(raw), `"openclawVersion":"1.2.3"`) {
		t.Fatalf("expected heartbeat file written, err=%v raw=%s", err, raw)
	}
	// Both provisioners accept only the UTC millisecond form of Date.toISOString().
	var heartbeat struct {
		Protocol   string `json:"protocol"`
		Version    int    `json:"version"`
		RevisionID string `json:"revisionId"`
		ObservedAt string `json:"observedAt"`
	}
	if err := json.Unmarshal(raw, &heartbeat); err != nil {
		t.Fatal(err)
	}
	if heartbeat.Protocol != "openclaw-dashboard-bridge" || heartbeat.Version != 1 || heartbeat.RevisionID != "gw-1" {
		t.Fatalf("invalid dashboard heartbeat: %+v", heartbeat)
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", heartbeat.ObservedAt); err != nil {
		t.Fatalf("isolated startup would reject dashboard capability time %q", heartbeat.ObservedAt)
	}
	if _, err := os.Stat(filepath.Join(dir, "dashboard_bridge.capability.json")); !os.IsNotExist(err) {
		t.Fatalf("expected heartbeat file removed on stop")
	}

	lease, ok, err := AcquireSystemConfigMutationLease(dir, nil)
	if err != nil || !ok {
		t.Fatalf("expected lease acquired, ok=%v err=%v", ok, err)
	}
	_, ok2, err := AcquireSystemConfigMutationLease(dir, nil)
	if err != nil || ok2 {
		t.Fatalf("expected second lease busy, ok2=%v err=%v", ok2, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release lease: %v", err)
	}
}

func TestDashboardProxyCSPReplacesMiddlewareLockdown(t *testing.T) {
	cases := []struct {
		name        string
		upstreamCSP []string
		wantContain []string
		wantAbsent  []string
	}{
		{
			name: "fallback dashboard CSP when upstream omits CSP",
			wantContain: []string{
				"frame-ancestors https://app.example.com",
				"script-src 'self' 'unsafe-inline'",
				"style-src 'self' 'unsafe-inline'",
				"manifest-src 'self'",
				"base-uri 'self'",
			},
			wantAbsent: []string{
				"frame-ancestors 'none'",
				"form-action 'none'",
				"base-uri 'none'",
			},
		},
		{
			name: "rewrites upstream CSP without keeping middleware default-src none",
			upstreamCSP: []string{
				"default-src 'self'; frame-ancestors 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'",
			},
			wantContain: []string{
				"default-src 'self'",
				"frame-ancestors https://app.example.com",
				"script-src 'self' 'wasm-unsafe-eval'",
				"style-src 'self' 'unsafe-inline'",
			},
			wantAbsent: []string{
				"default-src 'none'",
				"frame-ancestors 'none'",
				"form-action 'none'",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upLn := ws.NewPipeListener()
			defer upLn.Close()
			upSrv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					for _, csp := range tc.upstreamCSP {
						w.Header().Add("Content-Security-Policy", csp)
					}
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write([]byte("<html><body>dashboard</body></html>"))
				}),
			}
			go func() { _ = upSrv.Serve(upLn) }()
			defer upSrv.Close()

			surf, err := NewSurface(SurfaceOptions{
				GatewayID:    "gw-1",
				RevisionID:   "gw-1",
				GatewayClass: "isolated",
				AppOrigin:    "https://app.example.com",
				APIOrigin:    "https://api.example.com",
				UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
				Broker:       &fakeControlBroker{},
				Client:       &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
				DialContext:  upLn.DialContext,
				LoadGatewayToken: func(context.Context, string) (string, error) {
					return "gw-secret-tok", nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			h := auth.SecurityHeadersMiddleware(surf.HTTPHandler(2))
			launchRec := httptest.NewRecorder()
			h.ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
			if launchRec.Code != http.StatusSeeOther {
				t.Fatalf("launch status = %d body=%s", launchRec.Code, launchRec.Body.String())
			}
			cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

			req := httptest.NewRequest("GET", "/api/g/gw-1/openclaw/new", nil)
			req.Header.Set("Cookie", cookiePair)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("dashboard status = %d body=%s", rec.Code, rec.Body.String())
			}
			got := rec.Header().Values("Content-Security-Policy")
			if len(got) != 1 {
				t.Fatalf("expected 1 Content-Security-Policy header, got %v", got)
			}
			csp := got[0]
			for _, want := range tc.wantContain {
				if !strings.Contains(csp, want) {
					t.Errorf("CSP %q missing %q", csp, want)
				}
			}
			for _, forbidden := range tc.wantAbsent {
				if strings.Contains(csp, forbidden) {
					t.Errorf("CSP %q unexpectedly contains %q", csp, forbidden)
				}
			}
		})
	}
}

func TestDashboardPerUserWSDialSetsOriginHeader(t *testing.T) {
	upLn := ws.NewPipeListener()
	defer upLn.Close()
	gotOriginCh := make(chan string, 1)
	gotUserCh := make(chan string, 1)
	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotOriginCh <- r.Header.Get("Origin")
			gotUserCh <- r.Header.Get("X-Octogee-User")
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(data, &req)
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.read"]}}}`)
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	env := map[string]string{
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"OPENCLAW_GATEWAY_TOKEN":    "gw-secret-tok",
		"API_PUBLIC_URL":            "https://api.example.com",
	}
	surf, err := NewSurface(SurfaceOptions{
		GatewayID:    "gw-1",
		RevisionID:   "gw-1",
		GatewayClass: "isolated",
		AppOrigin:    "https://app.example.com",
		APIOrigin:    "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:       &fakeControlBroker{},
		Client:       &http.Client{Transport: &http.Transport{DialContext: upLn.DialContext}},
		DialContext:  upLn.DialContext,
		Getenv:       func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatal(err)
	}

	launchRec := httptest.NewRecorder()
	surf.HTTPHandler(2).ServeHTTP(launchRec, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
	if launchRec.Code != http.StatusSeeOther {
		t.Fatalf("launch status = %d body=%s", launchRec.Code, launchRec.Body.String())
	}
	cookiePair := strings.SplitN(launchRec.Header().Get("Set-Cookie"), ";", 2)[0]

	wsLn := ws.NewPipeListener()
	defer wsLn.Close()
	wsRouter := ws.NewUpgradeRouter()
	surf.AttachWSRoutes(wsRouter)
	wsSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !wsRouter.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = wsSrv.Serve(wsLn) }()
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := ws.Dial(ctx, "ws://pipe.local/openclaw", ws.DialOptions{
		Headers: http.Header{
			"Origin": []string{"https://api.example.com"},
			"Cookie": []string{cookiePair},
		},
		DialContext: wsLn.DialContext,
	})
	if err != nil {
		t.Fatalf("dial dashboard ws: %v", err)
	}
	defer conn.Close()

	select {
	case gotOrigin := <-gotOriginCh:
		if gotOrigin != "https://api.example.com" {
			t.Fatalf("upstream Origin = %q, want %q", gotOrigin, "https://api.example.com")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for upstream WS dial")
	}
	if gotUser := <-gotUserCh; gotUser != "u-1" {
		t.Fatalf("upstream X-Octogee-User = %q, want %q", gotUser, "u-1")
	}
}

type fakeControlBroker struct{}

func (f *fakeControlBroker) Redeem(ctx context.Context, ticket, sessionID, gatewayID, revisionID string) (*RedemptionResponse, error) {
	return &RedemptionResponse{
		UID:           "u-1",
		GatewayID:     gatewayID,
		WorkspaceSlug: "alice",
		RevisionID:    revisionID,
		ExpiresAt:     time.Now().Add(time.Hour).UnixMilli(),
	}, nil
}

func (f *fakeControlBroker) Authorize(ctx context.Context, sessionID, gatewayID, revisionID string) (bool, error) {
	return true, nil
}
