package broker

import (
	"math"
	"sort"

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
		ChargeUsd:    stored.ChargeUsd,
		RequestCount: stored.RequestCount,
		TotalTokens:  stored.TotalTokens,
		UpdatedAt:    stored.UpdatedAt,
	}
}

func ResolveFundedBudgetCap(budget model.FundedBudget, nowMs int64) (float64, *int64) {
	schedule := budget.UnlockSchedule
	if len(schedule) == 0 {
		return math.Min(budget.CapUsd, budget.HardCapUsd), budget.NextCapIncreaseAtMs
	}
	ordered := make([]model.FundedBudgetUnlockStep, 0, len(schedule))
	for _, step := range schedule {
		if !math.IsNaN(step.CapUsd) && !math.IsInf(step.CapUsd, 0) && step.CapUsd >= 0 {
			ordered = append(ordered, step)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].AtMs != ordered[j].AtMs {
			return ordered[i].AtMs < ordered[j].AtMs
		}
		return ordered[i].CapUsd < ordered[j].CapUsd
	})
	currentCap := budget.CapUsd
	matchedActive := false
	for _, step := range ordered {
		if step.AtMs <= nowMs {
			if matchedActive {
				if step.CapUsd > currentCap {
					currentCap = step.CapUsd
				}
			} else {
				currentCap = step.CapUsd
			}
			matchedActive = true
		}
	}
	effectiveCap := math.Min(currentCap, budget.HardCapUsd)
	if effectiveCap >= budget.HardCapUsd {
		return effectiveCap, nil
	}
	for _, step := range ordered {
		if step.AtMs > nowMs && step.AtMs < budget.ExpiresAtMs && step.CapUsd > effectiveCap {
			at := step.AtMs
			return effectiveCap, &at
		}
	}
	return effectiveCap, nil
}

func ComputeFundedBudgetStanding(budget model.FundedBudget, ledger model.FundedBudgetLedger, nowMs int64) FundedBudgetStanding {
	if nowMs >= budget.ExpiresAtMs {
		return FundedBudgetStanding{State: BudgetExhausted}
	}
	capUsd, nextIncrease := ResolveFundedBudgetCap(budget, nowMs)
	if ledger.ChargeUsd < capUsd {
		return FundedBudgetStanding{State: BudgetFunded}
	}
	if nextIncrease != nil && ledger.ChargeUsd < budget.HardCapUsd {
		return FundedBudgetStanding{State: BudgetAwaitingIncrease, IncreaseAtMs: *nextIncrease}
	}
	return FundedBudgetStanding{State: BudgetExhausted}
}
