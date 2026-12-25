package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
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

func TestServerRoutesToGatewayNamespaceWhenConfigured(t *testing.T) {
	netSim := newPipeNetwork(t)
	var dialed []string
	netSim.serve("gateway-edge-shared-a.octogee-test-gateways.svc.cluster.local:3001", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "isolated:"+r.URL.RequestURI())
	}))

	env := map[string]string{
		"K8S_NAMESPACE":     "octogee-test",
		"GATEWAY_NAMESPACE": "octogee-test-gateways",
	}
	router := NewServer(ServerOptions{
		Getenv: func(k string) string { return env[k] },
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			return netSim.dialContext(ctx, network, addr)
		},
	})
	routerAddr := netSim.serve("router:3001", router)
	client := netSim.httpClient()

	res, err := client.Get("http://" + routerAddr + "/g/shared-a/health")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != "isolated:/api/g/shared-a/health" {
		t.Fatalf("status=%d body=%q", res.StatusCode, string(body))
	}
	if len(dialed) != 1 || dialed[0] != "gateway-edge-shared-a.octogee-test-gateways.svc.cluster.local:3001" {
		t.Fatalf("dialed=%v, want gateway-edge-shared-a.octogee-test-gateways.svc.cluster.local:3001", dialed)
	}
}
