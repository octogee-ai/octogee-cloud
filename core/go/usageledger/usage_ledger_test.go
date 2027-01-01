package usageledger

import (
	"math"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWindowStartMath(t *testing.T) {
	for name, window := range map[string]struct {
		start            func(int64) int64
		exported, length int64
	}{
		"usage": {UsageWindowStartMs, ModelBrokerUsageWindowMs, 4 * 60 * 60 * 1000},
		"week":  {WeekWindowStartMs, ModelBrokerWeekWindowMs, 7 * 24 * 60 * 60 * 1000},
		"rate":  {RateWindowStartMs, ModelBrokerRateWindowMs, 60 * 1000},
	} {
		if window.exported != window.length {
			t.Errorf("%s window is exported as %d ms, want %d", name, window.exported, window.length)
		}
		for _, at := range []struct{ now, want int64 }{
			{0, 0}, {window.length - 1, 0}, {window.length, window.length}, {window.length + 1, window.length},
			{3000*window.length - 1, 2999 * window.length}, {3000 * window.length, 3000 * window.length},
			{1_800_000_123_456, 1_800_000_123_456 - 1_800_000_123_456%window.length},
		} {
			if got := window.start(at.now); got != at.want {
				t.Errorf("%s window at %d starts at %d, want %d", name, at.now, got, at.want)
			}
		}
	}
}

func fundedEntry() UsageLedgerEntry {
	owner := "u-1"
	return UsageLedgerEntry{
		EventID: "ev-1", OwnerKey: owner, CreatedAt: 1000, ExpiresAt: 2000, Event: map[string]any{},
		TotalTokens: 10, CostUsd: 0.25, ChargeUsd: 0.5,
		SpendPeriods:         []SpendPeriodEntry{{Period: SpendPeriodWindow, StartMs: 0}, {Period: SpendPeriodWeek, StartMs: 0}},
		BalanceDebitOwnerUID: &owner,
		FundedBudget:         &FundedBudgetCharge{LedgerKey: "grant-1", OwnerUID: owner, Binding: map[string]any{"program": "starter"}, ExpiresAtMs: 3000},
	}
}

func TestRecordRefusesInvalidEntry(t *testing.T) {
	// No server listens here, so an entry that passes validation reports a connection error instead.
	pool, err := pgxpool.New(t.Context(), "postgres://127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ledger := NewPostgresUsageLedger(pool)
	empty := ""
	for _, tc := range []struct {
		field  string
		change func(*UsageLedgerEntry)
	}{
		{"event id", func(e *UsageLedgerEntry) { *e = UsageLedgerEntry{} }},
		{"event id", func(e *UsageLedgerEntry) { e.EventID = "" }},
		{"owner key", func(e *UsageLedgerEntry) { e.OwnerKey = "" }},
		{"creation time", func(e *UsageLedgerEntry) { e.CreatedAt = -1 }},
		{"expiry", func(e *UsageLedgerEntry) { e.ExpiresAt = -1 }},
		{"token count", func(e *UsageLedgerEntry) { e.TotalTokens = -1 }},
		{"token count", func(e *UsageLedgerEntry) { e.TotalTokens = math.MinInt64 }},
		{"cost", func(e *UsageLedgerEntry) { e.CostUsd = -math.SmallestNonzeroFloat64 }},
		{"cost", func(e *UsageLedgerEntry) { e.CostUsd = math.NaN() }},
		{"cost", func(e *UsageLedgerEntry) { e.CostUsd = math.Inf(1) }},
		{"charge", func(e *UsageLedgerEntry) { e.ChargeUsd = -math.SmallestNonzeroFloat64 }},
		{"charge", func(e *UsageLedgerEntry) { e.ChargeUsd = math.NaN() }},
		{"charge", func(e *UsageLedgerEntry) { e.ChargeUsd = math.Inf(1) }},
		{"charge", func(e *UsageLedgerEntry) { e.ChargeUsd = math.Inf(-1) }},
		{"event", func(e *UsageLedgerEntry) { e.Event = nil }},
		{"spend period", func(e *UsageLedgerEntry) { e.SpendPeriods[1].Period = "month" }},
		{"spend period start", func(e *UsageLedgerEntry) { e.SpendPeriods[1].StartMs = -1 }},
		{"balance debit owner uid", func(e *UsageLedgerEntry) { e.BalanceDebitOwnerUID = &empty }},
		{"funded budget ledger key", func(e *UsageLedgerEntry) { e.FundedBudget.LedgerKey = "" }},
		{"funded budget owner uid", func(e *UsageLedgerEntry) { e.FundedBudget.OwnerUID = "" }},
		{"binding", func(e *UsageLedgerEntry) { e.FundedBudget.Binding = nil }},
		{"binding", func(e *UsageLedgerEntry) { e.FundedBudget.Binding["limit"] = math.NaN() }},
		{"binding", func(e *UsageLedgerEntry) { e.FundedBudget.Binding["nested"] = map[string]any{} }},
		{"funded budget expiry", func(e *UsageLedgerEntry) { e.FundedBudget.ExpiresAtMs = -1 }},
	} {
		entry := fundedEntry()
		tc.change(&entry)
		recorded, err := ledger.Record(t.Context(), entry)
		if want := "model broker usage entry has an invalid " + tc.field; recorded || err == nil || err.Error() != want {
			t.Errorf("recorded %t with error %v, want %q", recorded, err, want)
		}
	}
}
