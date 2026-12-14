package broker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	messageFixture = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"fixture-prompt"}]}`
	ownerSecret    = "byok-owner-one-anthropic"
)

func ownerCredential() *model.ModelCredentialRecord {
	return &model.ModelCredentialRecord{UID: "u1", Active: true, Provider: "anthropic", Mode: "api_key", Status: "active", SecretName: ownerSecret}
}

type countedState struct {
	*pgstore.InMemoryStateStore
	*pgstore.InMemoryTokenStore
	grants OwnerGrantReader
	fault  error
	reads  struct{ users, gateways, credentials, grants, tokens, secrets int }
}

func (s *countedState) GetUserRecord(ctx context.Context, id string) (*model.PlatformUserRecord, error) {
	s.reads.users++
	return s.InMemoryStateStore.GetUserRecord(ctx, id)
}
func (s *countedState) ReadGatewayAuthorization(ctx context.Context, id string) (*model.GatewayAuthorization, error) {
	s.reads.gateways++
	if s.fault != nil {
		return nil, s.fault
	}
	return s.InMemoryStateStore.ReadGatewayAuthorization(ctx, id)
}
func (s *countedState) GetModelCredential(ctx context.Context, id string) (*model.ModelCredentialRecord, error) {
	s.reads.credentials++
	return s.InMemoryStateStore.GetModelCredential(ctx, id)
}
func (s *countedState) GetOwnerGrant(ctx context.Context, id string) (*model.StoredOwnerGrant, error) {
	s.reads.grants++
	return s.grants.GetOwnerGrant(ctx, id)
}
func (s *countedState) LookupTokenRaw(ctx context.Context, hash string) (*model.ModelBrokerTokenRecord, error) {
	s.reads.tokens++
	return s.InMemoryTokenStore.LookupTokenRaw(ctx, hash)
}

func TestOwnerAndProviderDecisions(t *testing.T) {
	owner, slug, gw, other := "u1", "owner-one", "gw1", "elsewhere"
	for _, tc := range []struct {
		name               string
		allowed, wantError bool
	}{
		{"active", true, false}, {"suspended", false, false}, {"deletion_scheduled", false, false}, {"erasing", false, false},
		{"isolated", true, false}, {"unknown", false, false}, {"shared", false, false}, {"missing user", false, false}, {"invalid record", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &countedState{InMemoryStateStore: pgstore.NewInMemoryStateStore()}
			s.Gateways[gw] = &model.GatewayAuthorization{GatewayID: gw, OwnerUID: &owner}
			s.Users[owner] = &model.PlatformUserRecord{UID: owner}
			in := OwnerAccessInput{GatewayID: gw}
			switch tc.name {
			case "unknown":
				delete(s.Gateways, gw)
			case "shared":
				s.Gateways[gw].OwnerUID = nil
			case "missing user":
				delete(s.Users, owner)
			case "invalid record":
				s.fault = errors.New("malformed record")
			case "isolated":
			default:
				in.OwnerUID = &owner
				s.Users[owner].AccountLifecycle = &model.AccountLifecycle{Status: tc.name}
			}
			got, ok, err := NewOwnerResolver(s, 30000, 100, func() int64 { return 1 }).Resolve(t.Context(), in)
			if ok != tc.allowed || ok && got != owner || (err != nil) != tc.wantError {
				t.Error(got, ok, err)
			}
		})
	}
	for _, tc := range []struct {
		name, key string
		reads     int
		fail      bool
	}{
		{"shared", "platform", 0, false}, {"missing", "", 0, false}, {"different owner", "", 0, false}, {"parked", "", 0, false},
		{"changed", "", 1, false}, {"moved", "", 1, false}, {"revoked", "", 1, false}, {"unavailable", "", 0, true},
		{"openrouter", "router", 0, false}, {"active", "owner", 1, false}, {"inactive", "platform", 0, false},
		{"other provider", "platform", 0, false}, {"other secret", "", 0, false}, {"missing credential", "platform", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &countedState{InMemoryStateStore: pgstore.NewInMemoryStateStore()}
			s.Gateways[gw] = &model.GatewayAuthorization{GatewayID: gw, OwnerUID: &owner, BuilderSlug: &slug, GatewayClass: "isolated"}
			s.Users[owner] = &model.PlatformUserRecord{UID: owner, Slug: &slug, GatewayID: &gw}
			s.ModelCredentials[owner] = ownerCredential()
			provider := model.ProviderAnthropic
			switch tc.name {
			case "shared":
				s.Gateways[gw].GatewayClass = "shared"
			case "missing":
				delete(s.Gateways, gw)
			case "different owner":
				s.Gateways[gw].OwnerUID = &other
			case "parked":
				s.Users[owner].GatewayID = &other
			case "unavailable":
				s.fault = errors.New("store unavailable")
			case "openrouter":
				provider = model.ProviderOpenRouter
			case "inactive":
				s.ModelCredentials[owner].Active = false
			case "other provider":
				s.ModelCredentials[owner].Provider = "other"
			case "other secret":
				s.ModelCredentials[owner].SecretName = "different"
			case "missing credential":
				delete(s.ModelCredentials, owner)
			}
			read := func(_ context.Context, name, version string) (string, error) {
				s.reads.secrets++
				if name != ownerSecret || version != "latest" {
					t.Error("unexpected fixture read")
				}
				switch tc.name {
				case "changed":
					s.Gateways[gw].GatewayClass = "shared"
				case "moved":
					s.Users[owner].GatewayID = &other
				case "revoked":
					s.ModelCredentials[owner].Active = false
				}
				return " owner ", nil
			}
			resolver := NewProviderKeyResolver(s, map[model.ModelBrokerProvider]string{"anthropic": " platform ", "openrouter": " router "}, read, 30000, 100, func() int64 { return 1 })
			key, err := resolver.Resolve(t.Context(), ResolveProviderKeyInput{Provider: provider, Record: model.ModelBrokerTokenRecord{Provider: provider, GatewayID: gw, OwnerUID: &owner}})
			var got ProviderKey
			if key != nil {
				got = *key
			}
			expected := ProviderKey{}
			if tc.key != "" {
				expected = ProviderKey{APIKey: tc.key, Source: KeySourcePlatform}
			}
			if tc.key == "owner" {
				expected = ProviderKey{APIKey: "owner", Source: KeySourceOwnerModelCredential, SecretName: ownerSecret}
			}
			if got != expected || s.reads.secrets != tc.reads || (err != nil) != tc.fail {
				t.Errorf("source=%s reads=%d error=%v", got.Source, s.reads.secrets, err)
			}
		})
	}
}

func TestBrokerCacheLifecycle(t *testing.T) {
	now := int64(1700000000000)
	var s countedState
	calls := 0
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "owner" {
			t.Error("expected owner credential")
		}
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"msg%d","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":2}}`, calls)
	})
	h, _, _, cleanup := testBrokerEnv(t, upstream, func(state *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, ledger *pgstore.InMemoryUsageLedger, d *AppDeps) {
		state.ModelCredentials["u1"] = ownerCredential()
		s.InMemoryTokenStore = tokens
		s.InMemoryStateStore = state
		s.grants = ledger
		d.Now = func() int64 { return now }
		d.Store = pgstore.NewCachedTokenStore(&s, 30000, 100, d.Now)
		d.OwnerResolver = NewOwnerResolver(&s, 30000, 100, d.Now)
		d.GrantResolver = NewCachedOwnerGrantResolver(&s, &s, d.Rails, model.ModelBrokerTokenLimits{}, 30000, 100, d.Now, nil)
		d.ProviderKeyResolver = NewProviderKeyResolver(&s, d.ProviderKeys, func(context.Context, string, string) (string, error) { s.reads.secrets++; return "owner", nil }, 30000, 100, d.Now)
	})
	defer cleanup()
	send := func(code int) {
		t.Helper()
		w := brokerCall(h, "/v1/messages", testToken, messageFixture)
		if w.Code != code {
			t.Fatalf("want %d got %d %.100s", code, w.Code, w.Body.String())
		}
	}
	send(200)
	cold := s.reads
	if cold.users == 0 || cold.gateways == 0 || cold.credentials == 0 || cold.grants == 0 || cold.tokens != 1 || cold.secrets != 1 {
		t.Fatalf("cold reads: %+v", cold)
	}
	for i := 0; i < 5; i++ {
		now += 5000
		send(200)
	}
	if cold != s.reads {
		t.Fatalf("warm reads: %+v -> %+v", cold, s.reads)
	}
	now += 5001
	send(200)
	if s.reads.tokens != 2 || s.reads.secrets != 2 {
		t.Errorf("expired cache: %+v", s.reads)
	}
	s.RevokeHash(pgstore.HashBrokerToken(testToken), now)
	h.deps.Store.InvalidateToken(testToken)
	send(401)
}

func TestBrokerOwnerGrantIntegration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		source string
	}{
		{"shared", 200, KeySourcePlatform}, {"unknown shared owner", 403, ""}, {"missing owner grant", 403, ""},
		{"isolated", 200, KeySourceOwnerModelCredential}, {"operator fallback", 200, KeySourcePlatform}, {"read error", 503, ""},
		{"moved", 403, ""}, {"embeddings", 200, KeySourcePlatform},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reported := 0
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 200 {
					t.Error("unexpected upstream")
				}
				want := "plat-ant-key"
				if tc.source == KeySourceOwnerModelCredential {
					want = "owner"
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.name == "embeddings" {
					if r.Header.Get("Authorization") != "Bearer plat-oai-key" {
						t.Error("embedding provider")
					}
					_, _ = io.WriteString(w, `{"model":"text-embedding-3-small","data":[],"usage":{"prompt_tokens":16,"total_tokens":16}}`)
					return
				}
				if r.Header.Get("x-api-key") != want {
					t.Error("unexpected funding source")
				}
				_, _ = io.WriteString(w, `{"id":"fixture","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":2}}`)
			})
			h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(state *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, ledger *pgstore.InMemoryUsageLedger, d *AppDeps) {
				owner := "u1"
				d.RequireOwnerGrants = true
				d.OnMeteringError = func(error) { reported++ }
				rec := model.ModelBrokerTokenRecord{Provider: model.ProviderAnthropic, GatewayID: "gw1", OwnerUID: &owner, Purpose: model.PurposeModel, SecretName: "agent-model-token"}
				switch tc.name {
				case "shared", "unknown shared owner":
					state.Gateways["gw1"].GatewayClass = "shared"
					state.Gateways["gw1"].OwnerUID = nil
					if tc.name == "unknown shared owner" {
						rec.OwnerUID = nil
					}
				case "missing owner grant":
					rec.OwnerUID = nil
					rec.SecretName = "gateway"
				case "isolated", "read error":
					state.ModelCredentials[owner] = ownerCredential()
				case "moved":
					other := "gw2"
					state.Users[owner].GatewayID = &other
				case "embeddings":
					rec.Provider = model.ProviderOpenAI
					rec.Purpose = model.PurposeEmbeddings
					rec.SecretName = "agent-embedding-token"
				}
				tokens.PutToken(testToken, rec)
				if tc.name != "missing owner grant" && tc.name != "embeddings" {
					_, err := ledger.PutOwnerGrant(t.Context(), owner, model.OwnerModelBrokerGrant{Rail: SpendWindowRailID, Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: float64Ptr(10)}}, d.Now())
					if err != nil {
						t.Fatal(err)
					}
				}
				d.ProviderKeyResolver = NewProviderKeyResolver(state, d.ProviderKeys, func(context.Context, string, string) (string, error) {
					if tc.name == "read error" {
						return "", errors.New("fixture unavailable")
					}
					return "owner", nil
				}, 30000, 100, d.Now)
			})
			defer cleanup()
			path, body := "/v1/messages", messageFixture
			if tc.name == "embeddings" {
				path = "/v1/embeddings"
				body = `{"model":"text-embedding-3-small","input":"fixture"}`
			}
			w := brokerCall(h, path, testToken, body)
			if w.Code != tc.status {
				t.Fatalf("want %d got %d %.100s", tc.status, w.Code, w.Body.String())
			}
			if tc.name == "embeddings" && brokerCall(h, "/v1/messages", testToken, messageFixture).Code != 404 {
				t.Error("embeddings scope")
			}
			if tc.name == "read error" && reported != 1 {
				t.Error("missing error signal")
			}
			if tc.status != 200 {
				return
			}
			page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 10})
			if err != nil || len(page.Events) != 1 {
				t.Fatalf("usage count: %d %v", len(page.Events), err)
			}
			event := page.Events[0].Event
			if event["ownerUid"] != "u1" || event["gatewayId"] != "gw1" || event["providerKeySource"] != tc.source || tc.name == "isolated" && event["providerKeySecretName"] != ownerSecret {
				t.Error("incorrect attribution")
			}
		})
	}
}
