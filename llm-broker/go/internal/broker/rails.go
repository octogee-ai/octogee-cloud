package broker

import (
	"errors"
	"fmt"
	"math"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

const (
	OperatorRailID         = "operator"
	SpendWindowRailID      = "spend_window"
	PrepaidBalanceRailID   = "prepaid_balance"
	FundedBudgetRailID     = "funded_budget"
	houseOnlyDegradeReason = "house_only"
)

type RailCharge struct {
	PriceMultiplier float64
	BalanceDebit    *model.BalanceLedgerRef
}

var ChargeAtCost = RailCharge{PriceMultiplier: 1, BalanceDebit: nil}

type RailMeterInput struct {
	Grant    model.OwnerModelBrokerGrant
	Gate     GateDecision
	OwnerUID *string
}

type RailMeter struct {
	CountsTowardSpendWindow bool
	Charge                  RailCharge
}

type ModelBrokerRail interface {
	ID() string
	RequiresGate(grant model.OwnerModelBrokerGrant, ownerUID *string) bool
	Gate(ctx RailGateContext, budgets SpendBudgets) (*DegradeOutcome, error)
	BudgetExhausted(ctx RailGateContext) (DegradeOutcome, error)
	Meter(input RailMeterInput) (RailMeter, error)
	LogFields(grant model.OwnerModelBrokerGrant, served *GateDecision) map[string]any
}

type ModelBrokerRailRegistry struct {
	DefaultRailID string
	RailIDs       []string
	byID          map[string]ModelBrokerRail
}

func (r *ModelBrokerRailRegistry) Rail(id string) (ModelBrokerRail, error) {
	rail, ok := r.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", model.ErrUnknownModelBrokerRail, id)
	}
	return rail, nil
}

func (r *ModelBrokerRailRegistry) HasRail(id string) bool {
	_, ok := r.byID[id]
	return ok
}

func PlatformBalanceLedger(ownerUID string) model.BalanceLedgerRef {
	return model.BalanceLedgerRef{Collection: model.PlatformBalanceCollection, OwnerUID: ownerUID}
}

func grantPriceMultiplier(grant model.OwnerModelBrokerGrant) (float64, error) {
	if grant.PriceMultiplier == nil {
		return 1, nil
	}
	return RequirePriceMultiplier(*grant.PriceMultiplier)
}

func servedOnHouseOnly(gate GateDecision) bool {
	return gate.Degrade && gate.DegradeReason != nil && *gate.DegradeReason == houseOnlyDegradeReason
}

func usesBalance(gate GateDecision) bool {
	return gate.BalanceUsd != nil
}

func strPtr(s string) *string {
	return &s
}

func deniedOutcome(decision GateDecision) *DegradeOutcome {
	return &DegradeOutcome{Denied: true, Decision: decision}
}

func deniedNoBalancePath() DegradeOutcome {
	return DegradeOutcome{
		Denied: true,
		Decision: GateDecision{
			Allowed: false,
			Status:  402,
			Error:   "no active model allowance or prepaid balance available",
		},
	}
}

func balanceGateUnavailable() DegradeOutcome {
	return DegradeOutcome{
		Denied: true,
		Decision: GateDecision{
			Allowed: false,
			Status:  503,
			Error:   "model broker balance gate unavailable",
		},
	}
}

func houseOnlyGateOutcome(ctx RailGateContext, budgets SpendBudgets) (*DegradeOutcome, error) {
	reason := houseOnlyDegradeReason
	if budgets.SpendWindowUsd == nil && budgets.SpendWeekUsd == nil {
		return &DegradeOutcome{
			Degrade:        true,
			DegradeReason:  &reason,
			HouseModelDial: true,
		}, nil
	}
	degrade, windowCost, weekCost, denied, err := SpendWindowGate(ctx, budgets.SpendWindowUsd, budgets.SpendWeekUsd, ctx.ProjectedChargeUsd)
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return deniedOutcome(*denied), nil
	}
	if degrade {
		nowMs := ctx.Now()
		var refillAtMs int64
		if meterExhausted(weekCost, budgets.SpendWeekUsd) {
			refillAtMs = model.WeekWindowStartMs(nowMs) + model.ModelBrokerWeekWindowMs
		} else {
			refillAtMs = model.UsageWindowStartMs(nowMs) + model.ModelBrokerUsageWindowMs
		}
		retryAfter := int(math.Max(1, math.Ceil(float64(refillAtMs-nowMs)/1000.0)))
		return deniedOutcome(GateDecision{
			Allowed:           false,
			Status:            429,
			Error:             "house-model spend allowance exhausted — resumes at the next refill",
			RetryAfterSeconds: retryAfter,
		}), nil
	}
	return &DegradeOutcome{
		Degrade:        true,
		DegradeReason:  &reason,
		HouseModelDial: true,
		WindowCostUsd:  windowCost,
		WeekCostUsd:    weekCost,
	}, nil
}

func balanceFallbackOutcome(ctx RailGateContext) (DegradeOutcome, error) {
	if ctx.OwnerUID == nil || *ctx.OwnerUID == "" {
		return deniedNoBalancePath(), nil
	}
	if ctx.UsageStore == nil {
		return balanceGateUnavailable(), nil
	}
	bal, err := ctx.UsageStore.ReadBalance(ctx.Ctx, PlatformBalanceLedger(*ctx.OwnerUID))
	if err != nil {
		return DegradeOutcome{}, err
	}
	if bal <= 0 {
		return deniedNoBalancePath(), nil
	}
	return DegradeOutcome{
		Degrade:    false,
		BalanceUsd: &bal,
	}, nil
}

func balanceMeter(input RailMeterInput, usingBalance bool) (RailMeter, error) {
	charge := ChargeAtCost
	if usingBalance && !input.Gate.Degrade {
		mult, err := grantPriceMultiplier(input.Grant)
		if err != nil {
			return RailMeter{}, err
		}
		var debit *model.BalanceLedgerRef
		if input.OwnerUID != nil && *input.OwnerUID != "" {
			ref := PlatformBalanceLedger(*input.OwnerUID)
			debit = &ref
		}
		charge = RailCharge{PriceMultiplier: mult, BalanceDebit: debit}
	}
	countsTowardWindow := !usingBalance && (!input.Gate.Degrade || (input.Gate.DegradeReason != nil && *input.Gate.DegradeReason == houseOnlyDegradeReason))
	return RailMeter{
		CountsTowardSpendWindow: countsTowardWindow,
		Charge:                  charge,
	}, nil
}

func fundedBudgetLogFields(grant model.OwnerModelBrokerGrant) map[string]any {
	b := grant.FundedBudget
	if b == nil {
		return nil
	}
	fields := make(map[string]any, len(b.LogFields)+3)
	for k, v := range b.LogFields {
		fields[k] = v
	}
	fields["capUsd"] = b.CapUsd
	fields["hardCapUsd"] = b.HardCapUsd
	fields["nextCapIncreaseAtMs"] = b.NextCapIncreaseAtMs
	return fields
}

func commercialLogFields(grant model.OwnerModelBrokerGrant, served *GateDecision) map[string]any {
	onHouseOnly := served != nil && servedOnHouseOnly(*served)
	out := map[string]any{
		"houseOnly": grant.Policy.FreeTier || onHouseOnly,
	}
	for k, v := range fundedBudgetLogFields(grant) {
		out[k] = v
	}
	return out
}

type operatorRailImpl struct{}

func (operatorRailImpl) ID() string { return OperatorRailID }
func (operatorRailImpl) RequiresGate(grant model.OwnerModelBrokerGrant, _ *string) bool {
	return grant.Policy.FreeTier
}
func (operatorRailImpl) Gate(ctx RailGateContext, _ SpendBudgets) (*DegradeOutcome, error) {
	if ctx.Grant.Policy.FreeTier {
		return deniedOutcome(GateDecision{
			Allowed: false,
			Status:  503,
			Error:   "free-tier policy needs a product model broker rail",
		}), nil
	}
	return nil, nil
}
func (operatorRailImpl) BudgetExhausted(_ RailGateContext) (DegradeOutcome, error) {
	return DegradeOutcome{
		Denied: true,
		Decision: GateDecision{
			Allowed: false,
			Status:  402,
			Error:   "model budget exhausted for this window and no house model is configured",
		},
	}, nil
}
func (operatorRailImpl) Meter(input RailMeterInput) (RailMeter, error) {
	return RailMeter{CountsTowardSpendWindow: !input.Gate.Degrade, Charge: ChargeAtCost}, nil
}
func (operatorRailImpl) LogFields(_ model.OwnerModelBrokerGrant, _ *GateDecision) map[string]any {
	return map[string]any{}
}

type spendWindowRailImpl struct{}

func (spendWindowRailImpl) ID() string { return SpendWindowRailID }
func (spendWindowRailImpl) RequiresGate(grant model.OwnerModelBrokerGrant, _ *string) bool {
	return grant.Policy.FreeTier
}
func (spendWindowRailImpl) Gate(ctx RailGateContext, budgets SpendBudgets) (*DegradeOutcome, error) {
	if ctx.Grant.Policy.FreeTier {
		return houseOnlyGateOutcome(ctx, budgets)
	}
	return nil, nil
}
func (spendWindowRailImpl) BudgetExhausted(ctx RailGateContext) (DegradeOutcome, error) {
	return balanceFallbackOutcome(ctx)
}
func (spendWindowRailImpl) Meter(input RailMeterInput) (RailMeter, error) {
	return balanceMeter(input, usesBalance(input.Gate))
}
func (spendWindowRailImpl) LogFields(grant model.OwnerModelBrokerGrant, served *GateDecision) map[string]any {
	return commercialLogFields(grant, served)
}

type prepaidBalanceRailImpl struct{}

func (prepaidBalanceRailImpl) ID() string { return PrepaidBalanceRailID }
func (prepaidBalanceRailImpl) RequiresGate(grant model.OwnerModelBrokerGrant, ownerUID *string) bool {
	return (ownerUID != nil && *ownerUID != "") || grant.Policy.FreeTier
}
func (prepaidBalanceRailImpl) Gate(ctx RailGateContext, budgets SpendBudgets) (*DegradeOutcome, error) {
	if ctx.Grant.Policy.FreeTier {
		return houseOnlyGateOutcome(ctx, budgets)
	}
	if ctx.OwnerUID == nil || *ctx.OwnerUID == "" {
		d := deniedNoBalancePath()
		return &d, nil
	}
	if ctx.UsageStore == nil {
		d := balanceGateUnavailable()
		return &d, nil
	}
	bal, err := ctx.UsageStore.ReadBalance(ctx.Ctx, PlatformBalanceLedger(*ctx.OwnerUID))
	if err != nil {
		return nil, err
	}
	if bal <= 0 {
		if !ctx.Grant.Policy.HouseFallback {
			d := deniedNoBalancePath()
			return &d, nil
		}
		return houseOnlyGateOutcome(ctx, budgets)
	}
	return &DegradeOutcome{Degrade: false, BalanceUsd: &bal}, nil
}
func (prepaidBalanceRailImpl) BudgetExhausted(ctx RailGateContext) (DegradeOutcome, error) {
	return balanceFallbackOutcome(ctx)
}
func (prepaidBalanceRailImpl) Meter(input RailMeterInput) (RailMeter, error) {
	hasOwner := input.OwnerUID != nil && *input.OwnerUID != ""
	return balanceMeter(input, !servedOnHouseOnly(input.Gate) && (hasOwner || usesBalance(input.Gate)))
}
func (prepaidBalanceRailImpl) LogFields(grant model.OwnerModelBrokerGrant, served *GateDecision) map[string]any {
	return commercialLogFields(grant, served)
}

type fundedBudgetRailImpl struct{}

func (fundedBudgetRailImpl) ID() string { return FundedBudgetRailID }
func (fundedBudgetRailImpl) RequiresGate(grant model.OwnerModelBrokerGrant, ownerUID *string) bool {
	return (ownerUID != nil && *ownerUID != "") || grant.Policy.FreeTier
}
func (fundedBudgetRailImpl) Gate(ctx RailGateContext, _ SpendBudgets) (*DegradeOutcome, error) {
	budget := ctx.Grant.FundedBudget
	if budget == nil || ctx.UsageStore == nil {
		return deniedOutcome(GateDecision{
			Allowed: false,
			Status:  503,
			Error:   "funded budget gate unavailable",
		}), nil
	}
	ledger, err := ctx.UsageStore.ReadFundedBudgetLedger(ctx.Ctx, *budget)
	if err != nil {
		return nil, err
	}
	if ledger == nil {
		return nil, errors.New("funded budget ledger missing or does not match its binding")
	}
	standing := ComputeFundedBudgetStanding(*budget, *ledger, ctx.Now())
	if standing.State == BudgetFunded {
		charge := ledger.ChargeUsd
		return &DegradeOutcome{
			Degrade:         false,
			BudgetFunded:    true,
			BudgetChargeUsd: &charge,
		}, nil
	}
	if ctx.OwnerUID != nil && *ctx.OwnerUID != "" {
		bal, err := ctx.UsageStore.ReadBalance(ctx.Ctx, PlatformBalanceLedger(*ctx.OwnerUID))
		if err != nil {
			return nil, err
		}
		if bal > 0 {
			charge := ledger.ChargeUsd
			return &DegradeOutcome{
				Degrade:         false,
				DecisionName:    strPtr("balance"),
				BalanceUsd:      &bal,
				BudgetFunded:    false,
				BudgetChargeUsd: &charge,
			}, nil
		}
	}
	waiting := standing.State == BudgetAwaitingIncrease
	interruption := model.InterruptionExhausted
	errMsg := "funded budget exhausted — add prepaid balance to continue"
	retryAfter := 0
	if waiting {
		interruption = model.InterruptionAwaitingIncrease
		errMsg = "funded budget cap reached — unlocks again soon, or add prepaid balance to continue"
		retryAfter = int(math.Max(1, math.Ceil(float64(standing.IncreaseAtMs-ctx.Now())/1000.0)))
	}
	charge := ledger.ChargeUsd
	return deniedOutcome(GateDecision{
		Allowed:            false,
		Status:             402,
		Error:              errMsg,
		RetryAfterSeconds:  retryAfter,
		BudgetInterruption: &interruption,
		BudgetChargeUsd:    &charge,
	}), nil
}
func (fundedBudgetRailImpl) BudgetExhausted(ctx RailGateContext) (DegradeOutcome, error) {
	return balanceFallbackOutcome(ctx)
}
func (fundedBudgetRailImpl) Meter(input RailMeterInput) (RailMeter, error) {
	return balanceMeter(input, usesBalance(input.Gate))
}
func (fundedBudgetRailImpl) LogFields(grant model.OwnerModelBrokerGrant, served *GateDecision) map[string]any {
	return commercialLogFields(grant, served)
}

func newRegistry(rails []ModelBrokerRail, defaultID string) ModelBrokerRailRegistry {
	byID := make(map[string]ModelBrokerRail, len(rails))
	ids := make([]string, 0, len(rails))
	for _, r := range rails {
		byID[r.ID()] = r
		ids = append(ids, r.ID())
	}
	return ModelBrokerRailRegistry{
		DefaultRailID: defaultID,
		RailIDs:       ids,
		byID:          byID,
	}
}

func OperatorRailRegistry() ModelBrokerRailRegistry {
	return newRegistry([]ModelBrokerRail{operatorRailImpl{}}, OperatorRailID)
}

func PlatformRailRegistry() ModelBrokerRailRegistry {
	return newRegistry([]ModelBrokerRail{
		operatorRailImpl{},
		spendWindowRailImpl{},
		prepaidBalanceRailImpl{},
		fundedBudgetRailImpl{},
	}, OperatorRailID)
}
