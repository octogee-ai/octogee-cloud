package usageledger

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresUsageLedgerEndToEnd(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromOS()
	if err != nil {
		t.Fatalf("SettingsFromOS: %v", err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-usageledger-test")
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	const schema = "usage_ledger_go_test"
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		t.Fatalf("drop schema: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	}()

	ledger := NewPostgresUsageLedger(pool, schema)
	if err := ledger.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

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
		if !errors.As(err, &conflict) {
			t.Fatalf("expected FundedBudgetConflictError, got %T", err)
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
