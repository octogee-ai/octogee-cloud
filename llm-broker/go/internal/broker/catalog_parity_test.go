package broker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const testToken = "ogk_gw1_tok"

type resolverFunc func(ResolveProviderKeyInput) (*ProviderKey, error)

func (f resolverFunc) Resolve(_ context.Context, in ResolveProviderKeyInput) (*ProviderKey, error) {
	return f(in)
}
func (resolverFunc) Invalidate(string, *string) {}
func (resolverFunc) ClearCache()                {}

type unavailableStore struct{ pgstore.TokenStore }

func (unavailableStore) LookupTokenUncached(context.Context, string, int64) (model.ModelBrokerTokenLookup, error) {
	return model.ModelBrokerTokenLookup{}, errors.New("fixture-private-store")
}
func (unavailableStore) LookupToken(context.Context, string, int64) (model.ModelBrokerTokenLookup, error) {
	return model.ModelBrokerTokenLookup{}, errors.New("fixture-private-store")
}

func TestCatalogContract(t *testing.T) {
	const models = "GET /v1/models"
	const chat = "POST /v1/chat/completions"
	const messages = "POST /v1/messages"
	for provider, routes := range map[model.ModelBrokerProvider][]string{
		"anthropic":  {models, messages, "POST /v1/messages/count_tokens"},
		"openai":     {models, chat, "POST /v1/responses"},
		"openrouter": {models, chat},
		"vertex":     {models, messages, chat},
	} {
		t.Run(string(provider), func(t *testing.T) {
			agent, owner := "agent-"+string(provider), "u1"
			h, ledger, _, cleanup := testBrokerEnv(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("catalog used upstream") }), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				tokens.PutToken(testToken, model.ModelBrokerTokenRecord{Provider: provider, GatewayID: "gw1", OwnerUID: &owner, Purpose: model.PurposeModel, SecretName: "fixture-private-token", Trace: &model.ModelBrokerTokenTrace{AgentID: &agent}})
				d.Vertex = vertexFixture()
				d.RequireOwnerGrants = true
			})
			defer cleanup()
			w := brokerCall(h, "/v1/catalog?provider=other&ownerUid=other", testToken, "")
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%d %v", w.Code, w.Header())
			}
			var body struct {
				SchemaVersion                         int
				Provider, AgentID, Purpose, Admission string
				ProviderCredentialConfigured          bool
				Routes                                []struct{ Method, Path string }
				Models                                json.RawMessage
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.SchemaVersion != 1 || body.Provider != string(provider) || body.AgentID != agent || body.Purpose != "model" || body.Admission != "request-time" || !body.ProviderCredentialConfigured {
				t.Error("metadata mismatch")
			}
			modelJSON, _ := json.Marshal(ModelCatalogForProvider(string(provider)))
			if string(body.Models) != string(modelJSON) || string(body.Models) == "[]" {
				t.Error("model catalog mismatch")
			}
			var got []string
			for _, r := range body.Routes {
				got = append(got, r.Method+" "+r.Path)
			}
			if !reflect.DeepEqual(got, routes) {
				t.Errorf("routes: %v, want %v", got, routes)
			}
			for _, s := range []string{"fixture-private-", testToken, `"balance"`, `"limits"`} {
				if strings.Contains(w.Body.String(), s) {
					t.Error("unexpected private field")
				}
			}
			if page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 1}); err != nil || len(page.Events) > 0 {
				t.Error("catalog must not be metered")
			}
		})
	}
}

func TestCatalogDecisions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		status, reports int
	}{
		{"unknown", 401, 0}, {"expired", 401, 0}, {"revoked", 401, 0}, {"embeddings", 403, 0}, {"disabled", 403, 0}, {"unconfigured", 503, 0},
		{"late revoked", 401, 0}, {"late expired", 401, 0}, {"late disabled", 403, 0}, {"resolver", 503, 1}, {"store", 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reports, lookups int
			h, _, _, cleanup := testBrokerEnv(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") }), func(s *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.OnMeteringError = func(error) { reports++ }
				owner := "u1"
				record := model.ModelBrokerTokenRecord{Provider: model.ProviderOpenAI, GatewayID: "gw1", OwnerUID: &owner, Purpose: model.PurposeModel}
				transition := func(reason string) {
					switch reason {
					case "expired":
						record.ExpiresAt = int64Ptr(1)
					case "revoked":
						record.Revoked = true
					case "disabled":
						s.Users[owner].AccountLifecycle.Status = "suspended"
					case "embeddings":
						record.Purpose = model.PurposeEmbeddings
					case "store":
						d.Store = unavailableStore{d.Store}
					}
					tokens.PutToken(testToken, record)
				}
				transition(tc.name)
				d.ProviderKeyResolver = resolverFunc(func(in ResolveProviderKeyInput) (*ProviderKey, error) {
					lookups++
					if strings.HasPrefix(tc.name, "late ") {
						transition(strings.TrimPrefix(tc.name, "late "))
					}
					if tc.name == "resolver" {
						return nil, errors.New("fixture-private-diagnostic")
					}
					if tc.name == "unconfigured" {
						return nil, nil
					}
					return &ProviderKey{APIKey: "fixture-private-provider"}, nil
				})
			})
			defer cleanup()
			token := testToken
			if tc.name == "unknown" {
				token = "unrecognized"
			}
			w := brokerCall(h, "/v1/catalog", token, "")
			if w.Code != tc.status || reports != tc.reports || strings.Contains(w.Body.String(), "fixture-private") || strings.Contains(w.Body.String(), `"models"`) {
				t.Errorf("status %d reports %d", w.Code, reports)
			}
			if strings.HasPrefix(tc.name, "late ") && lookups != 1 {
				t.Error("missed post-resolution check")
			}
		})
	}
}

func TestCatalogRateByOwner(t *testing.T) {
	resolutions := 0
	h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(s *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		s.Users["u2"] = &model.PlatformUserRecord{UID: "u2", GatewayID: strPtr("gw1")}
		tokens.PutToken("ogk_gw1_second", model.ModelBrokerTokenRecord{Provider: model.ProviderOpenAI, GatewayID: "gw1", OwnerUID: strPtr("u2"), Purpose: model.PurposeModel, SecretName: "agent-model-token", Trace: &model.ModelBrokerTokenTrace{AgentID: strPtr("second")}})
		d.ProviderKeyResolver = resolverFunc(func(in ResolveProviderKeyInput) (*ProviderKey, error) {
			resolutions++
			return platformKeyResolution("fixture"), nil
		})
	})
	defer cleanup()
	// TestHealthzAndCatalog covers the default 120-request limit.
	h.catalogAuthLimiter = NewFixedWindowRateLimiter(60000, 1, h.now)
	if w := brokerCall(h, "/v1/catalog", testToken, ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := brokerCall(h, "/v1/catalog", testToken, ""); w.Code != 429 || resolutions != 1 {
		t.Fatalf("status=%d lookups=%d", w.Code, resolutions)
	}
	w := brokerCall(h, "/v1/catalog", "ogk_gw1_second", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"agentId":"second"`) || !strings.Contains(w.Body.String(), `"provider":"openai"`) {
		t.Error("second owner affected")
	}
}

func TestBrokerCatalogRefsMatchSharedCatalog(t *testing.T) {
	raw, err := os.ReadFile("../../../../core/go/modelcatalog/catalog.json")
	if err != nil {
		t.Fatalf("read shared core catalog.json: %v", err)
	}
	var entries []struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("unmarshal core catalog.json: %v", err)
	}
	want := make([]string, len(entries))
	for i, entry := range entries {
		want[i] = entry.Ref
	}
	got := make([]string, len(routableModelCatalog))
	for i, entry := range routableModelCatalog {
		got[i] = ModelRefForCatalogEntry(entry)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("routableModelCatalog refs diverged from core/go/modelcatalog/catalog.json: got %d refs, want %d refs", len(got), len(want))
	}
}

func TestEstimateAnthropicCostClaude55AndCacheReadParity(t *testing.T) {
	million := model.AnthropicTokenUsage{
		InputTokens:          1_000_000,
		OutputTokens:         1_000_000,
		CacheReadInputTokens: 1_000_000,
	}
	for _, tc := range []struct {
		modelID, pricingModel         string
		inputUSD, outputUSD, cacheUSD float64
	}{
		{"claude-opus-5-5", "opus-5.5", 4, 20, 0.2},
		{"claude-opus-5.5", "opus-5.5", 4, 20, 0.2},
		{"anthropic/claude-opus-5-5", "opus-5.5", 4, 20, 0.2},
		{"claude-opus-5", "opus-latest", 5, 25, 0.5},
		{"claude-sonnet-5-5", "sonnet-5.5", 2, 10, 0.1},
		{"claude-sonnet-5.5", "sonnet-5.5", 2, 10, 0.1},
		{"anthropic/claude-sonnet-5-5", "sonnet-5.5", 2, 10, 0.1},
		{"claude-sonnet-5", "sonnet-5", 2, 10, 0.2},
		{"claude-haiku-5-5", "haiku-5.5", 0.1, 0.5, 0.01},
		{"claude-haiku-5.5", "haiku-5.5", 0.1, 0.5, 0.01},
		{"anthropic/claude-haiku-5-5", "haiku-5.5", 0.1, 0.5, 0.01},
		{"claude-haiku-4-5", "haiku-4.5", 1, 5, 0.1},
	} {
		t.Run(tc.modelID, func(t *testing.T) {
			got := EstimateAnthropicCost(tc.modelID, million, model.CacheWrite5m)
			if got.PricingModel != tc.pricingModel {
				t.Errorf("pricingModel = %q, want %q", got.PricingModel, tc.pricingModel)
			}
			if math.Abs(got.Input-tc.inputUSD) > 1e-9 || math.Abs(got.Output-tc.outputUSD) > 1e-9 || math.Abs(got.CacheRead-tc.cacheUSD) > 1e-9 {
				t.Errorf("got input=%.6f output=%.6f cacheRead=%.6f, want %.6f / %.6f / %.6f",
					got.Input, got.Output, got.CacheRead, tc.inputUSD, tc.outputUSD, tc.cacheUSD)
			}
		})
	}
}
