package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/broker"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const ownerPath = "/v1/owners/u1"
const grantPath = ownerPath + "/grant"
const baseMs = int64(1700000000000)

type controlFlow struct {
	t                       *testing.T
	ledger                  *pgstore.InMemoryUsageLedger
	handler                 http.Handler
	now                     int64
	requests, interruptions int
	expectExhausted         bool
}

// Exercise real HTTP routing with an in-memory ledger. Only model calls
// and interruption notifications leave the broker, both through this stub.
func (f *controlFlow) RoundTrip(r *http.Request) (*http.Response, error) {
	var data map[string]any
	defer r.Body.Close()
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		return nil, err
	}
	reply := "{}"
	switch r.URL.String() {
	case "https://fixture.invalid/v1/messages":
		if data["model"] != "claude-sonnet-4-6" {
			f.t.Errorf("unexpected upstream model %v", data["model"])
		}
		f.requests++
		reply = fmt.Sprintf(`{"id":"msg-%d","model":"claude-sonnet-4-6","usage":{"input_tokens":1000000,"output_tokens":0}}`, f.requests)
	case "https://fixture.invalid/interrupted":
		reason := "awaiting_increase"
		if f.expectExhausted {
			reason = "exhausted"
		}
		if r.Method != "POST" || r.Header.Get(K8sSATokenHeader) != "fixture" || len(data) != 2 || data["uid"] != "u1" || data["reason"] != reason {
			f.t.Error("unexpected interruption notification")
		}
		f.interruptions++
	default:
		return nil, fmt.Errorf("unexpected request to %s", r.URL.Path)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
}

func newControlFlow(t *testing.T, required bool) *controlFlow {
	t.Helper()
	f := &controlFlow{t: t, now: baseMs, ledger: pgstore.NewInMemoryUsageLedger()}
	now := func() int64 { return f.now }
	uid, gw := "u1", "gw1"
	tokens := pgstore.NewInMemoryTokenStore()
	tokens.PutToken("ogk_gw1_tok", model.ModelBrokerTokenRecord{GatewayID: gw, OwnerUID: &uid, Provider: model.ProviderAnthropic, Purpose: model.PurposeModel, SecretName: "agent-model-token"})
	state := pgstore.NewInMemoryStateStore()
	state.Users[uid] = &model.PlatformUserRecord{UID: uid, GatewayID: &gw}
	state.Gateways[gw] = &model.GatewayAuthorization{GatewayID: gw, GatewayClass: "shared", DesiredStatus: "running", ModelBrokerLimits: &model.ModelBrokerTokenLimits{SpendWindowUsd: new(100.0)}}
	rails := broker.PlatformRailRegistry()
	resolver := broker.NewCachedOwnerGrantResolver(state, f.ledger, rails, model.ModelBrokerTokenLimits{}, 30000, 100, now, nil)
	env := func(k string) string {
		switch k {
		case "LLM_BROKER_CONTROL_BEARER_TOKEN":
			return "fixture"
		case "LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL":
			return "https://fixture.invalid/interrupted"
		}
		return ""
	}
	hookPath := filepath.Join(t.TempDir(), "projection")
	if err := os.WriteFile(hookPath, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: f}
	h, err := broker.NewBrokerHandler(broker.AppDeps{
		Store: pgstore.NewCachedTokenStore(tokens, 30000, 100, now), UsageStore: broker.NewLedgerUsageStore(f.ledger, now),
		HTTPClient: client, ProviderKeys: map[model.ModelBrokerProvider]string{model.ProviderAnthropic: "fixture"},
		UpstreamBaseURL: "https://fixture.invalid", HouseModel: "claude-haiku-4-5", Now: now, Rails: rails,
		RequireHouseModelProvider: true, ResolveHouseModel: broker.NewCachedHouseModelResolver(state, 60000, now, nil).Resolve,
		OwnerResolver: broker.NewOwnerResolver(state, 30000, 100, now), GrantResolver: resolver, RequireOwnerGrants: required,
		OnBudgetInterruption: broker.BudgetInterruptionWebhookHandler(env, client, hookPath),
		OnMeteringError:      func(e error) { t.Errorf("usage: %v", e) },
		ControlPathMatcher:   MatchesControlPath, ControlHandler: NewHandler(RouterDeps{Ledger: f.ledger, Rails: rails, Getenv: env, Now: now, OnGrantChanged: resolver.InvalidateOwner}),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.handler = h
	return f
}

func (f *controlFlow) request(method, path, body string, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if path == "/v1/messages" {
		req.Header.Set("X-API-Key", "ogk_gw1_tok")
	} else {
		req.Header.Set("Authorization", "Bearer fixture")
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != want {
		f.t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
	}
	return rec
}

func (f *controlFlow) call(want int) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.request("POST", "/v1/messages", `{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, want)
}

func (f *controlFlow) get(path string, dest any) {
	f.t.Helper()
	if err := json.Unmarshal(f.request("GET", path, "", 200).Body.Bytes(), dest); err != nil {
		f.t.Fatal(err)
	}
}

func (f *controlFlow) topup() {
	f.t.Helper()
	for _, first := range []bool{true, false} {
		rec := f.request("POST", ownerPath+"/balance/adjust", `{"idempotencyKey":"topup","deltaUsd":10}`, 200)
		var adj model.AdjustBalanceResult
		if json.Unmarshal(rec.Body.Bytes(), &adj) != nil || adj.Applied != first || adj.BalanceUsd != 10 || adj.OwnerUID != "u1" {
			f.t.Fatalf("adjustment: %s", rec.Body)
		}
	}
}

func TestControlGrantChangesReachWarmModelCalls(t *testing.T) {
	f := newControlFlow(t, false)
	unauthenticated := httptest.NewRecorder()
	f.handler.ServeHTTP(unauthenticated, httptest.NewRequest("GET", ownerPath+"/balance", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatal("owner balance was not protected")
	}
	f.request("GET", grantPath, "", 404)
	f.request("PUT", grantPath, `{"rail":"unknown"}`, 400)
	f.call(200)
	f.request("PUT", grantPath, `{"rail":"spend_window","limits":{"spendWindowUsd":100,"spendWeekUsd":500,"requestsPerMinute":null},"policy":{"houseOnly":true,"houseFallback":true}}`, 200)
	var stored model.StoredOwnerGrant
	f.get(grantPath, &stored)
	if stored.OwnerUID != "u1" || !stored.Grant.Policy.FreeTier || !stored.Grant.Policy.HouseFallback {
		t.Fatal("houseOnly was not normalized")
	}
	f.call(402)
	f.request("DELETE", grantPath, "", 204)
	f.call(200)
	if f.requests != 2 {
		t.Fatal("unexpected upstream request count")
	}
}

func TestRequiredGrantIsAlwaysFresh(t *testing.T) {
	f := newControlFlow(t, true)
	f.call(403)
	if _, err := f.ledger.PutOwnerGrant(t.Context(), "u1", model.OwnerModelBrokerGrant{Rail: "operator"}, baseMs); err != nil {
		t.Fatal(err)
	}
	f.call(200)
	if _, err := f.ledger.DeleteOwnerGrant(t.Context(), "u1"); err != nil {
		t.Fatal(err)
	}
	if rec := f.call(403); !strings.Contains(rec.Body.String(), "model broker owner grant required") || f.requests != 1 {
		t.Fatal("deleted required grant remained usable")
	}
}

func TestControlPrepaidAndPaidOwnerLimits(t *testing.T) {
	for _, rail := range []string{"prepaid_balance", "spend_window"} {
		t.Run(rail, func(t *testing.T) {
			f := newControlFlow(t, true)
			if rail == "spend_window" {
				f.request("PUT", grantPath, `{"rail":"spend_window","limits":{"spendWindowUsd":1,"requestsPerMinute":2},"policy":{"houseFallback":false},"priceMultiplier":1.5}`, 200)
				f.call(200)
			} else {
				f.request("PUT", grantPath, `{"rail":"prepaid_balance","policy":{"houseFallback":false},"priceMultiplier":1.5}`, 200)
			}
			f.call(402)
			f.topup()
			f.call(200)
			if rail == "spend_window" {
				f.call(429)
			}
			var bal model.AdjustBalanceResult
			f.get(ownerPath+"/balance", &bal)
			if bal.OwnerUID != "u1" || bal.BalanceUsd != 5.5 {
				t.Fatalf("unexpected final debit %+v", bal)
			}
		})
	}
}

func TestFundedUnlockAndPrepaidFallback(t *testing.T) {
	f := newControlFlow(t, true)
	const budgetPath = ownerPath + "/funded-budgets/fb-1"
	f.request("PUT", budgetPath, `{"binding":{"grantId":"g-1","rev":1},"expiresAtMs":1700000600000}`, 200)
	f.request("GET", "/v1/owners/other/funded-budgets/fb-1", "", 404)
	f.request("PUT", grantPath, `{"rail":"funded_budget","priceMultiplier":1.2,"fundedBudget":{"ledgerKey":"fb-1","ledgerBinding":{"grantId":"g-1","rev":1},"expiresAtMs":1700000600000,"capUsd":2.5,"hardCapUsd":5.5,"unlockSchedule":[{"atMs":1700000000000,"capUsd":2.5},{"atMs":1700000120000,"capUsd":5.5}]}}`, 200)
	f.call(200)
	var budget model.StoredFundedBudgetLedger
	f.get(budgetPath, &budget)
	if budget.OwnerUID != "u1" || budget.LedgerKey != "fb-1" || budget.ChargeUsd != 3 || budget.RequestCount != 1 {
		t.Fatalf("initial funded charge %+v", budget)
	}
	f.now += 30000
	if f.call(402).Header().Get("Retry-After") != "90" || f.interruptions != 1 {
		t.Fatal("missing unlock delay or interruption webhook")
	}
	f.now = baseMs + 120000
	f.call(200)
	f.topup()
	f.call(200)
	var summary struct {
		Lifetime            model.ModelBrokerSpendTotals
		BalanceUsd          float64
		ActiveFundedBudgets []model.StoredFundedBudgetLedger
	}
	f.get(ownerPath+"/usage/summary", &summary)
	if summary.Lifetime.RequestCount != 3 || math.Abs(summary.BalanceUsd-6.4) > 1e-8 || len(summary.ActiveFundedBudgets) != 1 || summary.ActiveFundedBudgets[0].LedgerKey != "fb-1" || summary.ActiveFundedBudgets[0].ChargeUsd != 6 || summary.ActiveFundedBudgets[0].RequestCount != 2 {
		t.Fatalf("incorrect usage summary %+v", summary)
	}
	for _, after := range []int{0, 2} {
		var page struct {
			Events  []model.ModelBrokerUsageEventCursorItem
			NextSeq int
		}
		f.get(fmt.Sprintf("/v1/usage/events?afterSeq=%d&limit=2", after), &page)
		if page.NextSeq != min(after+2, 3) || len(page.Events) != page.NextSeq-after {
			t.Fatalf("unexpected cursor %+v", page)
		}
		for i, event := range page.Events {
			if int(event.Seq) != after+i+1 {
				t.Fatal("non-consecutive event sequence")
			}
		}
	}
}

func TestAllowanceResetReopensOnlyIncludedUsage(t *testing.T) {
	for _, funded := range []bool{false, true} {
		f := newControlFlow(t, true)
		grant := `{"rail":"spend_window","limits":{"spendWindowUsd":3,"spendWeekUsd":3},"policy":{"houseFallback":false}}`
		terms := `"rail":"spend_window","windowUsd":3,"weekUsd":3`
		if funded {
			f.request("PUT", ownerPath+"/funded-budgets/offer", `{"binding":{"rev":1},"expiresAtMs":1700000600000}`, 200)
			grant = `{"rail":"funded_budget","fundedBudget":{"ledgerKey":"offer","ledgerBinding":{"rev":1},"expiresAtMs":1700000600000,"capUsd":3,"hardCapUsd":6,"unlockSchedule":[{"atMs":1700000000000,"capUsd":3},{"atMs":1700000200000,"capUsd":6}]}}`
			terms = `"rail":"funded_budget","ledgerKey":"offer"`
		}
		f.request("PUT", grantPath, grant, 200)
		f.call(200)
		f.call(402)
		reset := ownerPath + "/usage/reset"
		body := `{"requestId":"c7128eaf-e419-41df-842a-eb092fe7b52b","actor":"admin",` + terms + `}`
		lookup := ownerPath + "/usage/reset-receipt"
		f.request("POST", lookup, body, 409)
		resolve := ownerPath + "/usage/resolve-reset"
		abandoned := strings.Replace(body, "c712", "a712", 1)
		for range 2 {
			if out := f.request("POST", resolve, abandoned, 200); !strings.Contains(out.Body.String(), `"canceled":true`) {
				t.Fatal("missing durable cancellation")
			}
			f.request("POST", reset, abandoned, 409)
			f.request("POST", lookup, abandoned, 409)
		}
		f.call(402)
		committed := f.request("POST", reset, body, 200)
		if got := f.request("POST", resolve, body, 200); got.Body.String() != committed.Body.String() {
			t.Fatal("committed reset canceled")
		}
		f.request("POST", resolve, strings.Replace(body, "admin", "other", 1), 409)
		f.call(200)
		f.request("POST", lookup, strings.Replace(body, "admin", "other", 1), 409)
		f.request("POST", strings.Replace(lookup, "u1", "u2", 1), body, 409)
		if got := f.request("POST", lookup, body, 200); got.Body.String() != committed.Body.String() {
			t.Fatal("receipt changed")
		}
		f.request("POST", reset, body, 200)
		f.request("POST", reset, strings.Replace(body, "admin", "other", 1), 409)
		f.request("POST", reset, `{"requestId":"17128eaf-e419-41df-842a-eb092fe7b52b","actor":"admin","rail":"prepaid_balance","windowUsd":1,"weekUsd":1}`, 409)
		if funded {
			f.now += 200000
			f.expectExhausted = true
		}
		f.call(402)
		var s struct {
			Lifetime            model.ModelBrokerSpendTotals
			BalanceUsd          float64
			ActiveFundedBudgets []model.StoredFundedBudgetLedger
		}
		f.get(ownerPath+"/usage/summary", &s)
		if s.Lifetime.RequestCount != 2 || s.BalanceUsd != 0 || funded && (len(s.ActiveFundedBudgets) != 1 || s.ActiveFundedBudgets[0].ChargeUsd != 6) {
			t.Fatalf("reset altered charge history or balance %+v", s)
		}
	}
}

type delayedReset struct {
	pgstore.UsageLedger
	beforeLock func()
}

func (d delayedReset) ResetAllowance(ctx context.Context, uid string, terms pgstore.ResetTerms, now func() int64) (pgstore.Receipt, error) {
	d.beforeLock()
	return d.UsageLedger.ResetAllowance(ctx, uid, terms, now)
}

func TestDelayedAllowanceReset(t *testing.T) {
	t.Run("same plan", func(t *testing.T) { delayedAllowanceReset(t, false) })
	t.Run("replacement plan", func(t *testing.T) { delayedAllowanceReset(t, true) })
}

func delayedAllowanceReset(t *testing.T, replacement bool) {
	f := newControlFlow(t, true)
	f.now = model.WeekWindowStartMs(baseMs) + model.ModelBrokerUsageWindowMs
	boundary := model.UsageWindowStartMs(f.now)
	f.now = boundary - 1
	f.request("PUT", grantPath, `{"rail":"spend_window","limits":{"spendWindowUsd":3,"spendWeekUsd":3},"policy":{"houseFallback":false}}`, 200)
	f.call(200)
	reset := ownerPath + "/usage/reset"
	body := `{"requestId":"c7128eaf-e419-41df-842a-eb092fe7b52b","actor":"admin","rail":"spend_window","windowUsd":3,"weekUsd":3}`
	// Another reset and charge complete while the original request waits.
	delayed := delayedReset{f.ledger, func() {
		f.now = boundary
		if replacement {
			f.request("PUT", grantPath, `{"rail":"spend_window","limits":{"spendWindowUsd":6,"spendWeekUsd":9},"policy":{"houseFallback":false}}`, 200)
		} else {
			f.request("POST", reset, strings.Replace(body, "c712", "d712", 1), 200)
		}
		f.call(200)
	}}
	first := &controlFlow{t: t, handler: NewHandler(RouterDeps{Ledger: delayed, Now: func() int64 { return f.now },
		Getenv: func(k string) string {
			if k == "LLM_BROKER_CONTROL_BEARER_TOKEN" {
				return "fixture"
			}
			return ""
		}})}
	want, window, week := 200, 0.0, 0.0
	if replacement {
		want, window, week = 409, 3, 6
	}
	first.request("POST", reset, body, want)
	s, err := f.ledger.ReadOwnerUsageSummary(t.Context(), "u1", f.now)
	if err != nil || s.Window.ChargeUsd != window || s.Week.ChargeUsd != week || s.BalanceUsd != 0 {
		t.Fatalf("delayed reset split current spend: window=%v week=%v err=%v", s.Window.ChargeUsd, s.Week.ChargeUsd, err)
	}
}
