package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestGatewayTargetOriginRoutesVmAndClusterServices(t *testing.T) {
	origin := GatewayTargetOrigin("octogee", 3001, func(gatewayID string) string {
		if gatewayID == "b-vm" {
			return "http://10.8.0.4:3001"
		}
		return ""
	})

	if got := origin("api", "b-vm"); got != "http://10.8.0.4:3001" {
		t.Fatalf("b-vm origin = %q", got)
	}
	if got := origin("api", "walter"); got != "http://gateway-edge-walter.octogee.svc.cluster.local:3001" {
		t.Fatalf("walter origin = %q", got)
	}
}

func TestServerGatewayAffinityReachesOnlySelectedPod(t *testing.T) {
	var seenMu sync.Mutex
	var seen []string
	makeEcho := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenMu.Lock()
			seen = append(seen, name+" "+r.URL.RequestURI())
			seenMu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, name+":"+r.URL.RequestURI())
		})
	}

	netSim := newPipeNetwork(t)
	walterAddr := netSim.serve("walter-pod:3001", makeEcho("walter"))
	jesseAddr := netSim.serve("jesse-pod:3001", makeEcho("jesse"))

	origins := map[string]string{
		"walter": "http://" + walterAddr,
		"jesse":  "http://" + jesseAddr,
	}
	router := NewRouter(RouterOptions{
		Namespace:              "octogee",
		TargetOriginForGateway: func(_ string, id string) string { return origins[id] },
		DialContext:            netSim.dialContext,
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	resW, err := client.Get("http://" + routerAddr + "/g/walter/openclaw/assets/app.js?build=1")
	if err != nil {
		t.Fatalf("walter request failed: %v", err)
	}
	bodyW, _ := io.ReadAll(resW.Body)
	resW.Body.Close()

	resJ, err := client.Get("http://" + routerAddr + "/g/jesse/mm/api/v4/users/me")
	if err != nil {
		t.Fatalf("jesse request failed: %v", err)
	}
	bodyJ, _ := io.ReadAll(resJ.Body)
	resJ.Body.Close()

	if string(bodyW) != "walter:/api/g/walter/openclaw/assets/app.js?build=1" {
		t.Fatalf("walter body = %q", string(bodyW))
	}
	if string(bodyJ) != "jesse:/api/g/jesse/mm/api/v4/users/me" {
		t.Fatalf("jesse body = %q", string(bodyJ))
	}
	if len(seen) != 2 || seen[0] != "walter /api/g/walter/openclaw/assets/app.js?build=1" || seen[1] != "jesse /api/g/jesse/mm/api/v4/users/me" {
		t.Fatalf("seen = %v", seen)
	}
}

func TestServerRoutesVmHostedGatewayFromVmRoutesFile(t *testing.T) {
	netSim := newPipeNetwork(t)
	netSim.serve("127.0.0.1:43001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "vm:"+r.URL.RequestURI())
	}))

	dir := t.TempDir()
	routesFile := filepath.Join(dir, "routes.json")
	if err := os.WriteFile(routesFile, []byte(`{"b-vm":"127.0.0.1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var infoMsg string
	var infoMeta map[string]any
	env := map[string]string{
		"K8S_NAMESPACE":          "octogee",
		"GATEWAY_VM_ROUTES_FILE": routesFile,
	}
	router := NewServer(ServerOptions{
		Getenv:      func(k string) string { return env[k] },
		EdgePort:    43001,
		DialContext: netSim.dialContext,
		Info: func(msg string, meta map[string]any) {
			infoMsg = msg
			infoMeta = meta
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/b-vm/chat?x=1")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()

	if res.StatusCode != 200 || string(body) != "vm:/api/g/b-vm/chat?x=1" {
		t.Fatalf("status=%d body=%q", res.StatusCode, string(body))
	}
	if infoMsg != "[gateway-router] vm routes loaded" || infoMeta["count"] != 1 {
		t.Fatalf("unexpected info log: %q %v", infoMsg, infoMeta)
	}
}

func TestServerAnswersHealthCheckWithoutDialingGateway(t *testing.T) {
	netSim := newPipeNetwork(t)
	router := NewServer(ServerOptions{
		Getenv: func(k string) string {
			if k == "K8S_NAMESPACE" {
				return "octogee"
			}
			return ""
		},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			t.Fatal("health check must not dial upstream")
			return nil, nil
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	for _, path := range []string{"/health", "/health?probe=1"} {
		res, err := client.Get("http://" + routerAddr + path)
		if err != nil {
			t.Fatalf("health request failed: %v", err)
		}
		var body map[string]string
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if res.StatusCode != 200 || body["status"] != "ok" || body["service"] != "gateway-router" {
			t.Fatalf("%s -> status=%d body=%v", path, res.StatusCode, body)
		}
	}
}

func TestServerWiresPublicAppOriginsAndLocalOriginsForCORS(t *testing.T) {
	netSim := newPipeNetwork(t)
	env := map[string]string{
		"K8S_NAMESPACE":               "octogee",
		"PUBLIC_APP_ORIGINS":          "https://app.example.com, https://alt.example.com",
		"OCTOGEE_ALLOW_LOCAL_ORIGINS": "true",
	}
	router := NewServer(ServerOptions{
		Getenv: func(k string) string { return env[k] },
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, &net.DNSError{Err: "no such host", Name: "gateway-edge-shared-retired.octogee.svc.cluster.local", IsNotFound: true}
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	for _, origin := range []string{"https://app.example.com", "http://localhost:4322"} {
		preReq, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
		preReq.Header.Set("Origin", origin)
		preReq.Header.Set("Access-Control-Request-Method", "GET")
		preRes, err := client.Do(preReq)
		if err != nil {
			t.Fatal(err)
		}
		preRes.Body.Close()
		if preRes.StatusCode != http.StatusNoContent || preRes.Header.Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("preflight origin=%s: status=%d allow-origin=%q", origin, preRes.StatusCode, preRes.Header.Get("Access-Control-Allow-Origin"))
		}

		getReq, _ := http.NewRequest(http.MethodGet, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
		getReq.Header.Set("Origin", origin)
		getRes, err := client.Do(getReq)
		if err != nil {
			t.Fatal(err)
		}
		getRes.Body.Close()
		if getRes.StatusCode != http.StatusBadGateway || getRes.Header.Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("get origin=%s: status=%d allow-origin=%q", origin, getRes.StatusCode, getRes.Header.Get("Access-Control-Allow-Origin"))
		}
	}
}

func TestServerKeepsValidPublicAppOriginsWhenOneEntryIsMalformed(t *testing.T) {
	netSim := newPipeNetwork(t)
	var warnMsg string
	var warnMeta map[string]any
	env := map[string]string{
		"K8S_NAMESPACE":      "octogee",
		"PUBLIC_APP_ORIGINS": "https://app.example.com, https://bad.example.com/, https://alt.example.com",
	}
	router := NewServer(ServerOptions{
		Getenv: func(k string) string { return env[k] },
		Warn: func(msg string, meta map[string]any) {
			warnMsg = msg
			warnMeta = meta
		},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, &net.DNSError{Err: "no such host", Name: "gateway-edge-shared-retired.octogee.svc.cluster.local", IsNotFound: true}
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	if warnMsg != "[gateway-router] skipping invalid PUBLIC_APP_ORIGINS entries" || warnMeta["validCount"] != 2 {
		t.Fatalf("unexpected warn log: %q %v", warnMsg, warnMeta)
	}

	for _, origin := range []string{"https://app.example.com", "https://alt.example.com"} {
		req, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent || res.Header.Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("origin=%s: status=%d allow-origin=%q", origin, res.StatusCode, res.Header.Get("Access-Control-Allow-Origin"))
		}
	}

	badReq, _ := http.NewRequest(http.MethodOptions, "http://"+routerAddr+"/g/shared-retired/chat-model", nil)
	badReq.Header.Set("Origin", "https://bad.example.com")
	badReq.Header.Set("Access-Control-Request-Method", "GET")
	badRes, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if got := badRes.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("malformed origin should not be allowed, got %q", got)
	}
}

func TestServerRoutesMixedFleetAcrossGatewayAndControlPlaneNamespaces(t *testing.T) {
	netSim := newPipeNetwork(t)
	var dialedMu sync.Mutex
	var dialed []string
	netSim.serve("gateway-edge-shared-a.control-plane-gateways.svc.cluster.local:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "isolated:"+r.URL.RequestURI())
	}))
	netSim.serve("gateway-edge-legacy-b.control-plane.svc.cluster.local:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			rc := http.NewResponseController(w)
			conn, _, err := rc.Hijack()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nlegacy-ws-ok")
			_ = conn.Close()
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "legacy:"+r.URL.RequestURI()+":"+string(body))
	}))
	// Register a legacy listener for down-iso in control-plane so the test proves ECONNREFUSED
	// against an existing isolated Service fails fast without crossing namespaces.
	netSim.serve("gateway-edge-down-iso.control-plane.svc.cluster.local:3001", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "must-not-reach-legacy")
	}))

	// Simulate CoreDNS NXDOMAIN only for services absent from control-plane-gateways;
	// down-iso resolves in DNS but its pod refuses TCP connections (ECONNREFUSED from netSim).
	dnsMissing := map[string]bool{
		"gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001":  true,
		"gateway-edge-missing-c.control-plane-gateways.svc.cluster.local:3001": true,
		"gateway-edge-missing-c.control-plane.svc.cluster.local:3001":          true,
	}

	env := map[string]string{
		"K8S_NAMESPACE":     "control-plane",
		"GATEWAY_NAMESPACE": "control-plane-gateways",
	}
	router := NewServer(ServerOptions{
		Getenv: func(k string) string { return env[k] },
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedMu.Lock()
			dialed = append(dialed, addr)
			dialedMu.Unlock()
			if dnsMissing[addr] {
				host, _, _ := net.SplitHostPort(addr)
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			return netSim.dialContext(ctx, network, addr)
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	// 1. Migrated gateway resolves directly in control-plane-gateways without fallback.
	res, err := client.Get("http://" + routerAddr + "/g/shared-a/health")
	if err != nil {
		t.Fatalf("migrated request failed: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "isolated:/api/g/shared-a/health" {
		t.Fatalf("migrated: status=%d body=%q", res.StatusCode, string(body))
	}
	if len(dialed) != 1 || dialed[0] != "gateway-edge-shared-a.control-plane-gateways.svc.cluster.local:3001" {
		t.Fatalf("migrated dialed=%v", dialed)
	}

	// 2. Legacy gateway not yet moved (NXDOMAIN in isolated ns) falls back to control-plane namespace, preserving POST body.
	dialed = nil
	postRes, err := client.Post("http://"+routerAddr+"/g/legacy-b/rpc", "application/json", strings.NewReader(`{"ping":true}`))
	if err != nil {
		t.Fatalf("legacy POST failed: %v", err)
	}
	postBody, _ := io.ReadAll(postRes.Body)
	postRes.Body.Close()
	if postRes.StatusCode != http.StatusOK || string(postBody) != `legacy:/api/g/legacy-b/rpc:{"ping":true}` {
		t.Fatalf("legacy POST: status=%d body=%q", postRes.StatusCode, string(postBody))
	}
	if len(dialed) != 2 ||
		dialed[0] != "gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001" ||
		dialed[1] != "gateway-edge-legacy-b.control-plane.svc.cluster.local:3001" {
		t.Fatalf("legacy POST dialed=%v", dialed)
	}

	// 3. WebSocket upgrade to legacy gateway also falls back to control-plane namespace on DNS not-found.
	dialed = nil
	wsConn, err := netSim.dialContext(t.Context(), "tcp", routerAddr)
	if err != nil {
		t.Fatalf("dial router for ws: %v", err)
	}
	defer wsConn.Close()
	_, _ = io.WriteString(wsConn, "GET /g/legacy-b/ws HTTP/1.1\r\nHost: router:3001\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	wsReader := bufio.NewReader(wsConn)
	wsResp, err := http.ReadResponse(wsReader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read ws response: %v", err)
	}
	wsPayload, _ := io.ReadAll(wsReader)
	if wsResp.StatusCode != http.StatusSwitchingProtocols || string(wsPayload) != "legacy-ws-ok" {
		t.Fatalf("legacy WS: status=%d payload=%q", wsResp.StatusCode, string(wsPayload))
	}
	if len(dialed) != 2 ||
		dialed[0] != "gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001" ||
		dialed[1] != "gateway-edge-legacy-b.control-plane.svc.cluster.local:3001" {
		t.Fatalf("legacy WS dialed=%v", dialed)
	}

	// 4. ECONNREFUSED against an isolated gateway fails fast without crossing to control-plane.
	dialed = nil
	refusedRes, err := client.Get("http://" + routerAddr + "/g/down-iso/health")
	if err != nil {
		t.Fatalf("down-iso request failed: %v", err)
	}
	refusedRes.Body.Close()
	if refusedRes.StatusCode != http.StatusBadGateway {
		t.Fatalf("down-iso status=%d, want 502", refusedRes.StatusCode)
	}
	if len(dialed) != 1 || dialed[0] != "gateway-edge-down-iso.control-plane-gateways.svc.cluster.local:3001" {
		t.Fatalf("ECONNREFUSED must not cross namespaces, dialed=%v", dialed)
	}

	// 5. Missing gateway in both namespaces returns 502.
	dialed = nil
	missRes, err := client.Get("http://" + routerAddr + "/g/missing-c/health")
	if err != nil {
		t.Fatalf("missing request failed: %v", err)
	}
	missRes.Body.Close()
	if missRes.StatusCode != http.StatusBadGateway {
		t.Fatalf("missing status=%d, want 502", missRes.StatusCode)
	}
	if len(dialed) != 2 {
		t.Fatalf("missing dialed=%v, want 2 attempts", dialed)
	}

	// 6. Fallback dial error (e.g. deadline exceeded) is preserved instead of masked by primary NXDOMAIN.
	fallbackDialer := namespaceFallbackDialer(func(_ context.Context, _, addr string) (net.Conn, error) {
		if strings.Contains(addr, ".control-plane-gateways.") {
			return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
		}
		return nil, context.DeadlineExceeded
	}, "control-plane-gateways", "control-plane")
	_, fbErr := fallbackDialer(t.Context(), "tcp", "gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001")
	if !errors.Is(fbErr, context.DeadlineExceeded) {
		t.Fatalf("fallback error=%v, want context.DeadlineExceeded", fbErr)
	}
}

func TestServerAllowsLocalOriginsOnlyWhenTurnedOnAndExact(t *testing.T) {
	for _, tc := range []struct {
		setting, origin string
		allowed         bool
	}{
		{"true", "http://localhost:5173", true},
		{"", "http://localhost:4322", false},
		{"1", "http://localhost:4322", false},
		{"TRUE", "http://localhost:4322", false},
		{"true", "https://localhost:4322", false},
		{"true", "http://127.0.0.1:4322", false},
		{"true", "http://localhost.example.com:80", false},
		{"true", "http://localhost:4322.example.com", false},
	} {
		router := NewServer(ServerOptions{Getenv: func(k string) string {
			return map[string]string{"K8S_NAMESPACE": "octogee", "OCTOGEE_ALLOW_LOCAL_ORIGINS": tc.setting}[k]
		}, DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
		}})
		req := httptest.NewRequest(http.MethodOptions, "/g/shared-retired/chat-model", nil)
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		want := ""
		if tc.allowed {
			want = tc.origin
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("setting %q, origin %s: allows %q", tc.setting, tc.origin, got)
		}
	}
}

func TestServerLogsUpstreamDNSNotFoundAsWarningAndRealFailuresAsError(t *testing.T) {
	cases := []struct {
		name         string
		gatewayID    string
		dialErr      error
		wantSeverity string
		wantReason   string
	}{
		{
			name:         "unknown gateway NXDOMAIN logs WARNING",
			gatewayID:    "default",
			dialErr:      &net.DNSError{Err: "no such host", Name: "gateway-edge-default.octogee.svc.cluster.local", IsNotFound: true},
			wantSeverity: "WARNING",
			wantReason:   "gateway_unreachable",
		},
		{
			name:         "connection refused logs ERROR",
			gatewayID:    "walter",
			dialErr:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			wantSeverity: "ERROR",
			wantReason:   "gateway_unreachable",
		},
		{
			name:         "DNS server timeout logs ERROR",
			gatewayID:    "walter",
			dialErr:      &net.DNSError{Err: "i/o timeout", Name: "gateway-edge-walter.octogee.svc.cluster.local", IsTimeout: true, IsNotFound: false},
			wantSeverity: "ERROR",
			wantReason:   "gateway_timeout",
		},
		{
			name:         "dial deadline exceeded logs ERROR",
			gatewayID:    "walter",
			dialErr:      context.DeadlineExceeded,
			wantSeverity: "ERROR",
			wantReason:   "gateway_timeout",
		},
	}

	for _, tc := range cases {
		t.Run("http/"+tc.name, func(t *testing.T) {
			netSim := newPipeNetwork(t)
			var logBuf bytes.Buffer
			logger, err := NewLogger("gateway-router", func(string) string { return "" }, &logBuf)
			if err != nil {
				t.Fatal(err)
			}
			router := NewServer(ServerOptions{
				Getenv: func(k string) string {
					if k == "K8S_NAMESPACE" {
						return "octogee"
					}
					return ""
				},
				Log:  logger.Error,
				Warn: logger.Warn,
				Info: logger.Info,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, tc.dialErr
				},
			})
			routerAddr := netSim.serve("router:3001", router)
			client := netSim.httpClient()

			res, err := client.Get("http://" + routerAddr + "/g/" + tc.gatewayID + "/byosub/health")
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			_ = json.NewDecoder(res.Body).Decode(&payload)
			res.Body.Close()

			if res.StatusCode != http.StatusBadGateway || payload["error"] != "gateway upstream unavailable" || payload["reason"] != tc.wantReason || payload["gatewayId"] != tc.gatewayID {
				t.Fatalf("unexpected 502 response: status=%d payload=%v", res.StatusCode, payload)
			}

			var entry map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
				t.Fatalf("expected structured log line, got %q: %v", logBuf.String(), err)
			}
			if entry["severity"] != tc.wantSeverity || entry["message"] != "[gateway-router] upstream HTTP proxy failed" || entry["gatewayId"] != tc.gatewayID {
				t.Fatalf("unexpected log entry: %v (want severity %s)", entry, tc.wantSeverity)
			}
		})

		t.Run("ws/"+tc.name, func(t *testing.T) {
			netSim := newPipeNetwork(t)
			var logBuf bytes.Buffer
			logger, err := NewLogger("gateway-router", func(string) string { return "" }, &logBuf)
			if err != nil {
				t.Fatal(err)
			}
			router := NewServer(ServerOptions{
				Getenv: func(k string) string {
					if k == "K8S_NAMESPACE" {
						return "octogee"
					}
					return ""
				},
				Log:  logger.Error,
				Warn: logger.Warn,
				Info: logger.Info,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, tc.dialErr
				},
			})
			routerAddr := netSim.serve("router:3001", router)

			conn, err := netSim.dialContext(context.Background(), "tcp", routerAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "GET /g/"+tc.gatewayID+"/mm/websocket HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n\r\n")
			raw, _ := io.ReadAll(conn)
			if string(raw) != "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n" {
				t.Fatalf("expected 502 Bad Gateway close response, got %q", string(raw))
			}

			var entry map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &entry); err != nil {
				t.Fatalf("expected structured log line, got %q: %v", logBuf.String(), err)
			}
			if entry["severity"] != tc.wantSeverity || entry["message"] != "[gateway-router] upstream WebSocket proxy failed" || entry["gatewayId"] != tc.gatewayID {
				t.Fatalf("unexpected log entry: %v (want severity %s)", entry, tc.wantSeverity)
			}
		})
	}
}
