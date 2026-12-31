package broker

import (
	"math"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

type FundedBudgetStandingState string

const (
	BudgetFunded           FundedBudgetStandingState = "funded"
	BudgetAwaitingIncrease FundedBudgetStandingState = "awaiting_increase"
	BudgetExhausted        FundedBudgetStandingState = "exhausted"
)

type FundedBudgetStanding struct {
	State        FundedBudgetStandingState
	IncreaseAtMs int64
}

type FundedBudgetInterruptionHandler func(uid string, reason model.FundedBudgetInterruption) error

func ParseFundedBudgetLedger(stored *model.StoredFundedBudgetLedger, ref *model.FundedBudget) *model.FundedBudgetLedger {
	if stored == nil || ref == nil {
		return nil
	}
	if stored.OwnerUID != ref.OwnerUID || !model.BindingsEqual(stored.Binding, ref.LedgerBinding) {
		return nil
	}
	if math.IsNaN(stored.ChargeUsd) || math.IsInf(stored.ChargeUsd, 0) || stored.ChargeUsd < 0 {
		return nil
	}
	if stored.RequestCount < 0 || stored.TotalTokens < 0 || stored.UpdatedAt < 0 {
		return nil
	}
	return &model.FundedBudgetLedger{
		ChargeUsd: stored.ChargeUsd, ResetFloorUsd: stored.ResetFloorUsd,
		RequestCount: stored.RequestCount,
		TotalTokens:  stored.TotalTokens,
		UpdatedAt:    stored.UpdatedAt,
	}
}

func ComputeFundedBudgetStanding(budget model.FundedBudget, ledger model.FundedBudgetLedger, nowMs int64) FundedBudgetStanding {
	if nowMs >= budget.ExpiresAtMs {
		return FundedBudgetStanding{State: BudgetExhausted}
	}
	capUsd, nextIncrease := budget.Cap(nowMs, ledger.ResetFloorUsd)
	if ledger.ChargeUsd < capUsd {
		return FundedBudgetStanding{State: BudgetFunded}
	}
	if nextIncrease != nil && ledger.ChargeUsd < budget.HardCapUsd {
		return FundedBudgetStanding{State: BudgetAwaitingIncrease, IncreaseAtMs: *nextIncrease}
	}
	return FundedBudgetStanding{State: BudgetExhausted}
}
