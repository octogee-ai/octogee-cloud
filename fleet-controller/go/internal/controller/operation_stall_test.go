package controller

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func testStallObserver(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type rec = map[string]any
	const id = "failing-prewarm"
	now := int64(1000)
	var events []string
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }, emit: func(s string) { events = append(events, s) }}
	metrics := adminapi.NewMetricsRegistry()
	check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "prewarm-gateway", "status": "running", "startedAt": now, "firstStartedAt": now, "lastProgressAt": now, "createdAt": 1, "createdBy": "fixture", "input": rec{"gatewayId": "gw-blocked", "mode": "guest-release", "sourceSha": "fixture"}, "output": rec{"retainedVersion": "1", "prewarmState": "booting"}, "steps": []any{}}))
	check(db.Journal.CreateOperation(ctx, rec{"id": "queued", "kind": "rollout", "createdAt": 2, "createdBy": "fixture", "status": "pending", "input": rec{"gatewayId": "gw-blocked"}, "steps": []any{}}))
	defer func() { check(db.Journal.DeleteOperation(ctx, id)); check(db.Journal.DeleteOperation(ctx, "queued")) }()
	read := func() platformstate.OperationRecord {
		t.Helper()
		op, e := db.Journal.GetOperation(ctx, id)
		check(e)
		return *op
	}
	for i := 1; i <= 3; i++ {
		if e := d.operationTick(ctx); e == nil || !strings.Contains(e.Error(), "guest provider unavailable") {
			t.Fatal("worker did not retry")
		}
		op := read()
		if op.Attempts == nil || *op.Attempts != i || op.NextAttemptAt == nil || *op.NextAttemptAt != now+30000 || len(op.AttemptHistory) != i {
			t.Fatal("missing retry evidence")
		}
		check(d.operationTick(ctx))
		if read().Revision != op.Revision {
			t.Fatal("backoff ignored")
		}
		if i < 3 {
			now = *op.NextAttemptAt
		}
	}
	check(d.observeStalls(ctx, metrics))
	check(d.observeStalls(ctx, metrics))
	if len(events) != 1 || !strings.Contains(metrics.Render(), `reason="repeated-failure",state="retrying"} 1`) {
		t.Fatal("missing or duplicate onset")
	}
	stalled := now
	now += stallInterval - 1
	check(d.observeStalls(ctx, metrics))
	if read().StallPark != nil {
		t.Fatal("early park")
	}
	now++
	check(d.observeStalls(ctx, metrics))
	check(d.observeStalls(ctx, metrics))
	op := read()
	if op.StallPark == nil || number(op.StallPark["claimStartedAt"]) != 1000 || number(op.StallPark["stalledSince"]) != stalled || len(events) != 2 || !strings.Contains(metrics.Render(), `reason="repeated-failure",state="parked"} 1`) || !strings.Contains(metrics.Render(), `operation_stalled_queued_operations{operation_id="failing-prewarm"} 1`) {
		t.Fatal("park or metrics missing", op.StallPark)
	}
	check(d.operationTick(ctx))
	if read().Revision != op.Revision {
		t.Fatal("parked row advanced")
	}
	for _, action := range []string{"stalled", "parked"} {
		row, e := db.Journal.GetAuditByIdempotencyKey(ctx, fmt.Sprintf("operation-%s:%s:%d", action, id, stalled))
		check(e)
		if row["status"] != "completed" {
			t.Fatal("audit missing")
		}
	}
	h := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	q := httptest.NewRequest("POST", "/api/admin/operations/"+id+"/resume-parked", strings.NewReader(`{"reason":"fixture recovered"}`))
	q.Header.Set("X-Internal-Service-Key", "fixture")
	q.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, q)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	resumed := read()
	if resumed.StartedAt == nil || *resumed.StartedAt != 1000 || number(resumed.StallPark["resumedAt"]) != now {
		t.Fatal("resume rotated active claim")
	}
	check(d.observeStalls(ctx, metrics))
	if strings.Contains(metrics.Render(), `operation_id="failing-prewarm"`) {
		t.Fatal("stale stall metric")
	}
	check(d.recordFailure(ctx, op, now, errors.New("stale")))
	if read().Revision != resumed.Revision {
		t.Fatal("stale attempt overwrote a resumed claim")
	}

	const move = "held-move"
	check(db.Journal.CreateOperation(ctx, rec{"id": move, "kind": "migrate-user", "status": "running", "startedAt": now, "createdAt": now, "createdBy": "fixture", "steps": []any{}, "attempts": 2, "schedulerHandoff": rec{"migrationId": "original"}, "output": rec{"sharedMoveVersion": "1", "identity": "original"}}))
	defer func() { check(db.Journal.DeleteOperation(ctx, move)) }()
	for i := 0; i < 22; i++ {
		x, e := db.Journal.GetOperation(ctx, move)
		check(e)
		check(d.recordFailure(ctx, *x, now, errors.New("private upstream failure")))
		x, e = db.Journal.GetOperation(ctx, move)
		check(e)
		if x.Attempts == nil || *x.Attempts != 2 || x.Output["identity"] != "original" || x.SchedulerHandoff["migrationId"] != "original" || len(x.AttemptHistory) != 0 || x.NextAttemptAt == nil {
			t.Fatal("rotated scheduler claim")
		}
		count, history := retryHistory(*x)
		if count != i+1 || len(history) != min(i+1, 20) || strings.Contains(fmt.Sprint(history), "private upstream failure") {
			t.Fatal("retry history exceeded bound or exposed provider data")
		}
		if want := []int64{30000, 120000, 480000}[min(i, 2)]; *x.NextAttemptAt-now != want {
			t.Fatal("invalid backoff")
		}
		now = *x.NextAttemptAt
	}
}
