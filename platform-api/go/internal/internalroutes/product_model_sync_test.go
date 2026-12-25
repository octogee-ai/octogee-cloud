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

func TestModelSyncURLUsesGatewayNamespaceWhenSet(t *testing.T) {
	t.Setenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE", "")
	t.Setenv("K8S_NAMESPACE", "octogee-test")
	t.Setenv("GATEWAY_NAMESPACE", "octogee-test-gateways")
	d := PlatformStateAPIDeps{Store: &modelSyncStore{&mockPlatformStore{}}}

	got, err := d.modelSyncURL(context.Background(), "shared-a")
	if err != nil {
		t.Fatalf("modelSyncURL: %v", err)
	}
	want := "http://gateway-edge-shared-a.octogee-test-gateways.svc.cluster.local:3001/api/g/shared-a/internal/model-credential-sync"
	if got != want {
		t.Fatalf("modelSyncURL = %q, want %q", got, want)
	}

	t.Setenv("GATEWAY_NAMESPACE", "")
	gotFallback, err := d.modelSyncURL(context.Background(), "shared-a")
	if err != nil {
		t.Fatalf("modelSyncURL fallback: %v", err)
	}
	wantFallback := "http://gateway-edge-shared-a.octogee-test.svc.cluster.local:3001/api/g/shared-a/internal/model-credential-sync"
	if gotFallback != wantFallback {
		t.Fatalf("modelSyncURL fallback = %q, want %q", gotFallback, wantFallback)
	}
}
