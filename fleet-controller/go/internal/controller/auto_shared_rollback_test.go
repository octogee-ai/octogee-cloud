package controller

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testSharedCompensation(t *testing.T, d *deploymentReconciler, prior platformstate.OperationRecord, src surge.SurgePod) {
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const uid, slug = "u-rollback-shared", "back"
	from, to := textField(prior.Input, "fromGatewayId"), textField(prior.Input, "toGatewayId")
	now := d.now().UnixMilli()
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "back"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	row := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, State: "quiescing", Epoch: 1, Source: "migrate-user", CreatedAt: 1, UpdatedAt: now}
	id := adminapi.SharedDrainMove(row, to, 0).ID
	row.UpdatedByOperationID = &id
	i := maps.Clone(prior.Input)
	i["uid"], i["userSlug"], i["expectedSourceEpoch"] = uid, slug, row.Epoch
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "migrate-user", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "gatewayId": to, "inputUid": uid, "createdAt": 1, "startedAt": now, "status": "running", "input": i, "output": map[string]any{"sharedRebuildVersion": "1", "phase": "quiescing"}, "steps": []any{}}))
	check(db.Gateways.CreateAssignment(ctx, row))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}}, nil))
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": id, "state": "preparing", "startedAt": now}, "absent"))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-back-coach", GatewayID: &row.GatewayID, AssignmentEpoch: &row.Epoch, Schema: "agent_back", StoreID: "bbbbbbbb-0000-0000-0000-000000000004", RecordedAt: 1}))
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
	check(d.advanceOperation(ctx, read()))
	mounted = false
	if d.advanceOperation(ctx, read()) == nil {
		t.Fatal("resumed after losing owner")
	}
	mounted = true
	check(d.advanceOperation(ctx, read()))
	current := read()
	a, e := db.Gateways.GetAssignment(ctx, from, uid)
	check(e)
	u, e := db.Users.Get(ctx, uid)
	check(e)
	if current.Status != "failed" || current.RolledBack == nil || !*current.RolledBack || current.SourceRuntimeRecovery["sharedSourceRollback"] != "complete" || current.RestoreAttempt != nil || len(current.AttemptHistory) != 1 || a.State != "serving" || u.Fences.Migration != nil || strings.Join(calls, ",") != "scheduler,resume" {
		t.Fatal("rollback incomplete")
	}
}
