package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const tokensPerMillion = 1_000_000.0

var (
	sonnet5Re        = regexp.MustCompile(`^(?:anthropic/)?claude-sonnet-5(?:-\d{8})?$`)
	openAISnapshotRe = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)
	rollupSanitizeRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	rollupSlashDotRe = regexp.MustCompile(`[/.]`)
)

type anthropicPricing struct {
	inputPerMTok        float64
	outputPerMTok       float64
	cacheReadPerMTok    float64
	cacheWrite5mPerMTok float64
	cacheWrite1hPerMTok float64
	pricingModel        string
}

func makePricing(inputPerMTok, outputPerMTok float64, pricingModel string) anthropicPricing {
	return anthropicPricing{
		inputPerMTok:        inputPerMTok,
		outputPerMTok:       outputPerMTok,
		cacheWrite5mPerMTok: inputPerMTok * 1.25,
		cacheWrite1hPerMTok: inputPerMTok * 2.0,
		cacheReadPerMTok:    inputPerMTok * 0.1,
		pricingModel:        pricingModel,
	}
}

func makePricingWithCacheRead(inputPerMTok, outputPerMTok, cacheReadPerMTok float64, pricingModel string) anthropicPricing {
	p := makePricing(inputPerMTok, outputPerMTok, pricingModel)
	p.cacheReadPerMTok = cacheReadPerMTok
	return p
}

var (
	anthropicPricingMap = map[string]anthropicPricing{
		"fable":       makePricing(10, 50, "fable"),
		"mythos":      makePricing(10, 50, "mythos"),
		"opus-5.5":    makePricingWithCacheRead(4, 20, 0.2, "opus-5.5"),
		"opus-latest": makePricing(5, 25, "opus-latest"),
		"opus-legacy": makePricing(15, 75, "opus-legacy"),
		"sonnet-5.5":  makePricingWithCacheRead(2, 10, 0.1, "sonnet-5.5"),
		"sonnet":      makePricing(3, 15, "sonnet"),
		"sonnet-5":    makePricing(2, 10, "sonnet-5"),
		"haiku-5.5":   makePricing(0.1, 0.5, "haiku-5.5"),
		"haiku-4.5":   makePricing(1, 5, "haiku-4.5"),
		"haiku-3.5":   makePricing(0.8, 4, "haiku-3.5"),
	}
	unknownAnthropicFallback  = makePricing(10, 50, "unknown-fable-fallback")
	unknownOpenRouterFallback = makePricing(1, 5, "openrouter:unknown-fallback")
	openAIPricingList         = []struct {
		id      string
		pricing anthropicPricing
	}{
		{id: "gpt-5.4-mini", pricing: makePricing(0.75, 4.5, "openai:gpt-5.4-mini")},
		{id: "text-embedding-3-small", pricing: makePricing(0.02, 0, "openai:text-embedding-3-small")},
	}
	unknownOpenAIFallback = makePricing(2.5, 15, "openai:unknown-fallback")
)

type ModelBrokerUsageRecordInput struct {
	EventID                 string
	RequestID               string
	UpstreamID              *string
	Provider                model.ModelBrokerProvider
	GatewayID               string
	OwnerUID                *string
	BrokerTokenHash         *string
	BrokerTokenSecretName   *string
	ProviderKeySource       *string
	ProviderKeySecretName   *string
	Degraded                bool
	Model                   string
	Usage                   model.AnthropicTokenUsage
	CacheWriteTTL           model.AnthropicCacheWriteTTL
	Method                  string
	Path                    string
	UpstreamStatus          int
	Now                     int64
	CountsTowardSpendWindow bool
	PriceMultiplier         float64
	BalanceDebit            *model.BalanceLedgerRef
	FundedBudget            *model.FundedBudget
	ReportedCostUsd         *float64
	ChargeUsd               *float64
	UsageKind               string
	AgentID                 *string
}

type UsageStore interface {
	RecordUsage(ctx context.Context, input ModelBrokerUsageRecordInput) error
	ReadWindowUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerUsageWindowSnapshot, error)
	ReadWeekUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerWeekSnapshot, error)
	ReserveRateWindow(ctx context.Context, gatewayID string, ownerUID *string, scope string, nowMs int64) (model.ModelBrokerRateWindowSnapshot, error)
	ReadBalance(ctx context.Context, ref model.BalanceLedgerRef) (float64, error)
	ReadFundedBudgetLedger(ctx context.Context, ref model.FundedBudget) (*model.FundedBudgetLedger, error)
}

func TotalTokens(u model.AnthropicTokenUsage) float64 {
	return u.InputTokens + u.OutputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func MergeAnthropicUsage(current, next *model.AnthropicTokenUsage) *model.AnthropicTokenUsage {
	if next == nil {
		return current
	}
	if current == nil {
		cp := *next
		return &cp
	}
	return &model.AnthropicTokenUsage{
		InputTokens:              math.Max(current.InputTokens, next.InputTokens),
		OutputTokens:             math.Max(current.OutputTokens, next.OutputTokens),
		CacheCreationInputTokens: math.Max(current.CacheCreationInputTokens, next.CacheCreationInputTokens),
		CacheReadInputTokens:     math.Max(current.CacheReadInputTokens, next.CacheReadInputTokens),
	}
}

func NormalizeAnthropicUsage(raw map[string]any) *model.AnthropicTokenUsage {
	if raw == nil {
		return nil
	}
	u := model.AnthropicTokenUsage{
		InputTokens:              positiveOrZero(raw["input_tokens"]),
		OutputTokens:             positiveOrZero(raw["output_tokens"]),
		CacheCreationInputTokens: positiveOrZero(raw["cache_creation_input_tokens"]),
		CacheReadInputTokens:     positiveOrZero(raw["cache_read_input_tokens"]),
	}
	if TotalTokens(u) <= 0 {
		return nil
	}
	return &u
}

func positiveOrZero(v any) float64 {
	f, ok := model.AsFiniteFloat64(v)
	if !ok || f <= 0 {
		return 0
	}
	return f
}

func anthropicModelPricing(modelName string) anthropicPricing {
	n := strings.ToLower(modelName)
	switch {
	case strings.Contains(n, "fable"):
		return anthropicPricingMap["fable"]
	case strings.Contains(n, "mythos"):
		return anthropicPricingMap["mythos"]
	case strings.Contains(n, "sonnet-5-5") || strings.Contains(n, "sonnet-5.5"):
		return anthropicPricingMap["sonnet-5.5"]
	case sonnet5Re.MatchString(n):
		return anthropicPricingMap["sonnet-5"]
	case strings.Contains(n, "sonnet"):
		return anthropicPricingMap["sonnet"]
	case strings.Contains(n, "haiku-5-5") || strings.Contains(n, "haiku-5.5"):
		return anthropicPricingMap["haiku-5.5"]
	case strings.Contains(n, "haiku-3-5") || strings.Contains(n, "haiku-3.5") || strings.Contains(n, "3-5-haiku") || strings.Contains(n, "3.5-haiku"):
		return anthropicPricingMap["haiku-3.5"]
	case strings.Contains(n, "haiku"):
		return anthropicPricingMap["haiku-4.5"]
	case strings.Contains(n, "opus-5-5") || strings.Contains(n, "opus-5.5"):
		return anthropicPricingMap["opus-5.5"]
	case strings.Contains(n, "opus-4-1") || strings.Contains(n, "opus-4-0"):
		return anthropicPricingMap["opus-legacy"]
	case strings.Contains(n, "opus"):
		return anthropicPricingMap["opus-latest"]
	default:
		return unknownAnthropicFallback
	}
}

func openAIModelPricing(modelName string) anthropicPricing {
	n := strings.ToLower(modelName)
	for _, entry := range openAIPricingList {
		if n == entry.id {
			return entry.pricing
		}
	}
	for _, entry := range openAIPricingList {
		if strings.HasPrefix(n, entry.id+"-") {
			return entry.pricing
		}
	}
	return unknownOpenAIFallback
}

func tokensUSD(tokens, perMTok float64) float64 {
	return (tokens / tokensPerMillion) * perMTok
}

func EstimateAnthropicCost(modelName string, usage model.AnthropicTokenUsage, ttl model.AnthropicCacheWriteTTL) model.ModelBrokerUsageCost {
	if ttl == "" {
		ttl = model.CacheWrite5m
	}
	p := anthropicModelPricing(modelName)
	input := tokensUSD(usage.InputTokens, p.inputPerMTok)
	output := tokensUSD(usage.OutputTokens, p.outputPerMTok)
	cacheRead := tokensUSD(usage.CacheReadInputTokens, p.cacheReadPerMTok)
	writeRate := p.cacheWrite5mPerMTok
	if ttl == model.CacheWrite1h {
		writeRate = p.cacheWrite1hPerMTok
	}
	cacheWrite := tokensUSD(usage.CacheCreationInputTokens, writeRate)
	return model.ModelBrokerUsageCost{
		Input:         input,
		Output:        output,
		CacheRead:     cacheRead,
		CacheWrite:    cacheWrite,
		Total:         input + output + cacheRead + cacheWrite,
		PricingModel:  p.pricingModel,
		CacheWriteTTL: ttl,
		Source:        model.CostSourceEstimated,
	}
}

func canonicalCatalogModel(provider string, modelName string) string {
	if provider == "openai" {
		return openAISnapshotRe.ReplaceAllString(modelName, "")
	}
	if strings.HasPrefix(modelName, "z-ai/glm-5.2-") {
		return "z-ai/glm-5.2"
	}
	return modelName
}

func estimateCatalogCost(provider string, modelName string, usage model.AnthropicTokenUsage, ttl model.AnthropicCacheWriteTTL) *model.ModelBrokerUsageCost {
	canonical := canonicalCatalogModel(provider, modelName)
	entry := ModelCatalogEntryFor(provider, canonical)
	if entry == nil || entry.Pricing == nil {
		return nil
	}
	inputTokens := usage.InputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	prices := *entry.Pricing
	for _, ov := range entry.PricingOverrides {
		if inputTokens > ov.AboveInputTokens {
			if ov.InputPerMTok != nil {
				prices.InputPerMTok = *ov.InputPerMTok
			}
			if ov.OutputPerMTok != nil {
				prices.OutputPerMTok = *ov.OutputPerMTok
			}
			if ov.CacheReadPerMTok != nil {
				prices.CacheReadPerMTok = *ov.CacheReadPerMTok
			}
			if ov.CacheWritePerMTok != nil {
				prices.CacheWritePerMTok = *ov.CacheWritePerMTok
			}
		}
	}
	input := tokensUSD(usage.InputTokens, prices.InputPerMTok)
	output := tokensUSD(usage.OutputTokens, prices.OutputPerMTok)
	cacheRead := tokensUSD(usage.CacheReadInputTokens, prices.CacheReadPerMTok)
	cacheWrite := tokensUSD(usage.CacheCreationInputTokens, prices.CacheWritePerMTok)
	label := canonical
	if provider == "vertex" && entry.UpstreamID != "" {
		label = entry.UpstreamID
	}
	return &model.ModelBrokerUsageCost{
		Input:         input,
		Output:        output,
		CacheRead:     cacheRead,
		CacheWrite:    cacheWrite,
		Total:         input + output + cacheRead + cacheWrite,
		PricingModel:  provider + ":" + label,
		CacheWriteTTL: ttl,
		Source:        model.CostSourceEstimated,
	}
}

func validateTokenUsage(u model.AnthropicTokenUsage) error {
	for _, v := range []float64{u.InputTokens, u.OutputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("token usage counts must be finite non-negative numbers, got %v", v)
		}
	}
	return nil
}

func EstimateModelBrokerCost(provider model.ModelBrokerProvider, modelName string, usage model.AnthropicTokenUsage, ttl model.AnthropicCacheWriteTTL) (model.ModelBrokerUsageCost, error) {
	if err := validateTokenUsage(usage); err != nil {
		return model.ModelBrokerUsageCost{}, err
	}
	if ttl == "" {
		ttl = model.CacheWrite5m
	}
	if provider == model.ProviderAnthropic || provider == model.ProviderVertex {
		if provider == model.ProviderVertex {
			if c := estimateCatalogCost("vertex", modelName, usage, ttl); c != nil {
				return *c, nil
			}
		}
		return EstimateAnthropicCost(modelName, usage, ttl), nil
	}
	if provider == model.ProviderMeta {
		c := estimateCatalogCost("meta", modelName, usage, ttl)
		if c == nil {
			return model.ModelBrokerUsageCost{}, fmt.Errorf("No Meta pricing for %s", modelName)
		}
		return *c, nil
	}
	if c := estimateCatalogCost(string(provider), modelName, usage, ttl); c != nil {
		return *c, nil
	}
	prices := unknownOpenRouterFallback
	if provider == model.ProviderOpenAI {
		prices = openAIModelPricing(modelName)
	}
	input := tokensUSD(usage.InputTokens+usage.CacheCreationInputTokens, prices.inputPerMTok)
	output := tokensUSD(usage.OutputTokens, prices.outputPerMTok)
	cacheRead := tokensUSD(usage.CacheReadInputTokens, prices.cacheReadPerMTok)
	return model.ModelBrokerUsageCost{
		Input:         input,
		Output:        output,
		CacheRead:     cacheRead,
		CacheWrite:    0,
		Total:         input + output + cacheRead,
		PricingModel:  prices.pricingModel,
		CacheWriteTTL: ttl,
		Source:        model.CostSourceEstimated,
	}, nil
}

func IsUnknownPricingModel(provider model.ModelBrokerProvider, pricingModel string) bool {
	switch provider {
	case model.ProviderAnthropic, model.ProviderVertex:
		return pricingModel == unknownAnthropicFallback.pricingModel
	case model.ProviderOpenAI:
		return pricingModel == unknownOpenAIFallback.pricingModel
	case model.ProviderMeta:
		return pricingModel != "meta:muse-ember-1.0"
	default:
		return pricingModel == unknownOpenRouterFallback.pricingModel
	}
}

func RequirePriceMultiplier(v float64) (float64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 1 {
		return 0, fmt.Errorf("price multiplier must be a finite number >= 1, got %v", v)
	}
	return v, nil
}

func ResolveRecordedCost(input ModelBrokerUsageRecordInput, ttl model.AnthropicCacheWriteTTL) (model.ModelBrokerUsageCost, error) {
	estimated, err := EstimateModelBrokerCost(input.Provider, input.Model, input.Usage, ttl)
	if err != nil {
		return model.ModelBrokerUsageCost{}, err
	}
	if input.ReportedCostUsd == nil {
		return estimated, nil
	}
	if math.IsNaN(*input.ReportedCostUsd) || math.IsInf(*input.ReportedCostUsd, 0) || *input.ReportedCostUsd < 0 {
		return model.ModelBrokerUsageCost{}, fmt.Errorf("reported cost must be a finite non-negative number, got %v", *input.ReportedCostUsd)
	}
	reported := *input.ReportedCostUsd
	scale := 0.0
	if estimated.Total > 0 {
		scale = reported / estimated.Total
	}
	inputCost := reported
	if estimated.Total > 0 {
		inputCost = estimated.Input * scale
	}
	source := model.CostSourceProviderReported
	if input.Provider == model.ProviderOpenRouter {
		source = model.CostSourceOpenRouterReported
	}
	return model.ModelBrokerUsageCost{
		Input:         inputCost,
		Output:        estimated.Output * scale,
		CacheRead:     estimated.CacheRead * scale,
		CacheWrite:    estimated.CacheWrite * scale,
		Total:         reported,
		PricingModel:  estimated.PricingModel,
		CacheWriteTTL: ttl,
		Source:        source,
	}, nil
}

func ResolvedChargeUsd(input ModelBrokerUsageRecordInput, cost model.ModelBrokerUsageCost) (float64, error) {
	if input.ChargeUsd != nil {
		if math.IsNaN(*input.ChargeUsd) || math.IsInf(*input.ChargeUsd, 0) || *input.ChargeUsd < 0 {
			return 0, fmt.Errorf("charge amount must be a finite non-negative number, got %v", *input.ChargeUsd)
		}
		return *input.ChargeUsd, nil
	}
	mult := input.PriceMultiplier
	if mult == 0 {
		return cost.Total, nil
	}
	if _, err := RequirePriceMultiplier(mult); err != nil {
		return 0, err
	}
	return cost.Total * mult, nil
}

func ModelRollupKey(modelName string) string {
	s := rollupSlashDotRe.ReplaceAllString(modelName, "_")
	s = rollupSanitizeRe.ReplaceAllString(s, "_")
	if len(s) > 100 {
		s = s[:100]
	}
	if s == "" {
		return "unknown"
	}
	return s
}

func UsageExpiresAtMs(nowMs int64) int64 {
	return nowMs + int64(model.UsageRetentionDays)*24*60*60*1000
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func EventDocument(input ModelBrokerUsageRecordInput, eventID string, nowMs int64, ttl model.AnthropicCacheWriteTTL, cost model.ModelBrokerUsageCost, chargeUsd float64, windowStartMs int64) map[string]any {
	usageKind := input.UsageKind
	if usageKind == "" {
		usageKind = "model"
	}
	var fundedKey any
	if input.FundedBudget != nil {
		fundedKey = input.FundedBudget.LedgerKey
	}
	var ownerVal any
	if input.OwnerUID != nil {
		ownerVal = *input.OwnerUID
	}
	var upstreamVal any
	if input.UpstreamID != nil {
		upstreamVal = *input.UpstreamID
	}
	var agentVal any
	if input.AgentID != nil {
		agentVal = *input.AgentID
	}
	var tokHashVal, tokSecretVal, keySourceVal, keySecretVal any
	if input.BrokerTokenHash != nil {
		tokHashVal = *input.BrokerTokenHash
	}
	if input.BrokerTokenSecretName != nil {
		tokSecretVal = *input.BrokerTokenSecretName
	}
	if input.ProviderKeySource != nil {
		keySourceVal = *input.ProviderKeySource
	}
	if input.ProviderKeySecretName != nil {
		keySecretVal = *input.ProviderKeySecretName
	}
	return map[string]any{
		"eventId":                 eventID,
		"requestId":               input.RequestID,
		"upstreamId":              upstreamVal,
		"provider":                string(input.Provider),
		"gatewayId":               input.GatewayID,
		"ownerUid":                ownerVal,
		"usageKind":               usageKind,
		"agentId":                 agentVal,
		"toolName":                nil,
		"providerMetadata":        map[string]any{},
		"fundedBudgetKey":         fundedKey,
		"brokerTokenHash":         tokHashVal,
		"brokerTokenSecretName":   tokSecretVal,
		"providerKeySource":       keySourceVal,
		"providerKeySecretName":   keySecretVal,
		"degraded":                input.Degraded,
		"countsTowardSpendWindow": input.CountsTowardSpendWindow,
		"model":                   input.Model,
		"modelKey":                ModelRollupKey(input.Model),
		"method":                  input.Method,
		"path":                    input.Path,
		"upstreamStatus":          input.UpstreamStatus,
		"createdAt":               nowMs,
		"expiresAt":               time.UnixMilli(UsageExpiresAtMs(nowMs)).UTC().Format(time.RFC3339Nano),
		"windowStartMs":           windowStartMs,
		"usage":                   input.Usage,
		"totalTokens":             TotalTokens(input.Usage),
		"costUsd":                 cost.Total,
		"chargeUsd":               chargeUsd,
		"costBreakdown": map[string]any{
			"input":      cost.Input,
			"output":     cost.Output,
			"cacheRead":  cost.CacheRead,
			"cacheWrite": cost.CacheWrite,
		},
		"pricing": map[string]any{
			"model":         cost.PricingModel,
			"cacheWriteTtl": string(ttl),
			"source":        string(cost.Source),
		},
	}
}

type LedgerUsageStore struct {
	ledger pgstore.UsageLedger
	now    func() int64
}

func NewLedgerUsageStore(ledger pgstore.UsageLedger, now func() int64) *LedgerUsageStore {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &LedgerUsageStore{ledger: ledger, now: now}
}

func (s *LedgerUsageStore) RecordUsage(ctx context.Context, input ModelBrokerUsageRecordInput) error {
	nowMs := input.Now
	if nowMs == 0 {
		nowMs = s.now()
	}
	ttl := input.CacheWriteTTL
	if ttl == "" {
		ttl = model.CacheWrite5m
	}
	cost, err := ResolveRecordedCost(input, ttl)
	if err != nil {
		return err
	}
	chargeUsd, err := ResolvedChargeUsd(input, cost)
	if err != nil {
		return err
	}
	eventID := input.EventID
	if eventID == "" {
		eventID = randomUUID()
	}
	windowStartMs := model.UsageWindowStartMs(nowMs)
	weekStartMs := model.WeekWindowStartMs(nowMs)
	var spendPeriods []model.SpendPeriodEntry
	if input.CountsTowardSpendWindow {
		spendPeriods = []model.SpendPeriodEntry{
			{Period: model.PeriodWindow, StartMs: windowStartMs},
			{Period: model.PeriodWeek, StartMs: weekStartMs},
		}
	}
	var balanceOwner *string
	if input.BalanceDebit != nil {
		u := input.BalanceDebit.OwnerUID
		balanceOwner = &u
	}
	var fundedCharge *model.ModelBrokerUsageLedgerFundedBudgetCharge
	if input.FundedBudget != nil {
		fundedCharge = &model.ModelBrokerUsageLedgerFundedBudgetCharge{
			LedgerKey:   input.FundedBudget.LedgerKey,
			OwnerUID:    input.FundedBudget.OwnerUID,
			Binding:     input.FundedBudget.LedgerBinding,
			ExpiresAtMs: nowMs + input.FundedBudget.LedgerRetentionMs,
		}
	}
	_, err = s.ledger.Record(ctx, model.ModelBrokerUsageLedgerEntry{
		EventID:           eventID,
		OwnerKey:          model.WindowOwnerKey(input.GatewayID, input.OwnerUID),
		CreatedAt:         nowMs,
		ExpiresAt:         UsageExpiresAtMs(nowMs),
		Event:             EventDocument(input, eventID, nowMs, ttl, cost, chargeUsd, windowStartMs),
		TotalTokens:       int64(math.Round(TotalTokens(input.Usage))),
		CostUsd:           cost.Total,
		ChargeUsd:         chargeUsd,
		SpendPeriods:      spendPeriods,
		BalanceDebitOwner: balanceOwner,
		FundedBudget:      fundedCharge,
	})
	return err
}

func (s *LedgerUsageStore) ReadWindowUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerUsageWindowSnapshot, error) {
	if nowMs == 0 {
		nowMs = s.now()
	}
	startMs := model.UsageWindowStartMs(nowMs)
	ownerKey := model.WindowOwnerKey(gatewayID, ownerUID)
	totals, err := s.ledger.ReadSpend(ctx, ownerKey, model.PeriodWindow, startMs)
	if err != nil {
		return model.ModelBrokerUsageWindowSnapshot{}, err
	}
	return model.ModelBrokerUsageWindowSnapshot{
		OwnerKey:      ownerKey,
		WindowStartMs: startMs,
		RequestCount:  totals.RequestCount,
		TotalTokens:   totals.TotalTokens,
		CostUsd:       totals.CostUsd,
		ChargeUsd:     totals.ChargeUsd,
	}, nil
}

func (s *LedgerUsageStore) ReadWeekUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerWeekSnapshot, error) {
	if nowMs == 0 {
		nowMs = s.now()
	}
	startMs := model.WeekWindowStartMs(nowMs)
	ownerKey := model.WindowOwnerKey(gatewayID, ownerUID)
	totals, err := s.ledger.ReadSpend(ctx, ownerKey, model.PeriodWeek, startMs)
	if err != nil {
		return model.ModelBrokerWeekSnapshot{}, err
	}
	return model.ModelBrokerWeekSnapshot{
		OwnerKey:     ownerKey,
		WeekStartMs:  startMs,
		RequestCount: totals.RequestCount,
		TotalTokens:  totals.TotalTokens,
		CostUsd:      totals.CostUsd,
		ChargeUsd:    totals.ChargeUsd,
	}, nil
}

func (s *LedgerUsageStore) ReserveRateWindow(ctx context.Context, gatewayID string, ownerUID *string, scope string, nowMs int64) (model.ModelBrokerRateWindowSnapshot, error) {
	if nowMs == 0 {
		nowMs = s.now()
	}
	startMs := model.RateWindowStartMs(nowMs)
	ownerKey := model.RateWindowOwnerKey(gatewayID, ownerUID, scope)
	count, err := s.ledger.ReserveRequest(ctx, ownerKey, startMs)
	if err != nil {
		return model.ModelBrokerRateWindowSnapshot{}, err
	}
	return model.ModelBrokerRateWindowSnapshot{
		OwnerKey:      ownerKey,
		WindowStartMs: startMs,
		RequestCount:  count,
	}, nil
}

func (s *LedgerUsageStore) ReadBalance(ctx context.Context, ref model.BalanceLedgerRef) (float64, error) {
	return s.ledger.ReadBalance(ctx, ref.OwnerUID)
}

func (s *LedgerUsageStore) ReadFundedBudgetLedger(ctx context.Context, ref model.FundedBudget) (*model.FundedBudgetLedger, error) {
	stored, err := s.ledger.ReadFundedBudgetLedger(ctx, ref.LedgerKey)
	if err != nil {
		return nil, err
	}
	return ParseFundedBudgetLedger(stored, &ref), nil
}

type UsageNotRecordedError struct {
	Input ModelBrokerUsageRecordInput
	Err   error
}

func (e *UsageNotRecordedError) Error() string {
	return "model broker usage not recorded: " + e.Err.Error()
}

func (e *UsageNotRecordedError) Unwrap() error { return e.Err }

func (e *UsageNotRecordedError) LogFields() map[string]any {
	return map[string]any{
		"eventId":                  e.Input.EventID,
		"requestId":                e.Input.RequestID,
		"gatewayId":                e.Input.GatewayID,
		"ownerUid":                 e.Input.OwnerUID,
		"provider":                 string(e.Input.Provider),
		"model":                    e.Input.Model,
		"path":                     e.Input.Path,
		"upstreamStatus":           e.Input.UpstreamStatus,
		"createdAt":                e.Input.Now,
		"inputTokens":              e.Input.Usage.InputTokens,
		"outputTokens":             e.Input.Usage.OutputTokens,
		"cacheReadInputTokens":     e.Input.Usage.CacheReadInputTokens,
		"cacheCreationInputTokens": e.Input.Usage.CacheCreationInputTokens,
		"cacheWriteTtl":            string(e.Input.CacheWriteTTL),
	}
}
