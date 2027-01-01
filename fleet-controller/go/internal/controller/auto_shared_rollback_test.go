package controller

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testSharedCompensation(t *testing.T, d *deploymentReconciler, prior platformstate.OperationRecord, pods [2]surge.SurgePod, repaired bool) {
	src := pods[0]
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	uid, slug, store := "u-rollback-shared", "back", "bbbbbbbb-0000-0000-0000-000000000004"
	if repaired {
		uid, slug, store = "u-repaired-shared", "repaired", "bbbbbbbb-0000-0000-0000-000000000005"
	}
	from, to := textField(prior.Input, "fromGatewayId"), textField(prior.Input, "toGatewayId")
	now := d.now().UnixMilli()
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "back"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	row := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, State: "quiescing", Epoch: 1, Source: "migrate-user", CreatedAt: 1, UpdatedAt: now}
	id := adminapi.SharedDrainMove(row, to, 0).ID
	row.UpdatedByOperationID = &id
	i := maps.Clone(prior.Input)
	i["uid"], i["userSlug"], i["expectedSourceEpoch"] = uid, slug, row.Epoch
	delete(i, "sharedRebuildRetryOf")
	delete(i, "sharedRebuildRetryAuditId")
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "migrate-user", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "gatewayId": to, "inputUid": uid, "createdAt": 1, "startedAt": now, "status": "running", "input": i, "output": map[string]any{"sharedRebuildVersion": "1", "phase": "quiescing"}, "steps": []any{}}))
	check(db.Gateways.CreateAssignment(ctx, row))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}}, nil))
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": id, "state": "preparing", "startedAt": now}, "absent"))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &row.GatewayID, AssignmentEpoch: &row.Epoch, Schema: "agent_" + slug, StoreID: store, RecordedAt: 1}))
	mounted := false
	var calls []string
	d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		ack := map[string]any{"slug": slug, "migrationId": "mig-" + id}
		if action != "fleet-state" {
			if b["slug"] != slug || b["migrationId"] != "mig-"+id || req.Header.Get("X-Fleet-Controller-Signature") == "" || !mounted {
				t.Fatal("unauthorized source call")
			}
			calls = append(calls, action)
		}
		switch action {
		case "fleet-state":
			customers := []string{"neighbor"}
			if mounted {
				customers = append(customers, slug)
			}
			ack = map[string]any{"gatewayId": from, "startedAt": 1, "podUid": src.UID, "customers": customers, "migratingIn": []any{}, "status": "ready"}
		case "scheduler":
			if b["phase"] != "resume" {
				t.Fatal("source scheduler not resumed")
			}
			ack["operationId"], ack["phase"], ack["drained"] = b["migrationId"], "resume", true
		case "resume":
			ack["resumed"] = true
		default:
			t.Fatal(action)
		}
		w := httptest.NewRecorder()
		check(json.NewEncoder(w).Encode(ack))
		return w.Result(), nil
	})
	read := func() platformstate.OperationRecord { op, e := db.Journal.GetOperation(ctx, id); check(e); return *op }
	if d.compensateAutomatic(ctx, read()) == nil || read().SourceRuntimeRecovery != nil {
		t.Fatal("resumed an unmounted source")
	}
	mounted = true
	check(d.compensateAutomatic(ctx, read()))
	assertStepSequence(t, read().Steps, []struct{ name, status string }{
		{"quiesce-source", "failed"},
		{"resume-source-scheduler", "running"},
	})
	check(d.durableRebuildStep(ctx, read()))
	assertStepSequence(t, read().Steps, []struct{ name, status string }{
		{"quiesce-source", "failed"},
		{"resume-source-scheduler", "done"},
		{"resume-source-ingress", "running"},
	})
	mounted = false
	if d.advanceOperation(ctx, read()) == nil {
		t.Fatal("resumed after losing owner")
	}
	assertStepSequence(t, read().Steps, []struct{ name, status string }{
		{"quiesce-source", "failed"},
		{"resume-source-scheduler", "done"},
		{"resume-source-ingress", "running"},
	})
	mounted = true
	check(d.advanceOperation(ctx, read()))
	current := read()
	assertStepSequence(t, current.Steps, []struct{ name, status string }{
		{"resume-source-scheduler", "done"},
		{"resume-source-ingress", "done"},
	})
	a, e := db.Gateways.GetAssignment(ctx, from, uid)
	check(e)
	u, e := db.Users.Get(ctx, uid)
	check(e)
	if current.Status != "failed" || current.RolledBack == nil || !*current.RolledBack || current.SourceRuntimeRecovery["sharedSourceRollback"] != "complete" || current.RestoreAttempt != nil || len(current.AttemptHistory) != 1 || a.State != "serving" || u.Fences.Migration != nil || strings.Join(calls, ",") != "scheduler,resume" {
		t.Fatal("rollback incomplete")
	}

	srv := sharedRetryServer(t, d)
	retry := func(query string, status int) string {
		t.Helper()
		rec := postSharedRetry(srv, id, query)
		if rec.Code != status {
			t.Fatalf("retry got %d wanted %d: %s", rec.Code, status, rec.Body.String())
		}
		var reply map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &reply))
		return textField(reply, "retryOperationId")
	}
	heartbeat := func(id, member string) { recordSharedHeartbeat(t, db, id, member, d.now()) }
	heartbeat(from, slug)
	heartbeat(to, slug)
	retry("", 409)
	heartbeat(to, "neighbor")
	if repaired {
		testRepairedSharedRetry(t, d, current, pods, retry)
		return
	}
	retry("?dryRun=true", 200)
	// A heartbeat carries the database's time, which can be ahead of the controller's.
	ahead := d.now().Add(10 * time.Second)
	recordSharedHeartbeat(t, db, from, slug, ahead)
	recordSharedHeartbeat(t, db, to, "neighbor", ahead)
	retry("?dryRun=true", 200)
	heartbeat(from, slug)
	heartbeat(to, "neighbor")
	// Demand can arrive after rollback. Only an unallocated request matching
	// the original source is eligible for the normal Shared drain.
	request := recoveryMap{"status": "requested", "generation": 2, "leaseId": "retry-request", "sourceGatewayId": from, "sourceAssignmentEpoch": row.Epoch}
	setLease := func(l recoveryMap) {
		t.Helper()
		check(db.Users.SetActivationLease(ctx, uid, l, platformstate.ActivationLeaseFence{}))
	}
	for key, value := range (recoveryMap{"targetGatewayId": "allocated", "sourceAssignmentEpoch": row.Epoch + 1, "sourceGatewayId": to}) {
		wrong := maps.Clone(request)
		wrong[key] = value
		setLease(wrong)
		retry("?dryRun=true", 409)
	}
	setLease(request)
	retry("?dryRun=true", 200)
	active, e := db.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	check(e)
	if len(active) != 0 {
		t.Fatal("dry run changed operations")
	}
	child := retry("", 202)
	if child == "" || retry("", 202) != child {
		t.Fatal("retry did not replay")
	}
	op, e := db.Journal.GetOperation(ctx, child)
	check(e)
	if op == nil || op.Status != "pending" || op.Input["sharedRebuildRetryOf"] != id {
		t.Fatal("missing child")
	}
	for _, bad := range []string{"exclusion", "cutover", "missing rollback", "duplicate ingress", "wrong epoch"} {
		broken := current
		broken.SourceRuntimeRecovery = maps.Clone(current.SourceRuntimeRecovery)
		broken.Input = maps.Clone(current.Input)
		switch bad {
		case "exclusion":
			broken.SourceRuntimeRecovery["sharedSourceExclusionStarted"] = map[string]any{}
		case "cutover":
			broken.CutoverCommittedAt = &now
		case "missing rollback":
			broken.RolledBack = nil
		case "wrong epoch":
			broken.Input["expectedSourceEpoch"] = 2
		case "duplicate ingress":
			entry, _ := current.AttemptHistory[0].(map[string]any)
			last := maps.Clone(entry)
			steps, _ := last["steps"].([]any)
			last["steps"] = append(steps[:len(steps):len(steps)], steps[len(steps)-1])
			broken.AttemptHistory = []any{last}
		}
		ok, e := adminapi.IsSharedRetryParent(ctx, db, *op, broken)
		check(e)
		if ok {
			t.Fatalf("accepted invalid parent: %s", bad)
		}
	}
	ok, e := adminapi.IsSharedRetryParent(ctx, db, *op, current)
	check(e)
	if !ok {
		t.Fatal("retry audit not bound to compensated operation")
	}
	initial, e := migration.ReadMove(ctx, db, *op)
	check(e)
	if !automaticSharedPolicy(initial) {
		t.Fatal("retry not recognized")
	}
	check(adminapi.VerifySharedRetry(ctx, db, *op, now))
	owner, e := db.Users.Get(ctx, uid)
	check(e)
	if owner.ActivationLease["status"] != "requested" || owner.ActivationLease["leaseId"] != "retry-request" || owner.ActivationLease["targetGatewayId"] != nil {
		t.Fatal("retry changed the unallocated Builder request")
	}
	allocated := maps.Clone(request)
	allocated["targetGatewayId"] = "claimed"
	setLease(allocated)
	if adminapi.VerifySharedRetry(ctx, db, *op, now) == nil {
		t.Fatal("retry ignored a subsequent Builder allocation")
	}
	setLease(request)
	heartbeat(to, slug)
	if adminapi.VerifySharedRetry(ctx, db, *op, now) == nil {
		t.Fatal("retry allowed on occupied destination")
	}
	heartbeat(to, "neighbor")
	op.Input["sharedRebuildRetryAuditId"] = "wrong"
	if adminapi.VerifySharedRetry(ctx, db, *op, now) == nil {
		t.Fatal("accepted wrong audit")
	}
	// Settle this fixture before exercising recover-source on the same gateway.
	check(db.Journal.PatchOperation(ctx, child, recoveryMap{"status": "failed", "completedAt": now, "error": "fixture stopped before claim"}, opFence(*op)))
}

func sharedRetryServer(t *testing.T, d *deploymentReconciler) *adminapi.Server {
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: d.store, Now: d.now, Identity: fixtureAdminIdentity()})
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	return srv
}

func postSharedRetry(srv *adminapi.Server, id, query string) *httptest.ResponseRecorder {
	return postOperatorAction(srv, id, "retry-shared-rebuild"+query, "retry-"+id, `{"reason":"verified original source restored"}`)
}

func postOperatorAction(srv *adminapi.Server, id, action, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/admin/operations/"+id+"/"+action, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer fixture")
	r.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	return rec
}
