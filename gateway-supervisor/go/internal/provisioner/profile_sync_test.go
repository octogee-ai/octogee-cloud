package provisioner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func TestIsolatedProfileReconciliation(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-app-coach"
	type obj = map[string]any
	type cred = fleetbroker.SubscriptionCredential
	claim := identity.UserClaimRecord{BuilderSlug: "alice", OwnerUID: "owner", GatewayID: "gateway"}
	snapshot := ConfigGetResult{Config: obj{"agents": obj{"entries": obj{coach: obj{}, project: obj{}, "octogee-other-coach": obj{}}}}}
	runtime := &activationRPC{config: snapshot}
	rows := []cred{{Provider: "openai", SecretName: "byosub-owner-openai", Credential: "fixture"}}
	var writes []subscriptionInput
	s := profileSync{isolated: true,
		claim:      func() (*identity.UserClaimRecord, error) { copy := claim; return &copy, nil },
		readConfig: runtime.ConfigGet,
		fetch: func(_ context.Context, agent string) ([]cred, error) {
			if agent != coach {
				t.Fatal(agent)
			}
			return rows, nil
		},
		call: func(_ context.Context, method string, input subscriptionInput) (json.RawMessage, error) {
			if method != "profiles" || input.Action != "reconcile" || input.AgentID != coach || len(input.AgentIDs) != 2 || !slices.Contains(input.AgentIDs, coach) || !slices.Contains(input.AgentIDs, project) {
				t.Fatalf("unexpected profile scope: %q", input.AgentIDs)
			}
			writes = append(writes, input)
			return json.RawMessage(`{"ready":true}`), nil
		}}
	mux := http.NewServeMux()
	mountProfileSync(mux, "fixture", s.reconcile)
	req := func(key, slug, provider string, want int) {
		t.Helper()
		body, _ := json.Marshal(obj{"username": slug, "provider": provider})
		r := httptest.NewRequest("POST", "/internal/byosub/reconcile", strings.NewReader(string(body)))
		r.Header.Set(InternalServiceKeyHeader, key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), "fixture") {
			t.Fatalf("unexpected response %d %s", w.Code, w.Body.String())
		}
	}
	req("", "alice", "openai", 401)
	req("fixture", "other", "openai", 403)
	s.isolated = false
	req("fixture", "alice", "", 403)
	s.isolated = true
	req("fixture", "alice", "openai", 200)
	if len(writes) != 1 || !slices.Equal(writes[0].Disconnected, []string{"anthropic", "google"}) {
		t.Fatal("unexpected provider cleanup")
	}
	rows[0].SecretName = "byosub-other-openai"
	req("fixture", "alice", "openai", 503)
	rows = []cred{}
	req("fixture", "alice", "", 200)
	if len(writes) != 2 || len(writes[1].Disconnected) != 3 {
		t.Fatal("disconnect was not applied")
	}
	s.fetch = func(context.Context, string) ([]cred, error) { claim.OwnerUID = "other"; return rows, nil }
	req("fixture", "alice", "", 403)
	if len(writes) != 2 {
		t.Fatal("runtime changed during profile fetch")
	}

	// Expired subscription succeeds for general activation (provider == "") but
	// fails when that specific provider is explicitly required.
	claim.OwnerUID = "owner"
	rows = []cred{{Provider: "anthropic", SecretName: "byosub-owner-anthropic", Credential: "fixture"}}
	s.fetch = func(context.Context, string) ([]cred, error) { return rows, nil }
	s.call = func(_ context.Context, _ string, _ subscriptionInput) (json.RawMessage, error) {
		return json.RawMessage(`{"ready":true,"expired":["anthropic"]}`), nil
	}
	req("fixture", "alice", "", 200)
	req("fixture", "alice", "anthropic", 503)
}

func TestProfileSyncCommandRefusals(t *testing.T) {
	t.Setenv("GATEWAY_CLASS", "shared")
	if RunProfileSync([]string{"alice", "google"}) != 3 || RunProfileSync([]string{"alice", "foreign"}) != 2 {
		t.Fatal("accepted an invalid sync request")
	}
}
