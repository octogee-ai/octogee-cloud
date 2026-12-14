package controller

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func testSharedAdmin(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	now := time.Now()
	check(db.Config.PatchOrchestrator(ctx, recoveryMap{"placementAutomationOwner": "client", "placementAutomationYieldedAt": now.UnixMilli()}, ""))
	defer func() {
		check(db.Config.PatchOrchestrator(ctx, recoveryMap{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	}()
	const uid, slug, from, to, id = "u-drain", "drain", "shared-drain", "shared-drain2", "move-drain"
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: func() time.Time { return now }})
	defer srv.Shutdown(ctx)
	request := func(path string, body recoveryMap, want int) recoveryMap {
		t.Helper()
		data, e := json.Marshal(body)
		check(e)
		req := httptest.NewRequest("POST", "/api/admin"+path, strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("want %d got %d %s", want, rec.Code, rec.Body.String())
		}
		var result recoveryMap
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "draining", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Epoch: 7, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, recoveryMap{"gateway": recoveryMap{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": recoveryMap{"status": "complete"}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, recoveryMap{"leaseId": "lease", "generation": 3, "targetGatewayId": "gw-drain", "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	i := recoveryMap{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": "continuous-placement-policy"}
	for _, op := range []string{id, "claimed-drain"} {
		row := recoveryMap{"id": op, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdBy": "glm-controller-placement-policy", "inputUid": uid, "gatewayId": to, "createdAt": 1, "input": i, "steps": []any{}}
		if op != id {
			row["firstStartedAt"] = 2
		}
		check(db.Journal.CreateOperation(ctx, row))
	}
	body := recoveryMap{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": to, "targetGatewayId": "gw-drain", "leaseId": "lease", "generation": 2, "activationOperationId": "builder-activate-gw-drain-g3"}
	path := "/placement-migrations/" + id + "/supersede"
	request(path, body, 409)
	body["generation"] = 3
	request("/placement-migrations/claimed-drain/supersede", body, 409)
	request(path+"?dryRun=true", body, 200)
	for _, want := range []string{"superseded", "already-superseded"} {
		if request(path, body, 200)["outcome"] != want {
			t.Fatal("unexpected outcome", want)
		}
	}
	row, e := db.Journal.GetOperation(ctx, id)
	check(e)
	if row.Status != "failed" || row.SupersededBy["operationId"] != body["activationOperationId"] || row.ExpireAt == nil {
		t.Fatal("lost supersession receipt")
	}
}
