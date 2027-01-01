package controller

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func testRebuildRollback(t *testing.T, d *deploymentReconciler, handler http.Handler, machine *candidateMachine, op *platformstate.OperationRecord, checks []any, at *time.Time, recreate bool) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, source, target, slug := textField(op.Input, "uid"), textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId"), textField(op.Input, "userSlug")
	api := func(method string, body map[string]any, want int) map[string]any {
		t.Helper()
		data, e := json.Marshal(body)
		check(e)
		req := httptest.NewRequest(method, "/api/admin/operations/"+op.ID+"/rollback-durable-rebuild", strings.NewReader(string(data)))
		req.Header.Set("Authorization", "Bearer fixture-admin")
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
	assertStepSequence(t, parked.Steps, []struct{ name, status string }{
		{"reserve-target", "done"},
		{"quiesce-source", "done"},
		{"exclude-source", "done"},
		{"restore-target", "failed"},
	})
	api("GET", nil, 409)
	epoch := 3
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &source, AssignmentEpoch: &epoch, Schema: "agent_" + slug + "_store", StoreID: "12345678-1234-1234-1234-000000009920", RecordedAt: at.UnixMilli()}
	if recreate {
		store.StoreID = "12345678-1234-1234-1234-000000009921"
	}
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
	if recreate {
		testRollbackRecreatesSource(t, d, machine, op.ID, checks, at, step, read)
		return
	}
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
	check(db.FleetRegistry.Patch(ctx, source, map[string]any{"vmImages": map[string]any{"instanceId": machine.source.ID, "observedAt": at.UnixMilli(), "containers": checks}, "heartbeat": map[string]any{"startedAt": at.UnixMilli(), "lastHeartbeatAt": at.UnixMilli(), "status": "ready", "mountedCustomers": []string{slug}}}, nil))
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
	assertStepSequence(t, result.Steps, []struct{ name, status string }{
		{"reserve-target", "done"},
		{"quiesce-source", "done"},
		{"exclude-source", "done"},
		{"restore-target", "failed"},
		{"exclude-target", "done"},
		{"resume-source-scheduler", "done"},
		{"resume-source-ingress", "done"},
		{"verify-source", "done"},
	})
	for _, id := range []string{target, source} {
		root, e := db.Gateways.GetRoot(ctx, id)
		check(e)
		if root.RuntimeRestartFence != nil {
			t.Fatal("restart fence leaked")
		}
	}
}

// The armed rollback's original guest is deleted while its home disk survives.
func testRollbackRecreatesSource(t *testing.T, d *deploymentReconciler, machine *candidateMachine, id string, checks []any, at *time.Time, step func() error, read func() *platformstate.OperationRecord) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	op := read()
	uid, source, target, slug := textField(op.Input, "uid"), textField(op.Input, "fromGatewayId"), textField(op.Input, "toGatewayId"), textField(op.Input, "userSlug")
	original := textField(op.Input, "sourceInstanceId")
	receipt := func() map[string]any { return nestedMap(read().SourceRuntimeRecovery, "parkedRollback") }
	registry := func(g string) *platformstate.FleetRegistryRecord {
		rt, err := db.FleetRegistry.Get(ctx, g)
		check(err)
		return rt
	}
	machine.clock, machine.sourceGone = at, true
	held := func(name string, want error, change, undo func()) {
		t.Helper()
		change()
		err := step()
		undo()
		var refusal *adminapi.HTTPRefusalError
		if want == nil && !errors.As(err, &refusal) || want != nil && !errors.Is(err, want) || receipt()["phase"] != "armed" || machine.state.Status != "RUNNING" || machine.attempts != 0 {
			t.Fatalf("%s: %v phase=%v target=%s", name, err, receipt()["phase"], machine.state.Status)
		}
	}
	held("unreadable compute", errSourceUnreadable, func() { machine.getErr = errors.New("compute unavailable") }, func() { machine.getErr = nil })
	held("attached or missing home disk", errSourceHomeUnproven, func() { machine.homeAttached = true }, func() { machine.homeAttached = false })
	held("another instance under the name", errSourceNameHeld, func() { machine.impostor = true }, func() { machine.impostor = false })
	changed := maps.Clone(machine.sourceHome)
	changed["sizeGb"] = 31
	held("record and receipt disagree", nil, func() {
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": changed}}, nil))
	}, func() {
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": machine.sourceHome}}, nil))
	})

	check(step())
	if receipt()["phase"] != "target-excluded" || machine.state.Status != "TERMINATED" || machine.attempts != 0 {
		t.Fatal("target not excluded on proof that the original guest is gone")
	}
	check(step())
	plan := nestedMap(receipt(), "sourceRecreation")
	if plan["phase"] != "creating" || number(plan["requestedAt"]) != at.UnixMilli() || plan["homeDiskId"] != "456" || nestedMap(plan, "image")["id"] != "101" || machine.attempts != 0 {
		t.Fatal("recreation intent missing", plan)
	}

	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": changed}}, nil))
	var refusal *adminapi.HTTPRefusalError
	if err := step(); !errors.As(err, &refusal) || machine.attempts != 0 {
		t.Fatal("created a guest while the home record and receipt disagree", err)
	}
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": machine.sourceHome}}, nil))

	machine.changed = true
	if err := step(); !errors.Is(err, errSourceImage) || machine.attempts != 0 {
		t.Fatal("created a guest without its recorded image", err)
	}
	machine.changed = false

	// An intent is not permission to create on an occupied home or name.
	machine.homeAttached = true
	if err := step(); err == nil || machine.attempts != 0 {
		t.Fatal("attempted creation with an attached home", err)
	}
	machine.homeAttached, machine.impostor = false, true
	if err := step(); !errors.Is(err, errSourceNameHeld) || machine.attempts != 0 {
		t.Fatal("attempted creation while the old name was occupied", err)
	}
	machine.impostor = false
	machine.createErr = errors.New("quota exhausted")
	start := *at
	for range 60 {
		*at = at.Add(time.Minute)
		_ = d.operationTick(ctx)
	}
	history, _ := read().Output["retryHistory"].([]any)
	last, _ := history[len(history)-1].(map[string]any)
	if machine.attempts < 2 || machine.attempts > 10 || last["error"] != errSourceCreate.Error() || read().Status != "running" {
		t.Fatalf("failing creation retried %d times in %s, last error %v", machine.attempts, at.Sub(start), last["error"])
	}
	machine.createErr, machine.attempts = nil, 0
	check(db.Journal.PatchOperation(ctx, id, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(*read())))

	machine.afterCreate = func() {
		check(db.Journal.PatchOperation(ctx, id, map[string]any{"lastProgressAt": at.UnixMilli() + 1}, opFence(*read())))
	}
	if err := step(); err == nil || machine.recreations != 1 || registry(source).VM["instanceId"] != original {
		t.Fatal("recreation recorded despite the failed write", err)
	}
	// The home is now attached. The provider inventory, disk evidence and
	// the original name must all still agree before recording the guest.
	replacement := machine.recreated
	unchanged := func(label string, want error) {
		t.Helper()
		err := step()
		if !errors.Is(err, want) || machine.attempts != 1 || registry(source).VM["instanceId"] != original ||
			nestedMap(receipt(), "sourceRecreation")["phase"] != "creating" {
			t.Fatalf("%s allowed adoption or another creation: %v", label, err)
		}
	}
	machine.impostor = true
	unchanged("occupied legacy name", errSourceNameHeld)
	machine.impostor = false
	machine.recreatedDisks.BootImageID = "999"
	unchanged("different boot image", errSourceCreate)
	machine.recreatedDisks.BootImageID = "101"
	machine.recreatedDisks.Home["id"] = "999"
	unchanged("different home", errSourceCreate)
	machine.recreatedDisks.Home["id"] = machine.sourceHome["id"]
	machine.recreatedDisks.BootDiskID = "457"
	unchanged("reused boot disk", errSourceUnrecorded)
	machine.recreatedDisks.BootDiskID = "458"
	createdAt := replacement.CreationTimestamp
	replacement.CreationTimestamp = time.UnixMilli(number(plan["requestedAt"]) - 1).UTC().Format(time.RFC3339Nano)
	unchanged("VM predating this intent", errSourceUnrecorded)
	replacement.CreationTimestamp = createdAt
	// Modern homes reuse the original computer name. Only the verified
	// instance is allowed to occupy it, even on a second provider read.
	run := rollbackRun{d: d, op: *read()}
	check(run.current(ctx))
	run.Source.Runtime.VM["instanceName"] = replacement.Name
	check(run.checkSourceName(ctx, replacement))
	other := *replacement
	other.ID = "999"
	if !errors.Is(run.checkSourceName(ctx, &other), errSourceNameHeld) {
		t.Fatal("accepted another guest under the replacement name")
	}
	check(step())
	created := nestedMap(receipt(), "sourceRecreation")
	vm := registry(source).VM
	if machine.recreations != 1 || machine.attempts != 1 || created["phase"] != "created" || created["instanceId"] != "71599" || created["bootDiskId"] != "458" || vm["instanceId"] != "71599" || vm["instanceName"] != machine.recreated.Name || vm["status"] != "RUNNING" || machine.recreatedHome != machine.sourceHome["source"] {
		t.Fatal("recreated guest not adopted exactly once", machine.recreations, machine.attempts, created, vm)
	}
	if machine.recreated.Name != computerName(d.releaseEnvironment, uid) || machine.recreated.Labels["purpose"] != "octogee-computer" || nestedMap(registry(source).VMHome, "durableRebuildCandidate")["phase"] != "promoted" {
		t.Fatal("former candidate source recreated under candidate identity", machine.recreated.Name, machine.recreated.Labels)
	}

	guest := machine.recreated
	lost := func(phase string) {
		t.Helper()
		machine.recreated, machine.deleted = nil, guest.Name
		for range 3 {
			*at = at.Add(10 * time.Minute)
			check(db.Journal.PatchOperation(ctx, id, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(*read())))
			_ = d.operationTick(ctx)
		}
		history, _ := read().Output["retryHistory"].([]any)
		last, _ := history[len(history)-1].(map[string]any)
		if last["error"] != errRecreatedGuestLost.Error() || read().Status != "running" || receipt()["phase"] != phase || machine.recreations != 1 || machine.attempts != 1 || registry(source).VM["instanceId"] != "71599" {
			t.Fatalf("%s: deleted recreated guest gave %v, phase %v, %d creations", phase, last["error"], receipt()["phase"], machine.attempts)
		}
		machine.homeAttached = true
		check(db.Journal.PatchOperation(ctx, id, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(*read())))
		if err := step(); !errors.Is(err, errSourceHomeUnproven) || machine.attempts != 1 {
			t.Fatal(phase, ": attached home not reported", err)
		}
		machine.homeAttached, machine.recreated, machine.deleted = false, guest, ""
		check(db.Journal.PatchOperation(ctx, id, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(*read())))
	}
	lost("target-excluded")

	resumes := machine.schedulerResumes
	if err := step(); !errors.Is(err, errRebuildAck) {
		t.Fatal("served the recreated guest before it reported ready", err)
	}
	ready := func() {
		check(db.FleetRegistry.Patch(ctx, source, map[string]any{"vmImages": map[string]any{"instanceId": "71599", "observedAt": at.UnixMilli(), "containers": checks}, "heartbeat": map[string]any{"startedAt": at.UnixMilli(), "lastHeartbeatAt": at.UnixMilli(), "status": "ready", "mountedCustomers": []string{slug}}}, nil))
	}
	ready()
	for _, phase := range []string{"scheduler-resumed", "ingress-resumed", "complete"} {
		check(step())
		if receipt()["phase"] != phase {
			t.Fatal(phase)
		}
		if phase == "scheduler-resumed" {
			lost(phase)
			ready()
		}
	}

	result := read()
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	if result.Status != "failed" || result.RolledBack == nil || !*result.RolledBack || result.CompletedAt == nil || ptrString(result.Error) != "durable rebuild rolled back to the original serving Builder" || result.Output["durableRebuildRollbackCompleted"] != true {
		t.Fatal("rollback not completed", result.Status, result.Error)
	}
	assertStepSequence(t, result.Steps, []struct{ name, status string }{
		{"reserve-target", "done"},
		{"quiesce-source", "done"},
		{"exclude-source", "done"},
		{"restore-target", "failed"},
		{"exclude-target", "done"},
		{"resume-source-scheduler", "done"},
		{"resume-source-ingress", "done"},
		{"verify-source", "done"},
	})
	if owner.Gateway.GatewayID != source || owner.Home.HomeDisk["id"] != "456" || owner.Home.HomeDisk["id"] != machine.sourceHome["id"] || owner.Fences.ComputerRecovery != nil || owner.Fences.Migration != nil || owner.Fences.RestoreFence != nil || number(owner.ActivationLease["recoveryReadyAt"]) != at.UnixMilli() {
		t.Fatal("owner custody not restored on the original home", owner.Gateway, owner.Home.HomeDisk, owner.Fences)
	}
	served, err := db.Gateways.GetAssignment(ctx, source, uid)
	check(err)
	excluded, err := db.Gateways.GetAssignment(ctx, target, uid)
	check(err)
	if served == nil || served.State != "serving" || served.Epoch != 3 || excluded != nil {
		t.Fatal("assignments not restored", served, excluded)
	}
	for g, status := range map[string]string{source: "running", target: "paused"} {
		root, err := db.Gateways.GetRoot(ctx, g)
		check(err)
		if root.RuntimeRestartFence != nil || root.DesiredStatus != status {
			t.Fatal("gateway left fenced or in the wrong state", g, root.DesiredStatus)
		}
	}
	candidate := registry(target)
	if candidate.VM["status"] != "TERMINATED" || candidate.VM["instanceId"] != machine.vmID || machine.state.Status != "TERMINATED" || nestedMap(candidate.VMHome, "durableRebuildCandidate")["home"] == nil {
		t.Fatal("candidate guest or disks were touched beyond exclusion")
	}
	if machine.schedulerResumes != resumes+1 || machine.recreations != 1 {
		t.Fatal("schedules resumed", machine.schedulerResumes-resumes, "times; guests created", machine.recreations)
	}
}
