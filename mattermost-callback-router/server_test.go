package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestServerRefusesToStartWithoutSigningKey(t *testing.T) {
	_, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{"K8S_NAMESPACE": "octogee"},
	})
	if err == nil {
		t.Fatal("expected error without AGENT_CONTROL_ROUTER_KEY")
	}
}

func TestServerSignsAndRoutesVMGatewayFromFile(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, pub := generateTestKeyPair(t)
	var mu sync.Mutex
	var seen []string

	verifyingUpstream := func(name string) *pipeServer {
		return pn.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			ok := verifyAgentControlProof(
				body,
				r.Header.Get("x-octogee-agent-control-gateway"),
				r.Header.Get("x-octogee-agent-control-timestamp"),
				r.Header.Get("x-octogee-agent-control-signature"),
				pub,
				mustParseInt64(t, r.Header.Get("x-octogee-agent-control-timestamp")),
			)
			status := "unverified"
			if ok {
				status = "verified"
			}
			mu.Lock()
			seen = append(seen, name+" "+r.URL.RequestURI()+" "+status)
			mu.Unlock()
			_, _ = w.Write([]byte(name))
		}))
	}

	vmEdge := verifyingUpstream("vm")
	shared := verifyingUpstream("shared")

	dir := t.TempDir()
	routesFile := filepath.Join(dir, "routes.json")
	if err := os.WriteFile(routesFile, []byte(`{"b-vm":"127.0.0.1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "octogee",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
			"GATEWAY_VM_ROUTES_FILE":   routesFile,
		},
		edgePort:     vmEdge.Port,
		targetOrigin: func(string) string { return shared.URL },
		transport:    pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	routerSrv := pn.serve(t, handler)

	send := func(gatewayID string) string {
		resp, err := client.Post(
			routerSrv.URL+"/internal/openclaw/mattermost/"+gatewayID+"/mattermost/interactions/default",
			"application/json",
			strings.NewReader(`{"context":{"action":"approve"}}`),
		)
		if err != nil {
			t.Fatalf("POST %s: %v", gatewayID, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if got := send("b-vm"); got != "vm" {
		t.Fatalf("b-vm = %q, want vm", got)
	}
	if got := send("walter"); got != "shared" {
		t.Fatalf("walter = %q, want shared", got)
	}

	mu.Lock()
	defer mu.Unlock()
	expected := []string{
		"vm /api/g/b-vm/internal/openclaw/mattermost/interactions/default verified",
		"shared /api/g/walter/internal/openclaw/mattermost/interactions/default verified",
	}
	if len(seen) != len(expected) {
		t.Fatalf("seen = %#v, want %#v", seen, expected)
	}
	for i := range expected {
		if seen[i] != expected[i] {
			t.Fatalf("seen[%d] = %q, want %q", i, seen[i], expected[i])
		}
	}
}

func TestServerAnswersHealthWithoutContactingGateway(t *testing.T) {
	pn := newPipeNetwork()
	client := pn.client()
	signingKey, _ := generateTestKeyPair(t)
	called := false
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "octogee",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		},
		targetOrigin: func(string) string {
			called = true
			return "http://127.0.0.1:1"
		},
		transport: pn.transport(),
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	routerSrv := pn.serve(t, handler)

	resp, err := client.Get(routerSrv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != `{"status":"ok"}` {
		t.Fatalf("body = %q, want {\"status\":\"ok\"}", string(b))
	}
	if called {
		t.Fatal("health contacted a gateway")
	}
}

func mustParseInt64(t *testing.T, s string) int64 {
	t.Helper()
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("parse int64 %q: %v", s, err)
	}
	return v
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestServerSplitsControlPlaneAPIAndIsolatedGatewayNamespace(t *testing.T) {
	signingKey, _ := generateTestKeyPair(t)
	var hosts []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host+r.URL.Path)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "octogee-test",
			"GATEWAY_NAMESPACE":        "octogee-test-gateways",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		},
		transport: transport,
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	pn := newPipeNetwork()
	srv := pn.serve(t, handler)
	client := pn.client()

	for _, tc := range []struct {
		path string
		body string
		want string
	}{
		{
			path: "/internal/openclaw/mattermost/shared-a/mattermost/interactions/default",
			body: `{"context":{"action":"approve"}}`,
			want: "gateway-edge-shared-a.octogee-test-gateways.svc.cluster.local:3001/api/g/shared-a/internal/openclaw/mattermost/interactions/default",
		},
		{
			path: "/internal/mattermost/commands/control-ui",
			body: "team_id=t1&token=tok",
			want: "octogee-api.octogee-test.svc.cluster.local:3001/internal/mattermost/commands/control-ui",
		},
	} {
		hosts = nil
		resp, err := client.Post(srv.URL+tc.path, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("POST %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s: status=%d", tc.path, resp.StatusCode)
		}
		if len(hosts) != 1 || hosts[0] != tc.want {
			t.Fatalf("POST %s: routed to %v, want [%s]", tc.path, hosts, tc.want)
		}
	}
}
