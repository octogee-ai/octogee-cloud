package adminapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testRecoveredReset(t *testing.T, db *platformstate.Store) {
	type rec = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, target = "reset-user", "reset", "shared-reset"
	const operation = "recover-disposable-reset-reset-user-shared-reset-4"
	previous := "recover-disposable-reset-user-isolated-1"
	now := int64(300000)
	srv := NewServer(ServerDeps{Store: db, Now: func() time.Time { return time.UnixMilli(now) }, Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
		return VerifiedIdentity{Operator: true, OperatorOnly: true, OwnerID: "fixture"}, nil
	}}})
	defer srv.Shutdown(ctx)
	post := func(path string, payload rec, status int, expect string) {
		t.Helper()
		body, err := json.Marshal(payload)
		check(err)
		req := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		if out.Code != status || !strings.Contains(out.Body.String(), expect) {
			t.Fatalf("status %d %s, wanted %d %q", out.Code, out.Body.String(), status, expect)
		}
	}
	send := func(dry bool, epoch any, status int, expect string) {
		t.Helper()
		path := "/api/admin/users/" + uid + "/runtime-reset"
		if dry {
			path += "?dryRun=true"
		}
		post(path, rec{"slug": slug, "previousRecoveryOperationId": previous, "targetGatewayId": target, "expectedAssignmentEpoch": epoch}, status, expect)
	}
	check(db.Config.PatchOrchestrator(ctx, rec{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	send(false, 4, 409, "placement-owner")
	check(db.Config.PatchOrchestrator(ctx, rec{"placementAutomationOwner": "client", "placementAutomationYieldedAt": now}, ""))
	for _, invalid := range []any{-1, 0, 1.5, "4", nil} {
		send(false, invalid, 400, "expectedAssignmentEpoch")
	}
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": target, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "retired", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	send(true, 4, 409, "precondition-failed")
	check(db.Gateways.PatchRoot(ctx, target, rec{"desiredStatus": "running"}, nil))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: target, Source: "repair", State: "serving", Epoch: 4, UpdatedByOperationID: &previous, CreatedAt: 2, UpdatedAt: 3}))
	check(db.Users.Patch(ctx, uid, rec{"gateway": rec{"gatewayId": target, "gatewayAssignedAt": 3}}, nil))
	input := rec{"uid": uid, "slug": slug, "recoveryKind": "recover-disposable-customer", "fromGatewayId": "isolated", "toGatewayId": target, "sourceEpoch": 3, "disposableLease": rec{"leaseId": "lease", "generation": 1}}
	check(db.Journal.CreateOperation(ctx, rec{"id": previous, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdBy": placementPolicyActor, "gatewayId": target, "inputUid": uid, "createdAt": 1, "completedAt": 3, "input": input, "steps": []any{}}))
	send(false, 5, 409, "previous disposable recovery fence changed")
	hb := rec{"lastHeartbeatAt": 1, "mountedCustomers": []any{}}
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": target, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{}, "heartbeat": hb}))
	send(false, 4, 409, "fleet-state-changed")
	hb["lastHeartbeatAt"], hb["mountedCustomers"] = now, []any{slug}
	check(db.FleetRegistry.Patch(ctx, target, rec{"heartbeat": hb}, nil))
	send(true, 4, 409, "fleet-state-changed")
	hb["mountedCustomers"] = []any{}
	check(db.FleetRegistry.Patch(ctx, target, rec{"heartbeat": hb}, nil))
	send(true, 4, 200, "dryRun")
	op, err := db.Journal.GetOperation(ctx, operation)
	check(err)
	if op != nil {
		t.Fatal("dry run wrote a journal entry")
	}
	send(false, 4, 200, `"outcome":"committed"`)
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	marker := owner.Fences.RuntimeReset
	a, err := db.Gateways.GetAssignment(ctx, target, uid)
	check(err)
	op, err = db.Journal.GetOperation(ctx, operation)
	check(err)
	if op == nil || op.Status != "succeeded" || op.Input["previousRecoveryOperationId"] != previous ||
		a.Epoch != 5 || ptrStringValue(a.UpdatedByOperationID) != operation || marker["operationId"] != operation ||
		marker["status"] != "pending" || marker["disposableLeaseId"] != "lease" || rollbackNumber(marker["generation"]) != 5 {
		t.Fatal("reset and assignment are not bound to the same recovery")
	}
	now++
	send(false, 4, 200, "already-committed")

	const next = "shared-resetnext"
	check(db.Users.Patch(ctx, uid, rec{"openclaw": rec{"status": "complete"}, "provisioning": rec{"status": "complete"}}, nil))
	check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": next, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": next, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{},
		"heartbeat": rec{"status": "ready", "lastHeartbeatAt": now, "mountedCustomers": []any{}}, "kubernetes": rec{"status": "ready", "observedAt": now, "totalPods": 1, "readyPods": 1}}))
	a, err = db.Gateways.GetAssignment(ctx, target, uid)
	check(err)
	move := SharedDrainMove(*a, next, 0)
	moveBody := rec{"slug": slug, "fromGatewayId": target, "toGatewayId": next, "source": placementSource, "operationId": move.ID, "expectedTargetUsersAtMost": 10}
	movePath := "/api/admin/users/" + uid + "/placement-migrations?dryRun=true"
	deletionPath := "/api/admin/users/" + uid + "/delete"
	post(movePath, moveBody, 409, "runtime-reset-pending")
	post(deletionPath, rec{}, 409, "")

	ack := maps.Clone(marker)
	ack["status"], ack["acknowledgedAt"] = "acknowledged", platformstate.ServerNowMarker
	check(db.Users.SetFence(ctx, uid, "runtimeReset", ack, marker))
	owner, err = db.Users.Get(ctx, uid)
	check(err)
	ack = owner.Fences.RuntimeReset
	send(false, 4, 200, "already-committed")
	post(movePath, moveBody, 200, `"dryRun":true`)
	stale := maps.Clone(ack)
	stale["disposableLeaseId"] = "other"
	check(db.Users.SetFence(ctx, uid, "runtimeReset", stale, ack))
	send(false, 4, 409, "conflicts with current state")
	post(deletionPath, rec{}, 202, "deletionId")
}
