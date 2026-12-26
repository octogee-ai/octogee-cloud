package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

func TestServerSplitsControlPlaneAPIAndMixedFleetGatewayNamespaces(t *testing.T) {
	signingKey, _ := generateTestKeyPair(t)
	var hosts []string
	var lastBody string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host+r.URL.Path)
		if r.URL.Host == "gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001" {
			return nil, &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true}
		}
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "control-plane",
			"GATEWAY_NAMESPACE":        "control-plane-gateways",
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
		name      string
		path      string
		body      string
		wantHosts []string
	}{
		{
			name:      "migrated gateway hits isolated namespace directly",
			path:      "/internal/openclaw/mattermost/shared-a/mattermost/interactions/default",
			body:      `{"context":{"action":"approve"}}`,
			wantHosts: []string{"gateway-edge-shared-a.control-plane-gateways.svc.cluster.local:3001/api/g/shared-a/internal/openclaw/mattermost/interactions/default"},
		},
		{
			name: "legacy gateway falls back to control-plane namespace",
			path: "/internal/openclaw/mattermost/legacy-b/mattermost/interactions/default",
			body: `{"context":{"action":"legacy-approve"}}`,
			wantHosts: []string{
				"gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001/api/g/legacy-b/internal/openclaw/mattermost/interactions/default",
				"gateway-edge-legacy-b.control-plane.svc.cluster.local:3001/api/g/legacy-b/internal/openclaw/mattermost/interactions/default",
			},
		},
		{
			name:      "control-ui command targets control-plane octogee-api",
			path:      "/internal/mattermost/commands/control-ui",
			body:      "team_id=t1&token=tok",
			wantHosts: []string{"octogee-api.control-plane.svc.cluster.local:3001/internal/mattermost/commands/control-ui"},
		},
	} {
		hosts = nil
		lastBody = ""
		resp, err := client.Post(srv.URL+tc.path, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("%s: POST %s: %v", tc.name, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: POST %s: status=%d", tc.name, tc.path, resp.StatusCode)
		}
		if len(hosts) != len(tc.wantHosts) {
			t.Fatalf("%s: routed to %v, want %v", tc.name, hosts, tc.wantHosts)
		}
		for i := range tc.wantHosts {
			if hosts[i] != tc.wantHosts[i] {
				t.Fatalf("%s: host[%d]=%q, want %q", tc.name, i, hosts[i], tc.wantHosts[i])
			}
		}
		if lastBody != tc.body {
			t.Fatalf("%s: body=%q, want %q", tc.name, lastBody, tc.body)
		}
	}
}

func TestServerDoesNotReplayPostWriteErrorAndPreservesFallbackTimeout(t *testing.T) {
	signingKey, _ := generateTestKeyPair(t)
	var hosts []string
	var loggedErrors []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		switch r.URL.Host {
		case "gateway-edge-eof-gw.control-plane-gateways.svc.cluster.local:3001":
			return nil, io.EOF
		case "gateway-edge-reset-gw.control-plane-gateways.svc.cluster.local:3001":
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
		case "gateway-edge-timeout-gw.control-plane-gateways.svc.cluster.local:3001":
			return nil, &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true}
		case "gateway-edge-timeout-gw.control-plane.svc.cluster.local:3001":
			return nil, context.DeadlineExceeded
		default:
			t.Fatalf("unexpected fallback host dialed: %s", r.URL.Host)
			return nil, nil
		}
	})
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		env: map[string]string{
			"K8S_NAMESPACE":            "control-plane",
			"GATEWAY_NAMESPACE":        "control-plane-gateways",
			"AGENT_CONTROL_ROUTER_KEY": signingKey,
		},
		transport: transport,
		log: func(_ string, meta map[string]any) {
			if e, ok := meta["error"].(string); ok {
				loggedErrors = append(loggedErrors, e)
			}
		},
	})
	if err != nil {
		t.Fatalf("newMattermostCallbackRouterHandler: %v", err)
	}
	pn := newPipeNetwork()
	srv := pn.serve(t, handler)
	client := pn.client()

	for _, gw := range []string{"eof-gw", "reset-gw"} {
		hosts = nil
		resp, err := client.Post(srv.URL+"/internal/openclaw/mattermost/"+gw+"/mattermost/interactions/default", "application/json", strings.NewReader(`{"action":"mutate"}`))
		if err != nil {
			t.Fatalf("POST %s: %v", gw, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s: status=%d, want 502", gw, resp.StatusCode)
		}
		if len(hosts) != 1 {
			t.Fatalf("%s: post-write error must not retry across namespaces, got attempts=%v", gw, hosts)
		}
	}

	hosts = nil
	loggedErrors = nil
	resp, err := client.Post(srv.URL+"/internal/openclaw/mattermost/timeout-gw/mattermost/interactions/default", "application/json", strings.NewReader(`{"action":"slow"}`))
	if err != nil {
		t.Fatalf("POST timeout-gw: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("timeout-gw: status=%d, want 502", resp.StatusCode)
	}
	if len(hosts) != 2 ||
		hosts[0] != "gateway-edge-timeout-gw.control-plane-gateways.svc.cluster.local:3001" ||
		hosts[1] != "gateway-edge-timeout-gw.control-plane.svc.cluster.local:3001" {
		t.Fatalf("timeout-gw hosts=%v", hosts)
	}
	if len(loggedErrors) != 1 || loggedErrors[0] != "upstream_timeout" {
		t.Fatalf("expected fallback deadline exceeded to report upstream_timeout, got %v", loggedErrors)
	}
}
