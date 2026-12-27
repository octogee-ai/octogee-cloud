package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func failureErr(_ bool, err error) error { return err }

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
		if e := d.operationTick(ctx); e == nil || !strings.Contains(e.Error(), "guest provider unavailable") || !loops.IsRetrying(e) {
			t.Fatal("worker did not retry")
		}
		op := read()
		if op.Attempts == nil || *op.Attempts != i || op.NextAttemptAt == nil || *op.NextAttemptAt != now+quickReadinessDelayMs || len(op.AttemptHistory) != i {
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
	check(failureErr(d.recordFailure(ctx, op, now, errors.New("stale"))))
	if read().Revision != resumed.Revision {
		t.Fatal("stale attempt overwrote a resumed claim")
	}

	t.Run("terminal failure is not a retry", func(t *testing.T) {
		const id = "conflicting-add"
		check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "add-gateway", "status": "pending", "createdAt": now, "createdBy": "fixture", "steps": []any{}, "input": rec{"gatewayId": "gw-conflict"}}))
		defer func() { check(db.Journal.DeleteOperation(ctx, id)) }()
		o, e := db.Journal.GetOperation(ctx, id)
		check(e)
		retrying, e := d.recordFailure(ctx, *o, now, errGatewayConflict)
		check(e)
		if o, e = db.Journal.GetOperation(ctx, id); e != nil || retrying || o.Status != "failed" {
			t.Fatalf("terminal failure: retrying=%v status=%s err=%v", retrying, o.Status, e)
		}
	})

	t.Run("readiness", func(t *testing.T) {
		const id = "waiting-roster"
		check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "migrate-user", "status": "pending", "createdAt": now, "createdBy": "fixture", "steps": []any{}, "input": rec{"source": "operator-isolated-gateway", "fromGatewayId": "shared-a", "toGatewayId": "gw-iso"}}))
		defer func() { check(db.Journal.DeleteOperation(ctx, id)) }()
		read := func() platformstate.OperationRecord {
			o, e := db.Journal.GetOperation(ctx, id)
			check(e)
			return *o
		}
		// Reproduce an older controller: the same error text without
		// typed readiness sentinels received the regular failure schedule.
		for i, cause := range []error{errMovePodNotReady, errMovePodNotReady, errMoveRosterMounting, errMoveRosterMounting, errMoveRosterMounting} {
			check(failureErr(d.recordFailure(ctx, read(), now, errors.New(cause.Error()))))
			o := read()
			wait := []int64{30000, 120000, 30000, 120000, 480000}[i]
			if *o.NextAttemptAt-now != wait {
				t.Fatal("unexpected automatic delay", i)
			}
			if i < 4 {
				now += wait
			}
		}
		o := read()
		if !legacyReadinessDue(o, now+5000) || legacyReadinessDue(o, now+4999) {
			t.Fatal("legacy deadline")
		}
		due := selectOperations([]platformstate.OperationRecord{o}, now+5000)
		if len(due) != 1 || *due[0].NextAttemptAt != now+5000 || *read().NextAttemptAt != now+480000 {
			t.Fatal("did not select a copy")
		}
		manual := now + 480001
		for _, change := range []func(*platformstate.OperationRecord){
			func(op *platformstate.OperationRecord) { op.NextAttemptAt = &manual },
			func(op *platformstate.OperationRecord) { op.RetryRequestedAt = &now },
			func(op *platformstate.OperationRecord) { op.Steps = []any{rec{}} },
			func(op *platformstate.OperationRecord) { op.Status = "running" },
			func(op *platformstate.OperationRecord) { op.WaitingOn = &op.ID },
			func(op *platformstate.OperationRecord) { op.SchedulerHandoff = rec{} },
			func(op *platformstate.OperationRecord) { op.AttemptHistory[4].(rec)["error"] = "unknown" },
		} {
			v := read()
			change(&v)
			if legacyReadinessDue(v, now+5000) {
				t.Fatal("changed wait admitted")
			}
		}
		onset := now
		for i := 0; i < 25; i++ {
			now += 5000
			check(failureErr(d.recordFailure(ctx, read(), now, errMoveRosterMounting)))
			op := read()
			if *op.NextAttemptAt != now+5000 || repeatedFailures(op).stalled != onset || len(op.AttemptHistory) > 20 {
				t.Fatalf("lost stall onset or cap at %d", i)
			}
		}
		now = onset + stallInterval
		check(failureErr(d.recordFailure(ctx, read(), now, errMoveRosterMounting)))
		if op := read(); *op.NextAttemptAt != now+5000 || repeatedFailures(op).stalled != onset || len(op.AttemptHistory) > 20 {
			t.Fatal("lost stall onset at park boundary")
		}
		check(d.observeStalls(ctx, metrics))
		if number(read().StallPark["stalledSince"]) != onset {
			t.Fatal("permanent readiness failure never parked")
		}
	})
	t.Run("private-coach", func(t *testing.T) {
		const id = "waiting-coach"
		check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "migrate-user", "status": "pending", "createdAt": now, "createdBy": "fixture", "steps": []any{}, "input": rec{"fromGatewayId": "shared-a", "toGatewayId": "gw-iso"}}))
		defer func() { check(db.Journal.DeleteOperation(ctx, id)) }()
		for i := 0; i < 3; i++ {
			now += 30000
			op, err := db.Journal.GetOperation(ctx, id)
			check(err)
			check(failureErr(d.recordFailure(ctx, *op, now, errPrivateCoachPending)))
			check(d.observeStalls(ctx, metrics))
			if strings.Contains(metrics.Render(), `operation_id="waiting-coach"`) != (i == 2) {
				t.Fatal("unexpected stall visibility", i)
			}
		}
		now += stallInterval
		check(d.observeStalls(ctx, metrics))
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		if op.StallPark == nil {
			t.Fatal("permanent private Coach wait never parked")
		}
	})
	const move = "held-move"
	check(db.Journal.CreateOperation(ctx, rec{"id": move, "kind": "migrate-user", "status": "running", "startedAt": now, "createdAt": now, "createdBy": "fixture", "steps": []any{}, "attempts": 2, "schedulerHandoff": rec{"migrationId": "original"}, "output": rec{"sharedMoveVersion": "1", "identity": "original"}}))
	defer func() { check(db.Journal.DeleteOperation(ctx, move)) }()
	for i := 0; i < 22; i++ {
		x, e := db.Journal.GetOperation(ctx, move)
		check(e)
		check(failureErr(d.recordFailure(ctx, *x, now, errors.New("private upstream failure"))))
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

func TestReadinessPollingScope(t *testing.T) {
	op := platformstate.OperationRecord{Kind: "migrate-user", Status: "pending"}
	for _, cause := range []error{errMovePodNotReady, errMoveRosterMounting, errPrivateCoachPending} {
		if !quickReadinessPoll(op, cause, 1) || quickReadinessPoll(op, errors.New(cause.Error()), 1) {
			t.Fatal("expected sentinel classification")
		}
		started := op
		started.Steps = []any{"work"}
		if quickReadinessPoll(started, cause, 1) {
			t.Fatal("started poll")
		}
	}
	rows := []platformstate.GatewayAssignment{{State: "serving", Slug: "a"}, {State: "serving", Slug: "b"}, {State: "serving", Slug: "c"}}
	if !remountingRoster(rows, []string{"b"}) || remountingRoster(rows, []string{"x"}) || remountingRoster(rows, []string{"a", "a"}) || remountingRoster(rows, nil) {
		t.Fatal("unexpected roster accepted")
	}
}

func TestPostgresAccountClosingThatNeverEnds(t *testing.T) {
	t.Parallel()
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().UnixMilli()
	now := started
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
	metrics := adminapi.NewMetricsRegistry()
	overdue := func(id string) bool {
		t.Helper()
		check(d.observeStalls(ctx, metrics))
		return strings.Contains(metrics.Render(), `glm_operation_stalled{operation_id="`+id+`"`) && strings.Contains(metrics.Render(), `reason="account-closing",state="overdue"} 1`)
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "closing", CreatedAt: 1}))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: "closing", Actor: "fixture", Now: now})
	check(err)
	read := func() platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, plan.SuspensionOperationID)
		check(err)
		return *op
	}

	now = started + closingLimit - 1
	if overdue(plan.SuspensionOperationID) {
		t.Fatal("a suspension younger than an hour is not late")
	}
	now = started + closingLimit
	if !overdue(plan.SuspensionOperationID) || overdue(plan.ErasureOperationID) {
		t.Fatal("a suspension that is an hour old must be reported without a single failed attempt, and only that one")
	}

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	erasure, err := db.Journal.GetOperation(ctx, plan.ErasureOperationID)
	check(err)
	if _, err := d.closingOverdue(stopped, *erasure, now); err != nil {
		t.Fatalf("an erasure that waits for its deadline was looked up: %v", err)
	}

	first, polls := now, 0
	for ; now < first+2*stallInterval; polls++ {
		check(failureErr(d.recordFailure(ctx, read(), now, errIsolatedGuestNotCurrent)))
		if now += 5000; *read().NextAttemptAt > now {
			break
		}
	}
	if slowed := now - first; slowed < stallInterval || slowed > stallInterval+60_000 {
		t.Fatalf("fast retries ended after %d minutes and %d attempts", slowed/60_000, polls)
	}
	for range 25 {
		now = *read().NextAttemptAt
		check(failureErr(d.recordFailure(ctx, read(), now, errIsolatedGuestNotCurrent)))
		if wait := *read().NextAttemptAt - now; wait != 480_000 {
			t.Fatalf("a stalled closing retries after %d ms", wait)
		}
	}
	if !overdue(plan.SuspensionOperationID) || read().StallPark != nil {
		t.Fatal("a stalled closing must stay visible and keep trying")
	}

	check(db.Journal.PatchOperation(ctx, plan.SuspensionOperationID, map[string]any{"status": "succeeded", "completedAt": now}, nil))
	now = plan.EraseAfter + closingLimit - 1
	if overdue(plan.ErasureOperationID) {
		t.Fatal("an erasure is not late before its deadline has passed by an hour")
	}
	now++
	if !overdue(plan.ErasureOperationID) {
		t.Fatal("an erasure an hour past its deadline must be reported")
	}
}

func TestPostgresAccountClosingThatFailedIsReported(t *testing.T) {
	t.Parallel()
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
	metrics := adminapi.NewMetricsRegistry()
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "closing", CreatedAt: 1}))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: "closing", Actor: "fixture", Now: now, EraseNow: true})
	check(err)
	for _, step := range []struct {
		name, operation, status, job string
		reported                     bool
	}{
		{"suspension just failed", plan.SuspensionOperationID, "failed", "suspending", true},
		{"suspension finished", plan.SuspensionOperationID, "succeeded", "hibernating", false},
		{"erasure just failed", plan.ErasureOperationID, "failed", "hibernating", true},
		{"failed erasure settled another way", plan.ErasureOperationID, "failed", "verified", false},
	} {
		check(db.Journal.PatchOperation(ctx, step.operation, map[string]any{"status": step.status, "completedAt": now}, nil))
		check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, map[string]any{"status": step.job}, nil))
		check(d.observeStalls(ctx, metrics))
		if got := strings.Contains(metrics.Render(), `glm_operation_stalled{operation_id="`+step.operation+`"`) && strings.Contains(metrics.Render(), `reason="account-closing-failed",state="overdue"} 1`); got != step.reported {
			t.Fatalf("%s: reported %t", step.name, got)
		}
	}
}

func TestPostgresFailedDrainMoveIsReportedUntilTheUserLeaves(t *testing.T) {
	t.Parallel()
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
	metrics := adminapi.NewMetricsRegistry()
	const uid, from, to = "held", "shared-draining", "shared-replacement"
	for _, id := range []string{from, to, "shared-other"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: uid, CreatedAt: 1, ProvisioningStartedAt: 2}))
	assign := func(gateway string, at int) {
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gateway, UID: uid, Slug: uid, Source: "onboarding", State: "serving", Epoch: at, CreatedAt: int64(at), UpdatedAt: int64(at)}))
		check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": gateway, "gatewayAssignedAt": at}}, nil))
	}
	move := func(id, target, status string, at int64) {
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "migrate-user", "status": status, "origin": "automatic", "createdBy": "glm-controller-placement-policy", "createdAt": at, "steps": []any{}, "gatewayId": target, "inputUid": uid,
			"input": map[string]any{"uid": uid, "userSlug": uid, "fromGatewayId": from, "toGatewayId": target, "source": "continuous-placement-policy"}}))
	}
	pair := func(target string) {
		scaler, err := db.ControllerState.GetSharedPoolScaler(ctx)
		check(err)
		created := scaler == nil
		if created {
			scaler = &platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1}
		}
		scaler.Replacements = []map[string]any{{"sourceGatewayId": from, "targetGatewayId": target}}
		check(db.ControllerState.PutSharedPoolScaler(ctx, *scaler, created, nil))
	}
	settle := func(id, status string) {
		check(db.Journal.PatchOperation(ctx, id, map[string]any{"status": status, "completedAt": now}, nil))
	}
	unreadable := false
	rename := func(table, name string) {
		_, err := db.Pool().Exec(ctx, "ALTER TABLE "+db.Schema()+"."+table+" RENAME TO "+name)
		check(err)
		unreadable = name == "unreadable"
	}
	assign(from, 1)
	move("first", to, "failed", 10)
	account := func(status string) {
		check(db.Users.Patch(ctx, uid, map[string]any{"accountLifecycle": map[string]any{"status": status}}, nil))
	}
	for _, step := range []struct {
		name, reported string
		arrange        func()
	}{
		{"source still runs", "", func() {}},
		{"source drains", "first", func() {
			check(db.Gateways.PatchRoot(ctx, from, map[string]any{"desiredStatus": "draining"}, nil))
			pair(to)
		}},
		{"retry is queued", "", func() { move("retry", to, "pending", 20) }},
		{"retry failed", "retry", func() { settle("retry", "failed") }},
		{"pairing cannot be read", "retry", func() { rename("shared_pool_scaler_state", "unreadable") }},
		{"pairing can be read again", "retry", func() { rename("unreadable", "shared_pool_scaler_state") }},
		{"another replacement takes the drain", "", func() { pair("shared-other") }},
		{"the drain returns to the first replacement", "retry", func() { pair(to) }},
		{"account is suspended", "retry", func() { account("suspended") }},
		{"account is active again", "retry", func() { account("active") }},
		{"user left", "", func() {
			assign(to, 2)
			check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.left"}, func(tx *platformstate.Store) error {
				return tx.Gateways.DeleteAssignment(ctx, from, uid, nil)
			}))
		}},
		{"user came back after the failed moves", "", func() {
			assign(from, 30)
			check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.back"}, func(tx *platformstate.Store) error {
				return tx.Gateways.DeleteAssignment(ctx, to, uid, nil)
			}))
		}},
	} {
		step.arrange()
		if err := d.observeStalls(ctx, metrics); (err != nil) != unreadable {
			t.Fatalf("%s: %v", step.name, err)
		}
		got, state := metrics.Render(), "parked"
		if step.name == "account is suspended" {
			state = "account-inactive"
		}
		want := `glm_operation_stalled{operation_id="` + step.reported + `",kind="migrate-user",reason="shared-drain-held",state="` + state + `"} 1`
		if step.reported == "" && strings.Contains(got, "shared-drain-held") || step.reported != "" && (!strings.Contains(got, want) || strings.Count(got, "shared-drain-held") != 1) {
			t.Fatalf("%s: want %q in\n%s", step.name, step.reported, got)
		}
	}
}
