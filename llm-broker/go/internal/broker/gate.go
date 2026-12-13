package broker

import (
	"context"
	"math"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

const (
	defaultReservedOutputTokens = 1024.0
	maxReservedOutputTokens     = 65536.0
	charsPerTokenEstimate       = 4.0
	fallbackReservationUsd      = 0.01
)

type GateDecision struct {
	Allowed            bool
	Status             int
	Error              string
	RetryAfterSeconds  int
	BudgetInterruption *model.FundedBudgetInterruption
	BudgetChargeUsd    *float64

	Degrade        bool
	DegradeReason  *string
	HouseModelDial bool
	Decision       *string
	WindowCostUsd  *float64
	WeekCostUsd    *float64
	BalanceUsd     *float64
	BudgetFunded   bool
}

type DegradeOutcome struct {
	Denied   bool
	Decision GateDecision

	Degrade         bool
	DegradeReason   *string
	HouseModelDial  bool
	DecisionName    *string
	WindowCostUsd   *float64
	WeekCostUsd     *float64
	BalanceUsd      *float64
	BudgetFunded    bool
	BudgetChargeUsd *float64
}

type RailGateContext struct {
	Ctx        context.Context
	Grant      model.OwnerModelBrokerGrant
	GatewayID  string
	OwnerUID   *string
	UsageStore UsageStore
	Now        func() int64
}

type SpendBudgets struct {
	SpendWindowUsd *float64
	SpendWeekUsd   *float64
}

type EstimateRequestReservationInput struct {
	Provider        model.ModelBrokerProvider
	Model           string
	BodyBytes       int
	MaxOutputTokens *float64
	CacheWriteTTL   model.AnthropicCacheWriteTTL
	Purpose         model.ModelBrokerTokenPurpose
}

func EstimateRequestReservationUsd(input EstimateRequestReservationInput) float64 {
	inputTokens := 1.0
	if input.BodyBytes > 0 {
		inputTokens = math.Max(1, math.Ceil(float64(input.BodyBytes)/charsPerTokenEstimate))
	}
	outputTokens := 0.0
	if input.Purpose != model.PurposeEmbeddings {
		if input.MaxOutputTokens != nil && !math.IsNaN(*input.MaxOutputTokens) && !math.IsInf(*input.MaxOutputTokens, 0) && *input.MaxOutputTokens > 0 {
			outputTokens = math.Min(math.Ceil(*input.MaxOutputTokens), maxReservedOutputTokens)
		} else {
			outputTokens = defaultReservedOutputTokens
		}
	}
	modelName := strings.TrimSpace(input.Model)
	if modelName == "" {
		modelName = "unknown"
	}
	ttl := input.CacheWriteTTL
	if ttl == "" {
		ttl = model.CacheWrite5m
	}
	cost, err := EstimateModelBrokerCost(input.Provider, modelName, model.AnthropicTokenUsage{
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
	}, ttl)
	if err != nil || math.IsNaN(cost.Total) || math.IsInf(cost.Total, 0) || cost.Total <= 0 {
		return fallbackReservationUsd
	}
	return cost.Total
}

func balanceHoldKey(ref model.BalanceLedgerRef) string {
	return ref.Collection + "/" + ref.OwnerUID
}

type ownerLockEntry struct {
	mu   sync.Mutex
	refs int
}

type InFlightSpendReservation struct {
	tracker               *InFlightSpendReservationTracker
	OwnerKey              string
	AmountUsd             float64
	FundedBudgetLedgerKey string
	BalanceKey            string
	mu                    sync.Mutex
	released              bool
}

func (r *InFlightSpendReservation) Release() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.released || r.AmountUsd <= 0 {
		r.mu.Unlock()
		return
	}
	r.released = true
	r.mu.Unlock()

	r.tracker.mu.Lock()
	defer r.tracker.mu.Unlock()
	if r.BalanceKey != "" {
		r.tracker.decrementLocked(r.tracker.balanceHolds, r.BalanceKey, r.AmountUsd)
	} else if r.FundedBudgetLedgerKey != "" {
		r.tracker.decrementLocked(r.tracker.fundedHolds, r.FundedBudgetLedgerKey, r.AmountUsd)
	} else {
		r.tracker.decrementLocked(r.tracker.ownerHolds, r.OwnerKey, r.AmountUsd)
	}
}

type InFlightSpendReservationTracker struct {
	mu           sync.Mutex
	ownerHolds   map[string]float64
	fundedHolds  map[string]float64
	balanceHolds map[string]float64
	ownerLocks   map[string]*ownerLockEntry
}

func NewInFlightSpendReservationTracker() *InFlightSpendReservationTracker {
	return &InFlightSpendReservationTracker{
		ownerHolds:   make(map[string]float64),
		fundedHolds:  make(map[string]float64),
		balanceHolds: make(map[string]float64),
		ownerLocks:   make(map[string]*ownerLockEntry),
	}
}

func (t *InFlightSpendReservationTracker) RunSerialized(ownerKey string, fn func() error) error {
	t.mu.Lock()
	entry, ok := t.ownerLocks[ownerKey]
	if !ok {
		entry = &ownerLockEntry{}
		t.ownerLocks[ownerKey] = entry
	}
	entry.refs++
	t.mu.Unlock()

	entry.mu.Lock()
	defer func() {
		entry.mu.Unlock()
		t.mu.Lock()
		entry.refs--
		if entry.refs == 0 && t.ownerLocks[ownerKey] == entry {
			delete(t.ownerLocks, ownerKey)
		}
		t.mu.Unlock()
	}()

	return fn()
}

func (t *InFlightSpendReservationTracker) ReservedSpendUsd(ownerKey string) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ownerHolds[ownerKey]
}

func (t *InFlightSpendReservationTracker) ReservedFundedBudgetUsd(ledgerKey string) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fundedHolds[ledgerKey]
}

func (t *InFlightSpendReservationTracker) ReservedBalanceUsd(ref model.BalanceLedgerRef) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.balanceHolds[balanceHoldKey(ref)]
}

func (t *InFlightSpendReservationTracker) Reserve(ownerKey string, amountUsd float64, fundedBudgetLedgerKey string, balanceDebit *model.BalanceLedgerRef) *InFlightSpendReservation {
	amt := 0.0
	if !math.IsNaN(amountUsd) && !math.IsInf(amountUsd, 0) && amountUsd > 0 {
		amt = amountUsd
	}
	balKey := ""
	if balanceDebit != nil {
		balKey = balanceHoldKey(*balanceDebit)
	}
	if amt > 0 {
		t.mu.Lock()
		if balKey != "" {
			t.balanceHolds[balKey] += amt
		} else if fundedBudgetLedgerKey != "" {
			t.fundedHolds[fundedBudgetLedgerKey] += amt
		} else {
			t.ownerHolds[ownerKey] += amt
		}
		t.mu.Unlock()
	}
	return &InFlightSpendReservation{
		tracker:               t,
		OwnerKey:              ownerKey,
		AmountUsd:             amt,
		FundedBudgetLedgerKey: fundedBudgetLedgerKey,
		BalanceKey:            balKey,
	}
}

func (t *InFlightSpendReservationTracker) decrementLocked(m map[string]float64, key string, amount float64) {
	next := m[key] - amount
	if next <= 1e-12 {
		delete(m, key)
	} else {
		m[key] = next
	}
}

func (t *InFlightSpendReservationTracker) WrapUsageStore(inner UsageStore, projectedChargeUsd float64) UsageStore {
	if inner == nil {
		return nil
	}
	projected := 0.0
	if !math.IsNaN(projectedChargeUsd) && !math.IsInf(projectedChargeUsd, 0) && projectedChargeUsd > 0 {
		projected = projectedChargeUsd
	}
	return &reservedUsageStore{
		inner:     inner,
		tracker:   t,
		projected: projected,
	}
}

type reservedUsageStore struct {
	inner     UsageStore
	tracker   *InFlightSpendReservationTracker
	projected float64
}

func (w *reservedUsageStore) RecordUsage(ctx context.Context, input ModelBrokerUsageRecordInput) error {
	return w.inner.RecordUsage(ctx, input)
}

func (w *reservedUsageStore) ReserveRateWindow(ctx context.Context, gatewayID string, ownerUID *string, scope string, nowMs int64) (model.ModelBrokerRateWindowSnapshot, error) {
	return w.inner.ReserveRateWindow(ctx, gatewayID, ownerUID, scope, nowMs)
}

func (w *reservedUsageStore) ReadBalance(ctx context.Context, ref model.BalanceLedgerRef) (float64, error) {
	bal, err := w.inner.ReadBalance(ctx, ref)
	if err != nil {
		return 0, err
	}
	held := w.tracker.ReservedBalanceUsd(ref)
	if held <= 0 {
		return bal, nil
	}
	return math.Max(0, bal-(held+w.projected)), nil
}

func (w *reservedUsageStore) ReadWindowUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerUsageWindowSnapshot, error) {
	snap, err := w.inner.ReadWindowUsage(ctx, gatewayID, ownerUID, nowMs)
	if err != nil {
		return model.ModelBrokerUsageWindowSnapshot{}, err
	}
	held := w.tracker.ReservedSpendUsd(model.WindowOwnerKey(gatewayID, ownerUID))
	if held <= 0 {
		return snap, nil
	}
	delta := held + w.projected
	snap.CostUsd += delta
	snap.ChargeUsd += delta
	return snap, nil
}

func (w *reservedUsageStore) ReadWeekUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerWeekSnapshot, error) {
	snap, err := w.inner.ReadWeekUsage(ctx, gatewayID, ownerUID, nowMs)
	if err != nil {
		return model.ModelBrokerWeekSnapshot{}, err
	}
	held := w.tracker.ReservedSpendUsd(model.WindowOwnerKey(gatewayID, ownerUID))
	if held <= 0 {
		return snap, nil
	}
	delta := held + w.projected
	snap.CostUsd += delta
	snap.ChargeUsd += delta
	return snap, nil
}

func (w *reservedUsageStore) ReadFundedBudgetLedger(ctx context.Context, ref model.FundedBudget) (*model.FundedBudgetLedger, error) {
	ledger, err := w.inner.ReadFundedBudgetLedger(ctx, ref)
	if err != nil || ledger == nil {
		return ledger, err
	}
	held := w.tracker.ReservedFundedBudgetUsd(ref.LedgerKey)
	if held <= 0 {
		return ledger, nil
	}
	cp := *ledger
	cp.ChargeUsd += held + w.projected
	return &cp, nil
}

func meterExhausted(spendUsd *float64, budgetUsd *float64) bool {
	return spendUsd != nil && budgetUsd != nil && *spendUsd >= *budgetUsd
}

func exceedsProjectedLimit(spentUsd *float64, limitUsd *float64, projected float64) bool {
	if spentUsd == nil || limitUsd == nil || projected <= 0 {
		return false
	}
	return *spentUsd+projected > *limitUsd
}

func SpendWindowGate(ctx RailGateContext, spendWindowUsd *float64, spendWeekUsd *float64, projectedChargeUsd float64) (degrade bool, windowCost *float64, weekCost *float64, denied *GateDecision, err error) {
	if (spendWindowUsd != nil || spendWeekUsd != nil) && ctx.UsageStore == nil {
		d := GateDecision{Allowed: false, Status: 503, Error: "model broker spend gate unavailable"}
		return false, nil, nil, &d, nil
	}
	nowMs := ctx.Now()
	if spendWindowUsd != nil {
		snap, err := ctx.UsageStore.ReadWindowUsage(ctx.Ctx, ctx.GatewayID, ctx.OwnerUID, nowMs)
		if err != nil {
			return false, nil, nil, nil, err
		}
		v := snap.ChargeUsd
		windowCost = &v
	}
	if spendWeekUsd != nil {
		snap, err := ctx.UsageStore.ReadWeekUsage(ctx.Ctx, ctx.GatewayID, ctx.OwnerUID, nowMs)
		if err != nil {
			return false, nil, nil, nil, err
		}
		v := snap.ChargeUsd
		weekCost = &v
	}
	exhausted := meterExhausted(windowCost, spendWindowUsd) || meterExhausted(weekCost, spendWeekUsd)
	projExhausted := exceedsProjectedLimit(windowCost, spendWindowUsd, projectedChargeUsd) ||
		exceedsProjectedLimit(weekCost, spendWeekUsd, projectedChargeUsd)
	return exhausted || projExhausted, windowCost, weekCost, nil, nil
}
