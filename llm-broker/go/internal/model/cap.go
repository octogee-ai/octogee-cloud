package model

import (
	"math"
	"sort"
)

// Cap includes a one-time early unlock without changing the grant schedule or lifetime ceiling.
func (budget FundedBudget) Cap(nowMs int64, resetFloor float64) (float64, *int64) {
	schedule := budget.UnlockSchedule
	if len(schedule) == 0 {
		return math.Min(math.Max(resetFloor, budget.CapUsd), budget.HardCapUsd), budget.NextCapIncreaseAtMs
	}
	ordered := make([]FundedBudgetUnlockStep, 0, len(schedule))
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
	effectiveCap := math.Min(math.Max(currentCap, resetFloor), budget.HardCapUsd)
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
