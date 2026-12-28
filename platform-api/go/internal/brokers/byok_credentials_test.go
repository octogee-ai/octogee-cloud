package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type credTestStore struct {
	*mockBrokerAllStore
	subs []map[string]any
}

func (s *credTestStore) SubscriptionSummaries(_ context.Context, _ string) ([]map[string]any, error) {
	return s.subs, nil
}

type credTestSecrets struct {
	secretstore.SecretStore
	values map[string]string
}

func (s *credTestSecrets) ReadSecret(_ context.Context, name, _ string) (string, error) {
	return s.values[name], nil
}

func TestExpiredClaudeSsoCredentialDetection(t *testing.T) {
	nowMs := int64(2000000)
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"expired", `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1999999}}`, true},
		{"equal-now", `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":2000000}}`, true},
		{"future", `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":2000001}}`, false},
		{"setup-token", "sk-ant-oat01-fixture", false},
		{"invalid-json", "{bad", false},
		{"missing-expires", `{"claudeAiOauth":{"accessToken":"a"}}`, false},
		{"zero-expires", `{"claudeAiOauth":{"expiresAt":0}}`, false},
	}
	for _, tc := range cases {
		if got := expiredClaudeSsoCredential(tc.raw, nowMs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGatewayReadsItsOwnersKeyForEveryKeyProvider(t *testing.T) {
	base, ctx := usageTestFixture("isolated", "User1")
	secrets := &credTestSecrets{values: map[string]string{"byok-alice-google": "wrong", "byok-eve-openai": "wrong"}}
	providers := []string{"openai", "anthropic", "openrouter", "grok", "minimax", "openai-compatible"}
	for _, provider := range providers {
		secrets.values["byok-alice-"+provider] = provider + "-key"
	}
	h := NewByokBrokerHandler(ByokBrokerDeps{Store: base, Secrets: secrets})
	for _, provider := range providers {
		status, _, body := postJSONMap(t, h, ctx, "/api-key", `{"id":"byok-alice-`+provider+`"}`)
		if status != http.StatusOK || body["value"] != provider+"-key" {
			t.Errorf("%s: status=%d body=%v", provider, status, body)
		}
	}
	for id, want := range map[string]int{"byok-alice-google": http.StatusBadRequest, "byok-eve-openai": http.StatusForbidden} {
		if status, _, body := postJSONMap(t, h, ctx, "/api-key", `{"id":"`+id+`"}`); status != want {
			t.Errorf("%s: status=%d body=%v, want %d", id, status, body, want)
		}
	}
}

func TestByosubCredOmitsExpiredClaudeSso(t *testing.T) {
	base, ctx := usageTestFixture("isolated", "User1")
	base.roots["gw1"] = &platformstate.GatewayRoot{
		GatewayID:     "gw1",
		GatewayClass:  "isolated",
		DesiredStatus: "running",
		OwnerUID:      strPtr("User1"),
	}
	store := &credTestStore{
		mockBrokerAllStore: base,
		subs:               []map[string]any{{"provider": "anthropic", "status": "connected"}},
	}
	secrets := &credTestSecrets{values: map[string]string{
		"byosub-User1-anthropic": `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1000}}`,
	}}
	deps := ByokBrokerDeps{
		Store:   store,
		Secrets: secrets,
		Now:     func() time.Time { return time.UnixMilli(2000) },
	}
	h := NewByokBrokerHandler(deps)

	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/byosub-cred", strings.NewReader(`{"agentId":"octogee-alice-coach"}`)).WithContext(
			middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "User1"}),
		)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Only expired Claude SSO -> 404 not_found so gateways do not abort activation.
	if rec := call(); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for expired-only claude SSO, got %d %s", rec.Code, rec.Body.String())
	}

	// When another connected provider is valid, return only the valid provider.
	store.subs = append(store.subs, map[string]any{"provider": "openai", "status": "connected"})
	secrets.values["byosub-User1-openai"] = `{"tokens":{"access_token":"a","refresh_token":"r"}}`
	rec := call()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid openai provider, got %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Credentials []struct {
			Provider string `json:"provider"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Credentials) != 1 || payload.Credentials[0].Provider != "openai" {
		t.Fatalf("expected only openai credential, got %+v", payload.Credentials)
	}

	// Non-expired Claude SSO is still returned normally.
	secrets.values["byosub-User1-anthropic"] = `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":5000}}`
	rec = call()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with non-expired claude SSO, got %d %s", rec.Code, rec.Body.String())
	}
	payload.Credentials = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Credentials) != 2 {
		t.Fatalf("expected both providers when claude SSO is valid, got %+v", payload.Credentials)
	}
}
