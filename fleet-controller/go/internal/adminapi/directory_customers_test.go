package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

func TestDirectoryStanding(t *testing.T) {
	const grant = `{"rail":"spend_window","limits":{"spendWeekUsd":21,"spendWindowUsd":1.5},"policy":{"houseFallback":true}}`
	const credits = `{"rail":"prepaid_balance"}`
	const budget = `{"rail":"funded_budget","fundedBudget":{"ledgerKey":"a","ledgerBinding":{},"ownerUid":"u","capUsd":1,"hardCapUsd":10,"expiresAtMs":3000,"unlockSchedule":[{"atMs":1000,"capUsd":3},{"atMs":2000,"capUsd":5}]}}`
	used := 3.0
	for _, tc := range []struct {
		name               string
		obs                directoryObservation
		meter              string
		reason             any
		blocked, attention bool
	}{
		{"active", directoryObservation{active: true, rawGrant: []byte(grant), week: 22}, "owner_credential", nil, false, false},
		{"inactive", directoryObservation{rawGrant: []byte(grant), week: 10.5, window: 1.5}, "spend_windows", "window_exhausted", false, false},
		{"80 percent", directoryObservation{rawGrant: []byte(grant), week: 16.8}, "spend_windows", nil, false, true},
		{"no grant", directoryObservation{}, "unavailable", nil, false, true},
		{"malformed", directoryObservation{rawGrant: []byte("invalid")}, "unavailable", nil, false, true},
		{"prepaid", directoryObservation{rawGrant: []byte(credits), balance: 4.12}, "balance", nil, false, false},
		{"no balance", directoryObservation{rawGrant: []byte(credits)}, "balance", "balance_exhausted", true, true},
		{"missing binding", directoryObservation{uid: "u", rawGrant: []byte(budget)}, "funded_budget_unavailable", "funded_budget_unavailable", true, true},
		{"other owner", directoryObservation{uid: "other", rawGrant: []byte(budget), funded: &used}, "funded_budget_unavailable", "funded_budget_unavailable", true, true},
		{"restored allowance", directoryObservation{uid: "u", rawGrant: []byte(budget), funded: &used, resetFloor: 6}, "funded_budget", nil, false, false},
		{"waiting", directoryObservation{uid: "u", rawGrant: []byte(budget), funded: &used}, "funded_budget", "funded_budget_waiting", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.obs.standing(1200, true)
			if got.Meter["kind"] != tc.meter || got.Throttle.Reason != tc.reason || got.Throttle.Blocked != tc.blocked || got.NeedsAttention != tc.attention {
				t.Fatalf("%+v", got)
			}
		})
	}
	if got := (directoryObservation{}).standing(1200, false); got.Meter["cause"] != "no_usage_ledger" || got.NeedsAttention {
		t.Fatal(got)
	}
	r := directoryIdentity(platformstate.PlatformUserRecord{UID: "u", AccountLifecycle: &platformstate.AccountLifecycle{Status: "deletion_scheduled"}}, platformstate.UserAccountRecord{Email: "someone@example.test"})
	if r.DisplayName != "someone" || r.AccountLifecycleStatus != "deletion_scheduled" || r.ProvisioningStatus != nil || r.CreatedAt != nil {
		t.Fatal(r)
	}
}

func TestDirectoryPercentAgreesWithTheExactLimit(t *testing.T) {
	const windows = `{"rail":"spend_window","limits":{"spendWeekUsd":20,"spendWindowUsd":20},"policy":{"houseFallback":true}}`
	const budget = `{"rail":"funded_budget","fundedBudget":{"ledgerKey":"a","ledgerBinding":{},"ownerUid":"u","capUsd":20,"hardCapUsd":40,"expiresAtMs":3000}}`
	for _, tc := range []struct {
		used, percent float64
		attention     bool
		limited       bool
	}{
		{9.99, 49, false, false},
		{11.6, 58, false, false},
		{15.99, 79, false, false},
		{16, 80, true, false},
		{19.9, 99, true, false},
		{math.Nextafter(20, 0), 99, true, false},
		{20, 100, true, true},
		{25, 100, true, true},
	} {
		got := directoryObservation{rawGrant: []byte(windows), week: tc.used, window: tc.used}.standing(1200, true)
		week, window := got.Meter["week"].(map[string]any)["percentUsed"], got.Meter["window"].(map[string]any)["percentUsed"]
		if week != tc.percent || window != tc.percent || got.NeedsAttention != tc.attention || got.Throttle.Degraded != tc.limited {
			t.Errorf("spend %v of a limit of 20: week %v%%, window %v%%, attention %v, throttle %+v; want %+v", tc.used, week, window, got.NeedsAttention, got.Throttle, tc)
		}
		got = directoryObservation{uid: "u", rawGrant: []byte(budget), funded: &tc.used}.standing(1200, true)
		if got.Meter["percentUsed"] != tc.percent || got.NeedsAttention != tc.attention || got.Throttle.Blocked != tc.limited {
			t.Errorf("spend %v of a budget of 20: %v%%, attention %v, throttle %+v; want %+v", tc.used, got.Meter["percentUsed"], got.NeedsAttention, got.Throttle, tc)
		}
	}
}

func TestPostgresAdminDirectory(t *testing.T) {
	db := postgresStore(t)
	pool, schema := db.Pool(), db.Schema()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ledger := usageledger.NewPostgresUsageLedger(pool, schema)
	const now int64 = 1795006800000
	type obj = map[string]any
	for i, uid := range []string{"alice", "bob"} {
		at := now + int64(i)
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: uid, CreatedAt: at, ProvisioningStartedAt: at}))
		check(db.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: uid, Name: "user-" + uid, Email: uid + "@example.test", CreatedAt: at}))
		_, err := ledger.WriteOwnerGrant(ctx, uid, obj{"rail": "spend_window", "limits": obj{"spendWeekUsd": 10, "spendWindowUsd": 2}, "policy": obj{"houseFallback": false}}, now)
		check(err)
		status := "needs_reauth"
		if i == 1 {
			status = "active"
		}
		check(db.Secrets.PutModelCredential(ctx, platformstate.ModelCredentialRecord{UID: uid, Provider: "test", Mode: "api_key", Active: i == 1, Status: status, ReasonCode: "fixture", SecretName: "private-reference", AddedAt: at}))
	}
	_, err := ledger.Record(ctx, usageledger.UsageLedgerEntry{EventID: "one", OwnerKey: "alice", CreatedAt: now, ExpiresAt: now + 86400000,
		Event: obj{"totalTokens": 81, "costUsd": 1.25, "chargeUsd": 2.75, "model": "synthetic"}, TotalTokens: 81, CostUsd: 1.25, ChargeUsd: 2.75,
		SpendPeriods: []usageledger.SpendPeriodEntry{{Period: usageledger.SpendPeriodWeek, StartMs: usageledger.WeekWindowStartMs(now)}, {Period: usageledger.SpendPeriodWindow, StartMs: usageledger.UsageWindowStartMs(now)}}})
	check(err)
	srv := NewServer(ServerDeps{Store: db, UsageLedger: ledger, Now: func() time.Time { return time.UnixMilli(now) }, Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
		return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
	}}})
	defer srv.Shutdown(ctx)
	get := func(path string, code int) obj {
		t.Helper()
		if path != "/user-archives" {
			path = "/users" + path
		}
		req := httptest.NewRequest("GET", "/api/admin"+path, nil)
		req.Header.Set("Authorization", "Bearer fixture")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatalf("%s got %d %s", path, rec.Code, rec.Body.String())
		}
		for _, field := range []string{"private-reference", "secretName", "keyHash"} {
			if strings.Contains(rec.Body.String(), field) {
				t.Fatal("unexpected credential metadata")
			}
		}
		var data obj
		check(json.Unmarshal(rec.Body.Bytes(), &data))
		return data
	}
	page := get("?pageSize=1", 200)
	first := page["items"].([]any)[0].(obj)
	if page["nextCursor"] != "bob" || first["username"] != "user-bob" || first["byotActive"] != true || first["spend"].(obj)["meter"].(obj)["kind"] != "owner_credential" {
		t.Fatal(page)
	}
	for _, q := range []string{"?cursor=bob", "?search=USER-AL", "?byot=off", "?throttle=throttled", "?sort=lastActive&pageSize=1"} {
		items := get(q, 200)["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("%s %v", q, items)
		}
		row := items[0].(obj)
		s := row["spend"].(obj)
		week := s["meter"].(obj)["week"].(obj)
		if row["uid"] != "alice" || row["accountLifecycleStatus"] != "active" || row["byotActive"] != false || row["costUsd"] != 1.25 || row["brokerTotalTokens"] != 81.0 || row["lastActive"] != directoryTime(now) || week["usedUsd"] != 2.75 || week["limitUsd"] != 10.0 || s["throttle"].(obj)["blocked"] != true || s["needsAttention"] != true {
			t.Fatal(row)
		}
	}
	get("?cursor=gone", 400)
	get("?throttle=warning", 400)
	if items := get("?search=absent", 200)["items"].([]any); len(items) != 0 {
		t.Fatal(items)
	}
	stats := get("/stats", 200)
	if stats["totalCostUsd"] != 1.25 || stats["needsAttention"] != 1.0 || stats["totalUsers"] != 2.0 || stats["mrrUsd"] != nil {
		t.Fatal(stats)
	}
	detail := get("/alice", 200)
	if detail["summary"].(obj)["costUsd"] != 1.25 || detail["modelCredential"].(obj)["active"] != false || detail["accountLifecycle"].(obj)["status"] != "active" || detail["placement"].(obj)["managedBy"] != "cowboy" {
		t.Fatal(detail)
	}

	if detail["usageLogs"].([]any)[0].(obj)["costUsd"] != 1.25 || detail["modelCosts"].(obj)["synthetic"].(obj)["tokens"] != 81.0 {
		t.Fatal(detail)
	}
	_, err = db.Jobs.CreateArchive(ctx, now, obj{
		"environment": "private-reference", "gatewayClass": "builder", "totals": obj{"costUsd": 4.25, "requestCount": 42},
		"accountCreatedMonth": "private-reference", "deletionRequestedMonth": "2026-12",
		"cleanupOutcomeCodes": []any{"verified_erasure", "private-reference"},
		"models":              []any{obj{"provider": "anthropic", "model": "sonnet"}, obj{"provider": "anthropic", "model": "private-reference"}},
	})
	check(err)
	archive := get("/user-archives", 200)
	item := archive["archives"].([]any)[0].(obj)
	if archive["summary"].(obj)["totalCostUsd"] != 4.25 || item["environment"] != "unknown" || len(item["models"].([]any)) != 1 || item["gatewayClass"] != "isolated" {
		t.Fatal(archive)
	}

	binding := obj{"campaign": "one"}
	_, err = ledger.UpsertFundedBudgetLedger(ctx, usageledger.UpsertFundedBudgetInput{OwnerUID: "alice", LedgerKey: "award", Binding: binding, NowMs: now, ExpiresAtMs: now + 10000})
	check(err)
	_, err = ledger.Record(ctx, usageledger.UsageLedgerEntry{EventID: "two", OwnerKey: "alice", CreatedAt: now, ExpiresAt: now + 86400000,
		Event: obj{"totalTokens": 10, "costUsd": 0.25, "chargeUsd": 0.45, "model": "synthetic",
			"countsTowardSpendWindow": false, "degraded": true, "brokerTokenSecretName": "agent-model-token-canary",
			"providerKeySecretName": "private-reference", "brokerTokenHash": "private-reference",
			"usage":         obj{"inputTokens": 1, "outputTokens": 2, "cacheReadInputTokens": 3, "cacheCreationInputTokens": 4},
			"costBreakdown": obj{"input": 0.03125, "output": 0.0625, "cacheRead": 0.03125, "cacheWrite": 0.125}}, TotalTokens: 10, CostUsd: 0.25, ChargeUsd: 0.45,
		FundedBudget: &usageledger.FundedBudgetCharge{LedgerKey: "award", OwnerUID: "alice", Binding: binding, ExpiresAtMs: now + 10000}})
	check(err)
	for _, tc := range []struct{ campaign, kind string }{{"other", "funded_budget_unavailable"}, {"one", "funded_budget"}} {
		_, err = ledger.WriteOwnerGrant(ctx, "alice", obj{"rail": "funded_budget", "fundedBudget": obj{"ownerUid": "alice", "ledgerKey": "award",
			"ledgerBinding": obj{"campaign": tc.campaign}, "expiresAtMs": now + 1000, "capUsd": 1, "hardCapUsd": 2}}, now)
		check(err)
		got := get("?search=alice", 200)["items"].([]any)[0].(obj)["spend"].(obj)["meter"].(obj)
		if got["kind"] != tc.kind || tc.campaign == "one" && got["usedUsd"] != 0.45 {
			t.Fatal(got)
		}
	}

	// The PWA maps all three arrays directly, including for owners with no traffic.
	const path = "/alice/broker-diagnostics"
	empty := get("/bob/broker-diagnostics", 200)
	if !reflect.DeepEqual(empty, obj{
		"windows": []any{}, "days": []any{}, "recentCalls": []any{},
		"decomposition": obj{"input": 0.0, "output": 0.0, "cacheRead": 0.0, "cacheWrite": 0.0},
	}) {
		t.Fatal(empty)
	}

	// The previous spend window stays visible even with a one-day event lookback.
	start := usageledger.UsageWindowStartMs(now)
	for i, hours := range []int64{28, 48, 31 * 24} {
		at := start - hours*time.Hour.Milliseconds()
		_, err := ledger.Record(ctx, usageledger.UsageLedgerEntry{EventID: fmt.Sprintf("past-%d", i), OwnerKey: "alice", CreatedAt: at, ExpiresAt: now + 86400000,
			Event: obj{"model": "older", "totalTokens": 7, "costUsd": 0.5}, TotalTokens: 7, CostUsd: 0.5})
		check(err)
	}
	data := get(path+"?days=1", 200)
	if !reflect.DeepEqual(data["windows"], []any{
		obj{"windowStartMs": float64(start), "requestCount": 1.0, "totalTokens": 81.0, "costUsd": 1.25},
		obj{"windowStartMs": float64(start - 28*time.Hour.Milliseconds()), "requestCount": 1.0, "totalTokens": 7.0, "costUsd": 0.5},
	}) {
		t.Fatal(data["windows"])
	}
	if !reflect.DeepEqual(data["days"], []any{obj{
		"date": time.UnixMilli(now).UTC().Format(time.DateOnly), "model": "synthetic", "requestCount": 2.0,
		"totalTokens": 91.0, "costUsd": 1.5, "cacheWriteUsd": 0.125,
	}}) || !reflect.DeepEqual(data["decomposition"], obj{"input": 0.03125, "output": 0.0625, "cacheRead": 0.03125, "cacheWrite": 0.125}) {
		t.Fatal(data)
	}
	calls := get(path+"?days=14", 200)["recentCalls"].([]any)
	if len(calls) != 4 || calls[2].(obj)["model"] != "older" || calls[1].(obj)["cacheReadTokens"] != 0.0 || calls[1].(obj)["brokerTokenSecretName"] != nil {
		t.Fatal(calls)
	}
	if !reflect.DeepEqual(calls[0], obj{
		"at": float64(now), "model": "synthetic", "costUsd": 0.25, "brokerTokenSecretName": "agent-model-token-canary",
		"degraded": true, "inputTokens": 1.0, "outputTokens": 2.0, "cacheReadTokens": 3.0, "cacheWriteTokens": 4.0,
	}) {
		t.Fatal(calls[0])
	}
	// Only the recent-call list is bounded. Insert timestamp ties in reverse
	// chronological order so newer calls have smaller sequence numbers.
	_, err = pool.Exec(ctx, "INSERT INTO "+schema+`.model_broker_usage_events(event_id,owner_key,created_at,expires_at,event)
		SELECT 'bulk-'||i,'bob',$1::bigint-(i-1)/2,$1::bigint+86400000,
		       jsonb_build_object('totalTokens',1,'costUsd',0.5,'costBreakdown',jsonb_build_object('input',0.5),
		                          'usage',jsonb_build_object('inputTokens',i))
		FROM generate_series(1,20001) i ORDER BY i`, now)
	check(err)
	bulk := get("/bob/broker-diagnostics", 200)
	daily := bulk["days"].([]any)
	if len(daily) != 1 || daily[0].(obj)["requestCount"] != 20001.0 || daily[0].(obj)["totalTokens"] != 20001.0 ||
		daily[0].(obj)["costUsd"] != 10000.5 || bulk["decomposition"].(obj)["input"] != 10000.5 {
		t.Fatalf("truncated diagnostics: days=%v breakdown=%v", daily, bulk["decomposition"])
	}
	calls = bulk["recentCalls"].([]any)
	if len(calls) != 25 {
		t.Fatalf("got %d recent calls", len(calls))
	}
	for i, raw := range calls {
		call := raw.(obj)
		// For each timestamp the later insert must come first: 2, 1, 4, 3, ...
		if call["at"] != float64(now-int64(i/2)) || call["inputTokens"] != float64(2*(i/2+1)-i%2) || call["model"] != "unknown" {
			t.Fatalf("call %d out of order: %v", i, call)
		}
	}
}
