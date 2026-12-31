package adminapi

import (
	"encoding/json"
	"math"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

// The directory projects the broker's stored grant. It never makes billing
// decisions, mutates balances, or guesses an owner's policy from a plan name.
type directoryGrant struct {
	Rail         string
	Policy       struct{ FreeTier, HouseFallback bool }
	Limits       struct{ SpendWindowUSD, SpendWeekUSD *float64 }
	FundedBudget *struct {
		OwnerUID, LedgerKey string
		LedgerBinding       map[string]any
		ExpiresAtMs         int64
		CapUSD, HardCapUSD  float64
		NextCapIncreaseAtMs *int64
		UnlockSchedule      []struct {
			AtMs   int64
			CapUSD float64
		}
	}
}

type spendThrottle struct {
	Degraded bool `json:"degraded"`
	Blocked  bool `json:"blocked"`
	Reason   any  `json:"reason"`
}
type directorySpend struct {
	Rail           string         `json:"rail"`
	Meter          map[string]any `json:"meter"`
	BalanceUSD     *float64       `json:"balanceUsd"`
	Throttle       spendThrottle  `json:"throttle"`
	NeedsAttention bool           `json:"needsAttention"`
}

func directoryTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func spendCents(n float64) float64 { return math.Floor(n*100+0.5) / 100 }

func spendPercent(n, limit float64) float64 {
	if limit <= 0 {
		return 100
	}
	return min(100, math.Round(n/limit*100))
}

func unavailableSpend(cause string) directorySpend {
	return directorySpend{Rail: "operator", Meter: map[string]any{"kind": "unavailable", "cause": cause}, NeedsAttention: cause == "read_failed"}
}

type directoryObservation struct {
	uid                   string
	active                bool
	rawGrant              []byte
	window, week, balance float64
	funded                *float64
	resetFloor            float64
}

func (o directoryObservation) standing(now int64, hasLedger bool) directorySpend {
	if !hasLedger {
		return unavailableSpend("no_usage_ledger")
	}
	var grant directoryGrant
	if len(o.rawGrant) == 0 || json.Unmarshal(o.rawGrant, &grant) != nil {
		if o.active {
			return directorySpend{Rail: "operator", Meter: map[string]any{"kind": "owner_credential"}}
		}
		return unavailableSpend("read_failed")
	}
	if grant.Rail == "" {
		grant.Rail = "operator"
	}
	s := directorySpend{Rail: grant.Rail}
	balance := spendCents(o.balance)
	prepaid := grant.Rail == "prepaid_balance"
	if prepaid {
		s.BalanceUSD = &balance
	}
	if o.active {
		s.Meter = map[string]any{"kind": "owner_credential"}
		return s
	}
	if grant.Rail == "funded_budget" {
		return o.fundedSpend(grant, now)
	}
	if !prepaid && grant.Rail != "spend_window" && grant.Rail != "operator" {
		return unavailableSpend("read_failed")
	}
	fallback := grant.Policy.HouseFallback || (prepaid && grant.Policy.FreeTier)
	house := grant.Policy.FreeTier || (prepaid && fallback && o.balance <= 0)
	metered := (grant.Rail == "spend_window" || prepaid && house) && (grant.Limits.SpendWindowUSD != nil || grant.Limits.SpendWeekUSD != nil)
	limit := func(value *float64) float64 {
		if !metered || value == nil {
			return 9007199254740991 // TS Number.MAX_SAFE_INTEGER
		}
		return *value
	}
	week, window := limit(grant.Limits.SpendWeekUSD), limit(grant.Limits.SpendWindowUSD)
	reading := func(used, cap float64, reset int64) map[string]any {
		return map[string]any{"usedUsd": spendCents(used), "limitUsd": spendCents(cap), "percentUsed": spendPercent(used, cap), "resetsAt": directoryTime(reset)}
	}
	switch {
	case metered && week > 0:
		s.Meter = map[string]any{"kind": "spend_windows",
			"week":   reading(o.week, week, usageledger.WeekWindowStartMs(now)+usageledger.ModelBrokerWeekWindowMs),
			"window": reading(o.window, window, usageledger.UsageWindowStartMs(now)+usageledger.ModelBrokerUsageWindowMs)}
		s.NeedsAttention = spendPercent(o.week, week) >= 80
	case house && !metered || grant.Rail == "operator":
		s.Meter = map[string]any{"kind": "unmetered"}
	default:
		s.BalanceUSD = &balance
		s.Meter = map[string]any{"kind": "balance", "balanceUsd": balance}
	}
	exhausted := ""
	if o.week >= week {
		exhausted = "week_exhausted"
	} else if o.window >= window {
		exhausted = "window_exhausted"
	}
	switch {
	case grant.Rail == "operator", prepaid && !house && o.balance > 0:
	case prepaid && !fallback:
		s.Throttle = spendThrottle{Blocked: true, Reason: "balance_exhausted"}
	case house && exhausted != "":
		s.Throttle = spendThrottle{Blocked: true, Reason: exhausted}
	case house:
		s.Throttle = spendThrottle{Degraded: true, Reason: "house_only"}
	case exhausted != "" && fallback:
		s.Throttle = spendThrottle{Degraded: true, Reason: exhausted}
	case exhausted != "":
		s.BalanceUSD = &balance
		if o.balance <= 0 {
			s.Throttle = spendThrottle{Blocked: true, Reason: exhausted}
		}
	}
	s.NeedsAttention = s.NeedsAttention || s.Throttle.Blocked
	return s
}

func (o directoryObservation) fundedSpend(g directoryGrant, now int64) directorySpend {
	b := g.FundedBudget
	s := directorySpend{Rail: g.Rail}
	if b == nil || b.OwnerUID != o.uid || b.LedgerKey == "" || b.LedgerBinding == nil || o.funded == nil || *o.funded < 0 {
		s.Meter = map[string]any{"kind": "funded_budget_unavailable"}
		s.Throttle = spendThrottle{Blocked: true, Reason: "funded_budget_unavailable"}
		s.NeedsAttention = true
		return s
	}
	capUSD, next := b.CapUSD, b.NextCapIncreaseAtMs
	if len(b.UnlockSchedule) > 0 {
		matched := false
		next = nil
		for _, step := range b.UnlockSchedule {
			if step.AtMs <= now && step.CapUSD >= 0 && (!matched || step.CapUSD > capUSD) {
				matched = true
				capUSD = step.CapUSD
			}
		}
		capUSD = max(capUSD, o.resetFloor)
		if capUSD < b.HardCapUSD {
			for _, step := range b.UnlockSchedule {
				if step.AtMs > now && step.AtMs < b.ExpiresAtMs && step.CapUSD > capUSD && (next == nil || step.AtMs < *next) {
					next = &step.AtMs
				}
			}
		}
	}
	capUSD = min(max(capUSD, o.resetFloor), b.HardCapUSD)
	if capUSD >= b.HardCapUSD {
		next = nil
	}
	used := *o.funded
	percent := spendPercent(used, capUSD)
	s.Meter = map[string]any{"kind": "funded_budget", "usedUsd": spendCents(used), "availableUsd": spendCents(capUSD),
		"hardCapUsd": spendCents(b.HardCapUSD), "percentUsed": percent, "nextIncreaseAt": directoryISO(next), "endsAt": directoryTime(b.ExpiresAtMs)}
	if now >= b.ExpiresAtMs || used >= capUSD {
		if o.balance > 0 {
			v := spendCents(o.balance)
			s.BalanceUSD = &v
		} else {
			reason := "funded_budget_exhausted"
			if now < b.ExpiresAtMs && next != nil && used < b.HardCapUSD {
				reason = "funded_budget_waiting"
			}
			s.Throttle = spendThrottle{Blocked: true, Reason: reason}
		}
	}
	s.NeedsAttention = percent >= 80 || s.Throttle.Blocked
	return s
}
