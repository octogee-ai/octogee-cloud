package brokers

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type stubGrantResolver struct {
	mu    sync.Mutex
	grant OwnerModelBrokerGrant
	err   error
	calls int
}

func (s *stubGrantResolver) Resolve(_ context.Context, _, _ string, _ int64) (OwnerModelBrokerGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return OwnerModelBrokerGrant{}, s.err
	}
	return s.grant, nil
}

func (s *stubGrantResolver) Mint(ctx context.Context, gwID, ownerUID string, nowMs int64) (OwnerModelBrokerGrant, error) {
	g, err := s.Resolve(ctx, gwID, ownerUID, nowMs)
	if err != nil {
		var missing *MissingOwnerModelBrokerGrantError
		if errors.As(err, &missing) {
			return PendingHostedGrant(), nil
		}
		return OwnerModelBrokerGrant{}, err
	}
	return g, nil
}

func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64     { return &v }

func usageTestFixture(gwClass string, ownerUID string) (*mockBrokerAllStore, context.Context) {
	slug := "alice"
	u := &platformstate.PlatformUserRecord{
		UID:      ownerUID,
		Slug:     &slug,
		Gateway:  &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"},
		OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"},
	}
	root := &platformstate.GatewayRoot{
		GatewayID:     "gw1",
		DesiredStatus: "running",
		GatewayClass:  gwClass,
	}
	if gwClass == "isolated" || gwClass == "builder" {
		root.OwnerUID = &ownerUID
		root.BuilderSlug = &slug
	}
	store := &mockBrokerAllStore{
		users:         map[string]*platformstate.PlatformUserRecord{ownerUID: u},
		slugs:         map[string]*platformstate.PlatformUserRecord{slug: u},
		modelCreds:    map[string]*platformstate.ModelCredentialRecord{},
		roots:         map[string]*platformstate.GatewayRoot{"gw1": root},
		usageSummary:  &usageledger.OwnerUsageSummary{},
		fundedLedgers: map[string]*usageledger.StoredFundedBudgetLedger{},
	}
	bt := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", PodName: "octogee-gateway-gw1-aa"}
	if gwClass == "isolated" || gwClass == "builder" {
		bt.OwnerUID = ownerUID
	}
	return store, middleware.WithBoundTenant(context.Background(), bt)
}

// assertStatusClientContract mirrors gateway/extensions/platform/octogee-status-tools/status-client.ts
// validation (fetchAgentUsageStatus + isSpendStanding).
func assertStatusClientContract(t *testing.T, raw map[string]any) {
	t.Helper()
	if _, ok := raw["gatewayClass"].(string); !ok {
		t.Fatalf("missing gatewayClass string: %#v", raw)
	}
	win, ok := raw["window"].(map[string]any)
	if !ok {
		t.Fatalf("missing window object: %#v", raw)
	}
	if _, ok := win["percentUsed"].(float64); !ok {
		t.Fatalf("missing window.percentUsed: %#v", win)
	}
	if _, ok := win["nextRefillAt"].(string); !ok {
		t.Fatalf("missing window.nextRefillAt: %#v", win)
	}
	if _, ok := win["degraded"].(bool); !ok {
		t.Fatalf("missing window.degraded: %#v", win)
	}
	if _, ok := win["blocked"].(bool); !ok {
		t.Fatalf("missing window.blocked: %#v", win)
	}
	if _, exists := win["reason"]; !exists {
		t.Fatalf("missing window.reason key: %#v", win)
	}
	cred, ok := raw["credential"].(map[string]any)
	if !ok {
		t.Fatalf("missing credential object: %#v", raw)
	}
	if _, ok := cred["path"].(string); !ok {
		t.Fatalf("missing credential.path: %#v", cred)
	}
	if _, exists := cred["provider"]; !exists {
		t.Fatalf("missing credential.provider key: %#v", cred)
	}
	if _, exists := raw["credits"]; !exists {
		t.Fatalf("missing credits key: %#v", raw)
	}
	spend, ok := raw["spend"].(map[string]any)
	if !ok {
		t.Fatalf("missing spend object: %#v", raw)
	}
	meter, ok := spend["meter"].(map[string]any)
	if !ok {
		t.Fatalf("missing spend.meter object: %#v", spend)
	}
	if _, ok := meter["kind"].(string); !ok {
		t.Fatalf("missing spend.meter.kind: %#v", meter)
	}
	throttle, ok := spend["throttle"].(map[string]any)
	if !ok {
		t.Fatalf("missing spend.throttle object: %#v", spend)
	}
	if _, ok := throttle["blocked"].(bool); !ok {
		t.Fatalf("missing spend.throttle.blocked: %#v", throttle)
	}
	if _, ok := throttle["degraded"].(bool); !ok {
		t.Fatalf("missing spend.throttle.degraded: %#v", throttle)
	}
	if _, exists := throttle["reason"]; !exists {
		t.Fatalf("missing spend.throttle.reason key: %#v", throttle)
	}
	if _, exists := spend["balanceUsd"]; !exists {
		t.Fatalf("missing spend.balanceUsd key: %#v", spend)
	}
	if _, ok := spend["needsAttention"].(bool); !ok {
		t.Fatalf("missing spend.needsAttention: %#v", spend)
	}
}

func postJSONMap(t *testing.T, h http.Handler, ctx context.Context, path, body string) (int, http.Header, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s response (%d): %v body=%s", path, rec.Code, err, rec.Body.String())
		}
	}
	return rec.Code, rec.Header(), out
}

func TestAgentUsageStatusPrepaidBalanceRail(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	store, ctx := usageTestFixture("shared", "u1")
	grants := &stubGrantResolver{
		grant: OwnerModelBrokerGrant{
			Rail:   "prepaid_balance",
			Limits: ModelBrokerTokenLimits{SpendWindowUSD: floatPtr(2), SpendWeekUSD: floatPtr(20)},
			Policy: ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: true},
		},
	}
	h := NewByokBrokerHandler(ByokBrokerDeps{
		Store:     store,
		GrantMint: grants,
		Now:       func() time.Time { return now },
	})

	// 1. Zero balance with houseFallback: house-only spend windows, degraded.
	code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	if body["gatewayClass"] != "shared" {
		t.Fatalf("gatewayClass=%v want shared", body["gatewayClass"])
	}
	spend := body["spend"].(map[string]any)
	meter := spend["meter"].(map[string]any)
	throttle := spend["throttle"].(map[string]any)
	if spend["rail"] != "prepaid_balance" || meter["kind"] != "spend_windows" {
		t.Fatalf("unexpected zero-balance spend: %#v", spend)
	}
	if throttle["degraded"] != true || throttle["blocked"] != false || throttle["reason"] != "house_only" {
		t.Fatalf("unexpected zero-balance throttle: %#v", throttle)
	}
	if credits, ok := body["credits"].(map[string]any); !ok || credits["balanceUsd"] != float64(0) {
		t.Fatalf("expected credits balanceUsd 0, got %#v", body["credits"])
	}

	// 2. Zero balance + exhausted house burst window -> blocked with window_exhausted.
	store.usageSummary.Window.ChargeUsd = 2
	store.usageSummary.Week.ChargeUsd = 2
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend = body["spend"].(map[string]any)
	throttle = spend["throttle"].(map[string]any)
	if throttle["blocked"] != true || throttle["degraded"] != false || throttle["reason"] != "window_exhausted" {
		t.Fatalf("unexpected exhausted house throttle: %#v", throttle)
	}
	if spend["needsAttention"] != true {
		t.Fatalf("expected needsAttention=true when blocked")
	}
	win := body["window"].(map[string]any)
	if win["percentUsed"] != float64(100) || win["blocked"] != true || win["reason"] != "window_exhausted" || win["nextRefillAt"] != "2026-11-18T16:00:00.000Z" {
		t.Fatalf("unexpected legacy window: %#v", win)
	}

	// 3. Positive prepaid balance -> balance meter, unthrottled.
	store.usageSummary.BalanceUsd = 3.456
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend = body["spend"].(map[string]any)
	meter = spend["meter"].(map[string]any)
	throttle = spend["throttle"].(map[string]any)
	if meter["kind"] != "balance" || meter["balanceUsd"] != 3.46 {
		t.Fatalf("unexpected balance meter: %#v", meter)
	}
	if throttle["blocked"] != false || throttle["degraded"] != false || throttle["reason"] != nil {
		t.Fatalf("unexpected positive-balance throttle: %#v", throttle)
	}
	if credits := body["credits"].(map[string]any); credits["balanceUsd"] != 3.46 {
		t.Fatalf("unexpected credits: %#v", credits)
	}

	// 4. Zero balance + houseFallback=false -> balance meter, blocked with balance_exhausted.
	store.usageSummary.BalanceUsd = 0
	grants.grant = OwnerModelBrokerGrant{
		Rail:   "prepaid_balance",
		Policy: ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: false},
	}
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend = body["spend"].(map[string]any)
	meter = spend["meter"].(map[string]any)
	throttle = spend["throttle"].(map[string]any)
	if meter["kind"] != "balance" || meter["balanceUsd"] != float64(0) {
		t.Fatalf("unexpected no-fallback meter: %#v", meter)
	}
	if throttle["blocked"] != true || throttle["reason"] != "balance_exhausted" || spend["needsAttention"] != true {
		t.Fatalf("unexpected no-fallback throttle: %#v", spend)
	}
}

func TestAgentUsageStatusSpendWindowRailAndGatewayOverride(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	store, ctx := usageTestFixture("shared", "u1")
	store.usageSummary = &usageledger.OwnerUsageSummary{
		Window: usageledger.WindowedSpendSummary{ChargeUsd: 10},
		Week:   usageledger.WindowedSpendSummary{ChargeUsd: 10},
	}
	// Gateway tighter override reduces spendWindowUsd from 5 down to 2.
	store.roots["gw1"].ModelBrokerLimits = map[string]any{"spendWindowUsd": 2.0}
	grants := &stubGrantResolver{
		grant: OwnerModelBrokerGrant{
			Rail:   "spend_window",
			Limits: ModelBrokerTokenLimits{SpendWindowUSD: floatPtr(5), SpendWeekUSD: floatPtr(20)},
			Policy: ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: true},
		},
	}
	h := NewByokBrokerHandler(ByokBrokerDeps{
		Store:     store,
		GrantMint: grants,
		Now:       func() time.Time { return now },
	})

	code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend := body["spend"].(map[string]any)
	meter := spend["meter"].(map[string]any)
	if meter["kind"] != "spend_windows" {
		t.Fatalf("expected spend_windows meter, got %#v", meter)
	}
	weekM := meter["week"].(map[string]any)
	winM := meter["window"].(map[string]any)
	if weekM["usedUsd"] != float64(10) || weekM["limitUsd"] != float64(20) || weekM["percentUsed"] != float64(50) || weekM["resetsAt"] != "2026-11-19T00:00:00.000Z" {
		t.Fatalf("unexpected week meter: %#v", weekM)
	}
	if winM["usedUsd"] != float64(10) || winM["limitUsd"] != float64(2) || winM["percentUsed"] != float64(100) || winM["resetsAt"] != "2026-11-18T16:00:00.000Z" {
		t.Fatalf("unexpected window meter: %#v", winM)
	}
	throttle := spend["throttle"].(map[string]any)
	if throttle["degraded"] != true || throttle["blocked"] != false || throttle["reason"] != "window_exhausted" {
		t.Fatalf("unexpected throttle: %#v", throttle)
	}
	if body["credits"] != nil || spend["balanceUsd"] != nil {
		t.Fatalf("expected null credits on spend_window degrade, got credits=%#v balance=%#v", body["credits"], spend["balanceUsd"])
	}
	if legacyWeek := body["week"].(map[string]any); legacyWeek["percentUsed"] != float64(50) || legacyWeek["resetAt"] != "2026-11-19T00:00:00.000Z" {
		t.Fatalf("unexpected legacy week: %#v", legacyWeek)
	}
}

func TestAgentUsageStatusAgreesWithTheExactLimit(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		window, week               float64
		reason                     any
		windowPercent, weekPercent float64
		attention                  bool
	}{
		{1.99, 19.99, nil, 99, 99, true},
		{2, 19.99, "window_exhausted", 100, 99, true},
		{1.99, 20, "week_exhausted", 99, 100, true},
		{2, 20, "week_exhausted", 100, 100, true},
		{math.Nextafter(2, 0), math.Nextafter(20, 0), nil, 99, 99, true},
		{2.5, 30, "week_exhausted", 100, 100, true},
		{0, 15.99, nil, 0, 79, false},
		{0.58, 16, nil, 29, 80, true},
		{0.999, 9.99, nil, 49, 49, false},
		{1, 10, nil, 50, 50, false},
	} {
		store, ctx := usageTestFixture("shared", "u1")
		store.usageSummary = &usageledger.OwnerUsageSummary{
			Window: usageledger.WindowedSpendSummary{ChargeUsd: tc.window},
			Week:   usageledger.WindowedSpendSummary{ChargeUsd: tc.week},
		}
		grants := &stubGrantResolver{grant: OwnerModelBrokerGrant{
			Rail:   "spend_window",
			Limits: ModelBrokerTokenLimits{SpendWindowUSD: floatPtr(2), SpendWeekUSD: floatPtr(20)},
			Policy: ModelBrokerTokenPolicy{HouseFallback: true},
		}}
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("status %d %v", code, body)
		}
		spend := body["spend"].(map[string]any)
		meter := spend["meter"].(map[string]any)
		shown := []any{meter["window"].(map[string]any)["percentUsed"], meter["week"].(map[string]any)["percentUsed"], spend["needsAttention"]}
		if want := []any{tc.windowPercent, tc.weekPercent, tc.attention}; !reflect.DeepEqual(shown, want) {
			t.Errorf("window spend %v (limit 2), week spend %v (limit 20): window percent, week percent, attention = %v, want %v", tc.window, tc.week, shown, want)
		}
		throttle := spend["throttle"].(map[string]any)
		if throttle["reason"] != tc.reason || throttle["degraded"] != (tc.reason != nil) || throttle["blocked"] != false {
			t.Errorf("window spend %v (limit 2), week spend %v (limit 20): %v, want reason %v", tc.window, tc.week, throttle, tc.reason)
		}
	}
}

func TestAgentUsageStatusFundedBudgetRail(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	expiresMs := nowMs + 6*86_400_000
	nextUnlockMs := nowMs + 3_600_000
	ledgerKey := "u1_budget"

	store, ctx := usageTestFixture("shared", "u1")
	store.fundedLedgers[ledgerKey] = &usageledger.StoredFundedBudgetLedger{
		LedgerKey:    ledgerKey,
		OwnerUID:     "u1",
		Binding:      map[string]any{"budgetId": "b1"},
		ChargeUsd:    4.9,
		RequestCount: 12,
		TotalTokens:  5000,
		UpdatedAt:    nowMs,
		ExpiresAtMs:  expiresMs,
	}
	grants := &stubGrantResolver{
		grant: OwnerModelBrokerGrant{
			Rail:   "funded_budget",
			Policy: ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: false},
			FundedBudget: map[string]any{
				"ownerUid":            "u1",
				"ledgerCollection":    "fundedBudgets",
				"ledgerKey":           ledgerKey,
				"ledgerBinding":       map[string]any{"budgetId": "b1"},
				"ledgerRetentionMs":   30 * 86_400_000,
				"expiresAtMs":         expiresMs,
				"capUsd":              4.8,
				"hardCapUsd":          8.0,
				"nextCapIncreaseAtMs": nextUnlockMs,
				"unlockSchedule": []map[string]any{
					{"atMs": nowMs - 3600, "capUsd": 6.0},
					{"atMs": nextUnlockMs, "capUsd": 6.5},
					{"atMs": nextUnlockMs + 3_600_000, "capUsd": 8.0},
				},
			},
		},
	}
	h := NewByokBrokerHandler(ByokBrokerDeps{
		Store:     store,
		GrantMint: grants,
		Now:       func() time.Time { return now },
	})

	// 1. Unlock schedule raises available cap to 6.0 -> funded (4.9 < 6.0), percentUsed 81 -> needsAttention true.
	code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend := body["spend"].(map[string]any)
	meter := spend["meter"].(map[string]any)
	throttle := spend["throttle"].(map[string]any)
	if spend["rail"] != "funded_budget" || meter["kind"] != "funded_budget" {
		t.Fatalf("unexpected funded budget meter: %#v", spend)
	}
	if meter["usedUsd"] != 4.9 || meter["availableUsd"] != float64(6) || meter["hardCapUsd"] != float64(8) || meter["percentUsed"] != float64(81) {
		t.Fatalf("unexpected funded budget numbers: %#v", meter)
	}
	if meter["nextIncreaseAt"] != formatISOMillis(nextUnlockMs) || meter["endsAt"] != formatISOMillis(expiresMs) {
		t.Fatalf("unexpected funded budget timestamps: %#v", meter)
	}
	if throttle["blocked"] != false || spend["needsAttention"] != true {
		t.Fatalf("expected unblocked with needsAttention=true, got %#v", spend)
	}
	if win := body["window"].(map[string]any); win["percentUsed"] != float64(81) || win["nextRefillAt"] != formatISOMillis(nextUnlockMs) {
		t.Fatalf("unexpected legacy window for funded budget: %#v", win)
	}

	// 2. Spent reaches unlocked cap (6.0) with another unlock pending -> funded_budget_waiting.
	store.fundedLedgers[ledgerKey].ChargeUsd = 6.0
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	throttle = body["spend"].(map[string]any)["throttle"].(map[string]any)
	if throttle["blocked"] != true || throttle["reason"] != "funded_budget_waiting" {
		t.Fatalf("expected funded_budget_waiting, got %#v", throttle)
	}

	// A partial reset skips the next scheduled step but preserves the later increase.
	store.fundedLedgers[ledgerKey].ResetFloorUsd = 7
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	spend = body["spend"].(map[string]any)
	meter = spend["meter"].(map[string]any)
	if spend["throttle"].(map[string]any)["blocked"] != false || meter["availableUsd"] != float64(7) || meter["nextIncreaseAt"] != formatISOMillis(nextUnlockMs+3_600_000) {
		t.Fatalf("unexpected partial reset: %#v", spend)
	}

	store.fundedLedgers[ledgerKey].ResetFloorUsd = 8
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	spend = body["spend"].(map[string]any)
	meter = spend["meter"].(map[string]any)
	if code != 200 || spend["throttle"].(map[string]any)["blocked"] != false || meter["availableUsd"] != float64(8) || meter["usedUsd"] != float64(6) || meter["nextIncreaseAt"] != nil {
		t.Fatalf("reset not reflected in usage: %#v", spend)
	}

	// 3. Spent reaches hard cap (8.0) with positive prepaid balance -> falls back to balance, unblocked.
	store.fundedLedgers[ledgerKey].ChargeUsd = 8.0
	store.usageSummary.BalanceUsd = 5.0
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	spend = body["spend"].(map[string]any)
	throttle = spend["throttle"].(map[string]any)
	if throttle["blocked"] != false || spend["balanceUsd"] != float64(5) {
		t.Fatalf("expected balance fallback unblocked with balanceUsd=5, got %#v", spend)
	}

	// 4. Missing funded budget ledger -> /agent-usage-status returns 200 funded_budget_unavailable.
	store.usageSummary.BalanceUsd = 0
	delete(store.fundedLedgers, ledgerKey)
	code, _, body = postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	assertStatusClientContract(t, body)
	spend = body["spend"].(map[string]any)
	if spend["meter"].(map[string]any)["kind"] != "funded_budget_unavailable" || spend["throttle"].(map[string]any)["reason"] != "funded_budget_unavailable" {
		t.Fatalf("expected funded_budget_unavailable, got %#v", spend)
	}
}

func TestAgentUsageStatusCredentialsAndFallbacks(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

	t.Run("isolated byok api key", func(t *testing.T) {
		store, ctx := usageTestFixture("builder", "u1") // legacy class normalizes to isolated
		store.modelCreds["u1"] = &platformstate.ModelCredentialRecord{
			UID: "u1", Active: true, Provider: "openai", Mode: "api_key",
		}
		grants := &stubGrantResolver{grant: OwnerModelBrokerGrant{Rail: "spend_window", Limits: ModelBrokerTokenLimits{SpendWindowUSD: floatPtr(1), SpendWeekUSD: floatPtr(5)}}}
		store.usageSummary.Window.ChargeUsd = 10
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("expected 200, got %d %v", code, body)
		}
		assertStatusClientContract(t, body)
		if body["gatewayClass"] != "isolated" {
			t.Fatalf("expected normalized isolated class, got %v", body["gatewayClass"])
		}
		cred := body["credential"].(map[string]any)
		if cred["path"] != "byok_api_key" || cred["provider"] != "openai" {
			t.Fatalf("unexpected cred: %#v", cred)
		}
		spend := body["spend"].(map[string]any)
		if spend["meter"].(map[string]any)["kind"] != "owner_credential" {
			t.Fatalf("expected owner_credential meter, got %#v", spend["meter"])
		}
		if spend["throttle"].(map[string]any)["blocked"] != false || spend["throttle"].(map[string]any)["degraded"] != false {
			t.Fatalf("expected unthrottled on owner credential: %#v", spend["throttle"])
		}
	})

	t.Run("isolated byosub on prepaid rail preserves balance visibility", func(t *testing.T) {
		store, ctx := usageTestFixture("isolated", "u1")
		store.modelCreds["u1"] = &platformstate.ModelCredentialRecord{
			UID: "u1", Active: true, Provider: "anthropic", Mode: "oauth",
		}
		store.usageSummary.BalanceUsd = 7.25
		grants := &stubGrantResolver{grant: OwnerModelBrokerGrant{Rail: "prepaid_balance"}}
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("expected 200, got %d %v", code, body)
		}
		assertStatusClientContract(t, body)
		cred := body["credential"].(map[string]any)
		if cred["path"] != "byosub" || cred["provider"] != "anthropic" {
			t.Fatalf("unexpected cred: %#v", cred)
		}
		if credits := body["credits"].(map[string]any); credits["balanceUsd"] != 7.25 {
			t.Fatalf("expected balance visible on prepaid rail, got %#v", body["credits"])
		}
	})

	t.Run("shared gateway ignores owner credential", func(t *testing.T) {
		store, ctx := usageTestFixture("shared", "u1")
		store.modelCreds["u1"] = &platformstate.ModelCredentialRecord{
			UID: "u1", Active: true, Provider: "anthropic", Mode: "oauth",
		}
		grants := &stubGrantResolver{grant: OwnerModelBrokerGrant{Rail: "prepaid_balance"}}
		store.usageSummary.BalanceUsd = 4.0
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("expected 200, got %d %v", code, body)
		}
		cred := body["credential"].(map[string]any)
		if cred["path"] != "platform_broker" || cred["provider"] != nil {
			t.Fatalf("expected platform_broker on shared gateway, got %#v", cred)
		}
	})

	t.Run("suppressed oauth credential on non-isolated customer class", func(t *testing.T) {
		store, ctx := usageTestFixture("customer", "u1")
		store.modelCreds["u1"] = &platformstate.ModelCredentialRecord{
			UID: "u1", Active: true, Provider: "openai", Mode: "oauth",
		}
		grants := &stubGrantResolver{grant: OwnerModelBrokerGrant{Rail: "prepaid_balance", Policy: ModelBrokerTokenPolicy{HouseFallback: false}}}
		store.usageSummary.BalanceUsd = 0
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("expected 200, got %d %v", code, body)
		}
		assertStatusClientContract(t, body)
		cred := body["credential"].(map[string]any)
		if cred["path"] != "byosub_suppressed_customer" || cred["provider"] != "openai" {
			t.Fatalf("expected byosub_suppressed_customer, got %#v", cred)
		}
		if body["spend"].(map[string]any)["throttle"].(map[string]any)["blocked"] != true {
			t.Fatalf("suppressed oauth credential must run under platform policy")
		}
	})

	t.Run("missing grant returns 503 when GrantMint is configured", func(t *testing.T) {
		store, ctx := usageTestFixture("shared", "u1")
		grants := &stubGrantResolver{err: &MissingOwnerModelBrokerGrantError{}}
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, GrantMint: grants, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusServiceUnavailable || body["error"] != "agent usage unavailable" {
			t.Fatalf("expected 503 agent usage unavailable, got %d %v", code, body)
		}
	})

	t.Run("nil GrantMint falls back to operator rail unmetered", func(t *testing.T) {
		store, ctx := usageTestFixture("shared", "u1")
		h := NewByokBrokerHandler(ByokBrokerDeps{Store: store, Now: func() time.Time { return now }})
		code, _, body := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
		if code != http.StatusOK {
			t.Fatalf("expected 200, got %d %v", code, body)
		}
		assertStatusClientContract(t, body)
		spend := body["spend"].(map[string]any)
		if spend["rail"] != "operator" || spend["meter"].(map[string]any)["kind"] != "unmetered" || body["credits"] != nil {
			t.Fatalf("unexpected operator fallback: %#v", body)
		}
	})
}

func TestBrokerInspectContractAndParity(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	expiresMs := nowMs + 6*86_400_000
	nextUnlockMs := nowMs + 3_600_000
	ledgerKey := "u1_budget"

	store, ctx := usageTestFixture("shared", "u1")
	store.fundedLedgers[ledgerKey] = &usageledger.StoredFundedBudgetLedger{
		LedgerKey:    ledgerKey,
		OwnerUID:     "u1",
		Binding:      map[string]any{"budgetId": "b1"},
		ChargeUsd:    4.9,
		RequestCount: 5,
		TotalTokens:  1000,
		UpdatedAt:    nowMs,
		ExpiresAtMs:  expiresMs,
	}
	grants := &stubGrantResolver{
		grant: OwnerModelBrokerGrant{
			Rail:   "funded_budget",
			Policy: ModelBrokerTokenPolicy{HouseFallback: false},
			FundedBudget: map[string]any{
				"ownerUid":            "u1",
				"ledgerCollection":    "fundedBudgets",
				"ledgerKey":           ledgerKey,
				"ledgerBinding":       map[string]any{"budgetId": "b1"},
				"ledgerRetentionMs":   30 * 86_400_000,
				"expiresAtMs":         expiresMs,
				"capUsd":              6.0,
				"hardCapUsd":          8.0,
				"nextCapIncreaseAtMs": nextUnlockMs,
			},
		},
	}
	h := NewByokBrokerHandler(ByokBrokerDeps{
		Store:     store,
		GrantMint: grants,
		Now:       func() time.Time { return now },
	})

	// 1. Valid inspect with funded budget.
	code, hdr, body := postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u1"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", hdr.Get("Cache-Control"))
	}
	assertStatusClientContract(t, body)
	if body["schemaVersion"] != float64(1) || body["agentId"] != "octogee-alice-coach" || body["observedAt"] != "2026-11-18T12:00:00.000Z" {
		t.Fatalf("unexpected inspect envelope: %#v", body)
	}
	fb, ok := body["fundedBudget"].(map[string]any)
	if !ok {
		t.Fatalf("expected fundedBudget object, got %#v", body["fundedBudget"])
	}
	if fb["currency"] != "USD" || fb["spent"] != 4.9 || fb["cap"] != float64(6) || fb["hardCap"] != float64(8) || fb["expiresAt"] != formatISOMillis(expiresMs) || fb["nextCapIncreaseAt"] != formatISOMillis(nextUnlockMs) {
		t.Fatalf("unexpected fundedBudget inspection: %#v", fb)
	}
	if rem, ok := fb["remaining"].(float64); !ok || rem < 1.09 || rem > 1.11 {
		t.Fatalf("unexpected fundedBudget remaining: %v", fb["remaining"])
	}
	periods, ok := body["periods"].(map[string]any)
	if !ok {
		t.Fatalf("missing periods: %#v", body)
	}
	burst := periods["burst"].(map[string]any)
	week := periods["week"].(map[string]any)
	if burst["kind"] != "fixed" || burst["durationMs"] != float64(usageledger.ModelBrokerUsageWindowMs) || burst["startsAt"] != "2026-11-18T12:00:00.000Z" || burst["resetAt"] != "2026-11-18T16:00:00.000Z" {
		t.Fatalf("unexpected burst period: %#v", burst)
	}
	if week["kind"] != "fixed" || week["durationMs"] != float64(usageledger.ModelBrokerWeekWindowMs) || week["startsAt"] != "2026-11-12T00:00:00.000Z" || week["resetAt"] != "2026-11-19T00:00:00.000Z" {
		t.Fatalf("unexpected week period: %#v", week)
	}

	// 2. Missing funded budget ledger on /broker-inspect returns 503.
	delete(store.fundedLedgers, ledgerKey)
	code, _, body = postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u1"}`)
	if code != http.StatusServiceUnavailable || body["error"] != "broker inspection unavailable" {
		t.Fatalf("expected 503 when funded budget ledger missing, got %d %v", code, body)
	}

	// 3. Non-funded grant returns fundedBudget: null.
	grants.grant = OwnerModelBrokerGrant{Rail: "prepaid_balance"}
	store.usageSummary.BalanceUsd = 12.5
	code, _, body = postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u1"}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d %v", code, body)
	}
	if val, exists := body["fundedBudget"]; !exists || val != nil {
		t.Fatalf("expected fundedBudget: null, got exists=%v val=%#v", exists, val)
	}

	// 4. Mismatched requesterUid rejected with 403; extra fields rejected with 400.
	code, _, _ = postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u2"}`)
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong requesterUid, got %d", code)
	}
	code, _, _ = postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u1","extra":1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on extra body field, got %d", code)
	}

	// 5. Concurrent access under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c1, _, _ := postJSONMap(t, h, ctx, "/agent-usage-status", `{"agentId":"octogee-alice-coach"}`)
			c2, _, _ := postJSONMap(t, h, ctx, "/broker-inspect", `{"agentId":"octogee-alice-coach","requesterUid":"u1"}`)
			if c1 != http.StatusOK || c2 != http.StatusOK {
				t.Errorf("concurrent requests failed: status=%d inspect=%d", c1, c2)
			}
		}()
	}
	wg.Wait()
}
