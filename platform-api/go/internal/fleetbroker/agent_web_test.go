package fleetbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

func TestWebOwnerAndOptions(t *testing.T) {
	store, bound := snapshotFixture()
	store.users["u1"].OpenClaw.AgentID = "alice"
	for _, tc := range []struct {
		op, body string
		status   int
	}{
		{"search", `{"agentId":"?","requestId":"r"}`, 400},
		{"search", `{"agentId":"alice"}`, 400},
		{"search", `{"agentId":"elsewhere","requestId":"r","uid":"u1"}`, 403},
		{"search", `{"agentId":"alice","requestId":"r","query":"xyz","provider":"brave","count":11}`, 400},
		{"extract", `{"agentId":"alice","requestId":"r","urls":["http://localhost"]}`, 400},
		{"search", `{"agentId":"alice","requestId":"r","query":"xyz","provider":"brave"}`, 503},
	} {
		postFleet(t, FleetDeps{Store: store}, bound, "/agent/web-"+tc.op, tc.body, tc.status)
	}
	for _, raw := range []string{"file:///tmp/test", "https://a:b@example.org", "https://metadata.internal", "https://192.168.1.1", "http://[::1]", "http://127.1", "http://0x7f000001", "https://[::ffff:10.0.1.1]"} {
		if publicWebURL(raw) != "" {
			t.Errorf("accepted invalid URL %q", raw)
		}
	}
}

func TestWebExtractClassifiesEmbeddedIPv4(t *testing.T) {
	store, bound := snapshotFixture()
	store.users["u1"].OpenClaw.AgentID = "alice"
	// A URL that passes validation stops at the absent billing ledger.
	const refused, accepted = 400, 503
	for host, status := range map[string]int{
		"::7f00:1": refused, "::127.0.0.1": refused, "::a00:1": refused, "::808:808": accepted,
		"::ffff:0:7f00:1": refused, "::ffff:0:808:808": accepted,
		"64:ff9b::7f00:1": refused, "64:ff9b::a9fe:a9fe": refused, "64:ff9b::808:808": accepted,
		"64:ff9b::808:808%25eth0": refused,
		"64:ff9b:1::a00:1":        refused, "64:ff9b:1::808:808": refused, "64:ff9b:2::a00:1": accepted,
		"2002:7f00:1::": refused, "2002:a00:1::": refused, "2002:808:808::a00:1": accepted,
	} {
		t.Run(host, func(t *testing.T) {
			body := fmt.Sprintf(`{"agentId":"alice","requestId":"r","urls":["https://example.org","http://[%s]/"]}`, host)
			out := postFleet(t, FleetDeps{Store: store}, bound, "/agent/web-extract", body, status)
			if status == refused && out["error"] != "invalid_urls" {
				t.Errorf("error = %v", out["error"])
			}
		})
	}
}

type webFixture struct {
	webLedger
	grant    map[string]any
	funded   *usageledger.StoredFundedBudgetLedger
	balance  float64
	requests int
	entry    usageledger.UsageLedgerEntry
}

func (f *webFixture) ReadOwnerGrant(_ context.Context, owner string) (*usageledger.StoredOwnerGrant, error) {
	return &usageledger.StoredOwnerGrant{OwnerUID: owner, Grant: f.grant}, nil
}
func (f *webFixture) ReadSpend(context.Context, string, usageledger.SpendPeriod, int64) (usageledger.SpendTotals, error) {
	return usageledger.SpendTotals{ChargeUsd: 1}, nil
}
func (f *webFixture) ReadBalance(context.Context, string) (float64, error) { return f.balance, nil }
func (f *webFixture) ReadFundedBudgetLedger(context.Context, string) (*usageledger.StoredFundedBudgetLedger, error) {
	return f.funded, nil
}
func (f *webFixture) ReserveRequest(context.Context, string, int64) (int, error) {
	f.requests++
	return f.requests, nil
}
func (f *webFixture) Record(_ context.Context, e usageledger.UsageLedgerEntry) (bool, error) {
	f.entry = e
	return true, nil
}
func webEnv(k string) string {
	if strings.HasSuffix(k, "API_KEY") {
		return "fixture"
	}
	return ""
}
func TestWebProviderAndBilling(t *testing.T) {
	for _, tc := range []struct {
		op, provider, response string
		status                 int
		cost                   float64
	}{
		{"search", "brave", `{"web":{"results":[{"title":"page","url":"https://example.org","description":"private"}]}}`, 200, 0.005},
		{"search", "tavily", `{"results":[],"usage":{"credits":8}}`, 200, 0.016},
		{"extract", "tavily", `{"results":[{"url":"https://example.org","raw_content":"private"}],"failed_results":[{"url":"https://example.com","error":"failed"}],"usage":{"credits":3}}`, 200, 0.0032},
		{"search", "brave", "", 429, 0},
		{"search", "tavily", "", 500, 0},
	} {
		t.Run(fmt.Sprintf("%s-%s-%d", tc.provider, tc.op, tc.status), func(t *testing.T) {
			in := webInput{operation: tc.op, owner: "u", gateway: "gw", agent: "agent", request: "r"}
			if reason := in.parse(map[string]any{"provider": tc.provider, "query": "private", "freshness": "month", "country": "us", "extractDepth": "advanced", "searchDepth": "advanced", "urls": []any{"https://example.org", "https://example.com"}}); reason != "" {
				t.Fatal(reason)
			}
			client := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
				if tc.provider == "brave" {
					if req.URL.Host != "api.search.brave.com" || req.URL.Query().Get("freshness") != "pm" || req.URL.Query().Get("country") != "US" || req.Header.Get("X-Subscription-Token") != "fixture" {
						t.Fatal("brave contract")
					}
				} else {
					var b map[string]any
					if req.URL.String() != "https://api.tavily.com/"+tc.op || req.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(req.Body).Decode(&b) != nil || b["include_usage"] != true || b[tc.op+"_depth"] != "advanced" {
						t.Fatal("tavily contract")
					}
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})}
			f := &webFixture{grant: map[string]any{"rail": "spend_window", "webPriceMultiplier": 2}}
			_, problem := in.execute(t.Context(), f, nil, 12345, client, webEnv)
			if tc.status != 200 {
				if problem == nil || problem.status != map[int]int{429: 429, 500: 502}[tc.status] || f.entry.EventID != "" {
					t.Fatal("failed calls must not charge")
				}
				return
			}
			if problem != nil || math.Abs(f.entry.CostUsd-tc.cost) > 1e-10 || f.entry.ChargeUsd != 2*f.entry.CostUsd || len(f.entry.SpendPeriods) != 2 {
				t.Fatalf("billing %v %+v", problem, f.entry)
			}
			encoded, _ := json.Marshal(f.entry.Event)
			if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "example.") {
				t.Fatal("raw inputs or results leaked into meter")
			}
		})
	}
}
func TestWebAllowance(t *testing.T) {
	in := webInput{owner: "u"}
	f := &webFixture{grant: map[string]any{"rail": "spend_window", "limits": map[string]any{"spendWeekUsd": 1, "requestsPerMinute": 1}}}
	if _, e := in.admit(t.Context(), f, nil, 100); e == nil || e.code != "allowance_exhausted" {
		t.Fatal(e)
	}
	f.grant["policy"] = map[string]any{"houseFallback": false}
	if _, e := in.admit(t.Context(), f, nil, 100); e == nil || e.code != "credits_exhausted" {
		t.Fatal(e)
	}
	f.balance = 1
	if b, e := in.admit(t.Context(), f, nil, 100); e != nil || b.debit == nil || len(b.periods) != 0 {
		t.Fatalf("balance fallback %v %v", b, e)
	}
	if _, e := in.admit(t.Context(), f, nil, 100); e == nil || e.code != "rate_limited" {
		t.Fatal(e)
	}
	binding := map[string]any{"id": "signup"}
	f.grant = map[string]any{"rail": "funded_budget", "fundedBudget": map[string]any{"ownerUid": "u", "ledgerKey": "k", "ledgerBinding": binding, "expiresAtMs": 500, "ledgerRetentionMs": 600, "capUsd": 1, "hardCapUsd": 2, "unlockSchedule": []any{map[string]any{"atMs": 200, "capUsd": 2}}}}
	f.funded = &usageledger.StoredFundedBudgetLedger{OwnerUID: "u", LedgerKey: "k", Binding: binding, ChargeUsd: 1}
	if b, e := in.admit(t.Context(), f, nil, 100); e != nil || b.debit == nil || b.funded != nil {
		t.Fatal(e)
	}
	f.balance = 0
	for now, want := range map[int64]string{100: "awaiting_increase", 200: "", 500: "exhausted"} {
		notified := ""
		b, e := in.admit(t.Context(), f, func(uid, reason string) { notified = reason }, now)
		if notified != want || (want == "") != (e == nil && b.funded != nil) {
			t.Fatalf("now=%d got %s %+v %v", now, notified, b, e)
		}
	}
}
func TestPostgresWebLedgerIdempotent(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("local fixture ledger not configured")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := fmt.Sprintf("web_fixture_%d", time.Now().UnixNano())
	ledger := usageledger.NewPostgresUsageLedger(pool, schema)
	if err := ledger.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	now := time.Now().UnixMilli()
	if _, err := ledger.WriteOwnerGrant(ctx, "u", map[string]any{"rail": "prepaid_balance", "webPriceMultiplier": 2}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.AdjustBalance(ctx, usageledger.AdjustBalanceInput{OwnerUID: "u", DeltaUsd: 1, IdempotencyKey: "grant", NowMs: now}); err != nil {
		t.Fatal(err)
	}
	in := webInput{owner: "u", agent: "a", gateway: "gw", provider: "brave", operation: "search", request: "r"}
	client := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"web":{"results":[]}}`))}, nil
	})}
	for i := range 2 {
		if _, e := in.execute(ctx, ledger, nil, now+int64(i), client, webEnv); e != nil {
			t.Fatal(e)
		}
	}
	if balance, err := ledger.ReadBalance(ctx, "u"); err != nil || math.Abs(balance-.99) > 1e-10 {
		t.Fatalf("balance=%v err=%v", balance, err)
	}
	if events, err := ledger.ListUsageEvents(ctx, usageledger.ListUsageEventsInput{Limit: 5}); err != nil || len(events.Events) != 1 || events.Events[0].Event["toolName"] != "brave_search" {
		t.Fatalf("usage events %v err %v", events, err)
	}
}
