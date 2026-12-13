package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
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
	supportedModelProviders = map[string]bool{"openai": true, "anthropic": true, "google": true}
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
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error)
	PutModelCredential(ctx context.Context, cred platformstate.ModelCredentialRecord) error
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	CreateSubscriptionFlow(ctx context.Context, flow SubscriptionFlow) error
	GetSubscriptionFlow(ctx context.Context, flowID string) (*SubscriptionFlow, error)
	ReadUserUsageSummary(ctx context.Context, uid string, nowMs int64) (*usageledger.OwnerUsageSummary, error)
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

type tokenIssueFlight struct {
	done   chan struct{}
	result map[string]any
	err    error
}

type agentTokenCoordinator struct {
	mu      sync.Mutex
	flights map[string]*tokenIssueFlight
}

func (c *agentTokenCoordinator) run(key string, fn func() (map[string]any, error)) (map[string]any, error) {
	c.mu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*tokenIssueFlight)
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
	close(f.done)

	c.mu.Lock()
	delete(c.flights, key)
	c.mu.Unlock()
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
	slug, _, ok := slugFromAgentID(agentID)
	if !ok {
		return nil, nil
	}
	users, err := store.ListUsersByGateway(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].Slug != nil && *users[i].Slug == slug {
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
	coord := &agentTokenCoordinator{}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /byosub-cred-syncback", func(w http.ResponseWriter, r *http.Request) {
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
		credential := strings.TrimSpace(stringValue(body["credential"]))
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		modelProvider, ok := byosubProviders[provider]
		if !ok || credential == "" {
			server.WriteError(w, http.StatusBadRequest, "invalid subscription syncback payload")
			return
		}
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.Secrets == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_store_unavailable")
			return
		}
		secretName := "byosub-" + modelProvider + "-" + user.UID
		res, err := deps.Secrets.AddSecretVersionKeepingLatest(r.Context(), secretName, credential)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"changed":   res.Changed,
			"destroyed": res.Destroyed,
		})
	})

	mux.HandleFunc("POST /byosub-cred", func(w http.ResponseWriter, r *http.Request) {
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
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		cred, err := deps.Store.GetModelCredential(r.Context(), user.UID)
		if err != nil || cred == nil || !cred.Active || cred.Provider == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		out := map[string]any{}
		if deps.Secrets != nil {
			secretName := cred.SecretName
			if secretName == "" {
				secretName = "byosub-" + cred.Provider + "-" + user.UID
			}
			val, err := deps.Secrets.ReadSecret(r.Context(), secretName, "latest")
			if err == nil && val != "" {
				out[cred.Provider] = val
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":         user.UID,
			"credentials": out,
		})
	})

	mux.HandleFunc("POST /api-key", func(w http.ResponseWriter, r *http.Request) {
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
		if !safeAgentIDRe.MatchString(agentID) || !supportedModelProviders[provider] {
			server.WriteError(w, http.StatusBadRequest, "valid agentId and provider required")
			return
		}
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.Secrets == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "secret_store_unavailable")
			return
		}
		keyVal, err := deps.Secrets.ReadSecret(r.Context(), "byok-"+provider+"-"+user.UID, "latest")
		if err != nil || keyVal == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"provider": provider,
			"apiKey":   keyVal,
		})
	})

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
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TurnVerifier != nil && !deps.TurnVerifier(r.Context(), r, bound.GatewayID, agentID, user.UID, user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		nowMs := nowFn().UnixMilli()
		summary, err := deps.Store.ReadUserUsageSummary(r.Context(), user.UID, nowMs)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "agent usage unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":     user.UID,
			"summary": summary,
		})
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
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || user == nil || user.UID != reqUID || (bound.OwnerUID != "" && bound.OwnerUID != user.UID) || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TurnVerifier != nil && !deps.TurnVerifier(r.Context(), r, bound.GatewayID, agentID, user.UID, user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		nowMs := nowFn().UnixMilli()
		summary, err := deps.Store.ReadUserUsageSummary(r.Context(), user.UID, nowMs)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "broker inspection unavailable")
			return
		}
		burstStart := usageledger.UsageWindowStartMs(nowMs)
		weekStart := usageledger.WeekWindowStartMs(nowMs)
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"schemaVersion": 1,
			"agentId":       agentID,
			"observedAt":    time.UnixMilli(nowMs).UTC().Format(time.RFC3339),
			"summary":       summary,
			"periods": map[string]any{
				"burst": map[string]any{
					"kind":     "fixed",
					"startsAt": time.UnixMilli(burstStart).UTC().Format(time.RFC3339),
					"resetAt":  time.UnixMilli(burstStart + 5*3600*1000).UTC().Format(time.RFC3339),
				},
				"week": map[string]any{
					"kind":     "fixed",
					"startsAt": time.UnixMilli(weekStart).UTC().Format(time.RFC3339),
					"resetAt":  time.UnixMilli(weekStart + 7*24*3600*1000).UTC().Format(time.RFC3339),
				},
			},
		})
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
		var refProvider any
		if cred, err := deps.Store.GetModelCredential(r.Context(), uid); err == nil && cred != nil && cred.Active {
			switch cred.Provider {
			case "openai", "anthropic", "google":
				refProvider = cred.Provider
			}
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
		if purpose == "" {
			purpose = "chat"
		}
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if !supportedModelProviders[provider] {
			server.WriteError(w, http.StatusBadRequest, "unsupported provider")
			return
		}
		if (purpose != "chat" && purpose != "embeddings") || (purpose == "embeddings" && provider != "openai") {
			server.WriteError(w, http.StatusBadRequest, "unsupported purpose")
			return
		}
		user, err := findAssignedUserByAgentID(r.Context(), deps.Store, bound.GatewayID, agentID)
		if err != nil || !userAllowsInteractive(user) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TokenStore == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "token_store_unavailable")
			return
		}
		issueKey := bound.GatewayID + ":" + bound.PodName + ":" + agentID + ":" + provider + ":" + purpose
		res, err := coord.run(issueKey, func() (map[string]any, error) {
			nowMs := nowFn().UnixMilli()
			grant := PendingHostedGrant()
			if purpose == "embeddings" {
				rpm := 120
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
			ttlSec := int64(3600)
			slug := ""
			if user.Slug != nil {
				slug = *user.Slug
			}
			issued, err := deps.TokenStore.IssueToken(r.Context(), IssueModelTokenInput{
				GatewayID:                 bound.GatewayID,
				OwnerUID:                  user.UID,
				Provider:                  provider,
				Purpose:                   purpose,
				SecretName:                "agent-model-token-" + user.UID + "-" + provider + "-" + purpose,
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
			_ = deps.TokenStore.RevokeOwnerGatewayTokens(r.Context(), user.UID, bound.GatewayID, nowMs)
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
		if err != nil || !userAllowsInteractive(user) {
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
