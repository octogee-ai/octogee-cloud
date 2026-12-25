package internalroutes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
)

func (m *mockPlatformStore) SnapshotAgentModels(context.Context, string) (map[string]any, error) {
	return nil, nil
}

type modelSyncStore struct{ *mockPlatformStore }

func (m *modelSyncStore) SnapshotAgentModels(context.Context, string) (map[string]any, error) {
	return map[string]any{"coach": map[string]any{"primary": "foo", "fallbacks": []string{}}}, nil
}
func (m *modelSyncStore) GetModelCredential(context.Context, string) (*platformstate.ModelCredentialRecord, error) {
	return &platformstate.ModelCredentialRecord{Provider: "openai", Mode: "api_key", SecretName: "never-in-payload", Status: "active", Active: true}, nil
}

func TestModelSync(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BYOT_SYNC_INTERNAL_SIGNING_SECRET", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	t.Setenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE", "")
	t.Setenv("K8S_NAMESPACE", "ns")
	slug, vm := "alice", "gce-vm"
	store := &modelSyncStore{&mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{"alice": {UID: "alice", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}, "none": {}, "bad": {Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "a/b"}}}}}
	d := PlatformStateAPIDeps{Store: store}
	for _, tc := range []struct {
		record *platformstate.FleetRegistryRecord
		host   string
	}{
		{nil, "gateway-edge-gw1.ns.svc.cluster.local"},
		{&platformstate.FleetRegistryRecord{Runtime: &vm, VM: map[string]any{"status": "RUNNING", "internalIp": "10.0.0.7"}}, "10.0.0.7"},
		{&platformstate.FleetRegistryRecord{Runtime: &vm, VM: map[string]any{"status": "STOPPED", "internalIp": "10.0.0.7"}}, ""},
	} {
		store.fleet = tc.record
		url, err := d.modelSyncURL(context.Background(), "gw1")
		if (err != nil) != (tc.host == "") || !strings.Contains(url, tc.host) {
			t.Errorf("url=%s err=%v", url, err)
		}
	}
	received := make(chan bool, 2)
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		sig, _ := hex.DecodeString(r.Header.Get("x-byot-sync-signature"))
		ts := r.Header.Get("x-byot-sync-timestamp")
		var body map[string]any
		if r.URL.Path != "/api/g/gw1/internal/model-credential-sync" || r.Method != "POST" || ts == "" || !ed25519.Verify(pub, append([]byte("v1\ngw1\n"+ts+"\n"), data...), sig) || json.Unmarshal(data, &body) != nil || bytes.Contains(data, []byte("never-in-payload")) {
			t.Error("bad sync request")
		}
		if !bytes.Contains(data, []byte(`"resolvedPolicy":{"modelAccess":"restricted"}`)) || body["username"] != "alice" || body["builderAgentDefault"] == nil || body["planInputs"] == nil {
			t.Errorf("policy or owner missing: %s", data)
		}
		if body["byotActive"] == true && (!bytes.Contains(data, []byte(`"byot":{"provider":"openai"}`)) || !bytes.Contains(data, []byte(`"agentModels"`))) {
			t.Error("model config missing")
		}
		w.WriteHeader(200)
		received <- true
	}))
	defer edge.Close()
	t.Setenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE", edge.URL+"/")
	d.ReadRuntimePolicies = func(context.Context, []string) (map[string]fleetbroker.RuntimePolicy, error) {
		return map[string]fleetbroker.RuntimePolicy{"alice": {ResolvedPolicy: map[string]any{"modelAccess": "restricted"}}}, nil
	}
	h := NewPlatformStateAPIHandler(d)
	for _, tc := range []struct {
		uid, body string
		code      int
		want      string
	}{
		{"missing", "{}", 404, "not_found"}, {"none", "{}", 200, "no_gateway"}, {"bad", "{}", 400, "invalid_gateway_id"},
		{"alice", `{"gatewayId":"gw2"}`, 409, "gateway_mismatch"},
		{"alice", `{"wait":true,"resolvedPolicy":{"modelAccess":"all"}}`, 200, `"synced":true`},
		{"alice", `{"byotActive":false,"systemConfig":{}}`, 202, `"triggered":true`},
	} {
		r := productCall(h, "POST", "/users/"+tc.uid+"/byot-sync", tc.body)
		if r.Code != tc.code || !strings.Contains(r.Body.String(), tc.want) {
			t.Fatalf("got %d %s", r.Code, r.Body)
		}
		if tc.code/100 == 2 && tc.uid == "alice" {
			select {
			case <-received:
			case <-time.After(3 * time.Second):
				t.Fatal("no sync")
			}
		}
	}
	d.ReadRuntimePolicies = func(context.Context, []string) (map[string]fleetbroker.RuntimePolicy, error) {
		return map[string]fleetbroker.RuntimePolicy{"alice": {Inactive: true}}, nil
	}
	if got := productCall(NewPlatformStateAPIHandler(d), "POST", "/users/alice/byot-sync", `{"wait":true}`); got.Code != 502 {
		t.Fatal(got.Code)
	}
}

type syncRoundTripFunc func(*http.Request) (*http.Response, error)

func (f syncRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestModelSyncTargetsSupportMixedFleetPlacementAndFallback(t *testing.T) {
	t.Setenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE", "")
	t.Setenv("K8S_NAMESPACE", "control-plane")
	t.Setenv("GATEWAY_NAMESPACE", "control-plane-gateways")
	mock := &mockPlatformStore{}
	d := PlatformStateAPIDeps{Store: &modelSyncStore{mock}}

	// 1. Gateway with no recorded placement targets isolated namespace first and falls back to control-plane.
	targets, err := d.modelSyncTargets(context.Background(), "shared-a")
	if err != nil {
		t.Fatalf("modelSyncTargets unrecorded: %v", err)
	}
	wantUnrecorded := []string{
		"http://gateway-edge-shared-a.control-plane-gateways.svc.cluster.local:3001/api/g/shared-a/internal/model-credential-sync",
		"http://gateway-edge-shared-a.control-plane.svc.cluster.local:3001/api/g/shared-a/internal/model-credential-sync",
	}
	if len(targets) != 2 || targets[0] != wantUnrecorded[0] || targets[1] != wantUnrecorded[1] {
		t.Fatalf("modelSyncTargets unrecorded = %v, want %v", targets, wantUnrecorded)
	}

	// 2. Legacy gateway recorded in control-plane via heartbeat.internalUrl tries control-plane first and falls back to isolated ns if stale.
	mock.fleet = &platformstate.FleetRegistryRecord{
		GatewayID: "legacy-b",
		Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-legacy-b.control-plane.svc.cluster.local:18789"},
	}
	gotLegacy, err := d.modelSyncTargets(context.Background(), "legacy-b")
	if err != nil {
		t.Fatalf("modelSyncTargets legacy heartbeat: %v", err)
	}
	wantLegacy := []string{
		"http://gateway-edge-legacy-b.control-plane.svc.cluster.local:3001/api/g/legacy-b/internal/model-credential-sync",
		"http://gateway-edge-legacy-b.control-plane-gateways.svc.cluster.local:3001/api/g/legacy-b/internal/model-credential-sync",
	}
	if len(gotLegacy) != 2 || gotLegacy[0] != wantLegacy[0] || gotLegacy[1] != wantLegacy[1] {
		t.Fatalf("modelSyncTargets legacy heartbeat = %v, want %v", gotLegacy, wantLegacy)
	}

	// 3. Gateway with explicit helm.namespace tries that namespace first and falls back to the other valid namespace if stale.
	mock.fleet = &platformstate.FleetRegistryRecord{
		GatewayID: "moved-c",
		Helm:      map[string]any{"namespace": "control-plane-gateways"},
		Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-moved-c.control-plane.svc.cluster.local:18789"},
	}
	gotMoved, err := d.modelSyncTargets(context.Background(), "moved-c")
	if err != nil {
		t.Fatalf("modelSyncTargets helm namespace: %v", err)
	}
	wantMoved := []string{
		"http://gateway-edge-moved-c.control-plane-gateways.svc.cluster.local:3001/api/g/moved-c/internal/model-credential-sync",
		"http://gateway-edge-moved-c.control-plane.svc.cluster.local:3001/api/g/moved-c/internal/model-credential-sync",
	}
	if len(gotMoved) != 2 || gotMoved[0] != wantMoved[0] || gotMoved[1] != wantMoved[1] {
		t.Fatalf("modelSyncTargets helm namespace = %v, want %v", gotMoved, wantMoved)
	}

	// 4. Unrelated namespaces in helm.namespace or heartbeat.internalUrl are strictly ignored.
	for _, badRecord := range []*platformstate.FleetRegistryRecord{
		{
			GatewayID: "rogue-1",
			Helm:      map[string]any{"namespace": "kube-system"},
		},
		{
			GatewayID: "rogue-2",
			Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-rogue-2.other-tenant.svc.cluster.local:18789"},
		},
		{
			GatewayID: "rogue-3",
			Helm:      map[string]any{"namespace": "attacker-ns"},
			Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-rogue-3.control-plane.svc.cluster.local:18789"},
		},
	} {
		mock.fleet = badRecord
		got, err := d.modelSyncTargets(context.Background(), badRecord.GatewayID)
		if err != nil {
			t.Fatalf("%s: modelSyncTargets: %v", badRecord.GatewayID, err)
		}
		for _, target := range got {
			if strings.Contains(target, "kube-system") || strings.Contains(target, "other-tenant") || strings.Contains(target, "attacker-ns") {
				t.Fatalf("%s: target escaped namespace allowlist: %q", badRecord.GatewayID, target)
			}
		}
		if badRecord.GatewayID == "rogue-3" && !strings.Contains(got[0], ".control-plane.svc.cluster.local") {
			t.Fatalf("rogue-3: expected valid heartbeat namespace fallback after ignoring disallowed helm.namespace, got %v", got)
		}
	}

	// 5. deliverModelSync falls back on DNS not-found, but never retries reset/EOF across namespaces.
	var seen []string
	dnsFallbackClient := &http.Client{
		Transport: syncRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r.URL.Host)
			if r.URL.Host == "gateway-edge-legacy-b.control-plane.svc.cluster.local:3001" {
				return nil, &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}),
	}
	if err := deliverModelSync(context.Background(), dnsFallbackClient, wantLegacy, "1", "sig", []byte(`{}`)); err != nil {
		t.Fatalf("expected DNS not-found fallback to succeed: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("expected 2 attempts on DNS not-found fallback, got %v", seen)
	}

	for _, transportErr := range []error{io.EOF, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}} {
		seen = nil
		noReplayClient := &http.Client{
			Transport: syncRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				seen = append(seen, r.URL.Host)
				return nil, transportErr
			}),
		}
		if err := deliverModelSync(context.Background(), noReplayClient, wantMoved, "1", "sig", []byte(`{}`)); err == nil {
			t.Fatalf("expected error for %v", transportErr)
		}
		if len(seen) != 1 {
			t.Fatalf("post-write %v must not retry across namespaces, got %v", transportErr, seen)
		}
	}

	// 6. When GATEWAY_NAMESPACE is unset, single-namespace fallback targets K8S_NAMESPACE only.
	mock.fleet = nil
	t.Setenv("GATEWAY_NAMESPACE", "")
	gotFallback, err := d.modelSyncTargets(context.Background(), "shared-a")
	if err != nil {
		t.Fatalf("modelSyncTargets single-ns fallback: %v", err)
	}
	wantFallback := "http://gateway-edge-shared-a.control-plane.svc.cluster.local:3001/api/g/shared-a/internal/model-credential-sync"
	if len(gotFallback) != 1 || gotFallback[0] != wantFallback {
		t.Fatalf("modelSyncTargets single-ns fallback = %v, want [%s]", gotFallback, wantFallback)
	}
}
