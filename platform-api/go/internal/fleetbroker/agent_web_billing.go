package fleetbroker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

type webLedger interface {
	ReadOwnerGrant(context.Context, string) (*usageledger.StoredOwnerGrant, error)
	ReadSpend(context.Context, string, usageledger.SpendPeriod, int64) (usageledger.SpendTotals, error)
	ReadBalance(context.Context, string) (float64, error)
	ReadFundedBudgetLedger(context.Context, string) (*usageledger.StoredFundedBudgetLedger, error)
	ReserveRequest(context.Context, string, int64) (int, error)
	Record(context.Context, usageledger.UsageLedgerEntry) (bool, error)
}

type webGrant struct {
	Rail                                string
	PriceMultiplier, WebPriceMultiplier *float64
	Policy                              struct{ HouseFallback *bool }
	Limits                              struct {
		SpendWindowUSD, SpendWeekUSD *float64
		RequestsPerMinute            *int
	}
	FundedBudget *webFund
}
type webFund struct {
	OwnerUID, LedgerKey            string
	LedgerBinding                  map[string]any
	LedgerRetentionMs, ExpiresAtMs int64
	CapUSD, HardCapUSD             float64
	NextCapIncreaseAtMs            *int64
	UnlockSchedule                 []struct {
		AtMs   int64
		CapUSD float64
	}
}
type webBilling struct {
	multiplier float64
	debit      *string
	funded     *usageledger.FundedBudgetCharge
	periods    []usageledger.SpendPeriodEntry
}

func billingError(message string) *webError { return &webError{503, "billing_unavailable", message} }

func (in webInput) admit(ctx context.Context, ledger webLedger, notify func(string, string), now int64) (webBilling, *webError) {
	b := webBilling{multiplier: 1}
	stored, err := ledger.ReadOwnerGrant(ctx, in.owner)
	unavailable := billingError("Platform billing gate unavailable")
	if err != nil || stored == nil || stored.OwnerUID != in.owner || len(stored.Grant) == 0 {
		return b, unavailable
	}
	var g webGrant
	raw, err := json.Marshal(stored.Grant)
	if err != nil || json.Unmarshal(raw, &g) != nil {
		return b, unavailable
	}
	if g.Rail == "" {
		g.Rail = "operator"
	}
	if g.Rail != "operator" {
		multiplier := g.WebPriceMultiplier
		if multiplier == nil {
			multiplier = g.PriceMultiplier
		}
		if multiplier != nil {
			if *multiplier < 1 {
				return b, unavailable
			}
			b.multiplier = *multiplier
		}
	}
	var problem *webError
	switch g.Rail {
	case "operator", "spend_window":
		b.periods = []usageledger.SpendPeriodEntry{
			{Period: usageledger.SpendPeriodWindow, StartMs: usageledger.UsageWindowStartMs(now)},
			{Period: usageledger.SpendPeriodWeek, StartMs: usageledger.WeekWindowStartMs(now)},
		}
		exhausted := false
		for i, limit := range []*float64{g.Limits.SpendWindowUSD, g.Limits.SpendWeekUSD} {
			if limit == nil {
				continue
			}
			period := b.periods[i]
			total, err := ledger.ReadSpend(ctx, in.owner, period.Period, period.StartMs)
			if err != nil {
				return b, billingError("Platform allowance gate unavailable")
			}
			if total.ChargeUsd >= *limit {
				exhausted = true
			}
		}
		if exhausted {
			if g.Rail != "spend_window" || g.Policy.HouseFallback == nil || *g.Policy.HouseFallback {
				return b, &webError{429, "allowance_exhausted", "Platform allowance exhausted"}
			}
			b.periods = nil
			problem = b.prepaid(ctx, ledger, in.owner)
		}
	case "prepaid_balance":
		problem = b.prepaid(ctx, ledger, in.owner)
	case "funded_budget":
		problem = b.fund(ctx, ledger, in.owner, g.FundedBudget, now, notify)
	default:
		return b, unavailable
	}
	if problem != nil {
		return b, problem
	}
	if limit := g.Limits.RequestsPerMinute; limit != nil {
		count, err := ledger.ReserveRequest(ctx, in.owner, usageledger.RateWindowStartMs(now))
		if err != nil {
			return b, billingError("Platform rate gate unavailable")
		}
		if count > *limit {
			return b, &webError{429, "rate_limited", "Platform request rate limit exceeded"}
		}
	}
	return b, nil
}

func (b *webBilling) prepaid(ctx context.Context, ledger webLedger, owner string) *webError {
	balance, err := ledger.ReadBalance(ctx, owner)
	if err != nil {
		return billingError("Platform balance gate unavailable")
	}
	if balance <= 0 {
		return &webError{402, "credits_exhausted", "Prepaid balance exhausted"}
	}
	b.debit = &owner
	return nil
}

func (b *webBilling) fund(ctx context.Context, ledger webLedger, owner string, f *webFund, now int64, notify func(string, string)) *webError {
	if f == nil || f.OwnerUID != owner || f.LedgerKey == "" || f.LedgerBinding == nil || f.LedgerRetentionMs <= 0 || f.LedgerRetentionMs > math.MaxInt64-now {
		return billingError("Funded budget gate unavailable")
	}
	current, err := ledger.ReadFundedBudgetLedger(ctx, f.LedgerKey)
	if err != nil || current == nil || current.OwnerUID != owner || current.LedgerKey != f.LedgerKey || !reflect.DeepEqual(current.Binding, f.LedgerBinding) {
		return billingError("Funded budget ledger unavailable")
	}
	capUSD := f.CapUSD
	active := false
	for _, step := range f.UnlockSchedule {
		if step.CapUSD >= 0 && step.AtMs <= now && (!active || step.CapUSD > capUSD) {
			capUSD = step.CapUSD
			active = true
		}
	}
	capUSD = math.Min(capUSD, f.HardCapUSD)
	if now < f.ExpiresAtMs && current.ChargeUsd < capUSD {
		b.funded = &usageledger.FundedBudgetCharge{OwnerUID: owner, LedgerKey: f.LedgerKey, Binding: f.LedgerBinding, ExpiresAtMs: now + f.LedgerRetentionMs}
		return nil
	}
	if e := b.prepaid(ctx, ledger, owner); e == nil || e.status != 402 {
		return e
	}
	reason, message := "exhausted", "Funded budget allowance is complete"
	pending := len(f.UnlockSchedule) == 0 && f.NextCapIncreaseAtMs != nil
	for _, step := range f.UnlockSchedule {
		if step.AtMs > now && step.AtMs < f.ExpiresAtMs && step.CapUSD > capUSD {
			pending = true
		}
	}
	if pending && now < f.ExpiresAtMs && current.ChargeUsd < f.HardCapUSD {
		reason, message = "awaiting_increase", "Funded budget capacity unlocks again soon"
	}
	if notify != nil {
		notify(owner, reason)
	}
	return &webError{402, "allowance_exhausted", message}
}

// Charge the successful portion of an extraction, independent of the provider's
// invoice rounding. The ledger receives metering data only, never the query or URLs.
func (in webInput) entry(now int64, cost float64, b webBilling, out map[string]any) usageledger.UsageLedgerEntry {
	tool := in.provider + "_" + in.operation
	id := fmt.Sprintf("web_%x", sha256.Sum256([]byte(strings.Join([]string{in.gateway, in.agent, tool, in.request}, "\x00"))))
	metadata := map[string]any{"requestId": out["requestId"]}
	model := "brave/web-search"
	if in.provider == "tavily" {
		model = "tavily/" + in.operation + "-" + in.depth
		credits := 1.0
		if in.depth == "advanced" {
			credits = 2
		}
		if in.operation == "extract" {
			count := out["successfulUrlCount"].(int)
			credits = credits * float64(count) / 5
			metadata["successfulUrlCount"] = count
		}
		metadata["providerCredits"] = out["credits"]
		metadata["attributedCredits"] = credits
		cost *= credits
	}
	charge := cost * b.multiplier
	var fund any
	if b.funded != nil {
		fund = b.funded.LedgerKey
	}
	expiry := now + 180*86400000
	event := map[string]any{
		"eventId": id, "requestId": in.request, "provider": in.provider, "gatewayId": in.gateway, "ownerUid": in.owner, "agentId": in.agent,
		"usageKind": "web_" + in.operation, "toolName": tool, "model": model, "modelKey": strings.ReplaceAll(model, "/", "_"),
		"method": "POST", "path": "/internal/fleet/agent/web-" + in.operation, "upstreamStatus": 200, "createdAt": now,
		"expiresAt": time.UnixMilli(expiry).UTC().Format("2006-01-02T15:04:05.000Z"), "windowStartMs": usageledger.UsageWindowStartMs(now),
		"brokerTokenHash": nil, "brokerTokenSecretName": nil, "providerKeySource": nil, "providerKeySecretName": nil,
		"fundedBudgetKey": fund, "countsTowardSpendWindow": len(b.periods) > 0, "degraded": false, "providerMetadata": metadata,
		"usage":       map[string]int{"inputTokens": 0, "outputTokens": 0, "cacheCreationInputTokens": 0, "cacheReadInputTokens": 0},
		"totalTokens": 0, "costUsd": cost, "chargeUsd": charge,
		"costBreakdown": map[string]int{"input": 0, "output": 0, "cacheWrite": 0, "cacheRead": 0},
		"pricing":       map[string]any{"source": "reported", "model": model, "cacheWriteTtl": "5m"},
	}
	return usageledger.UsageLedgerEntry{EventID: id, OwnerKey: in.owner, CreatedAt: now, ExpiresAt: expiry, Event: event, CostUsd: cost, ChargeUsd: charge, SpendPeriods: b.periods, BalanceDebitOwnerUID: b.debit, FundedBudget: b.funded}
}
