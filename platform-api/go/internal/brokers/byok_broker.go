package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	safeFlowIDRe            = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
	byosubProviders         = map[string]string{"openai-codex": "openai", "claude-max": "anthropic", "claude-cli": "anthropic", "google-plan": "google", "gemini-cli": "google", "openai": "openai", "anthropic": "anthropic", "google": "google"}
	supportedModelProviders = map[string]bool{"openai": true, "anthropic": true, "openrouter": true, "meta": true, "vertex": true}
)

type SubscriptionFlow struct {
	FlowID                  string  `json:"flowId"`
	UID                     string  `json:"uid"`
	GatewayID               string  `json:"gatewayId"`
	AgentID                 string  `json:"agentId"`
	Provider                string  `json:"provider"`
	ModelCredentialProvider *string `json:"modelCredentialProvider,omitempty"`
	CreatedAt               int64   `json:"createdAt"`
	ExpireAt                int64   `json:"expireAt"`
}

type ByokBrokerStore interface {
	GetGatewayRoot(context.Context, string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(context.Context, string) (*platformstate.FleetRegistryRecord, error)
	GetAssignment(context.Context, string, string) (*platformstate.GatewayAssignment, error)
	ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error)
	SubscriptionSummaries(context.Context, string) ([]map[string]any, error)
	WithSubscriptionOwner(context.Context, string, bool, func() error) error
	FindAgentOwner(context.Context, string) (*platformstate.PlatformUserRecord, error)
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error)
	PutModelCredential(ctx context.Context, cred platformstate.ModelCredentialRecord) error
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	CreateSubscriptionFlow(ctx context.Context, flow SubscriptionFlow) error
	GetSubscriptionFlow(ctx context.Context, flowID string) (*SubscriptionFlow, error)
	ReadUserUsageSummary(ctx context.Context, uid string, nowMs int64) (*usageledger.OwnerUsageSummary, error)
	ReadFundedBudgetLedger(ctx context.Context, ledgerKey string) (*usageledger.StoredFundedBudgetLedger, error)
}

type ByokBrokerDeps struct {
	Store        ByokBrokerStore
	Secrets      secretstore.SecretStore
	TokenStore   ModelBrokerTokenStore
	GrantMint    ModelGrantResolver
	AccessReader ProductModelAccessReader
	TurnVerifier func(ctx context.Context, r *http.Request, gatewayID, agentID, ownerUID string, owner *platformstate.PlatformUserRecord) bool
	Now          func() time.Time
}

const (
	agentTokenResponseCacheTTL = 60 * time.Second
	agentTokenExpirySkew       = time.Second
)

type tokenIssueFlight struct {
	done       chan struct{}
	result     map[string]any
	err        error
	settled    bool
	cacheUntil time.Time
}

type agentTokenCoordinator struct {
	mu      sync.Mutex
	now     func() time.Time
	flights map[string]*tokenIssueFlight
}

func (c *agentTokenCoordinator) run(key string, fn func() (map[string]any, error)) (map[string]any, error) {
	c.mu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*tokenIssueFlight)
	}
	requestedAt := c.now()
	for k, f := range c.flights {
		if f.settled && !requestedAt.Before(f.cacheUntil) {
			delete(c.flights, k)
		}
	}
	if f, ok := c.flights[key]; ok {
		c.mu.Unlock()
		<-f.done
		return f.result, f.err
	}
	f := &tokenIssueFlight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()

	f.result, f.err = fn()

	c.mu.Lock()
	settledAt := c.now()
	f.cacheUntil = settledAt.Add(agentTokenResponseCacheTTL)
	if exp, ok := f.result["expiresAt"].(*int64); ok && exp != nil {
		if expiry := time.UnixMilli(*exp).Add(-agentTokenExpirySkew); expiry.Before(f.cacheUntil) {
			f.cacheUntil = expiry
		}
	}
	if f.err != nil || !f.cacheUntil.After(settledAt) {
		delete(c.flights, key)
	} else {
		f.settled = true
	}
	c.mu.Unlock()
	close(f.done)
	return f.result, f.err
}

func SubscriptionFlowGatewayReader(store interface {
	GetSubscriptionFlow(ctx context.Context, flowID string) (*SubscriptionFlow, error)
}) middleware.FlowGatewayReader {
	return func(ctx context.Context, flowID string) (string, error) {
		f, err := store.GetSubscriptionFlow(ctx, flowID)
		if err != nil || f == nil {
			return "", err
		}
		return f.GatewayID, nil
	}
}

func boundGatewayForBroker(w http.ResponseWriter, r *http.Request, body map[string]any) (middleware.BoundTenant, bool) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, false
	}
	if claimed, _ := body["gatewayId"].(string); claimed != "" && claimed != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, false
	}
	return bound, true
}

func findAssignedUserByAgentID(ctx context.Context, store ByokBrokerStore, gatewayID, agentID string) (*platformstate.PlatformUserRecord, error) {
	if !byosubAgent.MatchString(agentID) {
		return nil, nil
	}
	users, err := store.ListUsersByGateway(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].OpenClaw.AgentID == agentID || slices.Contains(users[i].Agents.AgentIDs, agentID) {
			return &users[i], nil
		}
	}
	return nil, nil
}

func userAllowsInteractive(u *platformstate.PlatformUserRecord) bool {
	if u == nil {
		return false
	}
	if u.AccountLifecycle == nil {
		return true
	}
	return u.AccountLifecycle.Status == "" || u.AccountLifecycle.Status == "active"
}

func NewByokBrokerHandler(deps ByokBrokerDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	coord := &agentTokenCoordinator{now: nowFn}

	for _, path := range []string{"/api-key", "/byosub-cred", "/byosub-cred-syncback"} {
		mux.HandleFunc("POST "+path, deps.credentialRoute)
	}

	mux.HandleFunc("POST /agent-usage-status", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if _, pid, valid := slugFromAgentID(agentID); !valid || pid != "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		user, _ := credentialOwner(r.Context(), deps.Store, bound, agentID, false)
		if !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TurnVerifier != nil && !deps.TurnVerifier(r.Context(), r, bound.GatewayID, agentID, user.UID, user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		nowMs := nowFn().UnixMilli()
		res, err := buildAgentUsageStatus(r.Context(), deps, bound.GatewayID, user.UID, nowMs)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "agent usage unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, res.status)
	})

	mux.HandleFunc("POST /broker-inspect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		reqUID := strings.TrimSpace(stringValue(body["requesterUid"]))
		if len(body) != 2 || !safeAgentIDRe.MatchString(agentID) || reqUID == "" || len(reqUID) > 128 {
			server.WriteError(w, http.StatusBadRequest, "valid agentId and attested requester required")
			return
		}
		authorize := func() *platformstate.PlatformUserRecord {
			user, _ := credentialOwner(r.Context(), deps.Store, bound, agentID, false)
			if user == nil || user.UID != reqUID || (bound.OwnerUID != "" && bound.OwnerUID != user.UID) || !userAllowsInteractive(user) {
				return nil
			}
			if deps.TurnVerifier != nil && !deps.TurnVerifier(r.Context(), r, bound.GatewayID, agentID, user.UID, user) {
				return nil
			}
			return user
		}
		user := authorize()
		if user == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		nowMs := nowFn().UnixMilli()
		payload, err := buildBrokerInspectPayload(r.Context(), deps, bound.GatewayID, user.UID, agentID, nowMs)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "broker inspection unavailable")
			return
		}
		if authorize() == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, payload)
	})

	mux.HandleFunc("POST /byosub-user", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		uid := strings.TrimSpace(stringValue(body["uid"]))
		if uid == "" || len(uid) > 128 {
			server.WriteError(w, http.StatusBadRequest, "valid uid required")
			return
		}
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || !userAllowsInteractive(u) || u.Slug == nil || u.Gateway == nil || u.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if !sharedAssignmentAllowsBroker(r.Context(), deps.Store, bound, u) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		var refProvider any
		providers, err := connectedSubscriptions(r.Context(), deps.Store, uid)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if len(providers) > 0 {
			refProvider = providers[0]
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"user": map[string]any{
				"uid":         uid,
				"slug":        *u.Slug,
				"gatewayId":   bound.GatewayID,
				"refProvider": refProvider,
			},
		})
	})

	mux.HandleFunc("POST /agent-model-token", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		provider := strings.TrimSpace(stringValue(body["provider"]))
		purpose := strings.TrimSpace(stringValue(body["purpose"]))
		if provider == "" {
			provider = "anthropic"
		}
		if purpose == "" || purpose == "chat" {
			purpose = "model"
		}
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if !supportedModelProviders[provider] {
			server.WriteError(w, http.StatusBadRequest, "unsupported provider")
			return
		}
		if (purpose != "model" && purpose != "embeddings") || (purpose == "embeddings" && provider != "openai") {
			server.WriteError(w, http.StatusBadRequest, "unsupported purpose")
			return
		}
		user, outbound := credentialOwner(r.Context(), deps.Store, bound, agentID, true)
		if !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TokenStore == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "token_store_unavailable")
			return
		}
		issueKey := bound.GatewayID + ":" + bound.PodName + ":" + agentID + ":" + provider + ":" + purpose + ":" + user.UID
		if outbound {
			issueKey += ":outbound"
		}
		if user.Gateway != nil && user.Gateway.GatewayAssignedAt != nil {
			issueKey += ":" + strconv.FormatInt(*user.Gateway.GatewayAssignedAt, 10)
		}
		res, err := coord.run(issueKey, func() (map[string]any, error) {
			nowMs := nowFn().UnixMilli()
			grant := PendingHostedGrant()
			if purpose == "embeddings" {
				rpm := 60
				grant = OwnerModelBrokerGrant{
					Rail:   "operator",
					Limits: ModelBrokerTokenLimits{RequestsPerMinute: &rpm},
					Policy: ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: true},
				}
			} else if deps.GrantMint != nil {
				g, err := deps.GrantMint.Mint(r.Context(), bound.GatewayID, user.UID, nowMs)
				if err != nil {
					return nil, err
				}
				grant = g
			}
			ttlSec := int64(86400)
			if outbound {
				ttlSec = 300
			}
			slug := ""
			if user.Slug != nil {
				slug = *user.Slug
			}
			issued, err := deps.TokenStore.IssueToken(r.Context(), IssueModelTokenInput{
				GatewayID:                 bound.GatewayID,
				OwnerUID:                  user.UID,
				Provider:                  provider,
				Purpose:                   purpose,
				SecretName:                agentCredentialSecretName(bound.GatewayID, user.UID, provider, purpose),
				PointerKey:                "agent-model-token:" + bound.GatewayID + ":" + user.UID + ":" + provider + ":" + purpose,
				PreservePreviousOnReissue: true,
				TTLSeconds:                &ttlSec,
				Limits:                    grant.Limits,
				Policy:                    grant.Policy,
				Trace: map[string]any{
					"source":    "shared_agent_model_token",
					"ownerSlug": slug,
					"agentId":   agentID,
				},
				NowMs: nowMs,
			})
			if err != nil {
				return nil, err
			}
			if user.Gateway != nil && user.Gateway.GatewayID == bound.GatewayID {
				if err := deps.TokenStore.RevokeOwnerGatewayTokens(r.Context(), user.UID, bound.GatewayID, nowMs); err != nil {
					return nil, err
				}
				if err := deps.TokenStore.DeleteExpiredOwnerTokens(r.Context(), user.UID, nowMs); err != nil {
					return nil, err
				}
			}
			return map[string]any{
				"value":     issued.Token,
				"expiresAt": issued.Record.ExpiresAt,
				"provider":  provider,
				"purpose":   purpose,
			}, nil
		})
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "token_issue_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("POST /byosub-flow", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		flowID := strings.TrimSpace(stringValue(body["flowId"]))
		provider := strings.TrimSpace(stringValue(body["provider"]))
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if !safeFlowIDRe.MatchString(flowID) {
			server.WriteError(w, http.StatusBadRequest, "valid flowId required")
			return
		}
		provider, ok = byosubProviders[provider]
		modelCredProv := map[string]string{"openai": "openai-codex", "anthropic": "claude-cli", "google": "google-plan"}[provider]
		if !ok {
			server.WriteError(w, http.StatusBadRequest, "unsupported subscription provider")
			return
		}
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) || !sharedAssignmentAllowsBroker(r.Context(), deps.Store, bound, user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		nowMs := nowFn().UnixMilli()
		if err := deps.Store.CreateSubscriptionFlow(r.Context(), SubscriptionFlow{
			FlowID:                  flowID,
			UID:                     user.UID,
			GatewayID:               bound.GatewayID,
			AgentID:                 agentID,
			Provider:                provider,
			ModelCredentialProvider: &modelCredProv,
			CreatedAt:               nowMs,
			ExpireAt:                nowMs + time.Hour.Milliseconds(),
		}); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "flow_create_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /byosub-flow-read", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		flowID := strings.TrimSpace(stringValue(body["flowId"]))
		if !safeFlowIDRe.MatchString(flowID) {
			server.WriteError(w, http.StatusBadRequest, "valid flowId required")
			return
		}
		data, err := deps.Store.GetSubscriptionFlow(r.Context(), flowID)
		if err != nil || data == nil || data.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		owner, err := deps.Store.GetUser(r.Context(), data.UID)
		if err != nil || !userAllowsInteractive(owner) {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if !sharedAssignmentAllowsBroker(r.Context(), deps.Store, bound, owner) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		flowOut := map[string]any{
			"uid":       data.UID,
			"gatewayId": data.GatewayID,
			"agentId":   data.AgentID,
			"provider":  data.Provider,
		}
		if data.ModelCredentialProvider != nil {
			flowOut["modelCredentialProvider"] = *data.ModelCredentialProvider
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"flow": flowOut})
	})

	return mux
}

type PlatformStateByokStore struct {
	Store  *platformstate.Store
	Ledger *usageledger.PostgresUsageLedger
}

func (p *PlatformStateByokStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.Get(ctx, uid)
}

func (p *PlatformStateByokStore) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.FindBySlug(ctx, slug)
}

func (p *PlatformStateByokStore) ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error) {
	return p.Store.Users.ListByGateway(ctx, gatewayID, platformstate.IsolatedGatewayFilter{})
}

func (p *PlatformStateByokStore) GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (p *PlatformStateByokStore) GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error) {
	return p.Store.Secrets.GetModelCredential(ctx, uid)
}

func (p *PlatformStateByokStore) PutModelCredential(ctx context.Context, cred platformstate.ModelCredentialRecord) error {
	return p.Store.Secrets.PutModelCredential(ctx, cred)
}

func (p *PlatformStateByokStore) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return p.Store.Secrets.Get(ctx, uid, secretID)
}

func (p *PlatformStateByokStore) CreateSubscriptionFlow(ctx context.Context, flow SubscriptionFlow) error {
	table := pgx.Identifier{p.Store.Schema(), "subscription_flows"}.Sanitize()
	_, err := p.Store.Pool().Exec(ctx, `INSERT INTO `+table+`(flow_id,uid,gateway_id,agent_id,provider,model_credential_provider,created_at,expire_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, flow.FlowID, flow.UID, flow.GatewayID, flow.AgentID, flow.Provider, flow.ModelCredentialProvider, flow.CreatedAt, flow.ExpireAt)
	return err
}

func (p *PlatformStateByokStore) GetSubscriptionFlow(ctx context.Context, flowID string) (*SubscriptionFlow, error) {
	entry, err := p.Store.Users.GetSubscriptionFlow(ctx, flowID)
	if err != nil || entry == nil {
		return nil, err
	}
	raw, _ := json.Marshal(entry)
	var flow SubscriptionFlow
	if err := json.Unmarshal(raw, &flow); err != nil {
		return nil, err
	}
	return &flow, nil
}

func (p *PlatformStateByokStore) ReadUserUsageSummary(ctx context.Context, uid string, nowMs int64) (*usageledger.OwnerUsageSummary, error) {
	if p.Ledger == nil {
		return &usageledger.OwnerUsageSummary{}, nil
	}
	s, err := p.Ledger.ReadOwnerUsageSummary(ctx, uid, nowMs)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (p *PlatformStateByokStore) ReadFundedBudgetLedger(ctx context.Context, ledgerKey string) (*usageledger.StoredFundedBudgetLedger, error) {
	if p.Ledger == nil {
		return nil, nil
	}
	return p.Ledger.ReadFundedBudgetLedger(ctx, ledgerKey)
}
