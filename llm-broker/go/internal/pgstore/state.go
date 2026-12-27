package pgstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

var (
	validGatewayIDRe  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	revisionGatewayRe = regexp.MustCompile(`-r[1-9]\d*$`)
	k8sServiceAcctRe  = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$`)
	platformSASet     = map[string]struct{}{
		"default":                {},
		"octogee-api":            {},
		"octogee-gateway":        {},
		"octogee-cron":           {},
		"glm-controller":         {},
		"llm-broker":             {},
		"octogee-glm-controller": {},
	}
)

type TokenStore interface {
	LookupToken(ctx context.Context, token string, nowMs int64) (model.ModelBrokerTokenLookup, error)
	LookupTokenUncached(ctx context.Context, token string, nowMs int64) (model.ModelBrokerTokenLookup, error)
	HasValidCachedToken(token string, nowMs int64) bool
	InvalidateToken(token string)
	InvalidateTokenHash(tokenHash string)
	InvalidateOwner(ownerUID string)
	ClearCache()
}

type GatewaySleepStateReader interface {
	GetGatewaySleepState(ctx context.Context, gatewayID string) (string, error)
}

type StateReader interface {
	GatewaySleepStateReader
	ReadGatewayAuthorization(ctx context.Context, gatewayID string) (*model.GatewayAuthorization, error)
	GetUserRecord(ctx context.Context, uid string) (*model.PlatformUserRecord, error)
	GetModelCredential(ctx context.Context, uid string) (*model.ModelCredentialRecord, error)
	GetPlatformModelConfig(ctx context.Context) (*model.PlatformModelConfig, error)
	GetUserAccount(ctx context.Context, uid string) (*model.UserAccount, error)
}

func HashBrokerToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func LookupOutcome(record *model.ModelBrokerTokenRecord, nowMs int64) model.ModelBrokerTokenLookup {
	if record == nil {
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupUnknown}
	}
	if record.Revoked {
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupRevoked, Record: record}
	}
	if record.ExpiresAt != nil && *record.ExpiresAt <= nowMs {
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupExpired, Record: record}
	}
	return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupValid, Record: record}
}

type RawTokenLookup interface {
	LookupTokenRaw(ctx context.Context, tokenHash string) (*model.ModelBrokerTokenRecord, error)
}

type CachedTokenStore struct {
	raw   RawTokenLookup
	cache *Sha256TtlLruCache[*model.ModelBrokerTokenRecord]
	now   func() int64
}

func NewCachedTokenStore(raw RawTokenLookup, ttlMs int64, maxEntries int, now func() int64) *CachedTokenStore {
	if ttlMs <= 0 {
		ttlMs = 30000
	}
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	return &CachedTokenStore{
		raw:   raw,
		cache: NewSha256TtlLruCache[*model.ModelBrokerTokenRecord](ttlMs, maxEntries, now),
		now:   now,
	}
}

func (s *CachedTokenStore) LookupToken(ctx context.Context, token string, nowMs int64) (model.ModelBrokerTokenLookup, error) {
	if token == "" {
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupUnknown}, nil
	}
	tokenHash := HashBrokerToken(token)
	if cached, ok := s.cache.GetByHash(tokenHash, nowMs); ok {
		outcome := LookupOutcome(cached, nowMs)
		if outcome.Outcome == model.TokenLookupValid {
			return outcome, nil
		}
		s.cache.DeleteByHash(tokenHash)
		return outcome, nil
	}
	return s.LookupTokenUncached(ctx, token, nowMs)
}

func (s *CachedTokenStore) LookupTokenUncached(ctx context.Context, token string, nowMs int64) (model.ModelBrokerTokenLookup, error) {
	if token == "" {
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupUnknown}, nil
	}
	tokenHash := HashBrokerToken(token)
	record, err := s.raw.LookupTokenRaw(ctx, tokenHash)
	if err != nil {
		return model.ModelBrokerTokenLookup{}, err
	}
	if record == nil {
		s.cache.DeleteByHash(tokenHash)
		return model.ModelBrokerTokenLookup{Outcome: model.TokenLookupUnknown}, nil
	}
	outcome := LookupOutcome(record, nowMs)
	if outcome.Outcome == model.TokenLookupValid {
		s.cache.SetByHash(tokenHash, record, nowMs)
	} else {
		s.cache.DeleteByHash(tokenHash)
	}
	return outcome, nil
}

func (s *CachedTokenStore) HasValidCachedToken(token string, nowMs int64) bool {
	if token == "" {
		return false
	}
	tokenHash := HashBrokerToken(token)
	cached, ok := s.cache.GetByHash(tokenHash, nowMs)
	if !ok {
		return false
	}
	outcome := LookupOutcome(cached, nowMs)
	if outcome.Outcome != model.TokenLookupValid || !cached.Capped {
		s.cache.DeleteByHash(tokenHash)
		return false
	}
	return true
}

func (s *CachedTokenStore) InvalidateToken(token string) {
	if token == "" {
		return
	}
	s.cache.DeleteByHash(HashBrokerToken(token))
}

func (s *CachedTokenStore) InvalidateTokenHash(tokenHash string) {
	s.cache.DeleteByHash(tokenHash)
}

func (s *CachedTokenStore) InvalidateOwner(ownerUID string) {
	s.cache.DeleteWhere(func(record *model.ModelBrokerTokenRecord, _ string) bool {
		return record.OwnerUID != nil && *record.OwnerUID == ownerUID
	})
}

func (s *CachedTokenStore) ClearCache() {
	s.cache.Clear()
}

type PostgresStateStore struct {
	pool   DBQuerier
	schema string
}

func NewPostgresStateStore(pool DBQuerier, schema string) *PostgresStateStore {
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	return &PostgresStateStore{
		pool:   pool,
		schema: schema,
	}
}

func (s *PostgresStateStore) ident() string {
	return pgx.Identifier{s.schema}.Sanitize()
}

func (s *PostgresStateStore) LookupTokenRaw(ctx context.Context, tokenHash string) (*model.ModelBrokerTokenRecord, error) {
	sql := fmt.Sprintf(
		`SELECT token_hash, gateway_id, owner_uid, provider, purpose, secret_name,
		        created_at, expires_at, limit_spend_window_usd, limit_spend_week_usd,
		        limit_requests_per_minute, rail_policy, trace, revoked, revoked_at
		   FROM %s.model_broker_tokens
		  WHERE token_hash = $1`,
		s.ident(),
	)
	var rec model.ModelBrokerTokenRecord
	var provider, purpose string
	var winLimit, weekLimit, rpmLimit *float64
	var policyBytes, traceBytes []byte
	err := s.pool.QueryRow(ctx, sql, tokenHash).Scan(
		&rec.TokenHash,
		&rec.GatewayID,
		&rec.OwnerUID,
		&provider,
		&purpose,
		&rec.SecretName,
		&rec.CreatedAt,
		&rec.ExpiresAt,
		&winLimit,
		&weekLimit,
		&rpmLimit,
		&policyBytes,
		&traceBytes,
		&rec.Revoked,
		&rec.RevokedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Provider = model.ModelBrokerProvider(provider)
	rec.Purpose = model.ModelBrokerTokenPurpose(purpose)
	rec.Capped = true
	rec.Limits = model.NormalizeTokenLimits(&model.ModelBrokerTokenLimits{
		SpendWindowUsd:    winLimit,
		SpendWeekUsd:      weekLimit,
		RequestsPerMinute: rpmLimit,
	})
	var policyObj struct {
		FreeTier      bool  `json:"freeTier"`
		HouseFallback *bool `json:"houseFallback"`
	}
	if len(policyBytes) > 0 {
		if err := json.Unmarshal(policyBytes, &policyObj); err != nil {
			return nil, err
		}
	}
	rec.Policy = model.NormalizeTokenPolicy(policyObj.FreeTier, policyObj.HouseFallback)
	if len(traceBytes) > 0 {
		var rawTrace struct {
			Source    string  `json:"source"`
			OwnerSlug *string `json:"ownerSlug"`
			AgentID   *string `json:"agentId"`
		}
		if err := json.Unmarshal(traceBytes, &rawTrace); err == nil {
			src := model.ModelBrokerTokenTraceSource(rawTrace.Source)
			if src == model.TraceSourceGatewayModelKeyIssuer || src == model.TraceSourceSharedAgentModelToken {
				var slug, agentID *string
				if rawTrace.OwnerSlug != nil && *rawTrace.OwnerSlug != "" {
					slug = rawTrace.OwnerSlug
				}
				if rawTrace.AgentID != nil && *rawTrace.AgentID != "" {
					agentID = rawTrace.AgentID
				}
				rec.Trace = &model.ModelBrokerTokenTrace{
					Source:    src,
					OwnerSlug: slug,
					AgentID:   agentID,
				}
			}
		}
	}
	return &rec, nil
}

func IsBareGatewayID(gatewayID string) bool {
	return validGatewayIDRe.MatchString(gatewayID) && !revisionGatewayRe.MatchString(gatewayID)
}

func validServiceAccountName(saName *string, gatewayID string) bool {
	if saName == nil || *saName == "" {
		return true
	}
	v := *saName
	if len(v) > 63 || !k8sServiceAcctRe.MatchString(v) {
		return false
	}
	if _, forbidden := platformSASet[v]; forbidden {
		return false
	}
	if len(v) >= len("octogee-gw-") && v[:len("octogee-gw-")] == "octogee-gw-" {
		return v == "octogee-gw-"+gatewayID
	}
	if len(v) >= len("octogee-gateway-") && v[:len("octogee-gateway-")] == "octogee-gateway-" {
		return v == "octogee-gateway-"+gatewayID
	}
	return true
}

func parseGatewayModelBrokerLimits(raw []byte) (*model.ModelBrokerTokenLimits, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	checkLimit := func(k string) (*float64, bool) {
		v, exists := m[k]
		if !exists || v == nil {
			return nil, true
		}
		f, ok := model.AsFiniteFloat64(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return nil, false
		}
		return &f, true
	}
	win, ok1 := checkLimit("spendWindowUsd")
	wk, ok2 := checkLimit("spendWeekUsd")
	rpm, ok3 := checkLimit("requestsPerMinute")
	if !ok1 || !ok2 || !ok3 {
		return nil, false
	}
	return &model.ModelBrokerTokenLimits{
		SpendWindowUsd:    win,
		SpendWeekUsd:      wk,
		RequestsPerMinute: rpm,
	}, true
}

func (s *PostgresStateStore) ReadGatewayAuthorization(ctx context.Context, gatewayID string) (*model.GatewayAuthorization, error) {
	if !IsBareGatewayID(gatewayID) {
		return nil, nil
	}
	sql := fmt.Sprintf(
		`SELECT gateway_id, desired_status, latest_release, desired_release, config_schema_version,
		        profile, gateway_class, image_profile, service_account_name,
		        owner_uid, user_slug, model_broker_limits, allocation_lease_id, allocation_claimed_by_uid
		   FROM %s.gateways
		  WHERE gateway_id = $1`,
		s.ident(),
	)
	var rowID, desiredStatus, gatewayClass, imageProfile string
	var latestRelease, desiredRelease, schemaVersion int
	var profile, saName, ownerUID, builderSlug, allocLeaseID, allocClaimedUID *string
	var limitsBytes []byte
	err := s.pool.QueryRow(ctx, sql, gatewayID).Scan(
		&rowID,
		&desiredStatus,
		&latestRelease,
		&desiredRelease,
		&schemaVersion,
		&profile,
		&gatewayClass,
		&imageProfile,
		&saName,
		&ownerUID,
		&builderSlug,
		&limitsBytes,
		&allocLeaseID,
		&allocClaimedUID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if rowID != gatewayID || schemaVersion != 1 {
		return nil, nil
	}
	switch desiredStatus {
	case "running", "paused", "draining", "retired":
	default:
		return nil, nil
	}
	if !validServiceAccountName(saName, gatewayID) {
		return nil, nil
	}
	switch gatewayClass {
	case "shared":
		if (profile != nil && *profile != "standard") || imageProfile != "standard" {
			return nil, nil
		}
		if ownerUID != nil || builderSlug != nil || allocLeaseID != nil {
			return nil, nil
		}
	case "isolated":
		if (profile != nil && *profile != "isolated") || imageProfile != "isolated" {
			return nil, nil
		}
		if ownerUID == nil || *ownerUID == "" || builderSlug == nil || *builderSlug == "" {
			return nil, nil
		}
		if allocLeaseID != nil && (allocClaimedUID == nil || *allocClaimedUID != *ownerUID) {
			return nil, nil
		}
	default:
		return nil, nil
	}
	limits, ok := parseGatewayModelBrokerLimits(limitsBytes)
	if !ok {
		return nil, nil
	}
	return &model.GatewayAuthorization{
		GatewayID:         rowID,
		DesiredStatus:     desiredStatus,
		GatewayClass:      gatewayClass,
		OwnerUID:          ownerUID,
		BuilderSlug:       builderSlug,
		ModelBrokerLimits: limits,
	}, nil
}

func (s *PostgresStateStore) GetUserRecord(ctx context.Context, uid string) (*model.PlatformUserRecord, error) {
	sql := fmt.Sprintf(
		`SELECT uid, slug, gateway_id, lifecycle_status FROM %s.users WHERE uid = $1`,
		s.ident(),
	)
	var rec model.PlatformUserRecord
	var lifecycleStatus *string
	err := s.pool.QueryRow(ctx, sql, uid).Scan(&rec.UID, &rec.Slug, &rec.GatewayID, &lifecycleStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lifecycleStatus != nil {
		rec.AccountLifecycle = &model.AccountLifecycle{Status: *lifecycleStatus}
	}
	return &rec, nil
}

func (s *PostgresStateStore) GetModelCredential(ctx context.Context, uid string) (*model.ModelCredentialRecord, error) {
	sql := fmt.Sprintf(
		`SELECT uid, active, provider, mode, status, reason_code, secret_name
		   FROM %s.user_model_credentials
		  WHERE uid = $1`,
		s.ident(),
	)
	var rec model.ModelCredentialRecord
	err := s.pool.QueryRow(ctx, sql, uid).Scan(
		&rec.UID,
		&rec.Active,
		&rec.Provider,
		&rec.Mode,
		&rec.Status,
		&rec.ReasonCode,
		&rec.SecretName,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *PostgresStateStore) GetPlatformModelConfig(ctx context.Context) (*model.PlatformModelConfig, error) {
	sql := fmt.Sprintf(
		`SELECT value FROM %s.platform_config WHERE key = 'models'`,
		s.ident(),
	)
	var raw []byte
	err := s.pool.QueryRow(ctx, sql).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg model.PlatformModelConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	if cfg.FreeTierModelRef == "" {
		return nil, &model.MalformedRecordError{Aggregate: "platform-config", Key: "models", Detail: "does not parse"}
	}
	return &cfg, nil
}

func (s *PostgresStateStore) GetGatewaySleepState(ctx context.Context, gatewayID string) (string, error) {
	if gatewayID == "" {
		return "", nil
	}
	sql := fmt.Sprintf(
		`SELECT sleep_state FROM %s.gateway_sleep_state WHERE gateway_id = $1`,
		s.ident(),
	)
	var state string
	err := s.pool.QueryRow(ctx, sql, gatewayID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return state, nil
}

func (s *PostgresStateStore) GetUserAccount(ctx context.Context, uid string) (*model.UserAccount, error) {
	sql := fmt.Sprintf(
		`SELECT uid, name, email, created_at FROM %s.user_accounts WHERE uid = $1`,
		s.ident(),
	)
	var out model.UserAccount
	var name, email string
	err := s.pool.QueryRow(ctx, sql, uid).Scan(&out.UID, &name, &email, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if name != "" {
		out.Username = &name
	}
	if email != "" {
		out.Email = &email
	}
	return &out, nil
}

type InMemoryTokenStore struct {
	mu       sync.RWMutex
	byHash   map[string]*model.ModelBrokerTokenRecord
	rawToTok map[string]string
}

func NewInMemoryTokenStore() *InMemoryTokenStore {
	return &InMemoryTokenStore{
		byHash:   make(map[string]*model.ModelBrokerTokenRecord),
		rawToTok: make(map[string]string),
	}
}

func (m *InMemoryTokenStore) PutToken(rawToken string, record model.ModelBrokerTokenRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if record.TokenHash == "" {
		record.TokenHash = HashBrokerToken(rawToken)
	}
	record.Capped = true
	cp := record
	m.byHash[record.TokenHash] = &cp
	if rawToken != "" {
		m.rawToTok[rawToken] = record.TokenHash
	}
}

func (m *InMemoryTokenStore) LookupTokenRaw(_ context.Context, tokenHash string) (*model.ModelBrokerTokenRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.byHash[tokenHash]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

func (m *InMemoryTokenStore) RevokeHash(tokenHash string, revokedAt int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.byHash[tokenHash]; ok {
		cp := *rec
		cp.Revoked = true
		cp.RevokedAt = &revokedAt
		m.byHash[tokenHash] = &cp
	}
}

type InMemoryStateStore struct {
	mu               sync.RWMutex
	Gateways         map[string]*model.GatewayAuthorization
	SleepStates      map[string]string
	SleepStateErr    error
	Users            map[string]*model.PlatformUserRecord
	ModelCredentials map[string]*model.ModelCredentialRecord
	PlatformModels   *model.PlatformModelConfig
	PlatformModelErr error
	Accounts         map[string]*model.UserAccount
}

func NewInMemoryStateStore() *InMemoryStateStore {
	return &InMemoryStateStore{
		Gateways:         make(map[string]*model.GatewayAuthorization),
		SleepStates:      make(map[string]string),
		Users:            make(map[string]*model.PlatformUserRecord),
		ModelCredentials: make(map[string]*model.ModelCredentialRecord),
		Accounts:         make(map[string]*model.UserAccount),
	}
}

func (s *InMemoryStateStore) GetGatewaySleepState(_ context.Context, gatewayID string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.SleepStateErr != nil {
		return "", s.SleepStateErr
	}
	return s.SleepStates[gatewayID], nil
}

func (s *InMemoryStateStore) ReadGatewayAuthorization(_ context.Context, gatewayID string) (*model.GatewayAuthorization, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !IsBareGatewayID(gatewayID) {
		return nil, nil
	}
	gw, ok := s.Gateways[gatewayID]
	if !ok || gw == nil {
		return nil, nil
	}
	cp := *gw
	return &cp, nil
}

func (s *InMemoryStateStore) GetUserRecord(_ context.Context, uid string) (*model.PlatformUserRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.Users[uid]
	if !ok || u == nil {
		return nil, nil
	}
	cp := *u
	return &cp, nil
}

func (s *InMemoryStateStore) GetModelCredential(_ context.Context, uid string) (*model.ModelCredentialRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.ModelCredentials[uid]
	if !ok || c == nil {
		return nil, nil
	}
	cp := *c
	return &cp, nil
}

func (s *InMemoryStateStore) GetPlatformModelConfig(_ context.Context) (*model.PlatformModelConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.PlatformModelErr != nil {
		return nil, s.PlatformModelErr
	}
	if s.PlatformModels == nil {
		return nil, nil
	}
	cp := *s.PlatformModels
	return &cp, nil
}

func (s *InMemoryStateStore) GetUserAccount(_ context.Context, uid string) (*model.UserAccount, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.Accounts[uid]
	if !ok || a == nil {
		return nil, nil
	}
	cp := *a
	return &cp, nil
}
