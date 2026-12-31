package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
)

type ModelBrokerProvider string

const (
	ProviderAnthropic  ModelBrokerProvider = "anthropic"
	ProviderVertex     ModelBrokerProvider = "vertex"
	ProviderOpenRouter ModelBrokerProvider = "openrouter"
	ProviderOpenAI     ModelBrokerProvider = "openai"
	ProviderMeta       ModelBrokerProvider = "meta"
)

type ModelBrokerTokenPurpose string

const (
	PurposeModel      ModelBrokerTokenPurpose = "model"
	PurposeEmbeddings ModelBrokerTokenPurpose = "embeddings"
)

type ModelBrokerTokenLimits struct {
	SpendWindowUsd    *float64 `json:"spendWindowUsd"`
	SpendWeekUsd      *float64 `json:"spendWeekUsd"`
	RequestsPerMinute *float64 `json:"requestsPerMinute"`
}

type ModelBrokerTokenPolicy struct {
	FreeTier      bool `json:"freeTier"`
	HouseFallback bool `json:"houseFallback"`
}

type ModelBrokerTokenTraceSource string

const (
	TraceSourceGatewayModelKeyIssuer ModelBrokerTokenTraceSource = "gateway_model_key_issuer"
	TraceSourceSharedAgentModelToken ModelBrokerTokenTraceSource = "shared_agent_model_token"
)

type ModelBrokerTokenTrace struct {
	Source    ModelBrokerTokenTraceSource `json:"source"`
	OwnerSlug *string                     `json:"ownerSlug"`
	AgentID   *string                     `json:"agentId"`
}

type ModelBrokerTokenRecord struct {
	TokenHash  string                  `json:"tokenHash"`
	GatewayID  string                  `json:"gatewayId"`
	OwnerUID   *string                 `json:"ownerUid"`
	Provider   ModelBrokerProvider     `json:"provider"`
	Purpose    ModelBrokerTokenPurpose `json:"purpose"`
	Capped     bool                    `json:"capped"`
	SecretName string                  `json:"secretName"`
	CreatedAt  int64                   `json:"createdAt"`
	ExpiresAt  *int64                  `json:"expiresAt"`
	Limits     ModelBrokerTokenLimits  `json:"limits"`
	Policy     ModelBrokerTokenPolicy  `json:"policy"`
	Trace      *ModelBrokerTokenTrace  `json:"trace"`
	Revoked    bool                    `json:"revoked"`
	RevokedAt  *int64                  `json:"revokedAt,omitempty"`
}

type TokenLookupOutcome string

const (
	TokenLookupValid   TokenLookupOutcome = "valid"
	TokenLookupExpired TokenLookupOutcome = "expired"
	TokenLookupRevoked TokenLookupOutcome = "revoked"
	TokenLookupUnknown TokenLookupOutcome = "unknown"
)

type ModelBrokerTokenLookup struct {
	Outcome TokenLookupOutcome
	Record  *ModelBrokerTokenRecord
}

type FundedBudgetUnlockStep struct {
	AtMs   int64   `json:"atMs"`
	CapUsd float64 `json:"capUsd"`
}

type FundedBudget struct {
	OwnerUID            string                   `json:"ownerUid"`
	LedgerCollection    string                   `json:"ledgerCollection"`
	LedgerKey           string                   `json:"ledgerKey"`
	LedgerBinding       map[string]any           `json:"ledgerBinding"`
	LedgerRetentionMs   int64                    `json:"ledgerRetentionMs"`
	ExpiresAtMs         int64                    `json:"expiresAtMs"`
	CapUsd              float64                  `json:"capUsd"`
	HardCapUsd          float64                  `json:"hardCapUsd"`
	NextCapIncreaseAtMs *int64                   `json:"nextCapIncreaseAtMs"`
	UnlockSchedule      []FundedBudgetUnlockStep `json:"unlockSchedule,omitempty"`
	LogFields           map[string]any           `json:"logFields"`
}

type FundedBudgetLedger struct {
	ResetFloorUsd float64 `json:"resetFloorUsd,omitempty"`
	ChargeUsd     float64 `json:"chargeUsd"`
	RequestCount  int64   `json:"requestCount"`
	TotalTokens   int64   `json:"totalTokens"`
	UpdatedAt     int64   `json:"updatedAt"`
}

type FundedBudgetInterruption string

const (
	InterruptionAwaitingIncrease FundedBudgetInterruption = "awaiting_increase"
	InterruptionExhausted        FundedBudgetInterruption = "exhausted"
)

type NullableFloat64 struct {
	Set   bool
	Valid bool
	Value float64
}

func (n NullableFloat64) MarshalJSON() ([]byte, error) {
	if !n.Set || !n.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(n.Value)
}

func (n *NullableFloat64) UnmarshalJSON(data []byte) error {
	n.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		n.Valid = false
		n.Value = 0
		return nil
	}
	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	n.Valid = true
	n.Value = v
	return nil
}

type OwnerModelBrokerGrant struct {
	Limits             ModelBrokerTokenLimits `json:"limits"`
	Policy             ModelBrokerTokenPolicy `json:"policy"`
	Rail               string                 `json:"rail"`
	FundedBudget       *FundedBudget          `json:"fundedBudget"`
	PriceMultiplier    *float64               `json:"priceMultiplier,omitempty"`
	WebPriceMultiplier NullableFloat64        `json:"webPriceMultiplier,omitzero"`
}

type storedGrantRaw struct {
	Limits             ModelBrokerTokenLimits `json:"limits"`
	Policy             ModelBrokerTokenPolicy `json:"policy"`
	Rail               string                 `json:"rail"`
	FundedBudget       *FundedBudget          `json:"fundedBudget"`
	PriceMultiplier    *float64               `json:"priceMultiplier,omitempty"`
	WebPriceMultiplier *NullableFloat64       `json:"webPriceMultiplier,omitempty"`
}

func (g OwnerModelBrokerGrant) MarshalJSON() ([]byte, error) {
	raw := storedGrantRaw{
		Limits:          g.Limits,
		Policy:          g.Policy,
		Rail:            g.Rail,
		FundedBudget:    g.FundedBudget,
		PriceMultiplier: g.PriceMultiplier,
	}
	if g.WebPriceMultiplier.Set {
		v := g.WebPriceMultiplier
		raw.WebPriceMultiplier = &v
	}
	return json.Marshal(raw)
}

func (g *OwnerModelBrokerGrant) UnmarshalJSON(data []byte) error {
	var raw storedGrantRaw
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	g.Limits = raw.Limits
	g.Policy = raw.Policy
	g.Rail = raw.Rail
	g.FundedBudget = raw.FundedBudget
	g.PriceMultiplier = raw.PriceMultiplier
	if raw.WebPriceMultiplier != nil {
		g.WebPriceMultiplier = *raw.WebPriceMultiplier
	} else {
		g.WebPriceMultiplier = NullableFloat64{}
	}
	return nil
}

type StoredOwnerGrant struct {
	OwnerUID  string                `json:"ownerUid"`
	Grant     OwnerModelBrokerGrant `json:"grant"`
	UpdatedAt int64                 `json:"updatedAt"`
}

type ModelBrokerSpendPeriod string

const (
	PeriodWindow ModelBrokerSpendPeriod = "window"
	PeriodWeek   ModelBrokerSpendPeriod = "week"
)

type ModelBrokerSpendTotals struct {
	RequestCount int64   `json:"requestCount"`
	TotalTokens  int64   `json:"totalTokens"`
	CostUsd      float64 `json:"costUsd"`
	ChargeUsd    float64 `json:"chargeUsd"`
}

type ModelBrokerUsageLedgerFundedBudgetCharge struct {
	LedgerKey   string
	OwnerUID    string
	Binding     map[string]any
	ExpiresAtMs int64
}

type SpendPeriodEntry struct {
	Period  ModelBrokerSpendPeriod
	StartMs int64
}

type ModelBrokerUsageLedgerEntry struct {
	EventID           string
	OwnerKey          string
	CreatedAt         int64
	ExpiresAt         int64
	Event             map[string]any
	TotalTokens       int64
	CostUsd           float64
	ChargeUsd         float64
	SpendPeriods      []SpendPeriodEntry
	BalanceDebitOwner *string
	FundedBudget      *ModelBrokerUsageLedgerFundedBudgetCharge
}

type AdjustBalanceInput struct {
	IdempotencyKey string
	OwnerUID       string
	DeltaUsd       float64
	NowMs          int64
}

type AdjustBalanceResult struct {
	OwnerUID   string  `json:"ownerUid"`
	BalanceUsd float64 `json:"balanceUsd"`
	Applied    bool    `json:"applied"`
}

type StoredFundedBudgetLedger struct {
	ResetFloorUsd float64        `json:"resetFloorUsd,omitempty"`
	LedgerKey     string         `json:"ledgerKey"`
	OwnerUID      string         `json:"ownerUid"`
	Binding       map[string]any `json:"binding"`
	ChargeUsd     float64        `json:"chargeUsd"`
	RequestCount  int64          `json:"requestCount"`
	TotalTokens   int64          `json:"totalTokens"`
	UpdatedAt     int64          `json:"updatedAt"`
	ExpiresAtMs   int64          `json:"expiresAtMs"`
}

type UpsertFundedBudgetInput struct {
	LedgerKey   string
	OwnerUID    string
	Binding     map[string]any
	ExpiresAtMs int64
	NowMs       int64
}

type ModelBrokerUsageEventCursorItem struct {
	Seq       int64          `json:"seq"`
	EventID   string         `json:"eventId"`
	OwnerKey  string         `json:"ownerKey"`
	CreatedAt int64          `json:"createdAt"`
	ExpiresAt int64          `json:"expiresAt"`
	Event     map[string]any `json:"event"`
}

type ListUsageEventsInput struct {
	AfterSeq int64
	Limit    int
}

type ListUsageEventsResult struct {
	Events  []ModelBrokerUsageEventCursorItem `json:"events"`
	NextSeq int64                             `json:"nextSeq"`
}

type WindowSpendSummary struct {
	StartMs      int64   `json:"startMs"`
	RequestCount int64   `json:"requestCount"`
	TotalTokens  int64   `json:"totalTokens"`
	CostUsd      float64 `json:"costUsd"`
	ChargeUsd    float64 `json:"chargeUsd"`
}

type OwnerUsageSummary struct {
	OwnerUID            string                     `json:"ownerUid"`
	NowMs               int64                      `json:"nowMs"`
	Window              WindowSpendSummary         `json:"window"`
	Week                WindowSpendSummary         `json:"week"`
	Lifetime            ModelBrokerSpendTotals     `json:"lifetime"`
	BalanceUsd          float64                    `json:"balanceUsd"`
	ActiveFundedBudgets []StoredFundedBudgetLedger `json:"activeFundedBudgets"`
}

type FundedBudgetConflictError struct {
	LedgerKey string
}

func (e *FundedBudgetConflictError) Error() string {
	b, _ := json.Marshal(e.LedgerKey)
	return fmt.Sprintf("funded budget ledger %s already exists with a different owner or binding", string(b))
}

type MissingOwnerModelBrokerGrantError struct{}

func (e *MissingOwnerModelBrokerGrantError) Error() string {
	return "model broker owner grant required"
}

type MalformedRecordError struct {
	Aggregate string
	Key       string
	Detail    string
}

func (e *MalformedRecordError) Error() string {
	return fmt.Sprintf("%s/%s: %s", e.Aggregate, e.Key, e.Detail)
}

type AnthropicCacheWriteTTL string

const (
	CacheWrite5m AnthropicCacheWriteTTL = "5m"
	CacheWrite1h AnthropicCacheWriteTTL = "1h"
)

type AnthropicTokenUsage struct {
	InputTokens              float64 `json:"inputTokens"`
	OutputTokens             float64 `json:"outputTokens"`
	CacheCreationInputTokens float64 `json:"cacheCreationInputTokens"`
	CacheReadInputTokens     float64 `json:"cacheReadInputTokens"`
}

type ModelBrokerCostSource string

const (
	CostSourceEstimated          ModelBrokerCostSource = "estimated"
	CostSourceOpenRouterReported ModelBrokerCostSource = "openrouter_reported"
	CostSourceProviderReported   ModelBrokerCostSource = "provider_reported"
)

type ModelBrokerUsageCost struct {
	Input         float64
	Output        float64
	CacheRead     float64
	CacheWrite    float64
	Total         float64
	PricingModel  string
	CacheWriteTTL AnthropicCacheWriteTTL
	Source        ModelBrokerCostSource
}

type BalanceLedgerRef struct {
	Collection string
	OwnerUID   string
}

type ModelBrokerUsageWindowSnapshot struct {
	OwnerKey      string
	WindowStartMs int64
	RequestCount  int64
	TotalTokens   int64
	CostUsd       float64
	ChargeUsd     float64
}

type ModelBrokerWeekSnapshot struct {
	OwnerKey     string
	WeekStartMs  int64
	RequestCount int64
	TotalTokens  int64
	CostUsd      float64
	ChargeUsd    float64
}

type ModelBrokerRateWindowSnapshot struct {
	OwnerKey      string
	WindowStartMs int64
	RequestCount  int64
}

type GatewayAuthorization struct {
	GatewayID         string
	DesiredStatus     string
	GatewayClass      string
	OwnerUID          *string
	BuilderSlug       *string
	ModelBrokerLimits *ModelBrokerTokenLimits
}

type AccountLifecycle struct {
	Status string `json:"status"`
}

type PlatformUserRecord struct {
	UID              string
	Slug             *string
	GatewayID        *string
	AccountLifecycle *AccountLifecycle
}

type ModelCredentialRecord struct {
	UID        string
	Active     bool
	Provider   string
	Mode       string
	Status     string
	ReasonCode string
	SecretName string
}

type PlatformModelConfig struct {
	FreeTierModelRef             string  `json:"freeTierModelRef"`
	OpsAgentModelRef             string  `json:"opsAgentModelRef"`
	BuilderAgentModelRef         string  `json:"builderAgentModelRef"`
	BuilderAgentFallbackModelRef *string `json:"builderAgentFallbackModelRef"`
}

type UserAccount struct {
	UID       string
	Username  *string
	Email     *string
	CreatedAt int64
}

type Logger interface {
	Info(msg string, fields map[string]any)
	Error(msg string, fields map[string]any)
}

const (
	WindowLengthHours         = 4
	ModelBrokerUsageWindowMs  = int64(WindowLengthHours) * 60 * 60 * 1000
	ModelBrokerWeekWindowMs   = int64(7) * 24 * 60 * 60 * 1000
	ModelBrokerRateWindowMs   = int64(60) * 1000
	UsageRetentionDays        = 180
	FundedBudgetCollection    = "model_broker_funded_budgets"
	PlatformBalanceCollection = "model_broker_balances"
)

func WindowOwnerKey(gatewayID string, ownerUID *string) string {
	if ownerUID != nil && *ownerUID != "" {
		return *ownerUID
	}
	return gatewayID
}

func UsageWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerUsageWindowMs) * ModelBrokerUsageWindowMs
}

func WeekWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerWeekWindowMs) * ModelBrokerWeekWindowMs
}

func RateWindowStartMs(nowMs int64) int64 {
	return (nowMs / ModelBrokerRateWindowMs) * ModelBrokerRateWindowMs
}

func RateWindowOwnerKey(gatewayID string, ownerUID *string, scope string) string {
	key := WindowOwnerKey(gatewayID, ownerUID)
	if scope != "" {
		return key + ":" + scope
	}
	return key
}

func ModelBrokerWindowDocID(ownerKey string, windowStartMs int64) string {
	return ownerKey + "_" + strconv.FormatInt(windowStartMs, 10)
}

func BindingsEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if !bindingValueEqual(va, vb) {
			return false
		}
	}
	return true
}

func bindingValueEqual(a, b any) bool {
	if sa, ok := a.(string); ok {
		sb, ok := b.(string)
		return ok && sa == sb
	}
	fa, okA := AsFiniteFloat64(a)
	fb, okB := AsFiniteFloat64(b)
	return okA && okB && fa == fb
}

func AsFiniteFloat64(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, !math.IsNaN(t) && !math.IsInf(t, 0)
	case float32:
		f := float64(t)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func ValidateBindingRecord(raw map[string]any, field string) (map[string]any, error) {
	if raw == nil {
		return nil, fmt.Errorf("%s must be an object", field)
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		if k == "__proto__" || k == "constructor" || k == "prototype" {
			return nil, fmt.Errorf("%s.%s is not an allowed key", field, k)
		}
		if s, ok := v.(string); ok {
			out[k] = s
			continue
		}
		if f, ok := AsFiniteFloat64(v); ok {
			out[k] = f
			continue
		}
		return nil, fmt.Errorf("%s.%s must be a string or finite number", field, k)
	}
	return out, nil
}

func NormalizeTokenLimits(limits *ModelBrokerTokenLimits) ModelBrokerTokenLimits {
	if limits == nil {
		return ModelBrokerTokenLimits{}
	}
	return ModelBrokerTokenLimits{
		SpendWindowUsd:    nonNegativeFloatPtr(limits.SpendWindowUsd),
		SpendWeekUsd:      nonNegativeFloatPtr(limits.SpendWeekUsd),
		RequestsPerMinute: nonNegativeFloatPtr(limits.RequestsPerMinute),
	}
}

func nonNegativeFloatPtr(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return nil
	}
	out := *v
	return &out
}

func NormalizeTokenPolicy(freeTier bool, houseFallback *bool) ModelBrokerTokenPolicy {
	hf := true
	if houseFallback != nil {
		hf = *houseFallback
	}
	return ModelBrokerTokenPolicy{
		FreeTier:      freeTier,
		HouseFallback: hf,
	}
}

var ErrUnknownModelBrokerRail = errors.New("model broker rail is not registered")
