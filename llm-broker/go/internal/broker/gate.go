package broker

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

const (
	defaultReservedOutputTokens = 1024.0
	maxReservedOutputTokens     = 65536.0
	charsPerTokenEstimate       = 4.0
	fallbackReservationUsd      = 0.01
	maxFiniteReservationUsd     = 1e18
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
	Ctx                context.Context
	Grant              model.OwnerModelBrokerGrant
	GatewayID          string
	OwnerUID           *string
	UsageStore         UsageStore
	Now                func() int64
	ProjectedChargeUsd float64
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
	Completions     int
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
			outputTokens = math.Ceil(*input.MaxOutputTokens)
		} else {
			outputTokens = defaultReservedOutputTokens
		}
		if input.Completions > 1 {
			outputTokens *= float64(input.Completions)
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
	if err != nil || math.IsNaN(cost.Total) || cost.Total <= 0 {
		return fallbackReservationUsd
	}
	if math.IsInf(cost.Total, 1) || cost.Total > maxFiniteReservationUsd {
		return maxFiniteReservationUsd
	}
	return cost.Total
}

func EstimateOutputTokenCostBounds(
	provider model.ModelBrokerProvider,
	modelName string,
	bodyBytes int,
	ttl model.AnthropicCacheWriteTTL,
	vertexPrices *VertexModelPriceTable,
) (inputCostUsd float64, perOutputTokenUsd float64, ok bool) {
	inputTokens := 1.0
	if bodyBytes > 0 {
		inputTokens = math.Max(1, math.Ceil(float64(bodyBytes)/charsPerTokenEstimate))
	}
	mName := strings.TrimSpace(modelName)
	if mName == "" {
		mName = "unknown"
	}
	if ttl == "" {
		ttl = model.CacheWrite5m
	}
	if provider == model.ProviderVertex && vertexPrices != nil {
		resolved := mName
		if _, exists := (*vertexPrices)[resolved]; !exists {
			if r := ResolveVertexModel(mName, ""); r != "" {
				resolved = r
			}
		}
		if _, exists := (*vertexPrices)[resolved]; exists {
			base, err1 := ComputeVertexCost(*vertexPrices, resolved, model.AnthropicTokenUsage{InputTokens: inputTokens, OutputTokens: 0}, ttl)
			oneM, err2 := ComputeVertexCost(*vertexPrices, resolved, model.AnthropicTokenUsage{InputTokens: inputTokens, OutputTokens: tokensPerMillion}, ttl)
			if err1 == nil && err2 == nil && oneM.Total > base.Total {
				return base.Total, (oneM.Total - base.Total) / tokensPerMillion, true
			}
		}
	}
	base, err1 := EstimateModelBrokerCost(provider, mName, model.AnthropicTokenUsage{InputTokens: inputTokens, OutputTokens: 0}, ttl)
	oneM, err2 := EstimateModelBrokerCost(provider, mName, model.AnthropicTokenUsage{InputTokens: inputTokens, OutputTokens: tokensPerMillion}, ttl)
	if err1 != nil || err2 != nil || math.IsNaN(base.Total) || math.IsNaN(oneM.Total) || oneM.Total <= base.Total {
		return 0, 0, false
	}
	return base.Total, (oneM.Total - base.Total) / tokensPerMillion, true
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
	leaseStore            SpendLeaseStore
	leaseID               string
	onReleaseError        func(error)
}

func (r *InFlightSpendReservation) attachLease(store SpendLeaseStore, leaseID string, onErr func(error)) {
	if r == nil || store == nil || leaseID == "" {
		return
	}
	r.mu.Lock()
	r.leaseStore = store
	r.leaseID = leaseID
	r.onReleaseError = onErr
	r.mu.Unlock()
}

func (r *InFlightSpendReservation) Release() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.released {
		r.mu.Unlock()
		return
	}
	r.released = true
	amt := r.AmountUsd
	leaseStore := r.leaseStore
	leaseID := r.leaseID
	onReleaseError := r.onReleaseError
	r.mu.Unlock()

	if amt > 0 && r.tracker != nil {
		r.tracker.mu.Lock()
		if r.BalanceKey != "" {
			r.tracker.decrementLocked(r.tracker.balanceHolds, r.BalanceKey, amt)
		} else if r.FundedBudgetLedgerKey != "" {
			r.tracker.decrementLocked(r.tracker.fundedHolds, r.FundedBudgetLedgerKey, amt)
		} else {
			r.tracker.decrementLocked(r.tracker.ownerHolds, r.OwnerKey, amt)
		}
		r.tracker.mu.Unlock()
	}

	if leaseStore != nil && leaseID != "" {
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := leaseStore.Release(relCtx, leaseID)
		cancel()
		if err != nil && onReleaseError != nil {
			onReleaseError(err)
		}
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
	return t.WrapUsageStoreWithBalance(inner, projectedChargeUsd, projectedChargeUsd)
}

func (t *InFlightSpendReservationTracker) WrapUsageStoreWithBalance(inner UsageStore, projectedSpendUsd float64, projectedBalanceUsd float64) UsageStore {
	if inner == nil {
		return nil
	}
	projected := 0.0
	if !math.IsNaN(projectedSpendUsd) && !math.IsInf(projectedSpendUsd, 0) && projectedSpendUsd > 0 {
		projected = projectedSpendUsd
	}
	projectedBal := 0.0
	if !math.IsNaN(projectedBalanceUsd) && !math.IsInf(projectedBalanceUsd, 0) && projectedBalanceUsd > 0 {
		projectedBal = projectedBalanceUsd
	}
	return &reservedUsageStore{
		inner:            inner,
		tracker:          t,
		projected:        projected,
		projectedBalance: projectedBal,
	}
}

type reservedUsageStore struct {
	inner            UsageStore
	tracker          *InFlightSpendReservationTracker
	projected        float64
	projectedBalance float64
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
	total := held + w.projectedBalance
	if total <= 0 {
		return bal, nil
	}
	return math.Max(0, bal-total), nil
}

func (w *reservedUsageStore) ReadWindowUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerUsageWindowSnapshot, error) {
	snap, err := w.inner.ReadWindowUsage(ctx, gatewayID, ownerUID, nowMs)
	if err != nil {
		return model.ModelBrokerUsageWindowSnapshot{}, err
	}
	held := w.tracker.ReservedSpendUsd(model.WindowOwnerKey(gatewayID, ownerUID))
	total := held + w.projected
	if total <= 0 {
		return snap, nil
	}
	snap.CostUsd += total
	snap.ChargeUsd += total
	return snap, nil
}

func (w *reservedUsageStore) ReadWeekUsage(ctx context.Context, gatewayID string, ownerUID *string, nowMs int64) (model.ModelBrokerWeekSnapshot, error) {
	snap, err := w.inner.ReadWeekUsage(ctx, gatewayID, ownerUID, nowMs)
	if err != nil {
		return model.ModelBrokerWeekSnapshot{}, err
	}
	held := w.tracker.ReservedSpendUsd(model.WindowOwnerKey(gatewayID, ownerUID))
	total := held + w.projected
	if total <= 0 {
		return snap, nil
	}
	snap.CostUsd += total
	snap.ChargeUsd += total
	return snap, nil
}

func (w *reservedUsageStore) ReadFundedBudgetLedger(ctx context.Context, ref model.FundedBudget) (*model.FundedBudgetLedger, error) {
	ledger, err := w.inner.ReadFundedBudgetLedger(ctx, ref)
	if err != nil || ledger == nil {
		return ledger, err
	}
	held := w.tracker.ReservedFundedBudgetUsd(ref.LedgerKey)
	total := held + w.projected
	if total <= 0 {
		return ledger, nil
	}
	cp := *ledger
	cp.ChargeUsd += total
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
	unaccountedProjected := projectedChargeUsd
	if rs, ok := ctx.UsageStore.(*reservedUsageStore); ok {
		unaccountedProjected = math.Max(0, projectedChargeUsd-rs.projected)
	}
	exhausted := meterExhausted(windowCost, spendWindowUsd) || meterExhausted(weekCost, spendWeekUsd)
	projExhausted := exceedsProjectedLimit(windowCost, spendWindowUsd, unaccountedProjected) ||
		exceedsProjectedLimit(weekCost, spendWeekUsd, unaccountedProjected)
	return exhausted || projExhausted, windowCost, weekCost, nil, nil
}
