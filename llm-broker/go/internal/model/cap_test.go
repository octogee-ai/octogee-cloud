package model

import "testing"

func TestUnscheduledCapIncrease(t *testing.T) {
	next := int64(200)
	budget := FundedBudget{CapUsd: 4, HardCapUsd: 8, NextCapIncreaseAtMs: &next, ExpiresAtMs: 300}
	if cap, at := budget.Cap(100, 6); cap != 6 || at == nil || *at != next {
		t.Fatalf("expected pending increase at %d with partial reset, got %v %v", next, cap, at)
	}
	if cap, at := budget.Cap(100, 8); cap != 8 || at != nil {
		t.Fatalf("expected no increase at hard cap, got %v %v", cap, at)
	}
}
