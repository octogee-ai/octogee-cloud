package controller

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"testing"
	"time"
)

func testQueuedHandoff(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	i := op.Input
	uid := textField(i, "uid")
	msg := "expected exactly one ready pod for transport=" + textField(i, "fromGatewayId") + "; found 0"
	history := []any{map[string]any{"attempt": 1, "startedAt": 101, "completedAt": 102, "classification": "transient", "error": msg, "steps": []any{map[string]any{"name": "keys-sync-state", "status": "failed", "error": msg}}}}
	h := map[string]any{"migrationId": "mig-" + op.ID + ":scheduler:2:claim:101", "fromGatewayId": i["fromGatewayId"], "toGatewayId": i["toGatewayId"], "uid": uid, "slug": i["userSlug"], "scheduleTransfer": true}
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": op.ID, "state": "preparing", "phase": "preparing", "startedAt": 101}, "absent"))
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": h, "schedulerHandoffReleased": false, "attempts": 1, "firstStartedAt": 101, "attemptHistory": history}, opFence(op)))
	check(migration.ReconcileSchedulerHolds(ctx, db, time.Now))
	current, err := db.Journal.GetOperation(ctx, op.ID)
	check(err)
	if current.SchedulerHandoffReleased == nil || *current.SchedulerHandoffReleased {
		t.Fatal("mismatched attempt released")
	}
	h["migrationId"] = "mig-" + op.ID + ":scheduler:1:claim:101"
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": h}, opFence(*current)))
	check(migration.ReconcileSchedulerHolds(ctx, db, time.Now))
	current, err = db.Journal.GetOperation(ctx, op.ID)
	check(err)
	if current.SchedulerHandoffReleased == nil || !*current.SchedulerHandoffReleased || current.SchedulerHandoffReleasedAt == nil {
		t.Fatal("queued handoff not acknowledged")
	}
}
func testRestoredHandoff(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord, epoch int) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	op.SchedulerHandoff["forwardRecovery"] = map[string]any{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": epoch + 1}
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": op.SchedulerHandoff, "schedulerHandoffReleased": false, "schedulerHandoffReleasedAt": platformstate.Clear}, opFence(op)))
	check(migration.ReconcileSchedulerHolds(ctx, db, time.Now))
	row, err := db.Journal.GetOperation(ctx, op.ID)
	check(err)
	if row.SchedulerHandoffReleased == nil || *row.SchedulerHandoffReleased {
		t.Fatal("wrong epoch released")
	}
	nestedMap(op.SchedulerHandoff, "forwardRecovery")["sourceEpoch"] = epoch
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": op.SchedulerHandoff}, opFence(*row)))
	check(migration.ReconcileSchedulerHolds(ctx, db, time.Now))
	row, err = db.Journal.GetOperation(ctx, op.ID)
	check(err)
	if row.SchedulerHandoffReleased == nil || !*row.SchedulerHandoffReleased || row.SchedulerHandoffReleasedAt == nil {
		t.Fatal("serving source with a restored schedule not acknowledged")
	}
}
