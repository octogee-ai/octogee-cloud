package loops

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestReaperAndOrphanClassification(t *testing.T) {
	started := int64(1000)
	progress := int64(2000)

	opSimple := platformstate.OperationRecord{
		ID:             "op-1",
		Kind:           "unknown",
		Status:         "running",
		CreatedAt:      500,
		StartedAt:      &started,
		LastProgressAt: &progress,
	}
	if reap, _ := ShouldReapOperation(opSimple, 50_000, 30_000); !reap {
		t.Fatal("expected stalled operation past staleness budget to be reaped")
	}

	opV2 := platformstate.OperationRecord{
		ID:              "op-v2",
		Kind:            "migrate-user",
		Status:          "running",
		StartedAt:       &started,
		UserMigrationV2: map[string]any{"phase": "transferred"},
	}
	if reap, _ := ShouldReapOperation(opV2, 999_999_999, 1000); reap {
		t.Fatal("expected v2 durable restart migration NOT to be reaped")
	}
	if cls := ClassifyOrphanedOperation(opV2, 5000); cls != OrphanActionSkipStr {
		t.Fatalf("must keep original v2 migration claim, got %s", cls)
	}
	if cls := ClassifyOrphanedOperation(opSimple, 5000); cls != OrphanActionFailStr {
		t.Fatalf("expected fail classification for non-durable pre-restart op, got %s", cls)
	}
}

func TestStrandedSourceBackoffAndTracker(t *testing.T) {
	if got := StrandedSourceBackoffMs(1); got != 60_000 {
		t.Fatalf("expected 60s for 1st failure, got %d", got)
	}
	if got := StrandedSourceBackoffMs(2); got != 120_000 {
		t.Fatalf("expected 120s for 2nd failure, got %d", got)
	}
	if got := StrandedSourceBackoffMs(20); got != StrandedSourceMaxBackoffMs {
		t.Fatalf("expected capped 30m backoff, got %d", got)
	}

	tracker := NewStrandedSourceTracker()
	op := platformstate.OperationRecord{ID: "op-mig-7", Revision: "rev-1"}
	if !tracker.Due(op, 1000) {
		t.Fatal("expected fresh op to be due")
	}
	_, nextAt, exhausted := tracker.RecordFailure(op, 1000)
	if exhausted || nextAt != 61_000 {
		t.Fatalf("unexpected 1st failure state: nextAt=%d exhausted=%v", nextAt, exhausted)
	}
	if tracker.Due(op, 30_000) {
		t.Fatal("expected op inside backoff window not to be due")
	}
	if !tracker.Due(op, 61_000) {
		t.Fatal("expected op after backoff window to be due")
	}
	if keepWaiting := tracker.RecordTransientRefusal(op, "fleet-state-changed", 61_000); !keepWaiting {
		t.Fatal("expected transient refusal to keep waiting")
	}
	tracker.Settle(op)
	if tracker.Due(op, 999_999) {
		t.Fatal("expected settled revision not to be due")
	}
	op.Revision = "rev-2"
	if !tracker.Due(op, 999_999) {
		t.Fatal("expected changed revision to re-enable due check")
	}
}

func TestBackgroundLoopRunnerOverlapAndPanicSafety(t *testing.T) {
	runner := NewBackgroundLoopRunner(nil)
	var runs atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{})

	if err := runner.Register(BackgroundLoopSpec{
		Name:     "slow-loop",
		Interval: 10 * time.Millisecond,
		Tick: func(_ context.Context) error {
			runs.Add(1)
			close(started)
			<-gate
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Register(BackgroundLoopSpec{
		Name:     "panic-loop",
		Interval: 10 * time.Millisecond,
		Tick: func(_ context.Context) error {
			panic("boom")
		},
	}); err != nil {
		t.Fatal(err)
	}

	go func() {
		_, _ = runner.RunOnce(context.Background(), "slow-loop")
	}()
	<-started
	ran2, err2 := runner.RunOnce(context.Background(), "slow-loop")
	if ran2 || err2 != nil {
		t.Fatalf("expected concurrent RunOnce to skip when already running, got ran=%v err=%v", ran2, err2)
	}
	close(gate)

	ranPanic, errPanic := runner.RunOnce(context.Background(), "panic-loop")
	if !ranPanic || errPanic == nil {
		t.Fatalf("expected panic recovery error, got ran=%v err=%v", ranPanic, errPanic)
	}
}

func TestDefaultReaperBudgetPreservesFreshProgress(t *testing.T) {
	now := int64(9_000_000)
	for _, tc := range []struct {
		age  int64
		reap bool
	}{{0, false}, {15*60_000 - 1, false}, {15 * 60_000, true}} {
		progress := now - tc.age
		op := platformstate.OperationRecord{Status: "running", CreatedAt: 1, LastProgressAt: &progress}
		if got, _ := ShouldReapOperation(op, now, 0); got != tc.reap {
			t.Errorf("age %d: reap=%v", tc.age, got)
		}
	}
}

func TestOnlyUntouchedGuestPrewarmCanRearm(t *testing.T) {
	start := int64(123)
	op := platformstate.OperationRecord{Status: "running", Kind: "prewarm-gateway", StartedAt: &start, Input: map[string]any{"mode": "guest-release", "sourceSha": "sha"}}
	if ClassifyOrphanedOperation(op, start+1) != OrphanActionResumeStr || ClassifyOrphanedOperation(op, start) != OrphanActionSkipStr {
		t.Fatal("wrong prewarm generation")
	}
	op.Steps = []any{map[string]any{"status": "running"}}
	if ClassifyOrphanedOperation(op, start+1) != OrphanActionSkipStr {
		t.Fatal("discarded prewarm progress")
	}
	op.Steps = nil
	op.CancellationRequestedAt = &start
	if ClassifyOrphanedOperation(op, start+1) != OrphanActionSkipStr {
		t.Fatal("rearmed a cancelled prewarm")
	}
}

func TestRecoverableJobsKeepOriginalClaim(t *testing.T) {
	started := int64(100)
	for _, op := range []platformstate.OperationRecord{
		{Kind: "migrate-user", Input: map[string]any{"durableRebuild": true}, Output: map[string]any{"rebuildVersion": "1"}},
		{Kind: "migrate-user", Input: map[string]any{"durableRebuild": true}, Output: map[string]any{"sharedRebuildVersion": "1"}},
		{Kind: "migrate-user", SchedulerHandoff: map[string]any{"slug": "ann"}, Output: map[string]any{"sharedMoveVersion": "1"}},
		{Kind: "retire-gateway"},
		{Kind: "rollout"},
		{Kind: "add-gateway"},
		{Kind: "gateway-vm", Input: map[string]any{"action": "archive"}},
		{Kind: "gateway-vm", Input: map[string]any{"action": "release-home-backup"}},
		{Kind: "migrate-user", CutoverCommittedAt: &started},
		{Kind: "migrate-user", SchedulerHandoff: map[string]any{"forwardRecovery": map[string]any{"phase": "source-flushed"}}},
		{Kind: "migrate-user", SourceTransferExecution: map[string]any{"phase": "running"}},
		{Kind: "prewarm-gateway", Output: map[string]any{"retainedVersion": "1"}},
		{Kind: "restart-gateway", Input: map[string]any{"sourceRecovery": map[string]any{}}},
		{Kind: "restart-gateway", Input: map[string]any{"restoreRecovery": map[string]any{}}},
		{Kind: "restart-gateway", Input: map[string]any{"gatewayId": "gw"}},
	} {
		op.Status = "running"
		op.StartedAt = &started
		if ClassifyOrphanedOperation(op, started+1) != OrphanActionSkipStr {
			t.Fatal(op.Kind, op.Input, op.Output)
		}
	}
}

func TestStallBoundKeepsTypeScriptExemptions(t *testing.T) {
	started := int64(100)
	operator, automatic := "operator", "automatic"
	returnArchive := "glm-controller-return-home-archive"
	for _, tc := range []struct {
		name string
		op   platformstate.OperationRecord
		reap bool
	}{
		{"rollout", platformstate.OperationRecord{Kind: "rollout"}, true},
		{"add-gateway", platformstate.OperationRecord{Kind: "add-gateway"}, true},
		{"retire-gateway", platformstate.OperationRecord{Kind: "retire-gateway"}, true},
		{"process restart", platformstate.OperationRecord{Kind: "restart-gateway", Input: map[string]any{"gatewayId": "gw"}}, true},
		{"vm start", platformstate.OperationRecord{Kind: "gateway-vm", Input: map[string]any{"action": "start"}}, true},
		{"vm stop", platformstate.OperationRecord{Kind: "gateway-vm", Input: map[string]any{"action": "stop"}}, true},
		{"vm replace", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &operator, Input: map[string]any{"action": "replace"}}, true},
		{"unauthorized archive", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &automatic, Input: map[string]any{"action": "archive"}}, true},
		{"operator backup release", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &operator, Input: map[string]any{"action": "release-home-backup"}}, true},
		{"unknown kind", platformstate.OperationRecord{Kind: "unknown"}, true},
		{"restore recovery", platformstate.OperationRecord{Kind: "restart-gateway", Input: map[string]any{"restoreRecovery": map[string]any{}}}, false},
		{"source recovery", platformstate.OperationRecord{Kind: "restart-gateway", Input: map[string]any{"sourceRecovery": map[string]any{}}}, false},
		{"prewarm", platformstate.OperationRecord{Kind: "prewarm-gateway"}, false},
		{"suspend", platformstate.OperationRecord{Kind: "suspend-user"}, false},
		{"erase", platformstate.OperationRecord{Kind: "erase-user"}, false},
		{"operator archive", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &operator, Input: map[string]any{"action": "archive"}}, false},
		{"return archive", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &automatic, CreatedBy: &returnArchive, Input: map[string]any{"action": "archive"}}, false},
		{"automatic backup release", platformstate.OperationRecord{Kind: "gateway-vm", Origin: &automatic, Input: map[string]any{"action": "release-home-backup"}}, false},
		{"v2 move", platformstate.OperationRecord{Kind: "migrate-user", UserMigrationV2: map[string]any{"phase": "transferred"}}, false},
		{"committed move", platformstate.OperationRecord{Kind: "migrate-user", CutoverCommittedAt: &started}, false},
		{"forward recovery", platformstate.OperationRecord{Kind: "migrate-user", SchedulerHandoff: map[string]any{"forwardRecovery": map[string]any{}}}, false},
		{"native move", platformstate.OperationRecord{Kind: "migrate-user", SchedulerHandoff: map[string]any{"slug": "ann"}, Output: map[string]any{"sharedMoveVersion": "1"}}, false},
		{"durable rebuild", platformstate.OperationRecord{Kind: "migrate-user", Input: map[string]any{"durableRebuild": true}, Output: map[string]any{"rebuildVersion": "1"}}, false},
		{"rebuild rollback", platformstate.OperationRecord{Kind: "migrate-user", SourceRuntimeRecovery: map[string]any{"parkedRollback": map[string]any{}}}, false},
		{"level-triggered return", platformstate.OperationRecord{ID: "builder-return-gw-g1", Kind: "migrate-user", Origin: &automatic, Input: map[string]any{"source": "builder-activation-lease", "fromGatewayId": "gw"}}, false},
		{"unsettled source transfer", platformstate.OperationRecord{Kind: "unknown", SourceTransferExecution: map[string]any{"status": "running"}}, false},
		{"settled source transfer", platformstate.OperationRecord{Kind: "unknown", SourceTransferExecution: map[string]any{"status": "transferred"}}, true},
		{"source transfer cleanup", platformstate.OperationRecord{Kind: "unknown", SourceTransferExecution: map[string]any{"status": "transferred", "targetCleanup": "pending"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := tc.op
			op.Status = "running"
			op.StartedAt = &started
			if reap, _ := ShouldReapOperation(op, started+(15*time.Minute).Milliseconds()-1, 0); reap {
				t.Fatal("reaped inside the bound")
			}
			if reap, _ := ShouldReapOperation(op, started+(15*time.Minute).Milliseconds(), 0); reap != tc.reap {
				t.Fatalf("reap=%t", reap)
			}
		})
	}
}

func TestDeletionClaimsAreNeverReapedAndStartupKeepsOnlySupportedOnes(t *testing.T) {
	started := int64(500)
	for _, kind := range []string{"erase-user", "suspend-user"} {
		for _, tt := range []struct {
			name    string
			corrupt func(*platformstate.OperationRecord)
		}{
			{"owned", nil},
			{"missing job", func(op *platformstate.OperationRecord) { delete(op.Input, "deletionId") }},
			{"different owner", func(op *platformstate.OperationRecord) { op.InputUID = new("other") }},
			{"missing claim", func(op *platformstate.OperationRecord) { op.FirstStartedAt = nil }},
			{"cancelled", func(op *platformstate.OperationRecord) { op.CancellationRequestedAt = &started }},
			{"parked", func(op *platformstate.OperationRecord) { op.StallPark = map[string]any{"parkedAt": started} }},
			{"unknown steps", func(op *platformstate.OperationRecord) { op.Steps = []any{map[string]any{"name": "unknown"}} }},
		} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				op := platformstate.OperationRecord{ID: "op", Kind: kind, Status: "running", StartedAt: &started, FirstStartedAt: &started, LastProgressAt: &started, InputUID: new("user"), Input: map[string]any{"uid": "user", "deletionId": "job"}}
				if kind == "suspend-user" {
					op.Steps = []any{map[string]any{"name": "unmount-gateway", "status": "done"}}
				}
				if tt.corrupt != nil {
					tt.corrupt(&op)
				}
				reap, _ := ShouldReapOperation(op, started+time.Hour.Milliseconds(), 0)
				action := ClassifyOrphanedOperation(op, started+1)
				if reap || tt.corrupt == nil && action != OrphanActionSkipStr || tt.corrupt != nil && action != OrphanActionFailStr {
					t.Fatalf("stalled=%t startup=%s", reap, action)
				}
			})
		}
	}
}
