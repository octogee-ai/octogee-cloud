package controller

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func testRebuildRollback(t *testing.T, d *deploymentReconciler, handler http.Handler, machine *candidateMachine, op *platformstate.OperationRecord, checks []any, at *time.Time) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, source, target := textField(op.Input, "uid"), textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId")
	api := func(method string, body map[string]any, want int) map[string]any {
		t.Helper()
		data, e := json.Marshal(body)
		check(e)
		req := httptest.NewRequest(method, "/api/admin/operations/"+op.ID+"/rollback-durable-rebuild", strings.NewReader(string(data)))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("rollback wanted %d received %d %s", want, rec.Code, rec.Body.String())
		}
		return out
	}
	read := func() *platformstate.OperationRecord {
		current, e := db.Journal.GetOperation(ctx, op.ID)
		check(e)
		return current
	}
	api("GET", nil, 409)
	for n := range 4 {
		if n == 3 {
			*at = at.Add(31 * time.Minute)
		}
		check(d.trackRebuildStall(ctx, *read(), errRebuildAck))
	}
	parked := read()
	auditID := textField(parked.StallPark, "auditId")
	audit, e := db.Journal.GetAudit(ctx, auditID)
	check(e)
	if audit["action_claim_id"] != auditID || audit["action_started_at"] != at.UnixMilli() ||
		audit["action_recovery_count"] != int32(0) || audit["expire_at"] != at.Add(30*24*time.Hour).UnixMilli() {
		t.Fatal("incomplete stalled operation audit")
	}
	if parked.Status != "pending" || parked.StartedAt != nil || len(selectOperations([]platformstate.OperationRecord{*parked}, at.UnixMilli())) != 0 {
		t.Fatal("stalled rebuild can run", parked.Status, parked.Output)
	}
	api("GET", nil, 409)
	epoch := 3
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-undo-coach", GatewayID: &source, AssignmentEpoch: &epoch, Schema: "agent_undo_store", StoreID: "12345678-1234-1234-1234-000000009920", RecordedAt: at.UnixMilli()}
	check(db.AgentStores.Put(ctx, uid, store))
	plan := api("GET", nil, 200)
	if plan["sourceGatewayId"] != source || plan["targetGatewayId"] != target || number(plan["parkedAt"]) != at.UnixMilli() {
		t.Fatal(plan)
	}
	stale := maps.Clone(plan)
	stale["targetAssignmentEpoch"] = 6
	api("POST", map[string]any{"plan": stale, "reason": "fixture"}, 409)
	api("POST", map[string]any{"plan": plan, "reason": "fixture"}, 202)
	api("POST", map[string]any{"plan": plan, "reason": "fixture"}, 409)
	owner, e := db.Users.Get(ctx, uid)
	check(e)
	if owner.Fences.RestoreFence != nil || owner.Fences.ComputerRecovery == nil || owner.Fences.Migration == nil {
		t.Fatal("incorrect fences after rollback admission")
	}
	step := func() error {
		j := read()
		if len(selectOperations([]platformstate.OperationRecord{*j}, at.UnixMilli())) != 1 {
			t.Fatal("rollback was not selected")
		}
		return d.advanceOperation(ctx, *j)
	}
	check(step())
	testRollbackOfDeletedGuest(t, d, machine, op.ID, source, target, at)
	machine.home["id"] = "123"
	if step() == nil || machine.state.Status != "RUNNING" || machine.source.Status != "TERMINATED" {
		t.Fatal("rollback stopped a different VM")
	}
	machine.home["id"] = machine.homeID
	check(step())
	if machine.state.Status != "TERMINATED" || machine.source.Status != "TERMINATED" {
		t.Fatal("overlapping writers")
	}
	machine.boot = *at
	check(step())
	if machine.source.Status != "RUNNING" || step() == nil {
		t.Fatal("resumed before verifying original Builder boot")
	}
	check(db.FleetRegistry.Patch(ctx, source, map[string]any{"vmImages": map[string]any{"instanceId": machine.source.ID, "observedAt": at.UnixMilli(), "containers": checks}, "heartbeat": map[string]any{"startedAt": at.UnixMilli(), "lastHeartbeatAt": at.UnixMilli(), "status": "ready", "mountedCustomers": []string{"undo"}}}, nil))
	for _, phase := range []string{"scheduler-resumed", "ingress-resumed", "complete"} {
		check(step())
		if nestedMap(read().SourceRuntimeRecovery, "parkedRollback")["phase"] != phase {
			t.Fatal(phase)
		}
	}
	result := read()
	owner, e = db.Users.Get(ctx, uid)
	check(e)
	if result.Status != "failed" || result.RolledBack == nil || !*result.RolledBack || owner.Gateway.GatewayID != source || owner.Fences.ComputerRecovery != nil || owner.Fences.Migration != nil || owner.Home.HomeDisk["id"] != "456" {
		t.Fatal("original custody not restored")
	}
	for _, id := range []string{target, source} {
		root, e := db.Gateways.GetRoot(ctx, id)
		check(e)
		if root.RuntimeRestartFence != nil {
			t.Fatal("restart fence leaked")
		}
	}
}

// The original guest of an armed rollback is deleted. A deleted instance
// never returns under its ID, so the rollback can never boot it again.
func testRollbackOfDeletedGuest(t *testing.T, d *deploymentReconciler, machine *candidateMachine, id, source, target string, at *time.Time) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	before := *at
	machine.sourceGone = true
	defer func() {
		machine.sourceGone = false
		*at = before
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		if op.NextAttemptAt != nil {
			check(db.Journal.PatchOperation(ctx, id, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(*op)))
		}
	}()
	for range 24 {
		*at = at.Add(10 * time.Minute)
		_ = d.operationTick(ctx)
		_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: d.now})
		check(err)
		_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: at.UnixMilli(), Now: d.now})
		check(err)
	}
	op, err := db.Journal.GetOperation(ctx, id)
	check(err)
	owner, err := db.Users.Get(ctx, textField(op.Input, "uid"))
	check(err)
	fenced := []string{}
	for _, g := range []string{source, target} {
		root, err := db.Gateways.GetRoot(ctx, g)
		check(err)
		if root.RuntimeRestartFence != nil {
			fenced = append(fenced, g)
		}
	}
	t.Logf("after %s with the original guest deleted: status=%s phase=%v error=%v; fenced gateways=%v; user gateway=%s computerRecovery=%v migration=%v", at.Sub(before), op.Status, nestedMap(op.SourceRuntimeRecovery, "parkedRollback")["phase"], op.Error, fenced, owner.Gateway.GatewayID, owner.Fences.ComputerRecovery != nil, owner.Fences.Migration != nil)
	if op.Status == "running" || op.Status == "pending" {
		t.Errorf("a rollback whose original guest was deleted is still %s after %s", op.Status, at.Sub(before))
	}
}
