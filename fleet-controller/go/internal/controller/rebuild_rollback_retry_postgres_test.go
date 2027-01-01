package controller

import (
	"context"
	"testing"
	"time"
)

func TestPostgresFailingRebuildRollbackBacksOff(t *testing.T) {
	t.Parallel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	db := testStore(t)

	clock := time.UnixMilli(10_000_000)
	started := clock.UnixMilli()
	check(db.Journal.CreateOperation(ctx, map[string]any{
		"id": "rollback-stuck", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "operator", "createdAt": started, "startedAt": started,
		"inputUid": "user", "gatewayId": "isolated-target", "steps": []any{},
		"input":                 map[string]any{"uid": "user", "userSlug": "user", "fromGatewayId": "isolated-source", "toGatewayId": "isolated-target", "durableRebuild": true, "sourceInstanceId": "1"},
		"output":                map[string]any{"rebuildVersion": "1", "phase": "holding"},
		"sourceRuntimeRecovery": map[string]any{"kind": "durable-rebuild", "parkedRollback": map[string]any{"phase": "armed"}},
		"stallPark":             map[string]any{"parkedAt": started - 1, "resumedAt": started, "resumeAuditId": "audit"},
	}))
	d := &deploymentReconciler{store: db, now: func() time.Time { return clock }}
	attempts := 0
	for range 720 {
		listed, err := db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		check(err)
		selected := len(selectOperations(listed, clock.UnixMilli())) == 1
		if selected {
			attempts++
		}
		if err := d.operationTick(ctx); selected == (err == nil) {
			t.Fatalf("selected %v, tick error %v", selected, err)
		}
		clock = clock.Add(5 * time.Second)
	}
	op, err := db.Journal.GetOperation(ctx, "rollback-stuck")
	check(err)
	t.Logf("rollback attempts in one hour of 5 s ticks: %d; status %s", attempts, op.Status)
	if op.Status != "running" || attempts > 12 {
		t.Fatalf("a failing rollback ran %d times in an hour", attempts)
	}
}
