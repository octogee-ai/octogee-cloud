package usageledger

import (
	"errors"
	"testing"
)

func TestWindowStartMath(t *testing.T) {
	now := int64(1_800_000_123_456)
	win := UsageWindowStartMs(now)
	if win%ModelBrokerUsageWindowMs != 0 || win > now || now-win >= ModelBrokerUsageWindowMs {
		t.Fatalf("unexpected usage window start: %d for %d", win, now)
	}
	wk := WeekWindowStartMs(now)
	if wk%ModelBrokerWeekWindowMs != 0 || wk > now || now-wk >= ModelBrokerWeekWindowMs {
		t.Fatalf("unexpected week window start: %d for %d", wk, now)
	}
	rt := RateWindowStartMs(now)
	if rt%ModelBrokerRateWindowMs != 0 || rt > now || now-rt >= ModelBrokerRateWindowMs {
		t.Fatalf("unexpected rate window start: %d for %d", rt, now)
	}
}

func TestValidationAndErrors(t *testing.T) {
	if err := validateEntry(UsageLedgerEntry{}); err == nil {
		t.Fatalf("expected validation error for empty entry")
	}
	conflict := &FundedBudgetConflictError{LedgerKey: "budget-1"}
	var target *FundedBudgetConflictError
	if !errors.As(conflict, &target) || target.LedgerKey != "budget-1" {
		t.Fatalf("unexpected conflict error: %v", conflict)
	}
}
