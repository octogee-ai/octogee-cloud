package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestConcurrentSharedPairMoveSelection(t *testing.T) {
	sharedMove := func(id, uid, from, to string, created int64) platformstate.OperationRecord {
		gw := to
		u := uid
		return platformstate.OperationRecord{
			ID:        id,
			Kind:      "migrate-user",
			Status:    "pending",
			CreatedAt: created,
			GatewayID: &gw,
			InputUID:  &u,
			Input: map[string]any{
				"uid":           uid,
				"userSlug":      uid,
				"fromGatewayId": from,
				"toGatewayId":   to,
				"source":        "continuous-placement-policy",
			},
		}
	}
	idsOf := func(ops []platformstate.OperationRecord) []string {
		out := make([]string, len(ops))
		for i, op := range ops {
			out[i] = op.ID
		}
		return out
	}

	t.Run("selects up to four concurrent moves on same shared pair and blocks gateway exclusive ops", func(t *testing.T) {
		ops := []platformstate.OperationRecord{
			sharedMove("m1", "u1", "shared-a", "shared-b", 10),
			sharedMove("m2", "u2", "shared-a", "shared-b", 20),
			sharedMove("m3", "u3", "shared-a", "shared-b", 30),
			sharedMove("m4", "u4", "shared-a", "shared-b", 40),
			sharedMove("m5", "u5", "shared-a", "shared-b", 50),
			{ID: "retire-a", Kind: "retire-gateway", Status: "pending", CreatedAt: 60, Input: map[string]any{"gatewayId": "shared-a"}},
			{ID: "rollout-b", Kind: "rollout", Status: "pending", CreatedAt: 70, Input: map[string]any{"gatewayId": "shared-b"}},
		}
		got := idsOf(selectOperations(ops, 1000))
		want := []string{"m1", "m2", "m3", "m4"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("blocks shared moves behind rollout or retire on shared gateway", func(t *testing.T) {
		for _, exclusive := range []platformstate.OperationRecord{
			{ID: "retire-a", Kind: "retire-gateway", Status: "pending", CreatedAt: 5, Input: map[string]any{"gatewayId": "shared-a"}},
			{ID: "rollout-a", Kind: "rollout", Status: "running", CreatedAt: 5, Input: map[string]any{"gatewayId": "shared-a"}},
			{ID: "rollout-b", Kind: "rollout", Status: "pending", CreatedAt: 5, Input: map[string]any{"gatewayId": "shared-b"}},
		} {
			ops := []platformstate.OperationRecord{
				exclusive,
				sharedMove("m1", "u1", "shared-a", "shared-b", 10),
				sharedMove("m2", "u2", "shared-a", "shared-b", 20),
			}
			got := idsOf(selectOperations(ops, 1000))
			if !slices.Equal(got, []string{exclusive.ID}) {
				t.Fatalf("%s: got %v, want [%s]", exclusive.ID, got, exclusive.ID)
			}
		}
	})

	t.Run("locks same user exclusively across shared moves", func(t *testing.T) {
		ops := []platformstate.OperationRecord{
			sharedMove("m1", "u1", "shared-a", "shared-b", 10),
			sharedMove("m2", "u1", "shared-a", "shared-c", 20),
			sharedMove("m3", "u2", "shared-a", "shared-b", 30),
		}
		got := idsOf(selectOperations(ops, 1000))
		want := []string{"m1", "m3"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("keeps isolated gateway activations exclusive", func(t *testing.T) {
		activation := func(id, uid, to string, created int64) platformstate.OperationRecord {
			gw, u := to, uid
			return platformstate.OperationRecord{
				ID:        id,
				Kind:      "migrate-user",
				Status:    "pending",
				CreatedAt: created,
				GatewayID: &gw,
				InputUID:  &u,
				Input: map[string]any{
					"uid":           uid,
					"userSlug":      uid,
					"fromGatewayId": "shared-a",
					"toGatewayId":   to,
					"source":        "builder-activation-lease",
				},
			}
		}
		ops := []platformstate.OperationRecord{
			activation("a1", "u1", "gw-u1", 10),
			activation("a2", "u2", "gw-u2", 20),
		}
		got := idsOf(selectOperations(ops, 1000))
		if !slices.Equal(got, []string{"a1"}) {
			t.Fatalf("got %v, want [a1]", got)
		}
	})

	t.Run("counts running shared move once and preserves cap", func(t *testing.T) {
		later := int64(5000)
		running := sharedMove("m1", "u1", "shared-a", "shared-b", 10)
		running.Status = "running"
		running.Output = map[string]any{"sharedMoveVersion": "1"}
		running.NextAttemptAt = &later
		ops := []platformstate.OperationRecord{
			running,
			sharedMove("m2", "u2", "shared-a", "shared-b", 20),
			sharedMove("m3", "u3", "shared-a", "shared-b", 30),
			sharedMove("m4", "u4", "shared-a", "shared-b", 40),
			sharedMove("m5", "u5", "shared-a", "shared-b", 50),
			{ID: "retire-a", Kind: "retire-gateway", Status: "pending", CreatedAt: 60, Input: map[string]any{"gatewayId": "shared-a"}},
		}
		got := idsOf(selectOperations(ops, 1000))
		want := []string{"m2", "m3", "m4"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestExecuteOperationsRunsConcurrentlyWithinBoundAndTracksInFlight(t *testing.T) {
	d := &deploymentReconciler{}
	ops := make([]platformstate.OperationRecord, 12)
	for i := range ops {
		uid := fmt.Sprintf("u%d", i)
		gw := "shared-b"
		ops[i] = platformstate.OperationRecord{
			ID:        fmt.Sprintf("op-%d", i),
			Kind:      "migrate-user",
			Status:    "pending",
			CreatedAt: int64(i + 1),
			GatewayID: &gw,
			InputUID:  &uid,
			Input:     map[string]any{"uid": uid, "userSlug": uid, "fromGatewayId": "shared-a", "toGatewayId": "shared-b"},
		}
	}

	batch := d.claimInFlight(ops)
	if len(batch) != len(ops) {
		t.Fatalf("claimed %d, want %d", len(batch), len(ops))
	}
	if dup := d.claimInFlight(ops[:2]); len(dup) != 0 {
		t.Fatalf("duplicate claim returned %d ops", len(dup))
	}
	if !d.isOperationInFlight("op-0") {
		t.Fatal("op-0 not marked in-flight")
	}

	var active, peak atomic.Int32
	barrier := make(chan struct{})
	var arrived atomic.Int32
	errTarget := errors.New("op-3 failed")

	err := executeOperations(t.Context(), batch, maxConcurrentOperations, func(_ context.Context, op platformstate.OperationRecord) error {
		defer d.releaseInFlight(op.ID)
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		if arrived.Add(1) == maxConcurrentOperations {
			close(barrier)
		}
		select {
		case <-barrier:
		case <-time.After(2 * time.Second):
			return errors.New("workers did not execute concurrently")
		}
		active.Add(-1)
		if op.ID == "op-3" {
			return errTarget
		}
		return nil
	})
	if !errors.Is(err, errTarget) {
		t.Fatalf("expected %v, got %v", errTarget, err)
	}
	if p := peak.Load(); p < maxConcurrentOperations || p > maxConcurrentOperations {
		t.Fatalf("peak concurrency = %d, want %d", p, maxConcurrentOperations)
	}
	for _, op := range ops {
		if d.isOperationInFlight(op.ID) {
			t.Fatalf("%s leaked in inFlightOps", op.ID)
		}
	}
}

func TestFourSharedMovesExecuteConcurrentlyInWorkerPool(t *testing.T) {
	ops := make([]platformstate.OperationRecord, 4)
	for i := range ops {
		uid := fmt.Sprintf("u%d", i)
		gw := "shared-b"
		ops[i] = platformstate.OperationRecord{
			ID:        fmt.Sprintf("move-%d", i),
			Kind:      "migrate-user",
			Status:    "pending",
			CreatedAt: int64(i + 1),
			GatewayID: &gw,
			InputUID:  &uid,
			Input:     map[string]any{"uid": uid, "userSlug": uid, "fromGatewayId": "shared-a", "toGatewayId": "shared-b"},
		}
	}
	selected := selectOperations(ops, 1000)
	if len(selected) != 4 {
		t.Fatalf("selected %d moves, want 4", len(selected))
	}
	var arrived atomic.Int32
	ready := make(chan struct{})
	var mu sync.Mutex
	ran := []string{}
	err := executeOperations(t.Context(), selected, maxConcurrentOperations, func(_ context.Context, op platformstate.OperationRecord) error {
		if arrived.Add(1) == 4 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			return errors.New("four shared moves did not overlap")
		}
		mu.Lock()
		ran = append(ran, op.ID)
		mu.Unlock()
		return nil
	})
	if err != nil || len(ran) != 4 {
		t.Fatalf("err=%v ran=%v", err, ran)
	}
}
