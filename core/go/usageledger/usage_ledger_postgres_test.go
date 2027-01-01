package usageledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func postgresLedger(t *testing.T, schema string) *PostgresUsageLedger {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	settings, err := platformstate.SettingsFromOS()
	if err != nil {
		t.Fatalf("SettingsFromOS: %v", err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-usageledger-test")
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		t.Fatalf("drop schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	ledger := NewPostgresUsageLedger(pool, schema)
	if err := ledger.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return ledger
}

func TestPostgresUsageLedgerEndToEnd(t *testing.T) {
	ledger := postgresLedger(t, "usage_ledger_go_test")
	ctx := t.Context()

	nowMs := int64(1_800_000_000_000)
	winStart := UsageWindowStartMs(nowMs)
	weekStart := WeekWindowStartMs(nowMs)

	adj1, err := ledger.AdjustBalance(ctx, AdjustBalanceInput{
		IdempotencyKey: "topup-1",
		OwnerUID:       "u-1",
		DeltaUsd:       25.5,
		NowMs:          nowMs,
	})
	if err != nil || !adj1.Applied || adj1.BalanceUsd != 25.5 {
		t.Fatalf("AdjustBalance 1: %+v err=%v", adj1, err)
	}
	adjDup, err := ledger.AdjustBalance(ctx, AdjustBalanceInput{
		IdempotencyKey: "topup-1",
		OwnerUID:       "u-1",
		DeltaUsd:       25.5,
		NowMs:          nowMs,
	})
	if err != nil || adjDup.Applied || adjDup.BalanceUsd != 25.5 {
		t.Fatalf("AdjustBalance dup: %+v err=%v", adjDup, err)
	}

	fb, err := ledger.UpsertFundedBudgetLedger(ctx, UpsertFundedBudgetInput{
		LedgerKey:   "grant-1",
		OwnerUID:    "u-1",
		Binding:     map[string]any{"program": "starter"},
		ExpiresAtMs: nowMs + 86_400_000,
		NowMs:       nowMs,
	})
	if err != nil || fb.LedgerKey != "grant-1" {
		t.Fatalf("UpsertFundedBudgetLedger: %+v err=%v", fb, err)
	}
	if _, err := ledger.UpsertFundedBudgetLedger(ctx, UpsertFundedBudgetInput{
		LedgerKey:   "grant-1",
		OwnerUID:    "u-2",
		Binding:     map[string]any{"program": "starter"},
		ExpiresAtMs: nowMs + 86_400_000,
		NowMs:       nowMs,
	}); err == nil {
		t.Fatalf("expected FundedBudgetConflictError")
	} else {
		var conflict *FundedBudgetConflictError
		if !errors.As(err, &conflict) || conflict.LedgerKey != "grant-1" {
			t.Fatalf("expected FundedBudgetConflictError for grant-1, got %T: %v", err, err)
		}
	}

	debitUID := "u-1"
	recorded, err := ledger.Record(ctx, UsageLedgerEntry{
		EventID:     "ev-1",
		OwnerKey:    "u-1",
		CreatedAt:   nowMs,
		ExpiresAt:   nowMs + 86_400_000,
		TotalTokens: 1500,
		CostUsd:     0.25,
		ChargeUsd:   0.5,
		Event: map[string]any{
			"totalTokens": 1500,
			"costUsd":     0.25,
			"chargeUsd":   0.5,
		},
		SpendPeriods: []SpendPeriodEntry{
			{Period: SpendPeriodWindow, StartMs: winStart},
			{Period: SpendPeriodWeek, StartMs: weekStart},
		},
		BalanceDebitOwnerUID: &debitUID,
		FundedBudget: &FundedBudgetCharge{
			LedgerKey:   "grant-1",
			OwnerUID:    "u-1",
			Binding:     map[string]any{"program": "starter"},
			ExpiresAtMs: nowMs + 86_400_000,
		},
	})
	if err != nil || !recorded {
		t.Fatalf("Record 1: recorded=%v err=%v", recorded, err)
	}
	recordedDup, err := ledger.Record(ctx, UsageLedgerEntry{
		EventID:     "ev-1",
		OwnerKey:    "u-1",
		CreatedAt:   nowMs,
		ExpiresAt:   nowMs + 86_400_000,
		TotalTokens: 1500,
		CostUsd:     0.25,
		ChargeUsd:   0.5,
		Event:       map[string]any{"totalTokens": 1500},
		SpendPeriods: []SpendPeriodEntry{
			{Period: SpendPeriodWindow, StartMs: winStart},
		},
	})
	if err != nil || recordedDup {
		t.Fatalf("Record dup: recorded=%v err=%v", recordedDup, err)
	}

	if _, err := ledger.WriteOwnerGrant(ctx, "u-1", map[string]any{"rail": "house"}, nowMs); err != nil {
		t.Fatalf("WriteOwnerGrant: %v", err)
	}
	grant, err := ledger.ReadOwnerGrant(ctx, "u-1")
	if err != nil || grant == nil || grant.Grant["rail"] != "house" {
		t.Fatalf("ReadOwnerGrant: %+v err=%v", grant, err)
	}
	deleted, err := ledger.DeleteOwnerGrant(ctx, "u-1")
	if err != nil || !deleted {
		t.Fatalf("DeleteOwnerGrant: deleted=%v err=%v", deleted, err)
	}

	reqCount, err := ledger.ReserveRequest(ctx, "u-1", RateWindowStartMs(nowMs))
	if err != nil || reqCount != 1 {
		t.Fatalf("ReserveRequest: count=%d err=%v", reqCount, err)
	}

	evList, err := ledger.ListUsageEvents(ctx, ListUsageEventsInput{AfterSeq: 0, Limit: 10})
	if err != nil || len(evList.Events) != 1 || evList.Events[0].EventID != "ev-1" {
		t.Fatalf("ListUsageEvents: %+v err=%v", evList, err)
	}

	summary, err := ledger.ReadOwnerUsageSummary(ctx, "u-1", nowMs)
	if err != nil || summary.BalanceUsd != 25.0 || summary.Window.TotalTokens != 1500 || summary.Lifetime.RequestCount != 1 || len(summary.ActiveFundedBudgets) != 1 {
		t.Fatalf("ReadOwnerUsageSummary: %+v err=%v", summary, err)
	}
}

func TestPostgresConcurrentChargesAreEachCountedOnce(t *testing.T) {
	ledger := postgresLedger(t, "usage_ledger_concurrency_test")
	ctx := t.Context()
	const nowMs, calls = int64(1_800_000_000_000), 24
	owner := "u-1"
	budget := UpsertFundedBudgetInput{LedgerKey: "grant-1", OwnerUID: owner, Binding: map[string]any{"program": "starter"}, ExpiresAtMs: nowMs + 86_400_000, NowMs: nowMs}
	if _, err := ledger.UpsertFundedBudgetLedger(ctx, budget); err != nil {
		t.Fatal(err)
	}
	var applied atomic.Int32
	counts := make([]int, calls)
	var group sync.WaitGroup
	for i := range calls * 2 {
		group.Go(func() {
			event := i % calls
			ok, err := ledger.Record(ctx, UsageLedgerEntry{
				EventID: fmt.Sprint("call-", event), OwnerKey: owner, CreatedAt: nowMs, ExpiresAt: nowMs + 1000, TotalTokens: 10, CostUsd: 0.25, ChargeUsd: 0.5, Event: map[string]any{},
				SpendPeriods:         []SpendPeriodEntry{{Period: SpendPeriodWindow, StartMs: UsageWindowStartMs(nowMs)}},
				BalanceDebitOwnerUID: &owner,
				FundedBudget:         &FundedBudgetCharge{LedgerKey: budget.LedgerKey, OwnerUID: owner, Binding: budget.Binding, ExpiresAtMs: budget.ExpiresAtMs},
			})
			if err != nil {
				t.Error(err)
			}
			if ok {
				applied.Add(1)
			}
			if i < calls {
				if counts[i], err = ledger.ReserveRequest(ctx, owner, RateWindowStartMs(nowMs)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()
	slices.Sort(counts)
	if applied.Load() != calls || counts[0] != 1 || counts[calls-1] != calls || len(slices.Compact(counts)) != calls {
		t.Fatalf("applied %d of %d calls, reservations %v", applied.Load(), calls, counts)
	}
	spend, err := ledger.ReadSpend(ctx, owner, SpendPeriodWindow, UsageWindowStartMs(nowMs))
	if err != nil {
		t.Fatal(err)
	}
	funded, err := ledger.ReadFundedBudgetLedger(ctx, budget.LedgerKey)
	if err != nil {
		t.Fatal(err)
	}
	balance, err := ledger.ReadBalance(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if spend.RequestCount != calls || spend.ChargeUsd != calls*0.5 || funded.RequestCount != calls || funded.ChargeUsd != calls*0.5 || balance != -calls*0.5 {
		t.Fatalf("spend %+v, funded %+v, balance %v", spend, funded, balance)
	}
}

func TestPostgresRecordsBoundaryAmounts(t *testing.T) {
	ledger := postgresLedger(t, "usage_ledger_boundary_test")
	ctx := t.Context()
	budget := fundedEntry().FundedBudget
	if _, err := ledger.UpsertFundedBudgetLedger(ctx, UpsertFundedBudgetInput{LedgerKey: budget.LedgerKey, OwnerUID: budget.OwnerUID, Binding: budget.Binding, ExpiresAtMs: budget.ExpiresAtMs}); err != nil {
		t.Fatal(err)
	}
	record := func(event string, tokens int64, amount float64) error {
		t.Helper()
		entry := fundedEntry()
		entry.EventID, entry.TotalTokens, entry.CostUsd, entry.ChargeUsd = event, tokens, amount, amount
		recorded, err := ledger.Record(ctx, entry)
		if recorded != (err == nil) {
			t.Fatalf("%s recorded %t with error %v", event, recorded, err)
		}
		return err
	}
	check := func(requests, tokens int64, amount float64) {
		t.Helper()
		want := SpendTotals{RequestCount: requests, TotalTokens: tokens, CostUsd: amount, ChargeUsd: amount}
		for _, period := range []SpendPeriod{SpendPeriodWindow, SpendPeriodWeek} {
			if got, err := ledger.ReadSpend(ctx, "u-1", period, 0); err != nil || got != want {
				t.Fatalf("%s spend %+v, want %+v: %v", period, got, want, err)
			}
		}
		funded, err := ledger.ReadFundedBudgetLedger(ctx, budget.LedgerKey)
		if err != nil || funded.RequestCount != requests || funded.TotalTokens != tokens || funded.ChargeUsd != amount {
			t.Fatalf("funded %+v, want %+v: %v", funded, want, err)
		}
		if balance, err := ledger.ReadBalance(ctx, "u-1"); err != nil || balance != -amount {
			t.Fatalf("balance %v, want %v: %v", balance, -amount, err)
		}
	}
	for _, zero := range []float64{0, math.Copysign(0, -1)} {
		if err := record(fmt.Sprint("zero ", zero), 0, zero); err != nil {
			t.Fatal(err)
		}
	}
	check(2, 0, 0)
	if err := record("largest", math.MaxInt64, math.MaxFloat64); err != nil {
		t.Fatal(err)
	}
	check(3, math.MaxInt64, math.MaxFloat64)
	// A total that no longer fits refuses the whole entry rather than wrapping.
	if record("token overflow", 1, 0) == nil || record("amount overflow", 0, math.MaxFloat64) == nil {
		t.Fatal("recorded an entry beyond the largest total")
	}
	check(3, math.MaxInt64, math.MaxFloat64)
	events, err := ledger.ListUsageEvents(ctx, ListUsageEventsInput{Limit: 10})
	if err != nil || len(events.Events) != 3 {
		t.Fatalf("events %+v: %v", events, err)
	}
}

func TestPostgresUpgradeResetFloor(t *testing.T) {
	ctx := t.Context()
	l := postgresLedger(t, "usage_ledger_upgrade")
	if _, e := l.pool.Exec(ctx, "ALTER TABLE "+l.tables.fundedBudgets+" DROP COLUMN reset_floor_usd; INSERT INTO "+l.tables.fundedBudgets+" (ledger_key,owner_uid,binding,charge_usd,updated_at,expires_at) VALUES ('offer','u1','{}',1.25,1,2)"); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e := l.EnsureSchema(ctx); e != nil {
			t.Fatal(e)
		}
		row, e := l.ReadFundedBudgetLedger(ctx, "offer")
		if e != nil || row == nil || row.ResetFloorUsd != 0 || row.ChargeUsd != 1.25 {
			t.Fatal(row, e)
		}
	}
}
