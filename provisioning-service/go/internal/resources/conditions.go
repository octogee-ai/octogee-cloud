package resources

import (
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type ConditionUpdate struct {
	Type    string
	Status  string
	Reason  string
	Message string
}

func PendingConditions(condTypes []string, now time.Time) []types.ProvisioningCondition {
	ts := types.FormatISO(now)
	out := make([]types.ProvisioningCondition, len(condTypes))
	for i, condType := range condTypes {
		out[i] = types.ProvisioningCondition{
			Type:               condType,
			Status:             "Unknown",
			Reason:             "Pending",
			Message:            "",
			LastTransitionTime: ts,
			ObservedGeneration: 0,
		}
	}
	return out
}

func ApplyConditions(current []types.ProvisioningCondition, updates []ConditionUpdate, generation int, now time.Time) []types.ProvisioningCondition {
	next := make([]types.ProvisioningCondition, len(current))
	copy(next, current)
	ts := types.FormatISO(now)
	for _, update := range updates {
		idx := -1
		for i := range next {
			if next[i].Type == update.Type {
				idx = i
				break
			}
		}
		transitionTime := ts
		if idx >= 0 && next[idx].Status == update.Status {
			transitionTime = next[idx].LastTransitionTime
		}
		cond := types.ProvisioningCondition{
			Type:               update.Type,
			Status:             update.Status,
			Reason:             update.Reason,
			Message:            update.Message,
			LastTransitionTime: transitionTime,
			ObservedGeneration: generation,
		}
		if idx >= 0 {
			next[idx] = cond
		} else {
			next = append(next, cond)
		}
	}
	return next
}
