package brokers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

const (
	operatorRailID         = "operator"
	spendWindowRailID      = "spend_window"
	prepaidBalanceRailID   = "prepaid_balance"
	fundedBudgetRailID     = "funded_budget"
	houseOnlyDegradeReason = "house_only"

	spendAttentionPercent = 80
	unmeteredUSD          = float64(1<<53 - 1)
	isoMillisLayout       = "2006-01-02T15:04:05.000Z"
)

func isKnownModelBrokerRail(rail string) bool {
	switch rail {
	case operatorRailID, spendWindowRailID, prepaidBalanceRailID, fundedBudgetRailID:
		return true
	default:
		return false
	}
}

func normalizeGatewayClass(raw string) string {
	if raw == "builder" {
		return "isolated"
	}
	return raw
}

func formatISOMillis(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(isoMillisLayout)
}

func jsRound(v float64) float64 {
	r := math.Floor(v + 0.5)
	if r == 0 {
		return 0
	}
	return r
}

func roundCents(v float64) float64 {
	return jsRound(v*100) / 100
}

func spendWindowPercentUsed(costUSD, budgetUSD float64) int {
	if budgetUSD <= 0 {
		return 100
	}
	pct := int(jsRound((costUSD / budgetUSD) * 100))
	if pct > 100 {
		return 100
	}
	return pct
}

func exhaustedSpendBudget(windowCost, windowBudget, weekCost, weekBudget float64) string {
	if weekCost >= weekBudget {
		return "week"
	}
	if windowCost >= windowBudget {
		return "window"
	}
	return ""
}

type AgentCredentialStatus struct {
	Path     string  `json:"path"`
	Provider *string `json:"provider"`
}

type AgentUsageWeek struct {
	PercentUsed int    `json:"percentUsed"`
	ResetAt     string `json:"resetAt"`
}

type AgentUsageWindow struct {
	PercentUsed  int     `json:"percentUsed"`
	NextRefillAt string  `json:"nextRefillAt"`
	Degraded     bool    `json:"degraded"`
	Blocked      bool    `json:"blocked"`
	Reason       *string `json:"reason"`
}

type AgentCredits struct {
	BalanceUSD float64 `json:"balanceUsd"`
}

type SpendThrottleState struct {
	Degraded bool    `json:"degraded"`
	Blocked  bool    `json:"blocked"`
	Reason   *string `json:"reason"`
}

type SpendMeterReading struct {
	UsedUSD     float64 `json:"usedUsd"`
	LimitUSD    float64 `json:"limitUsd"`
	PercentUsed int     `json:"percentUsed"`
	ResetsAt    string  `json:"resetsAt"`
}

type OwnerSpendStanding struct {
	Rail           string             `json:"rail"`
	Meter          any                `json:"meter"`
	BalanceUSD     *float64           `json:"balanceUsd"`
	Throttle       SpendThrottleState `json:"throttle"`
	NeedsAttention bool               `json:"needsAttention"`
}

type AgentUsageStatus struct {
	GatewayClass string                `json:"gatewayClass"`
	Week         AgentUsageWeek        `json:"week"`
	Window       AgentUsageWindow      `json:"window"`
	Credits      *AgentCredits         `json:"credits"`
	Credential   AgentCredentialStatus `json:"credential"`
	Spend        OwnerSpendStanding    `json:"spend"`
}

type FundedBudgetUnlockStep struct {
	AtMs   int64   `json:"atMs"`
	CapUSD float64 `json:"capUsd"`
}

type FundedBudget struct {
	OwnerUID            string                   `json:"ownerUid"`
	LedgerCollection    string                   `json:"ledgerCollection"`
	LedgerKey           string                   `json:"ledgerKey"`
	LedgerBinding       map[string]any           `json:"ledgerBinding"`
	LedgerRetentionMs   int64                    `json:"ledgerRetentionMs"`
	ExpiresAtMs         int64                    `json:"expiresAtMs"`
	CapUSD              float64                  `json:"capUsd"`
	HardCapUSD          float64                  `json:"hardCapUsd"`
	NextCapIncreaseAtMs *int64                   `json:"nextCapIncreaseAtMs"`
	UnlockSchedule      []FundedBudgetUnlockStep `json:"unlockSchedule,omitempty"`
	LogFields           map[string]any           `json:"logFields,omitempty"`
}

type fundedBudgetLedger struct {
	ChargeUSD    float64
	RequestCount int64
	TotalTokens  int64
	UpdatedAt    int64
}

type fundedBudgetStanding struct {
	state        string
	increaseAtMs int64
}

type ownerRailProfile struct {
	rail           string
	spendWindowUSD float64
	spendWeekUSD   float64
	windowBudgets  bool
	freeTier       bool
	houseFallback  bool
	fundedBudget   *FundedBudget
}

type ownerSpendObservation struct {
	profile           *ownerRailProfile
	modelAccess       string
	onOwnerCredential bool
	windowCostUSD     float64
	weekCostUSD       float64
	balanceUSD        *float64
	fundedLedger      *fundedBudgetLedger
	nowMs             int64
}

type railSpendThrottle struct {
	SpendThrottleState
	balanceVisible bool
}

type FundedBudgetInspection struct {
	Currency          string  `json:"currency"`
	Spent             float64 `json:"spent"`
	Cap               float64 `json:"cap"`
	HardCap           float64 `json:"hardCap"`
	Remaining         float64 `json:"remaining"`
	ExpiresAt         string  `json:"expiresAt"`
	NextCapIncreaseAt *string `json:"nextCapIncreaseAt"`
}

type BrokerInspectPeriod struct {
	Kind       string `json:"kind"`
	DurationMs int64  `json:"durationMs"`
	StartsAt   string `json:"startsAt"`
	ResetAt    string `json:"resetAt"`
}

type BrokerInspectPeriods struct {
	Burst BrokerInspectPeriod `json:"burst"`
	Week  BrokerInspectPeriod `json:"week"`
}

type BrokerInspectPayload struct {
	SchemaVersion int                     `json:"schemaVersion"`
	AgentID       string                  `json:"agentId"`
	GatewayClass  string                  `json:"gatewayClass"`
	Week          AgentUsageWeek          `json:"week"`
	Window        AgentUsageWindow        `json:"window"`
	Credits       *AgentCredits           `json:"credits"`
	Credential    AgentCredentialStatus   `json:"credential"`
	Spend         OwnerSpendStanding      `json:"spend"`
	ObservedAt    string                  `json:"observedAt"`
	FundedBudget  *FundedBudgetInspection `json:"fundedBudget"`
	Periods       BrokerInspectPeriods    `json:"periods"`
}

func credentialPathFor(cred *platformstate.ModelCredentialRecord, gatewayClass string) AgentCredentialStatus {
	if gatewayClass == "shared" || cred == nil || !cred.Active {
		return AgentCredentialStatus{Path: "platform_broker", Provider: nil}
	}
	var provider *string
	if cred.Provider != "" {
		p := cred.Provider
		provider = &p
	}
	if cred.Mode != "oauth" {
		return AgentCredentialStatus{Path: "byok_api_key", Provider: provider}
	}
	if gatewayClass == "isolated" {
		return AgentCredentialStatus{Path: "byosub", Provider: provider}
	}
	return AgentCredentialStatus{Path: "byosub_suppressed_customer", Provider: provider}
}

func asFiniteFloat64(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, !math.IsNaN(t) && !math.IsInf(t, 0)
	case float32:
		f := float64(t)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func nonNegativeFloatPtr(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return nil
	}
	out := *v
	return &out
}

func tighterLimitFloat(owner *float64, rawOverride any) *float64 {
	ownerNorm := nonNegativeFloatPtr(owner)
	if rawOverride == nil {
		return ownerNorm
	}
	ov, ok := asFiniteFloat64(rawOverride)
	if !ok || ov < 0 {
		return ownerNorm
	}
	if ownerNorm == nil {
		return &ov
	}
	m := math.Min(*ownerNorm, ov)
	return &m
}

func tighterLimitInt(owner *int, rawOverride any) *int {
	var ownerNorm *int
	if owner != nil && *owner >= 0 {
		v := *owner
		ownerNorm = &v
	}
	if rawOverride == nil {
		return ownerNorm
	}
	ovF, ok := asFiniteFloat64(rawOverride)
	if !ok || ovF < 0 {
		return ownerNorm
	}
	ov := int(ovF)
	if ownerNorm == nil {
		return &ov
	}
	if ov < *ownerNorm {
		return &ov
	}
	return ownerNorm
}

func applyGatewayLimitOverrides(grant OwnerModelBrokerGrant, overrides map[string]any) OwnerModelBrokerGrant {
	grant.Limits = ModelBrokerTokenLimits{
		SpendWindowUSD:    tighterLimitFloat(grant.Limits.SpendWindowUSD, overrides["spendWindowUsd"]),
		SpendWeekUSD:      tighterLimitFloat(grant.Limits.SpendWeekUSD, overrides["spendWeekUsd"]),
		RequestsPerMinute: tighterLimitInt(grant.Limits.RequestsPerMinute, overrides["requestsPerMinute"]),
	}
	return grant
}

func bindingsEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if sa, ok := va.(string); ok {
			sb, ok := vb.(string)
			if !ok || sa != sb {
				return false
			}
			continue
		}
		fa, okA := asFiniteFloat64(va)
		fb, okB := asFiniteFloat64(vb)
		if !okA || !okB || fa != fb {
			return false
		}
	}
	return true
}

func parseFundedBudget(raw map[string]any) (*FundedBudget, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var fb FundedBudget
	if err := json.Unmarshal(encoded, &fb); err != nil {
		return nil, err
	}
	return &fb, nil
}

func parseFundedBudgetLedger(stored *usageledger.StoredFundedBudgetLedger, ref *FundedBudget) *fundedBudgetLedger {
	if stored == nil || ref == nil {
		return nil
	}
	if stored.OwnerUID != ref.OwnerUID || !bindingsEqual(stored.Binding, ref.LedgerBinding) {
		return nil
	}
	if math.IsNaN(stored.ChargeUsd) || math.IsInf(stored.ChargeUsd, 0) || stored.ChargeUsd < 0 {
		return nil
	}
	if stored.RequestCount < 0 || stored.TotalTokens < 0 || stored.UpdatedAt < 0 {
		return nil
	}
	return &fundedBudgetLedger{
		ChargeUSD:    stored.ChargeUsd,
		RequestCount: stored.RequestCount,
		TotalTokens:  stored.TotalTokens,
		UpdatedAt:    stored.UpdatedAt,
	}
}

func resolveFundedBudgetCap(budget FundedBudget, nowMs int64) (float64, *int64) {
	schedule := budget.UnlockSchedule
	if len(schedule) == 0 {
		return math.Min(budget.CapUSD, budget.HardCapUSD), budget.NextCapIncreaseAtMs
	}
	ordered := make([]FundedBudgetUnlockStep, 0, len(schedule))
	for _, step := range schedule {
		if !math.IsNaN(step.CapUSD) && !math.IsInf(step.CapUSD, 0) && step.CapUSD >= 0 {
			ordered = append(ordered, step)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].AtMs != ordered[j].AtMs {
			return ordered[i].AtMs < ordered[j].AtMs
		}
		return ordered[i].CapUSD < ordered[j].CapUSD
	})
	currentCap := budget.CapUSD
	matchedActive := false
	for _, step := range ordered {
		if step.AtMs <= nowMs {
			if matchedActive {
				if step.CapUSD > currentCap {
					currentCap = step.CapUSD
				}
			} else {
				currentCap = step.CapUSD
			}
			matchedActive = true
		}
	}
	effectiveCap := math.Min(currentCap, budget.HardCapUSD)
	if effectiveCap >= budget.HardCapUSD {
		return effectiveCap, nil
	}
	for _, step := range ordered {
		if step.AtMs > nowMs && step.AtMs < budget.ExpiresAtMs && step.CapUSD > effectiveCap {
			at := step.AtMs
			return effectiveCap, &at
		}
	}
	return effectiveCap, nil
}

func computeFundedBudgetStanding(budget FundedBudget, ledger fundedBudgetLedger, nowMs int64) fundedBudgetStanding {
	if nowMs >= budget.ExpiresAtMs {
		return fundedBudgetStanding{state: "exhausted"}
	}
	capUSD, nextIncrease := resolveFundedBudgetCap(budget, nowMs)
	if ledger.ChargeUSD < capUSD {
		return fundedBudgetStanding{state: "funded"}
	}
	if nextIncrease != nil && ledger.ChargeUSD < budget.HardCapUSD {
		return fundedBudgetStanding{state: "awaiting_increase", increaseAtMs: *nextIncrease}
	}
	return fundedBudgetStanding{state: "exhausted"}
}

func profileFromGrant(grant OwnerModelBrokerGrant, budget *FundedBudget, nowMs int64, balanceUSD *float64) *ownerRailProfile {
	usesPrepaid := grant.Rail == prepaidBalanceRailID
	houseFallback := grant.Policy.HouseFallback || (usesPrepaid && grant.Policy.FreeTier)
	bal := 0.0
	if balanceUSD != nil {
		bal = *balanceUSD
	}
	houseOnly := grant.Policy.FreeTier || (usesPrepaid && houseFallback && bal <= 0)
	hasSpendLimit := grant.Limits.SpendWeekUSD != nil || grant.Limits.SpendWindowUSD != nil
	usesSpendWindows := grant.Rail == spendWindowRailID || (usesPrepaid && houseOnly)

	spendWindow := unmeteredUSD
	if grant.Limits.SpendWindowUSD != nil {
		spendWindow = *grant.Limits.SpendWindowUSD
	}
	spendWeek := unmeteredUSD
	if grant.Limits.SpendWeekUSD != nil {
		spendWeek = *grant.Limits.SpendWeekUSD
	}

	var resolvedBudget *FundedBudget
	if budget != nil {
		cp := *budget
		capUSD, nextInc := resolveFundedBudgetCap(cp, nowMs)
		cp.CapUSD = capUSD
		cp.NextCapIncreaseAtMs = nextInc
		resolvedBudget = &cp
	}

	return &ownerRailProfile{
		rail:           grant.Rail,
		spendWindowUSD: spendWindow,
		spendWeekUSD:   spendWeek,
		windowBudgets:  hasSpendLimit && usesSpendWindows,
		freeTier:       houseOnly,
		houseFallback:  houseFallback,
		fundedBudget:   resolvedBudget,
	}
}

func spendReading(usedUSD, limitUSD float64, resetsAtMs int64) SpendMeterReading {
	return SpendMeterReading{
		UsedUSD:     roundCents(usedUSD),
		LimitUSD:    roundCents(limitUSD),
		PercentUsed: spendWindowPercentUsed(usedUSD, limitUSD),
		ResetsAt:    formatISOMillis(resetsAtMs),
	}
}

func ownerSpendMeter(obs ownerSpendObservation) (meter any, kind string, bindPct int) {
	if obs.onOwnerCredential {
		return map[string]any{"kind": "owner_credential"}, "owner_credential", 0
	}
	var budget *FundedBudget
	if obs.profile != nil {
		budget = obs.profile.fundedBudget
	}
	if budget != nil {
		if obs.fundedLedger == nil {
			return map[string]any{"kind": "funded_budget_unavailable"}, "funded_budget_unavailable", 0
		}
		availableUSD := math.Min(budget.CapUSD, budget.HardCapUSD)
		pct := spendWindowPercentUsed(obs.fundedLedger.ChargeUSD, availableUSD)
		var nextInc *string
		if budget.NextCapIncreaseAtMs != nil {
			s := formatISOMillis(*budget.NextCapIncreaseAtMs)
			nextInc = &s
		}
		return map[string]any{
			"kind":           "funded_budget",
			"usedUsd":        roundCents(obs.fundedLedger.ChargeUSD),
			"availableUsd":   roundCents(availableUSD),
			"hardCapUsd":     roundCents(budget.HardCapUSD),
			"percentUsed":    pct,
			"nextIncreaseAt": nextInc,
			"endsAt":         formatISOMillis(budget.ExpiresAtMs),
		}, "funded_budget", pct
	}
	if obs.profile != nil && obs.profile.windowBudgets && obs.profile.spendWeekUSD > 0 {
		weekR := spendReading(obs.weekCostUSD, obs.profile.spendWeekUSD, usageledger.WeekWindowStartMs(obs.nowMs)+usageledger.ModelBrokerWeekWindowMs)
		winR := spendReading(obs.windowCostUSD, obs.profile.spendWindowUSD, usageledger.UsageWindowStartMs(obs.nowMs)+usageledger.ModelBrokerUsageWindowMs)
		return map[string]any{
			"kind":   "spend_windows",
			"week":   weekR,
			"window": winR,
		}, "spend_windows", weekR.PercentUsed
	}
	if obs.profile != nil && obs.profile.freeTier && !obs.profile.windowBudgets {
		return map[string]any{"kind": "unmetered"}, "unmetered", 0
	}
	if obs.balanceUSD != nil {
		return map[string]any{
			"kind":       "balance",
			"balanceUsd": roundCents(*obs.balanceUSD),
		}, "balance", 0
	}
	return map[string]any{"kind": "unmetered"}, "unmetered", 0
}

func reasonPtr(s string) *string {
	return &s
}

func computeRailThrottle(rail string, obs ownerSpendObservation) railSpendThrottle {
	windowBudget := unmeteredUSD
	weekBudget := unmeteredUSD
	houseFallback := true
	var budget *FundedBudget
	if obs.profile != nil {
		if obs.profile.windowBudgets {
			windowBudget = obs.profile.spendWindowUSD
			weekBudget = obs.profile.spendWeekUSD
		}
		houseFallback = obs.profile.houseFallback
		budget = obs.profile.fundedBudget
	}
	bal := 0.0
	if obs.balanceUSD != nil {
		bal = *obs.balanceUSD
	}

	switch rail {
	case spendWindowRailID:
		if obs.onOwnerCredential {
			return railSpendThrottle{}
		}
		exhausted := exhaustedSpendBudget(obs.windowCostUSD, windowBudget, obs.weekCostUSD, weekBudget)
		if obs.modelAccess == "house_only" {
			if exhausted != "" {
				return railSpendThrottle{
					SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr(exhausted + "_exhausted")},
				}
			}
			return railSpendThrottle{
				SpendThrottleState: SpendThrottleState{Degraded: true, Reason: reasonPtr(houseOnlyDegradeReason)},
			}
		}
		if exhausted == "" {
			return railSpendThrottle{}
		}
		if houseFallback {
			return railSpendThrottle{
				SpendThrottleState: SpendThrottleState{Degraded: true, Reason: reasonPtr(exhausted + "_exhausted")},
			}
		}
		if bal > 0 {
			return railSpendThrottle{balanceVisible: true}
		}
		return railSpendThrottle{
			SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr(exhausted + "_exhausted")},
			balanceVisible:     true,
		}

	case prepaidBalanceRailID:
		if obs.onOwnerCredential {
			return railSpendThrottle{balanceVisible: true}
		}
		if obs.modelAccess != "house_only" && bal > 0 {
			return railSpendThrottle{balanceVisible: true}
		}
		if !houseFallback {
			return railSpendThrottle{
				SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr("balance_exhausted")},
				balanceVisible:     true,
			}
		}
		exhausted := exhaustedSpendBudget(obs.windowCostUSD, windowBudget, obs.weekCostUSD, weekBudget)
		if exhausted != "" {
			return railSpendThrottle{
				SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr(exhausted + "_exhausted")},
				balanceVisible:     true,
			}
		}
		return railSpendThrottle{
			SpendThrottleState: SpendThrottleState{Degraded: true, Reason: reasonPtr(houseOnlyDegradeReason)},
			balanceVisible:     true,
		}

	case fundedBudgetRailID:
		if budget == nil || obs.onOwnerCredential {
			return railSpendThrottle{}
		}
		if obs.fundedLedger == nil {
			return railSpendThrottle{
				SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr("funded_budget_unavailable")},
			}
		}
		standing := computeFundedBudgetStanding(*budget, *obs.fundedLedger, obs.nowMs)
		if standing.state == "funded" {
			return railSpendThrottle{}
		}
		if bal > 0 {
			return railSpendThrottle{balanceVisible: true}
		}
		reason := "funded_budget_exhausted"
		if standing.state == "awaiting_increase" {
			reason = "funded_budget_waiting"
		}
		return railSpendThrottle{
			SpendThrottleState: SpendThrottleState{Blocked: true, Reason: reasonPtr(reason)},
		}

	default: // operator
		if obs.onOwnerCredential {
			return railSpendThrottle{}
		}
		exhausted := exhaustedSpendBudget(obs.windowCostUSD, windowBudget, obs.weekCostUSD, weekBudget)
		if exhausted == "" {
			return railSpendThrottle{}
		}
		return railSpendThrottle{
			SpendThrottleState: SpendThrottleState{
				Degraded: houseFallback,
				Blocked:  !houseFallback,
				Reason:   reasonPtr(exhausted + "_exhausted"),
			},
		}
	}
}

func computeOwnerSpendStanding(obs ownerSpendObservation) OwnerSpendStanding {
	rail := operatorRailID
	if obs.profile != nil && obs.profile.rail != "" {
		rail = obs.profile.rail
	}
	meter, meterKind, bindPct := ownerSpendMeter(obs)
	throttle := computeRailThrottle(rail, obs)
	var balanceOut *float64
	if throttle.balanceVisible || meterKind == "balance" {
		bal := 0.0
		if obs.balanceUSD != nil {
			bal = *obs.balanceUSD
		}
		c := roundCents(bal)
		balanceOut = &c
	}
	return OwnerSpendStanding{
		Rail:           rail,
		Meter:          meter,
		BalanceUSD:     balanceOut,
		Throttle:       throttle.SpendThrottleState,
		NeedsAttention: throttle.Blocked || bindPct >= spendAttentionPercent,
	}
}

func legacyMeterFields(standing OwnerSpendStanding, nowMs int64) (AgentUsageWeek, AgentUsageWindow) {
	weekResetAt := formatISOMillis(usageledger.WeekWindowStartMs(nowMs) + usageledger.ModelBrokerWeekWindowMs)
	nextRefillAt := formatISOMillis(usageledger.UsageWindowStartMs(nowMs) + usageledger.ModelBrokerUsageWindowMs)
	week := AgentUsageWeek{PercentUsed: 0, ResetAt: weekResetAt}
	win := AgentUsageWindow{
		PercentUsed:  0,
		NextRefillAt: nextRefillAt,
		Degraded:     standing.Throttle.Degraded,
		Blocked:      standing.Throttle.Blocked,
		Reason:       standing.Throttle.Reason,
	}
	meterMap, _ := standing.Meter.(map[string]any)
	switch meterMap["kind"] {
	case "spend_windows":
		if wr, ok := meterMap["week"].(SpendMeterReading); ok {
			week = AgentUsageWeek{PercentUsed: wr.PercentUsed, ResetAt: wr.ResetsAt}
		}
		if br, ok := meterMap["window"].(SpendMeterReading); ok {
			win.PercentUsed = br.PercentUsed
			win.NextRefillAt = br.ResetsAt
		}
	case "funded_budget":
		pct, _ := meterMap["percentUsed"].(int)
		endsAt, _ := meterMap["endsAt"].(string)
		nextRefill := endsAt
		if inc, ok := meterMap["nextIncreaseAt"].(*string); ok && inc != nil {
			nextRefill = *inc
		}
		week = AgentUsageWeek{PercentUsed: pct, ResetAt: endsAt}
		win.PercentUsed = pct
		win.NextRefillAt = nextRefill
	}
	return week, win
}

type usageStatusResult struct {
	status       AgentUsageStatus
	fundedBudget *FundedBudget
	fundedLedger *fundedBudgetLedger
}

func buildAgentUsageStatus(ctx context.Context, deps ByokBrokerDeps, gatewayID, ownerUID string, nowMs int64) (*usageStatusResult, error) {
	gwRoot, err := deps.Store.GetGatewayRoot(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	if gwRoot == nil || gwRoot.GatewayClass == "" {
		return nil, fmt.Errorf("durable root config unavailable for gateways/%s", gatewayID)
	}
	gatewayClass := normalizeGatewayClass(gwRoot.GatewayClass)

	ownerCred, err := deps.Store.GetModelCredential(ctx, ownerUID)
	if err != nil {
		return nil, err
	}
	credential := credentialPathFor(ownerCred, gatewayClass)

	var (
		hasGrant     bool
		grant        OwnerModelBrokerGrant
		fundedBudget *FundedBudget
	)
	if deps.GrantMint != nil {
		g, gerr := deps.GrantMint.Resolve(ctx, gatewayID, ownerUID, nowMs)
		if gerr != nil {
			return nil, gerr
		}
		if g.Rail == "" {
			g.Rail = operatorRailID
		}
		if !isKnownModelBrokerRail(g.Rail) {
			return nil, fmt.Errorf("model broker rail is not registered: %q", g.Rail)
		}
		grant = applyGatewayLimitOverrides(g, gwRoot.ModelBrokerLimits)
		fb, perr := parseFundedBudget(grant.FundedBudget)
		if perr != nil {
			return nil, perr
		}
		fundedBudget = fb
		hasGrant = true
	}

	summary, err := deps.Store.ReadUserUsageSummary(ctx, ownerUID, nowMs)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		summary = &usageledger.OwnerUsageSummary{}
	}

	var fundedLedger *fundedBudgetLedger
	if fundedBudget != nil {
		stored, lerr := deps.Store.ReadFundedBudgetLedger(ctx, fundedBudget.LedgerKey)
		if lerr != nil {
			return nil, lerr
		}
		fundedLedger = parseFundedBudgetLedger(stored, fundedBudget)
		if fundedLedger != nil && stored.ResetFloorUsd > 0 {
			floor := min(stored.ResetFloorUsd, fundedBudget.HardCapUSD)
			fundedBudget.CapUSD = max(fundedBudget.CapUSD, floor)
			for i := range fundedBudget.UnlockSchedule {
				step := &fundedBudget.UnlockSchedule[i]
				step.CapUSD = max(step.CapUSD, floor)
			}
			if floor >= fundedBudget.HardCapUSD {
				fundedBudget.NextCapIncreaseAtMs = nil
			}
		}
	}

	var balancePtr *float64
	if hasGrant {
		bal := summary.BalanceUsd
		balancePtr = &bal
	}

	var profile *ownerRailProfile
	modelAccess := "catalog"
	if hasGrant {
		profile = profileFromGrant(grant, fundedBudget, nowMs, balancePtr)
		if profile.freeTier {
			modelAccess = "house_only"
		}
	}

	onOwnerCred := credential.Path == "byok_api_key" || credential.Path == "byosub"
	spend := computeOwnerSpendStanding(ownerSpendObservation{
		profile:           profile,
		modelAccess:       modelAccess,
		onOwnerCredential: onOwnerCred,
		windowCostUSD:     summary.Window.ChargeUsd,
		weekCostUSD:       summary.Week.ChargeUsd,
		balanceUSD:        balancePtr,
		fundedLedger:      fundedLedger,
		nowMs:             nowMs,
	})
	week, win := legacyMeterFields(spend, nowMs)
	var credits *AgentCredits
	if spend.BalanceUSD != nil {
		credits = &AgentCredits{BalanceUSD: *spend.BalanceUSD}
	}

	var effectiveBudget *FundedBudget
	if profile != nil {
		effectiveBudget = profile.fundedBudget
	}
	return &usageStatusResult{
		status: AgentUsageStatus{
			GatewayClass: gatewayClass,
			Week:         week,
			Window:       win,
			Credits:      credits,
			Credential:   credential,
			Spend:        spend,
		},
		fundedBudget: effectiveBudget,
		fundedLedger: fundedLedger,
	}, nil
}

func buildBrokerInspectPayload(ctx context.Context, deps ByokBrokerDeps, gatewayID, ownerUID, agentID string, nowMs int64) (*BrokerInspectPayload, error) {
	res, err := buildAgentUsageStatus(ctx, deps, gatewayID, ownerUID, nowMs)
	if err != nil {
		return nil, err
	}
	var fbInspect *FundedBudgetInspection
	if res.fundedBudget != nil {
		if res.fundedLedger == nil {
			return nil, errors.New("funded budget accounting unavailable")
		}
		capUSD := math.Min(res.fundedBudget.CapUSD, res.fundedBudget.HardCapUSD)
		remaining := math.Max(0, capUSD-res.fundedLedger.ChargeUSD)
		var nextInc *string
		if res.fundedBudget.NextCapIncreaseAtMs != nil {
			s := formatISOMillis(*res.fundedBudget.NextCapIncreaseAtMs)
			nextInc = &s
		}
		fbInspect = &FundedBudgetInspection{
			Currency:          "USD",
			Spent:             res.fundedLedger.ChargeUSD,
			Cap:               capUSD,
			HardCap:           res.fundedBudget.HardCapUSD,
			Remaining:         remaining,
			ExpiresAt:         formatISOMillis(res.fundedBudget.ExpiresAtMs),
			NextCapIncreaseAt: nextInc,
		}
	}
	burstStart := usageledger.UsageWindowStartMs(nowMs)
	weekStart := usageledger.WeekWindowStartMs(nowMs)
	return &BrokerInspectPayload{
		SchemaVersion: 1,
		AgentID:       agentID,
		GatewayClass:  res.status.GatewayClass,
		Week:          res.status.Week,
		Window:        res.status.Window,
		Credits:       res.status.Credits,
		Credential:    res.status.Credential,
		Spend:         res.status.Spend,
		ObservedAt:    formatISOMillis(nowMs),
		FundedBudget:  fbInspect,
		Periods: BrokerInspectPeriods{
			Burst: BrokerInspectPeriod{
				Kind:       "fixed",
				DurationMs: usageledger.ModelBrokerUsageWindowMs,
				StartsAt:   formatISOMillis(burstStart),
				ResetAt:    formatISOMillis(burstStart + usageledger.ModelBrokerUsageWindowMs),
			},
			Week: BrokerInspectPeriod{
				Kind:       "fixed",
				DurationMs: usageledger.ModelBrokerWeekWindowMs,
				StartsAt:   formatISOMillis(weekStart),
				ResetAt:    formatISOMillis(weekStart + usageledger.ModelBrokerWeekWindowMs),
			},
		},
	}, nil
}
