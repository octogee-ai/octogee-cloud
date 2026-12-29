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

func TestStallParkedMigrateUserSelection(t *testing.T) {
	ptr := func(s string) *string { return &s }
	i64 := func(v int64) *int64 { return &v }
	i32 := func(v int) *int { return &v }
	bptr := func(v bool) *bool { return &v }
	idsOf := func(ops []platformstate.OperationRecord) []string {
		out := make([]string, len(ops))
		for i, op := range ops {
			out[i] = op.ID
		}
		return out
	}
	move := func(id, uid, from, to, source string, created int64) platformstate.OperationRecord {
		input := map[string]any{
			"uid":           uid,
			"userSlug":      uid,
			"fromGatewayId": from,
			"toGatewayId":   to,
		}
		if source != "" {
			input["source"] = source
		}
		return platformstate.OperationRecord{
			ID:        id,
			Kind:      "migrate-user",
			Status:    "pending",
			CreatedAt: created,
			GatewayID: ptr(to),
			InputUID:  ptr(uid),
			Input:     input,
		}
	}
	park := func(op platformstate.OperationRecord) platformstate.OperationRecord {
		op.Attempts = i32(5)
		op.AttemptHistory = []any{map[string]any{"attempt": 5, "error": "Shared import pin lacks a completed handoff"}}
		op.WaitingOn = ptr("parked; an operator resumes it")
		op.StallPark = map[string]any{"parkedAt": int64(900), "reason": "repeated-failure"}
		return op
	}

	t.Run("unstarted parked activation does not block other customers on Shared while holding owner, target, and retire", func(t *testing.T) {
		parked := park(move("builder-activate-residentretained-g25", "u1", "shared-a", "iso-u1", "builder-activation-lease", 10))
		// Resumed-then-reparked unstarted op may carry LastProgressAt.
		parked.LastProgressAt = i64(800)

		otherActivation := move("op-other-customer", "u2", "shared-a", "iso-u2", "operator-isolated-gateway", 20)
		thirdActivation := move("op-third-customer", "u3", "shared-a", "iso-u3", "builder-activation-lease", 30)
		sameOwnerVM := platformstate.OperationRecord{ID: "same-owner-vm", Kind: "gateway-vm", Status: "pending", CreatedAt: 15, Input: map[string]any{"ownerUid": "u1", "gatewayId": "iso-other", "action": "stop"}}
		sameOwnerMove := move("same-owner-move", "u1", "shared-a", "shared-b", "continuous-placement-policy", 16)
		sameTargetRoll := platformstate.OperationRecord{ID: "same-target-roll", Kind: "rollout", Status: "pending", CreatedAt: 17, Input: map[string]any{"gatewayId": "iso-u1"}}
		retireShared := platformstate.OperationRecord{ID: "retire-shared", Kind: "retire-gateway", Status: "pending", CreatedAt: 18, Input: map[string]any{"gatewayId": "shared-a"}}
		disjoint := move("disjoint", "u4", "shared-c", "shared-d", "continuous-placement-policy", 40)

		got := idsOf(selectOperations([]platformstate.OperationRecord{
			parked, sameOwnerVM, sameOwnerMove, sameTargetRoll, retireShared, otherActivation, thirdActivation, disjoint,
		}, 1000))
		want := []string{"op-other-customer", "disjoint"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}

		// Rollout and restart on Shared are still permitted while an unstarted move is parked.
		rollShared := platformstate.OperationRecord{ID: "roll-shared", Kind: "rollout", Status: "pending", CreatedAt: 25, Input: map[string]any{"gatewayId": "shared-a"}}
		if got := idsOf(selectOperations([]platformstate.OperationRecord{parked, retireShared, rollShared}, 1000)); !slices.Equal(got, []string{"roll-shared"}) {
			t.Fatalf("rollout beside parked unstarted move: got %v, want [roll-shared]", got)
		}
		restartShared := platformstate.OperationRecord{ID: "restart-shared", Kind: "restart-gateway", Status: "pending", CreatedAt: 26, Input: map[string]any{"gatewayId": "shared-a"}}
		if got := idsOf(selectOperations([]platformstate.OperationRecord{parked, retireShared, restartShared}, 1000)); !slices.Equal(got, []string{"restart-shared"}) {
			t.Fatalf("restart beside parked unstarted move: got %v, want [restart-shared]", got)
		}

		// Once an operator resumes the parked op, it is selected normally and serializes Shared again.
		resumed := parked
		resumed.StallPark = map[string]any{"parkedAt": int64(900), "resumedAt": int64(950), "reason": "repeated-failure"}
		if got := idsOf(selectOperations([]platformstate.OperationRecord{resumed, otherActivation}, 1000)); !slices.Equal(got, []string{resumed.ID}) {
			t.Fatalf("resumed move selection: got %v, want [%s]", got, resumed.ID)
		}
	})

	t.Run("unstarted parked return and shared-pair moves release Shared while keeping owner, isolated source, and retire blocked", func(t *testing.T) {
		parkedReturn := park(move("parked-return", "u1", "iso-u1", "shared-a", "operator-isolated-gateway", 10))
		otherInbound := move("other-inbound", "u2", "shared-b", "shared-a", "continuous-placement-policy", 20)
		sameIsoVM := platformstate.OperationRecord{ID: "same-iso-vm", Kind: "gateway-vm", Status: "pending", CreatedAt: 15, Input: map[string]any{"ownerUid": "u1", "gatewayId": "iso-u1", "action": "stop"}}
		retireShared := platformstate.OperationRecord{ID: "retire-shared", Kind: "retire-gateway", Status: "pending", CreatedAt: 16, Input: map[string]any{"gatewayId": "shared-a"}}
		if got := idsOf(selectOperations([]platformstate.OperationRecord{parkedReturn, sameIsoVM, retireShared, otherInbound}, 1000)); !slices.Equal(got, []string{"other-inbound"}) {
			t.Fatalf("parked return: got %v, want [other-inbound]", got)
		}

		parkedPair := park(move("parked-pair", "u1", "shared-a", "shared-b", "continuous-placement-policy", 10))
		otherPair := move("other-pair", "u2", "shared-a", "shared-b", "continuous-placement-policy", 20)
		retireB := platformstate.OperationRecord{ID: "retire-b", Kind: "retire-gateway", Status: "pending", CreatedAt: 15, Input: map[string]any{"gatewayId": "shared-b"}}
		if got := idsOf(selectOperations([]platformstate.OperationRecord{parkedPair, retireB, otherPair}, 1000)); !slices.Equal(got, []string{"other-pair"}) {
			t.Fatalf("parked shared pair: got %v, want [other-pair]", got)
		}
	})

	t.Run("started or stateful parked moves still block Shared exclusively even if created later", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*platformstate.OperationRecord)
		}{
			{"running", func(op *platformstate.OperationRecord) { op.Status = "running"; op.StartedAt = i64(500) }},
			{"startedAt", func(op *platformstate.OperationRecord) { op.StartedAt = i64(500) }},
			{"firstStartedAt", func(op *platformstate.OperationRecord) { op.FirstStartedAt = i64(500) }},
			{"lastResumedAt", func(op *platformstate.OperationRecord) { op.LastResumedAt = i64(500) }},
			{"resumeCount", func(op *platformstate.OperationRecord) { op.ResumeCount = i32(1) }},
			{"steps", func(op *platformstate.OperationRecord) { op.Steps = []any{map[string]any{"name": "quiesce-source"}} }},
			{"output", func(op *platformstate.OperationRecord) { op.Output = map[string]any{"sharedRebuildVersion": "1"} }},
			{"progress", func(op *platformstate.OperationRecord) { op.Progress = []any{"step"} }},
			{"userMigrationV2", func(op *platformstate.OperationRecord) { op.UserMigrationV2 = map[string]any{"phase": "copy"} }},
			{"sourceTransferExecution", func(op *platformstate.OperationRecord) { op.SourceTransferExecution = map[string]any{"id": "t1"} }},
			{"schedulerHandoff", func(op *platformstate.OperationRecord) { op.SchedulerHandoff = map[string]any{"migrationId": "m1"} }},
			{"schedulerHandoffReleased", func(op *platformstate.OperationRecord) { op.SchedulerHandoffReleased = bptr(true) }},
			{"cutoverCommittedAt", func(op *platformstate.OperationRecord) { op.CutoverCommittedAt = i64(500) }},
			{"restoreAttempt", func(op *platformstate.OperationRecord) { op.RestoreAttempt = map[string]any{"phase": "dispatched"} }},
			{"restoreRuntimeRecovery", func(op *platformstate.OperationRecord) { op.RestoreRuntimeRecovery = map[string]any{"phase": "active"} }},
			{"sourceRuntimeRecovery", func(op *platformstate.OperationRecord) {
				op.SourceRuntimeRecovery = map[string]any{"phase": "excluded"}
			}},
			{"durableRebuild", func(op *platformstate.OperationRecord) { op.Input["durableRebuild"] = true }},
			{"durableRecovery", func(op *platformstate.OperationRecord) { op.Input["durableRecovery"] = true }},
			{"claimStartedAt", func(op *platformstate.OperationRecord) { op.StallPark["claimStartedAt"] = int64(500) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Give the parked op a NEWER CreatedAt than otherMove to prove pending parked ops
				// reserve their keys before any pending non-parked op is selected.
				otherMove := move("other-earlier", "u2", "shared-a", "iso-u2", "operator-isolated-gateway", 10)
				parked := park(move("parked-stateful", "u1", "shared-a", "iso-u1", "builder-activation-lease", 20))
				tc.mutate(&parked)
				disjoint := move("disjoint", "u3", "shared-c", "shared-d", "continuous-placement-policy", 30)
				got := idsOf(selectOperations([]platformstate.OperationRecord{otherMove, parked, disjoint}, 1000))
				if !slices.Equal(got, []string{"disjoint"}) {
					t.Fatalf("%s: got %v, want [disjoint]", tc.name, got)
				}
			})
		}
	})

	t.Run("non-migrate-user parked ops still block Shared exclusively", func(t *testing.T) {
		for _, kind := range []string{"rollout", "retire-gateway", "restart-gateway"} {
			parked := platformstate.OperationRecord{
				ID:        "parked-" + kind,
				Kind:      kind,
				Status:    "pending",
				CreatedAt: 20,
				Input:     map[string]any{"gatewayId": "shared-a"},
				StallPark: map[string]any{"parkedAt": int64(900), "reason": "repeated-failure"},
			}
			other := move("other", "u2", "shared-a", "iso-u2", "operator-isolated-gateway", 10)
			if got := idsOf(selectOperations([]platformstate.OperationRecord{other, parked}, 1000)); len(got) != 0 {
				t.Fatalf("parked %s: got %v, want []", kind, got)
			}
		}
	})

	t.Run("queuedBehind matches unstarted vs stateful parked resource scope", func(t *testing.T) {
		unstarted := park(move("parked-unstarted", "u1", "shared-a", "iso-u1", "builder-activation-lease", 10))
		otherMove := move("other-move", "u2", "shared-a", "iso-u2", "operator-isolated-gateway", 20)
		rollShared := platformstate.OperationRecord{ID: "roll-shared", Kind: "rollout", Status: "pending", CreatedAt: 21, Input: map[string]any{"gatewayId": "shared-a"}}
		retireShared := platformstate.OperationRecord{ID: "retire-shared", Kind: "retire-gateway", Status: "pending", CreatedAt: 22, Input: map[string]any{"gatewayId": "shared-a"}}
		sameOwner := platformstate.OperationRecord{ID: "same-owner", Kind: "gateway-vm", Status: "pending", CreatedAt: 23, Input: map[string]any{"ownerUid": "u1", "gatewayId": "iso-other", "action": "stop"}}
		sameTarget := platformstate.OperationRecord{ID: "same-target", Kind: "rollout", Status: "pending", CreatedAt: 24, Input: map[string]any{"gatewayId": "iso-u1"}}
		active := []platformstate.OperationRecord{unstarted, otherMove, rollShared, retireShared, sameOwner, sameTarget}

		got := queuedBehind(unstarted, active)
		want := []string{"retire-shared", "same-owner", "same-target"}
		if !slices.Equal(got, want) {
			t.Fatalf("unstarted parked queuedBehind: got %v, want %v", got, want)
		}

		stateful := unstarted
		stateful.RestoreAttempt = map[string]any{"phase": "dispatched"}
		gotStateful := queuedBehind(stateful, active)
		wantStateful := []string{"other-move", "retire-shared", "roll-shared", "same-owner", "same-target"}
		if !slices.Equal(gotStateful, wantStateful) {
			t.Fatalf("stateful parked queuedBehind: got %v, want %v", gotStateful, wantStateful)
		}
	})
}

// Let one move finish while three are still restoring. The next user should
// start before any of those three finish, but only after a fresh selection.
func TestPostgresSharedWorkerReplenishment(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	d := &deploymentReconciler{store: db, now: time.Now}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for i := 1; i <= 8; i++ {
		enqueueTestDrain(t, db, i)
	}
	started := make(chan string, 10)
	release := make(chan struct{})
	slow := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- d.dispatchOperations(ctx, func(ctx context.Context, op platformstate.OperationRecord) error {
			if !d.isOperationInFlight(op.ID) {
				return fmt.Errorf("%s missing in-flight reservation", op.ID)
			}
			started <- op.ID
			wait := slow
			if op.ID == "move1" || op.ID == "move6" {
				wait = release
			}
			select {
			case <-wait:
			case <-ctx.Done():
				return ctx.Err()
			}
			return db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": time.Now().UnixMilli()}, opFence(op))
		})
	}()
	defer func() {
		if t.Failed() {
			cancel()
		}
		if err := <-done; err != nil && !t.Failed() {
			t.Error(err)
		}
		if len(started) != 0 {
			t.Error("dispatched extra work outside the original queue")
		}
		for i := 1; i <= 9; i++ {
			if d.isOperationInFlight(fmt.Sprintf("move%d", i)) {
				t.Errorf("leaked reservation for move%d", i)
			}
		}
	}()
	receive := func() string {
		t.Helper()
		select {
		case id := <-started:
			return id
		case <-time.After(2 * time.Second):
			t.Fatal("worker left a slot idle behind slow peers")
			return ""
		}
	}
	first := []string{receive(), receive(), receive(), receive()}
	slices.Sort(first)
	if !slices.Equal(first, []string{"move1", "move2", "move3", "move4"}) {
		t.Fatal(first)
	}
	if err := db.Journal.PatchOperation(ctx, "move5", map[string]any{"nextAttemptAt": time.Now().Add(time.Hour).UnixMilli()}, nil); err != nil {
		t.Fatal(err)
	}
	enqueueTestDrain(t, db, 9) // New arrivals belong to the next journal pass.
	close(release)
	for _, want := range []string{"move6", "move7"} {
		if id := receive(); id != want {
			t.Fatalf("started %s, want %s", id, want)
		}
	}
	close(slow)
	if id := receive(); id != "move8" {
		t.Fatalf("last = %s", id)
	}
}

func enqueueTestDrain(t *testing.T, db *platformstate.Store, i int) {
	t.Helper()
	uid := fmt.Sprintf("move%d", i)
	if err := db.Journal.CreateOperation(t.Context(), map[string]any{
		"id": uid, "inputUid": uid, "kind": "migrate-user", "status": "pending",
		"origin": "automatic", "createdBy": "glm-controller-placement-policy",
		"createdAt": i, "gatewayId": "shared-b",
		"input": map[string]any{"uid": uid, "userSlug": uid, "fromGatewayId": "shared-a", "toGatewayId": "shared-b", "source": "continuous-placement-policy"},
	}); err != nil {
		t.Fatal(err)
	}
}

// A worker can yield after committing cutover. Starting more moves in that
// pass would keep the paused user waiting for the entire replenished queue.
func TestPostgresSharedDrainYieldsToRecovery(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	d := &deploymentReconciler{store: db, now: time.Now}
	ctx := t.Context()
	for i := 1; i <= 5; i++ {
		enqueueTestDrain(t, db, i)
	}
	busy := errors.New("target activation busy")
	err := d.dispatchOperations(ctx, func(ctx context.Context, op platformstate.OperationRecord) error {
		if op.ID == "move1" {
			op.Input["durableRebuild"] = true
			op.Input["plannedSharedRestore"] = map[string]any{"targetPodUid": "target"}
			if err := db.Journal.PatchOperation(ctx, op.ID, map[string]any{
				"status": "running", "startedAt": 100, "cutoverCommittedAt": 150, "input": op.Input,
				"output": map[string]any{"sharedRebuildVersion": "1", "phase": "acknowledged"},
			}, opFence(op)); err != nil {
				return err
			}
			return busy
		}
		if op.ID == "move5" {
			t.Error("started another move before the interrupted activation could retry")
			return nil
		}
		deadline := time.Now().Add(2 * time.Second)
		for d.isOperationInFlight("move1") {
			if time.Now().After(deadline) {
				return errors.New("busy worker never returned")
			}
			time.Sleep(time.Millisecond)
		}
		return db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": 250}, opFence(op))
	})
	if !errors.Is(err, busy) {
		t.Fatalf("lost activation error: %v", err)
	}
}

// Even when the pair and retry deadline are unchanged, a modified move
// belongs to a new pass. A newly eligible restart takes precedence too.
func TestPostgresSharedDrainRechecksQueue(t *testing.T) {
	for _, tc := range []string{"new revision", "restart ahead"} {
		t.Run(tc, func(t *testing.T) {
			db, cleanup := openWakeTestStore(t)
			defer cleanup()
			d := &deploymentReconciler{store: db, now: time.Now}
			for i := 1; i <= 5; i++ {
				enqueueTestDrain(t, db, i)
			}
			changed := make(chan struct{})
			err := d.dispatchOperations(t.Context(), func(ctx context.Context, op platformstate.OperationRecord) error {
				if op.ID == "move5" {
					t.Error("refilled before reconsidering the changed queue")
					return nil
				}
				if op.ID == "move1" {
					defer close(changed)
					if tc == "new revision" {
						if err := db.Journal.PatchOperation(ctx, "move5", map[string]any{"attempts": 1}, nil); err != nil {
							return err
						}
					} else if err := db.Journal.CreateOperation(ctx, map[string]any{
						"id": "restart", "kind": "restart-gateway", "status": "pending", "createdAt": 6,
						"gatewayId": "shared-c", "input": map[string]any{"gatewayId": "shared-c"},
					}); err != nil {
						return err
					}
				} else {
					<-changed
				}
				return db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": 100}, opFence(op))
			})
			if err != nil {
				t.Fatal(err)
			}
			var next []string
			if err := d.dispatchOperations(t.Context(), func(_ context.Context, op platformstate.OperationRecord) error {
				if op.ID == "move5" {
					next = append(next, op.ID)
				}
				return nil
			}); err != nil || len(next) != 1 {
				t.Fatalf("expected still-runnable move on next pass, got %v, %v", next, err)
			}
		})
	}
}

// Finish a peer between the refill's journal read and admission. Its new
// recovery state cannot be visible in the selection already being made.
func TestPostgresSharedDrainStaleSelection(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := 1; i <= 5; i++ {
		enqueueTestDrain(t, db, i)
	}
	d := &deploymentReconciler{store: db}
	var selecting atomic.Bool
	yield := make(chan struct{})
	d.now = func() time.Time {
		if selecting.CompareAndSwap(true, false) {
			close(yield)
			for d.isOperationInFlight("move1") && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
		}
		return time.Now()
	}
	busy := errors.New("activation busy")
	err := d.dispatchOperations(ctx, func(ctx context.Context, op platformstate.OperationRecord) error {
		switch op.ID {
		case "move2":
			selecting.Store(true)
			return db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": 100}, opFence(op))
		case "move5":
			t.Error("stale selection admitted a refill after a peer yielded")
			return nil
		}
		select {
		case <-yield:
		case <-ctx.Done():
			return ctx.Err()
		}
		if op.ID == "move1" {
			if err := db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "running", "startedAt": 100, "cutoverCommittedAt": 150}, opFence(op)); err != nil {
				return err
			}
			return busy
		}
		return nil
	})
	if !errors.Is(err, busy) || ctx.Err() != nil {
		t.Fatalf("expected interrupted worker, got %v (%v)", err, ctx.Err())
	}
}
