package controller

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestCompensatedSharedRetryChain(t *testing.T) {
	failedRollback := func(id string, retryOf string) platformstate.OperationRecord {
		input := map[string]any{"uid": "u1"}
		if retryOf != "" {
			input["sharedRebuildRetryOf"] = retryOf
		}
		return platformstate.OperationRecord{
			ID:                    id,
			Status:                "failed",
			Input:                 input,
			SourceRuntimeRecovery: map[string]any{"sharedSourceRollback": "complete"},
		}
	}
	currentOp := func(id string, retryOf string) platformstate.OperationRecord {
		input := map[string]any{"uid": "u1"}
		if retryOf != "" {
			input["sharedRebuildRetryOf"] = retryOf
		}
		return platformstate.OperationRecord{
			ID:     id,
			Status: "running",
			Input:  input,
		}
	}
	alwaysValid := func(child, parent platformstate.OperationRecord) (bool, error) {
		return child.Input["sharedRebuildRetryOf"] == parent.ID, nil
	}

	t.Run("no retry returns empty set", func(t *testing.T) {
		op := currentOp("op-0", "")
		got, ok, err := compensatedSharedRetryChain(op, []platformstate.OperationRecord{op}, alwaysValid)
		if err != nil || !ok || len(got) != 0 {
			t.Fatalf("got (%v, %v, %v), want empty ok", got, ok, err)
		}
	})

	t.Run("multi-hop verified retry chain compensates every ancestor", func(t *testing.T) {
		op0 := failedRollback("placement-0", "")
		op1 := failedRollback("placement-1", "placement-0")
		op2 := currentOp("placement-2", "placement-1")
		unrelated := failedRollback("placement-other", "")
		history := []platformstate.OperationRecord{op0, op1, op2, unrelated}

		got, ok, err := compensatedSharedRetryChain(op2, history, alwaysValid)
		if err != nil || !ok {
			t.Fatalf("got (%v, %v, %v), want ok", got, ok, err)
		}
		if !got["placement-0"] || !got["placement-1"] || got["placement-other"] || len(got) != 2 {
			t.Fatalf("unexpected compensated set: %v", got)
		}
	})

	t.Run("rejects ancestor with saved config evidence", func(t *testing.T) {
		op0 := failedRollback("placement-0", "")
		op0.SourceRuntimeRecovery["expectedSystemConfigCommit"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		op1 := failedRollback("placement-1", "placement-0")
		op2 := currentOp("placement-2", "placement-1")
		if _, ok, err := compensatedSharedRetryChain(op2, []platformstate.OperationRecord{op0, op1, op2}, alwaysValid); err != nil || ok {
			t.Fatalf("expected rejection for saved ancestor, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("rejects ancestor with restore attempt or cutover", func(t *testing.T) {
		op0 := failedRollback("placement-0", "")
		op0.RestoreAttempt = map[string]any{"phase": "dispatched"}
		op1 := currentOp("placement-1", "placement-0")
		if _, ok, err := compensatedSharedRetryChain(op1, []platformstate.OperationRecord{op0, op1}, alwaysValid); err != nil || ok {
			t.Fatalf("expected rejection for restoreAttempt ancestor, got ok=%v err=%v", ok, err)
		}

		cutover := int64(100)
		op0Cut := failedRollback("placement-0", "")
		op0Cut.CutoverCommittedAt = &cutover
		if _, ok, err := compensatedSharedRetryChain(op1, []platformstate.OperationRecord{op0Cut, op1}, alwaysValid); err != nil || ok {
			t.Fatalf("expected rejection for cutover ancestor, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("rejects missing, unverified, or cyclic retry chain", func(t *testing.T) {
		op1 := failedRollback("placement-1", "placement-missing")
		op2 := currentOp("placement-2", "placement-1")
		if _, ok, err := compensatedSharedRetryChain(op2, []platformstate.OperationRecord{op1, op2}, alwaysValid); err != nil || ok {
			t.Fatalf("expected rejection for missing ancestor, got ok=%v err=%v", ok, err)
		}

		op0 := failedRollback("placement-0", "")
		op1Valid := failedRollback("placement-1", "placement-0")
		rejectRoot := func(child, parent platformstate.OperationRecord) (bool, error) {
			return parent.ID != "placement-0", nil
		}
		if _, ok, err := compensatedSharedRetryChain(op2, []platformstate.OperationRecord{op0, op1Valid, op2}, rejectRoot); err != nil || ok {
			t.Fatalf("expected rejection for unverified ancestor, got ok=%v err=%v", ok, err)
		}

		cycA := failedRollback("placement-a", "placement-b")
		cycB := failedRollback("placement-b", "placement-a")
		cycCur := currentOp("placement-c", "placement-a")
		if _, ok, err := compensatedSharedRetryChain(cycCur, []platformstate.OperationRecord{cycA, cycB, cycCur}, alwaysValid); err != nil || ok {
			t.Fatalf("expected rejection for cyclic chain, got ok=%v err=%v", ok, err)
		}
	})
}
