package brokers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	bareGatewayIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	templateKeyRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
	safeAgentIDRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

	removableContextFiles = map[string]bool{
		"BOOTSTRAP.md": true,
	}
)

type ModelBrokerTokenLimits struct {
	SpendWindowUSD    *float64 `json:"spendWindowUsd"`
	SpendWeekUSD      *float64 `json:"spendWeekUsd"`
	RequestsPerMinute *int     `json:"requestsPerMinute"`
}

type ModelBrokerTokenPolicy struct {
	FreeTier      bool `json:"freeTier"`
	HouseFallback bool `json:"houseFallback"`
}

type OwnerModelBrokerGrant struct {
	Rail         string                 `json:"rail"`
	Limits       ModelBrokerTokenLimits `json:"limits"`
	Policy       ModelBrokerTokenPolicy `json:"policy"`
	FundedBudget map[string]any         `json:"fundedBudget,omitempty"`
}

type MissingOwnerModelBrokerGrantError struct{}

func (e *MissingOwnerModelBrokerGrantError) Error() string {
	return "owner model broker grant is missing"
}

type ModelBrokerTokenStore interface {
	IssueToken(ctx context.Context, input IssueModelTokenInput) (*IssuedModelToken, error)
	RevokeGatewayToken(ctx context.Context, gatewayID, provider string, nowMs int64) (bool, error)
	RevokeOwnerGatewayTokens(ctx context.Context, ownerUID, excludeGatewayID string, nowMs int64) error
	DeleteExpiredOwnerTokens(ctx context.Context, ownerUID string, nowMs int64) error
}

type IssueModelTokenInput struct {
	GatewayID                 string
	OwnerUID                  string
	SecretName                string
	PointerKey                string
	Provider                  string
	Purpose                   string
	TTLSeconds                *int64
	Limits                    ModelBrokerTokenLimits
	Policy                    ModelBrokerTokenPolicy
	Trace                     map[string]any
	PreservePreviousOnReissue bool
	NowMs                     int64
}

type IssuedModelToken struct {
	Token  string
	Record platformstate.ModelBrokerToken
}

type ModelGrantResolver interface {
	Resolve(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (OwnerModelBrokerGrant, error)
	Mint(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (OwnerModelBrokerGrant, error)
}

type RuntimeModelPolicy = fleetbroker.RuntimePolicy

type ProductModelAccessReader interface {
	ReadModelAccess(ctx context.Context, uid string) (string, error)
	ReadRuntimePolicies(ctx context.Context, uids []string) (map[string]RuntimeModelPolicy, error)
}

func PendingHostedGrant() OwnerModelBrokerGrant {
	zero := 0.0
	rpm := 0
	return OwnerModelBrokerGrant{
		Rail: "operator",
		Limits: ModelBrokerTokenLimits{
			SpendWindowUSD:    &zero,
			SpendWeekUSD:      &zero,
			RequestsPerMinute: &rpm,
		},
		Policy: ModelBrokerTokenPolicy{
			FreeTier:      true,
			HouseFallback: false,
		},
	}
}

type HostedModelGrants struct {
	Ledger *usageledger.PostgresUsageLedger
}

func (h *HostedModelGrants) Resolve(ctx context.Context, _, ownerUID string, _ int64) (OwnerModelBrokerGrant, error) {
	if h == nil || h.Ledger == nil || ownerUID == "" {
		return OwnerModelBrokerGrant{}, &MissingOwnerModelBrokerGrantError{}
	}
	stored, err := h.Ledger.ReadOwnerGrant(ctx, ownerUID)
	if err != nil {
		return OwnerModelBrokerGrant{}, err
	}
	if stored == nil {
		return OwnerModelBrokerGrant{}, &MissingOwnerModelBrokerGrantError{}
	}
	grant := OwnerModelBrokerGrant{
		Policy: ModelBrokerTokenPolicy{HouseFallback: true},
	}
	raw, _ := json.Marshal(stored.Grant)
	if err := json.Unmarshal(raw, &grant); err != nil {
		return OwnerModelBrokerGrant{}, err
	}
	if grant.Rail == "" {
		grant.Rail = operatorRailID
	}
	if !isKnownModelBrokerRail(grant.Rail) {
		return OwnerModelBrokerGrant{}, fmt.Errorf("model broker rail is not registered: %q", grant.Rail)
	}
	return grant, nil
}

func (h *HostedModelGrants) Mint(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (OwnerModelBrokerGrant, error) {
	grant, err := h.Resolve(ctx, gatewayID, ownerUID, nowMs)
	if err != nil {
		var missing *MissingOwnerModelBrokerGrantError
		if errors.As(err, &missing) {
			return PendingHostedGrant(), nil
		}
		return OwnerModelBrokerGrant{}, err
	}
	return grant, nil
}

type HTTPProductModelAccess struct {
	Endpoint  string
	TokenPath string
	Client    *http.Client
}

func ProductModelAccessFromEnv(client *http.Client) *HTTPProductModelAccess {
	u := strings.TrimSpace(os.Getenv("PRODUCT_MODEL_ACCESS_URL"))
	if u == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	path := os.Getenv("PRODUCT_MODEL_ACCESS_TOKEN_PATH")
	if path == "" {
		path = "/var/run/secrets/product-model-access/token"
	}
	local := *client
	local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPProductModelAccess{Endpoint: u, TokenPath: path, Client: &local}
}

func (p *HTTPProductModelAccess) call(ctx context.Context, payload any) (map[string]any, error) {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "configuration"}
	}
	req.Header.Set("Content-Type", "application/json")
	endpoint, err := url.Parse(p.Endpoint)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "configuration"}
	}
	token, err := os.ReadFile(p.TokenPath)
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "projection"}
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := p.Client.Do(req)
	if err != nil {
		phase := "transport"
		if errors.Is(err, context.DeadlineExceeded) {
			phase = "timeout"
		}
		return nil, &fleetbroker.RuntimePolicyError{Phase: phase}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "read", Status: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "callback", Status: resp.StatusCode}
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &fleetbroker.RuntimePolicyError{Phase: "decode", Status: resp.StatusCode}
	}
	return out, nil
}

func (p *HTTPProductModelAccess) ReadModelAccess(ctx context.Context, uid string) (string, error) {
	out, err := p.call(ctx, map[string]string{"uid": uid})
	if err != nil {
		return "", err
	}
	ma, _ := out["modelAccess"].(string)
	if ma != "catalog" && ma != "house_only" {
		return "", errors.New("invalid product model access response")
	}
	return ma, nil
}

func (p *HTTPProductModelAccess) ReadRuntimePolicies(ctx context.Context, uids []string) (map[string]RuntimeModelPolicy, error) {
	// Product expects distinct UIDs per request. Deduplicate across the
	// entire roster first, preserving first-seen order across batches.
	unique := make([]string, 0, len(uids))
	seen := make(map[string]bool, len(uids))
	for _, uid := range uids {
		if !seen[uid] {
			unique = append(unique, uid)
			seen[uid] = true
		}
	}
	res := make(map[string]RuntimeModelPolicy, len(unique))
	invalid := &fleetbroker.RuntimePolicyError{Phase: "validate", Status: http.StatusOK}
	for batch := range slices.Chunk(unique, 100) {
		out, err := p.call(ctx, map[string]any{"uids": batch})
		if err != nil {
			return nil, err
		}
		rawPolicies, _ := out["policies"].(map[string]any)
		if len(rawPolicies) != len(batch) {
			return nil, invalid
		}
		for _, uid := range batch {
			rawPol, exists := rawPolicies[uid]
			if !exists {
				return nil, invalid
			}
			encoded, _ := json.Marshal(rawPol)
			var pol RuntimeModelPolicy
			if err := json.Unmarshal(encoded, &pol); err != nil || !validRuntimePolicy(pol) {
				return nil, invalid
			}
			res[uid] = pol
		}
	}
	return res, nil
}

type PlatformStateTokenStore struct {
	Store *platformstate.Store
}

func (s *PlatformStateTokenStore) IssueToken(ctx context.Context, input IssueModelTokenInput) (*IssuedModelToken, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	plaintext := "octk_" + base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(plaintext))
	tokenHash := hex.EncodeToString(sum[:])

	var expPtr *int64
	if input.TTLSeconds != nil && *input.TTLSeconds > 0 {
		exp := input.NowMs + (*input.TTLSeconds)*1000
		expPtr = &exp
	}
	var ownerPtr *string
	if input.OwnerUID != "" {
		ownerPtr = &input.OwnerUID
	}
	var rpmFloat *float64
	if input.Limits.RequestsPerMinute != nil {
		v := float64(*input.Limits.RequestsPerMinute)
		rpmFloat = &v
	}
	purpose := input.Purpose
	if purpose == "" || purpose == "chat" {
		purpose = "model"
	}
	rec := platformstate.ModelBrokerToken{
		TokenHash:  tokenHash,
		GatewayID:  input.GatewayID,
		OwnerUID:   ownerPtr,
		SecretName: input.SecretName,
		Provider:   input.Provider,
		Purpose:    purpose,
		CreatedAt:  input.NowMs,
		ExpiresAt:  expPtr,
		Limits: platformstate.ModelBrokerTokenLimits{
			SpendWindowUsd:    input.Limits.SpendWindowUSD,
			SpendWeekUsd:      input.Limits.SpendWeekUSD,
			RequestsPerMinute: rpmFloat,
		},
		RailPolicy: map[string]any{
			"freeTier":      input.Policy.FreeTier,
			"houseFallback": input.Policy.HouseFallback,
		},
		Trace: input.Trace,
	}
	err := s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "modelBroker.issue"}, func(tx *platformstate.Store) error {
		if input.PointerKey != "" && !input.PreservePreviousOnReissue {
			if _, err := revokeModelPointers(ctx, tx, input.PointerKey, input.GatewayID, input.Provider, input.SecretName, input.NowMs); err != nil {
				return err
			}
		}
		if err := tx.Access.CreateModelBrokerToken(ctx, rec); err != nil {
			return err
		}
		if input.PointerKey == "" {
			return nil
		}
		return tx.Access.PutModelBrokerGatewayToken(ctx, platformstate.ModelBrokerGatewayToken{
			PointerKey: input.PointerKey, GatewayID: input.GatewayID, OwnerUID: ownerPtr, Provider: input.Provider, SecretName: input.SecretName, TokenHash: tokenHash, UpdatedAt: input.NowMs,
		})
	})
	if err != nil {
		return nil, err
	}
	return &IssuedModelToken{Token: plaintext, Record: rec}, nil
}

// TypeScript and the fleet issuer use the gateway ID. Also retire the
// provider-qualified pointer written by early Go builds. Agent pointers have
// an independent lifetime and are never included in a gateway rotation.
func revokeModelPointers(ctx context.Context, tx *platformstate.Store, key, gatewayID, provider, secretName string, nowMs int64) (bool, error) {
	keys := []string{key}
	if key == gatewayID && secretName == "gateway-model-key-"+gatewayID {
		keys = append(keys, "gateway-model-key:"+gatewayID+":"+provider)
	}
	var pointers []*platformstate.ModelBrokerGatewayToken
	for _, k := range keys {
		ptr, err := tx.Access.GetModelBrokerGatewayToken(ctx, k)
		if err != nil {
			return false, err
		}
		if ptr == nil || ptr.GatewayID != gatewayID || ptr.Provider != provider || ptr.SecretName != secretName {
			continue
		}
		token, err := tx.Access.GetModelBrokerToken(ctx, ptr.TokenHash)
		if err != nil {
			return false, err
		}
		if token == nil || token.GatewayID != gatewayID || token.Provider != provider || token.SecretName != secretName {
			continue
		}
		pointers = append(pointers, ptr)
	}
	for _, ptr := range pointers {
		if err := tx.Access.RevokeModelBrokerToken(ctx, ptr.TokenHash, nowMs); err != nil {
			return false, err
		}
		if err := tx.Access.DeleteModelBrokerGatewayToken(ctx, ptr.PointerKey); err != nil {
			return false, err
		}
	}
	return len(pointers) > 0, nil
}

func (s *PlatformStateTokenStore) RevokeGatewayToken(ctx context.Context, gatewayID, provider string, nowMs int64) (bool, error) {
	var revoked bool
	err := s.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "modelBroker.revoke"}, func(tx *platformstate.Store) error {
		var err error
		revoked, err = revokeModelPointers(ctx, tx, gatewayID, gatewayID, provider, "gateway-model-key-"+gatewayID, nowMs)
		return err
	})
	return revoked && err == nil, err
}

func (s *PlatformStateTokenStore) RevokeOwnerGatewayTokens(ctx context.Context, ownerUID, excludeGatewayID string, nowMs int64) error {
	return s.Store.Access.RevokeOwnerModelBrokerTokensOutsideGateway(ctx, ownerUID, excludeGatewayID, nowMs)
}

func (s *PlatformStateTokenStore) DeleteExpiredOwnerTokens(ctx context.Context, ownerUID string, nowMs int64) error {
	return s.Store.Access.DeleteExpiredOwnerModelBrokerTokens(ctx, ownerUID, nowMs)
}

type ModelKeyIssuerDeps struct {
	Tokens      ModelBrokerTokenStore
	GrantMint   ModelGrantResolver
	BearerToken string
	TTLSeconds  *int64
	Limiter     *middleware.RateLimiter
	Now         func() time.Time
}

func NewModelKeyIssuerHandler(deps ModelKeyIssuerDeps) http.Handler {
	mux := http.NewServeMux()
	authorize := func(w http.ResponseWriter, r *http.Request) bool {
		if bound, ok := middleware.BoundTenantFromContext(r.Context()); ok && bound.Kind == "platform" && bound.Actor == "glm-controller" {
			return true
		}
		if deps.BearerToken == "" {
			server.WriteError(w, http.StatusServiceUnavailable, "model key issuer disabled")
			return false
		}
		if !middleware.ConstantTimeBearerEquals(middleware.ExtractBearerToken(r), deps.BearerToken) {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return false
		}
		return true
	}

	parseIssueBody := func(body map[string]any) (gatewayID, ownerUID, secretName string, errMsg string) {
		gatewayID = strings.TrimSpace(stringValue(body["gatewayId"]))
		secretName = strings.TrimSpace(stringValue(body["secretName"]))
		ownerUID = strings.TrimSpace(stringValue(body["ownerUid"]))
		provider := strings.TrimSpace(stringValue(body["provider"]))
		if !bareGatewayIDRe.MatchString(gatewayID) {
			return "", "", "", "invalid gatewayId"
		}
		if ownerUID != "" && strings.Contains(ownerUID, "/") {
			return "", "", "", "ownerUid must be a safe document id when present"
		}
		if provider != "anthropic" {
			return "", "", "", "unsupported provider"
		}
		if secretName != "gateway-model-key-"+gatewayID {
			return "", "", "", "secretName does not match gatewayId"
		}
		return gatewayID, ownerUID, secretName, ""
	}

	issueHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		gwID, ownerUID, secretName, errMsg := parseIssueBody(body)
		if errMsg != "" {
			server.WriteError(w, http.StatusBadRequest, errMsg)
			return
		}
		if deps.Tokens == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "token_store_unavailable")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		grant := PendingHostedGrant()
		if deps.GrantMint != nil {
			grant, err = deps.GrantMint.Mint(r.Context(), gwID, ownerUID, nowMs)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "grant_unavailable")
				return
			}
		}
		issued, err := deps.Tokens.IssueToken(r.Context(), IssueModelTokenInput{
			GatewayID:  gwID,
			OwnerUID:   ownerUID,
			SecretName: secretName,
			PointerKey: gwID,
			Provider:   "anthropic",
			TTLSeconds: deps.TTLSeconds,
			Limits:     grant.Limits,
			Policy:     grant.Policy,
			Trace:      map[string]any{"source": "gateway_model_key_issuer"},
			NowMs:      nowMs,
		})
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "issue_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"value":     issued.Token,
			"provider":  "anthropic",
			"capped":    true,
			"expiresAt": issued.Record.ExpiresAt,
		})
	})

	revokeHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		gwID, _, _, errMsg := parseIssueBody(body)
		if errMsg != "" {
			server.WriteError(w, http.StatusBadRequest, errMsg)
			return
		}
		if deps.Tokens == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "token_store_unavailable")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		revoked, err := deps.Tokens.RevokeGatewayToken(r.Context(), gwID, "anthropic", nowMs)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "revoke_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"revoked": revoked,
		})
	})

	if deps.Limiter != nil {
		mux.Handle("POST /issue", deps.Limiter.Middleware("ip", issueHandler))
		mux.Handle("POST /revoke", deps.Limiter.Middleware("ip", revokeHandler))
	} else {
		mux.Handle("POST /issue", issueHandler)
		mux.Handle("POST /revoke", revokeHandler)
	}
	return mux
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func validRuntimePolicy(pol RuntimeModelPolicy) bool {
	p := pol.ResolvedPolicy
	week, wok := p["spendWeekUsd"].(float64)
	window, vok := p["spendWindowUsd"].(float64)
	tool, tok := p["toolAccess"].(bool)
	fallback, fok := p["houseFallback"].(bool)
	if !wok || !vok || !tok || !fok || week < 0 || window < 0 || (p["modelAccess"] != "catalog" && p["modelAccess"] != "house_only") {
		return false
	}
	if pol.Inactive && (tool || fallback || week != 0 || window != 0 || p["modelAccess"] != "house_only") {
		return false
	}
	template, _ := pol.ContextFilePolicy["templateKey"].(string)
	files, ok := pol.ContextFilePolicy["removedFiles"].([]any)
	if !ok || !templateKeyRe.MatchString(template) || !templateKeyRe.MatchString(pol.ContextTemplateKey) {
		return false
	}
	for _, v := range files {
		file, ok := v.(string)
		if !ok || !removableContextFiles[file] {
			return false
		}
	}
	return true
}
