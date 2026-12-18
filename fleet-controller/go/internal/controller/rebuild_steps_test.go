package controller

import (
	"maps"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type wantRebuildStep struct {
	name      string
	status    string
	startedAt int64
	completed int64
}

func assertStepSequence(t *testing.T, got []any, want []struct{ name, status string }) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("steps len = %d (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		step, _ := got[i].(map[string]any)
		if step == nil || textField(step, "name") != w.name || textField(step, "status") != w.status {
			t.Fatalf("step[%d] = %+v, want (%q, %q)", i, got[i], w.name, w.status)
		}
		start, end := number(step["startedAt"]), number(step["completedAt"])
		if start <= 0 {
			t.Fatalf("step[%d] (%s) missing startedAt: %+v", i, w.name, step)
		}
		if w.status == "running" {
			if step["completedAt"] != nil {
				t.Fatalf("running step[%d] (%s) unexpected completedAt: %+v", i, w.name, step)
			}
		} else if end < start {
			t.Fatalf("finished step[%d] (%s) invalid completedAt=%d < startedAt=%d", i, w.name, end, start)
		}
	}
}

func assertRebuildSteps(t *testing.T, got []any, want []wantRebuildStep) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("steps len = %d (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		step, _ := got[i].(map[string]any)
		if step == nil {
			t.Fatalf("step[%d] is nil", i)
		}
		if textField(step, "name") != w.name || textField(step, "status") != w.status {
			t.Fatalf("step[%d] = (%q, %q), want (%q, %q)", i, step["name"], step["status"], w.name, w.status)
		}
		if gotStart := number(step["startedAt"]); gotStart != w.startedAt {
			t.Fatalf("step[%d] (%s) startedAt = %d, want %d", i, w.name, gotStart, w.startedAt)
		}
		if w.completed == 0 {
			if step["completedAt"] != nil {
				t.Fatalf("step[%d] (%s) unexpected completedAt=%v", i, w.name, step["completedAt"])
			}
		} else if gotEnd := number(step["completedAt"]); gotEnd != w.completed {
			t.Fatalf("step[%d] (%s) completedAt = %d, want %d", i, w.name, gotEnd, w.completed)
		}
	}
}

func TestDurableRebuildStepTransitions(t *testing.T) {
	t.Run("operator isolated durable rebuild lifecycle", func(t *testing.T) {
		op := platformstate.OperationRecord{
			ID:     "rebuild-isolated-1",
			Kind:   "migrate-user",
			Status: "running",
			Input:  map[string]any{"durableRebuild": true},
		}
		transitions := []struct {
			from, to  string
			at        int64
			wantSteps []wantRebuildStep
		}{
			{
				from: "", to: "reserving", at: 1000,
				wantSteps: []wantRebuildStep{
					{name: "reserve-target", status: "running", startedAt: 1000},
				},
			},
			{
				from: "reserving", to: "quiescing", at: 1200,
				wantSteps: []wantRebuildStep{
					{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
					{name: "quiesce-source", status: "running", startedAt: 1200},
				},
			},
			{
				from: "quiescing", to: "saved", at: 1500,
				wantSteps: []wantRebuildStep{
					{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
					{name: "quiesce-source", status: "done", startedAt: 1200, completed: 1500},
					{name: "exclude-source", status: "running", startedAt: 1500},
				},
			},
			{
				from: "saved", to: "holding", at: 1900,
				wantSteps: []wantRebuildStep{
					{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
					{name: "quiesce-source", status: "done", startedAt: 1200, completed: 1500},
					{name: "exclude-source", status: "done", startedAt: 1500, completed: 1900},
					{name: "restore-target", status: "running", startedAt: 1900},
				},
			},
			{from: "holding", to: "restored", at: 2600},
			{from: "restored", to: "staged", at: 2800},
			{from: "staged", to: "acknowledged", at: 3200},
			{from: "acknowledged", to: "activated", at: 3500},
			{from: "activated", to: "serving", at: 3800},
			{from: "serving", to: "complete", at: 4100},
		}

		for _, tr := range transitions {
			next := rebuildTransitionSteps(&op, tr.from, tr.to, false, tr.at)
			if next == nil {
				t.Fatalf("unexpected nil steps for %q -> %q", tr.from, tr.to)
			}
			op.Steps = next
			if tr.wantSteps != nil {
				assertRebuildSteps(t, op.Steps, tr.wantSteps)
			}
		}

		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
			{name: "quiesce-source", status: "done", startedAt: 1200, completed: 1500},
			{name: "exclude-source", status: "done", startedAt: 1500, completed: 1900},
			{name: "restore-target", status: "done", startedAt: 1900, completed: 2600},
			{name: "stage-scheduler", status: "done", startedAt: 2600, completed: 2800},
			{name: "cutover-firestore", status: "done", startedAt: 2800, completed: 3200},
			{name: "activate-scheduler", status: "done", startedAt: 3200, completed: 3500},
			{name: "activate-target", status: "done", startedAt: 3500, completed: 3800},
			{name: "restore-durable-schedule-declarations", status: "done", startedAt: 3800, completed: 4100},
		})
		if hasNativeReturnStep(op.Steps) {
			t.Fatal("durable rebuild steps must not classify as native return")
		}
		cutover := int64(3200)
		op.CutoverCommittedAt = &cutover
		pause := computeCutoverPauseMs(op)
		if pause == nil || *pause != 2000 {
			t.Fatalf("computeCutoverPauseMs = %v, want 2000", pause)
		}
	})

	t.Run("automatic shared durable rebuild lifecycle", func(t *testing.T) {
		op := platformstate.OperationRecord{
			ID:     "placement-shared-1",
			Kind:   "migrate-user",
			Status: "running",
			Input:  map[string]any{"durableRebuild": true},
			Steps:  []any{map[string]any{"name": rebuildStepName("quiescing", true), "status": "running", "startedAt": int64(5000)}},
		}
		sequence := []struct {
			from, to string
			at       int64
		}{
			{"quiescing", "saved", 5400},
			{"saved", "prepared", 5700},
			{"prepared", "excluding", 5800},
			{"excluding", "excluded", 6100},
			{"excluded", "holding", 6300},
			{"holding", "restored", 7100},
			{"restored", "staged", 7300},
			{"staged", "acknowledged", 7600},
			{"acknowledged", "activated", 7900},
			{"activated", "serving", 8200},
			{"serving", "complete", 8500},
		}
		for _, tr := range sequence {
			next := rebuildTransitionSteps(&op, tr.from, tr.to, true, tr.at)
			if next == nil {
				t.Fatalf("unexpected nil steps for %q -> %q", tr.from, tr.to)
			}
			op.Steps = next
		}

		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "quiesce-source", status: "done", startedAt: 5000, completed: 5400},
			{name: "preflight-target", status: "done", startedAt: 5400, completed: 5700},
			{name: "prepare-source-exclusion", status: "done", startedAt: 5700, completed: 5800},
			{name: "exclude-source", status: "done", startedAt: 5800, completed: 6100},
			{name: "stage-target-restore", status: "done", startedAt: 6100, completed: 6300},
			{name: "restore-target", status: "done", startedAt: 6300, completed: 7100},
			{name: "stage-scheduler", status: "done", startedAt: 7100, completed: 7300},
			{name: "cutover-firestore", status: "done", startedAt: 7300, completed: 7600},
			{name: "activate-target", status: "done", startedAt: 7600, completed: 7900},
			{name: "activate-scheduler", status: "done", startedAt: 7900, completed: 8200},
			{name: "restore-durable-schedule-declarations", status: "done", startedAt: 8200, completed: 8500},
		})
		if hasNativeReturnStep(op.Steps) {
			t.Fatal("automatic shared steps must not classify as native return")
		}
		cutover := int64(7600)
		op.CutoverCommittedAt = &cutover
		pause := computeCutoverPauseMs(op)
		if pause == nil || *pause != 2600 {
			t.Fatalf("computeCutoverPauseMs = %v, want 2600", pause)
		}
	})

	t.Run("mid-flight operation without prior steps records completed phase cleanly", func(t *testing.T) {
		op := platformstate.OperationRecord{ID: "legacy-inflight", Steps: []any{}}
		got := rebuildTransitionSteps(&op, "holding", "restored", false, 9000)
		assertRebuildSteps(t, got, []wantRebuildStep{
			{name: "restore-target", status: "done", startedAt: 9000, completed: 9000},
			{name: "stage-scheduler", status: "running", startedAt: 9000},
		})
	})
}

func TestDurableRebuildRetryIdempotencyAndStallPark(t *testing.T) {
	originalStep := map[string]any{"name": "restore-target", "status": "running", "startedAt": int64(2000)}
	op := platformstate.OperationRecord{
		ID:    "op-retry",
		Steps: []any{map[string]any{"name": "exclude-source", "status": "done", "startedAt": int64(1500), "completedAt": int64(2000)}, maps.Clone(originalStep)},
	}
	snapshot := cloneOperationSteps(op.Steps)

	// Re-entering the already-active phase must be a no-op so retries never spam duplicate steps.
	if got := rebuildTransitionSteps(&op, "holding", "holding", false, 2500); got != nil {
		t.Fatalf("expected nil on identical running phase, got %+v", got)
	}
	if got := rebuildTransitionSteps(&op, "saved", "holding", false, 2500); got != nil {
		t.Fatalf("expected nil when target step is already running, got %+v", got)
	}
	if got := rebuildResumeSteps(op.Steps, "restore-target", 2500); got != nil {
		t.Fatalf("expected nil when resuming already-running step, got %+v", got)
	}

	// Parking closes the stalled running step as failed while leaving the input slice unmutated.
	parked := closeRunningRebuildStep(op.Steps, "failed", 3000)
	if !reflect.DeepEqual(op.Steps, snapshot) {
		t.Fatalf("input steps mutated: got %+v, want %+v", op.Steps, snapshot)
	}
	assertRebuildSteps(t, parked, []wantRebuildStep{
		{name: "exclude-source", status: "done", startedAt: 1500, completed: 2000},
		{name: "restore-target", status: "failed", startedAt: 2000, completed: 3000},
	})
	if again := closeRunningRebuildStep(parked, "failed", 3100); again != nil {
		t.Fatalf("closing already-parked steps should be a no-op, got %+v", again)
	}

	// Resuming without retarget appends a fresh running restore-target with the new start timestamp.
	resumed := rebuildResumeSteps(parked, "restore-target", 4000)
	assertRebuildSteps(t, resumed, []wantRebuildStep{
		{name: "exclude-source", status: "done", startedAt: 1500, completed: 2000},
		{name: "restore-target", status: "failed", startedAt: 2000, completed: 3000},
		{name: "restore-target", status: "running", startedAt: 4000},
	})

	// Retargeting while a step is still running closes the stalled step failed before opening preflight-target.
	retargeted := rebuildResumeSteps(op.Steps, rebuildStepName("saved", true), 5000)
	assertRebuildSteps(t, retargeted, []wantRebuildStep{
		{name: "exclude-source", status: "done", startedAt: 1500, completed: 2000},
		{name: "restore-target", status: "failed", startedAt: 2000, completed: 5000},
		{name: "preflight-target", status: "running", startedAt: 5000},
	})
}

func TestDurableRebuildApprovalDeclineAndRollbackSteps(t *testing.T) {
	t.Run("immediate approval refusal on begin", func(t *testing.T) {
		op := platformstate.OperationRecord{ID: "op-begin-fail", Steps: []any{}}
		got := rebuildTransitionSteps(&op, "", "failed", false, 1000)
		assertRebuildSteps(t, got, []wantRebuildStep{
			{name: "initialized", status: "failed", startedAt: 1000, completed: 1000},
		})
	})

	t.Run("approval refusal during reserving", func(t *testing.T) {
		op := platformstate.OperationRecord{
			Steps: []any{map[string]any{"name": "reserve-target", "status": "running", "startedAt": int64(1000)}},
		}
		op.Steps = rebuildTransitionSteps(&op, "reserving", "releasing", false, 1300)
		op.Steps = rebuildTransitionSteps(&op, "releasing", "failed", false, 1600)
		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "reserve-target", status: "failed", startedAt: 1000, completed: 1300},
			{name: "release-target", status: "done", startedAt: 1300, completed: 1600},
		})
	})

	t.Run("approval refusal during quiescing", func(t *testing.T) {
		op := platformstate.OperationRecord{
			Steps: []any{
				map[string]any{"name": "reserve-target", "status": "done", "startedAt": int64(1000), "completedAt": int64(1200)},
				map[string]any{"name": "quiesce-source", "status": "running", "startedAt": int64(1200)},
			},
		}
		op.Steps = rebuildTransitionSteps(&op, "quiescing", "declined", false, 1500)
		op.Steps = rebuildTransitionSteps(&op, "declined", "failed", false, 1800)
		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
			{name: "quiesce-source", status: "failed", startedAt: 1200, completed: 1500},
			{name: "resume-source", status: "done", startedAt: 1500, completed: 1800},
		})
	})

	t.Run("parked isolated rollback progression and retry idempotency", func(t *testing.T) {
		steps := []any{
			map[string]any{"name": "reserve-target", "status": "done", "startedAt": int64(1000), "completedAt": int64(1200)},
			map[string]any{"name": "quiesce-source", "status": "done", "startedAt": int64(1200), "completedAt": int64(1500)},
			map[string]any{"name": "exclude-source", "status": "done", "startedAt": int64(1500), "completedAt": int64(1800)},
			map[string]any{"name": "restore-target", "status": "failed", "startedAt": int64(1800), "completedAt": int64(2500)},
		}
		steps = rebuildResumeSteps(steps, rollbackStepName("armed"), 3000)
		if dup := rebuildResumeSteps(steps, rollbackStepName("armed"), 3100); dup != nil {
			t.Fatalf("expected idempotent rollback claim, got %+v", dup)
		}
		steps = rollbackTransitionSteps(steps, "armed", "target-excluded", 3400)
		if dup := rollbackTransitionSteps(steps, "armed", "target-excluded", 3500); dup != nil {
			t.Fatalf("expected idempotent target-excluded retry, got %+v", dup)
		}
		steps = rollbackTransitionSteps(steps, "target-excluded", "scheduler-resumed", 3800)
		steps = rollbackTransitionSteps(steps, "scheduler-resumed", "ingress-resumed", 4100)
		steps = rollbackTransitionSteps(steps, "ingress-resumed", "complete", 4400)

		assertRebuildSteps(t, steps, []wantRebuildStep{
			{name: "reserve-target", status: "done", startedAt: 1000, completed: 1200},
			{name: "quiesce-source", status: "done", startedAt: 1200, completed: 1500},
			{name: "exclude-source", status: "done", startedAt: 1500, completed: 1800},
			{name: "restore-target", status: "failed", startedAt: 1800, completed: 2500},
			{name: "exclude-target", status: "done", startedAt: 3000, completed: 3400},
			{name: "resume-source-scheduler", status: "done", startedAt: 3400, completed: 3800},
			{name: "resume-source-ingress", status: "done", startedAt: 3800, completed: 4100},
			{name: "verify-source", status: "done", startedAt: 4100, completed: 4400},
		})
		if hasNativeReturnStep(steps) {
			t.Fatal("parked rollback steps must not classify as native return")
		}
	})
}

func TestAutomaticSharedRollbackStepContracts(t *testing.T) {
	t.Run("live rollback progression and pre-saved terminal compatibility", func(t *testing.T) {
		op := platformstate.OperationRecord{
			Steps: []any{map[string]any{"name": "quiesce-source", "status": "running", "startedAt": int64(1000)}},
		}
		op.Steps = rebuildTransitionSteps(&op, "quiescing", "resume-source-scheduler", true, 1300)
		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "quiesce-source", status: "failed", startedAt: 1000, completed: 1300},
			{name: "resume-source-scheduler", status: "running", startedAt: 1300},
		})
		op.Steps = rebuildTransitionSteps(&op, "resume-source-scheduler", "resume-source-ingress", true, 1600)
		assertRebuildSteps(t, op.Steps, []wantRebuildStep{
			{name: "quiesce-source", status: "failed", startedAt: 1000, completed: 1300},
			{name: "resume-source-scheduler", status: "done", startedAt: 1300, completed: 1600},
			{name: "resume-source-ingress", status: "running", startedAt: 1600},
		})

		terminal := automaticRollbackSteps(op.Steps, map[string]any{"sharedSourceRollback": "complete"}, 1000, 1300, 1600, 1900)
		assertRebuildSteps(t, terminal, []wantRebuildStep{
			{name: "resume-source-scheduler", status: "done", startedAt: 1300, completed: 1600},
			{name: "resume-source-ingress", status: "done", startedAt: 1600, completed: 1900},
		})
	})

	t.Run("post-saved rollback pre-preflight preserves rollbackSchedule invariants", func(t *testing.T) {
		saved := map[string]any{
			"kind":           "durable-rebuild",
			"flushStartedAt": int64(1200),
			"savedAt":        int64(1400),
		}
		terminal := automaticRollbackSteps(nil, saved, 1000, 1700, 1900, 2200)
		assertRebuildSteps(t, terminal, []wantRebuildStep{
			{name: "save-schedules", status: "done", startedAt: 1000, completed: 1200},
			{name: "save-source", status: "done", startedAt: 1200, completed: 1400},
			{name: "preflight-target", status: "failed", startedAt: 1400, completed: 1700},
			{name: "resume-source-scheduler", status: "done", startedAt: 1700, completed: 1900},
			{name: "resume-source-ingress", status: "done", startedAt: 1900, completed: 2200},
		})
	})

	t.Run("post-preflight rollback records preflight completion and exclusion prep failure", func(t *testing.T) {
		existing := []any{
			map[string]any{"name": "quiesce-source", "status": "done", "startedAt": int64(1000), "completedAt": int64(1400)},
			map[string]any{"name": "preflight-target", "status": "done", "startedAt": int64(1400), "completedAt": int64(1650)},
			map[string]any{"name": "prepare-source-exclusion", "status": "failed", "startedAt": int64(1650), "completedAt": int64(1800)},
		}
		saved := map[string]any{
			"kind":            "durable-rebuild",
			"flushStartedAt":  int64(1200),
			"savedAt":         int64(1400),
			"targetPreflight": map[string]any{"configRevision": "rev"},
		}
		terminal := automaticRollbackSteps(existing, saved, 1000, 1800, 2000, 2300)
		assertRebuildSteps(t, terminal, []wantRebuildStep{
			{name: "save-schedules", status: "done", startedAt: 1000, completed: 1200},
			{name: "save-source", status: "done", startedAt: 1200, completed: 1400},
			{name: "preflight-target", status: "done", startedAt: 1400, completed: 1650},
			{name: "prepare-source-exclusion", status: "failed", startedAt: 1650, completed: 1800},
			{name: "resume-source-scheduler", status: "done", startedAt: 1800, completed: 2000},
			{name: "resume-source-ingress", status: "done", startedAt: 2000, completed: 2300},
		})
	})
}
