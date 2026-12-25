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
	"net/http"
	"net/http/httptest"
	"strings"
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

	// 2. Legacy gateway recorded in control-plane via heartbeat.internalUrl routes directly to control-plane.
	mock.fleet = &platformstate.FleetRegistryRecord{
		GatewayID: "legacy-b",
		Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-legacy-b.control-plane.svc.cluster.local:18789"},
	}
	gotLegacy, err := d.modelSyncTargets(context.Background(), "legacy-b")
	if err != nil {
		t.Fatalf("modelSyncTargets legacy heartbeat: %v", err)
	}
	wantLegacy := "http://gateway-edge-legacy-b.control-plane.svc.cluster.local:3001/api/g/legacy-b/internal/model-credential-sync"
	if len(gotLegacy) != 1 || gotLegacy[0] != wantLegacy {
		t.Fatalf("modelSyncTargets legacy heartbeat = %v, want [%s]", gotLegacy, wantLegacy)
	}

	// 3. Gateway with explicit helm.namespace routes directly to that recorded namespace (takes precedence over heartbeat).
	mock.fleet = &platformstate.FleetRegistryRecord{
		GatewayID: "moved-c",
		Helm:      map[string]any{"namespace": "control-plane-gateways"},
		Heartbeat: map[string]any{"internalUrl": "http://octogee-gateway-moved-c.control-plane.svc.cluster.local:18789"},
	}
	gotMoved, err := d.modelSyncTargets(context.Background(), "moved-c")
	if err != nil {
		t.Fatalf("modelSyncTargets helm namespace: %v", err)
	}
	wantMoved := "http://gateway-edge-moved-c.control-plane-gateways.svc.cluster.local:3001/api/g/moved-c/internal/model-credential-sync"
	if len(gotMoved) != 1 || gotMoved[0] != wantMoved {
		t.Fatalf("modelSyncTargets helm namespace = %v, want [%s]", gotMoved, wantMoved)
	}

	// 4. When GATEWAY_NAMESPACE is unset, single-namespace fallback targets K8S_NAMESPACE only.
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
