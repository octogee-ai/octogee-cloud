package controller

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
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
	missing := false
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, ObserveGatewayPods: func(_ context.Context, id string) (kube.GatewayPodDiagnostics, error) {
		if id != from {
			t.Fatal("wrong source observation")
		}
		if missing {
			return kube.GatewayPodDiagnostics{Status: "missing"}, nil
		}
		return kube.GatewayPodDiagnostics{Status: "not-ready", TotalPods: 1}, nil
	}, InternalServiceKey: "fixture", Now: func() time.Time { return now }})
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

	const second = "u-rehome"
	at := now.UnixMilli()
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	for _, gw := range []string{from, to} {
		observed := recoveryMap{"status": "ready", "totalPods": 1, "readyPods": 1, "observedAt": at}
		hb := recoveryMap{"status": "ready", "lastHeartbeatAt": at, "mountedCustomers": []any{}}
		if gw == from {
			observed = recoveryMap{"status": "missing", "totalPods": 0, "readyPods": 0, "observedAt": at}
			hb["lastHeartbeatAt"] = at - 181000
			hb["mountedCustomers"] = []any{"rehome", "neighbor"}
		}
		check(db.FleetRegistry.Create(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "runtime": "cluster", "release": 1, "lifecycle": "serving", "helm": recoveryMap{}, "lastError": recoveryMap{}, "heartbeat": hb, "kubernetes": observed}))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: second, CreatedAt: 1}))
	check(db.Users.Admit(ctx, second, platformstate.AdmitUserInput{Slug: "rehome", Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: second, Slug: "rehome", Epoch: 4, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, second, recoveryMap{"gateway": recoveryMap{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": recoveryMap{"status": "complete"}}, nil))
	movePath := "/shared-gateways/" + from + "/users/" + second + "/recover"
	b := recoveryMap{"slug": "rehome", "toGatewayId": to, "expectedSourceEpoch": 4, "expectedTargetUsersAtMost": 0}
	request(movePath, b, 409)
	missing = true
	request(movePath, b, 409) // The earlier pending move is an inbound reservation.
	b["expectedTargetUsersAtMost"] = 1
	request(movePath+"?dryRun=true", b, 200)
	a, e := db.Gateways.GetAssignment(ctx, from, second)
	check(e)
	if a == nil {
		t.Fatal("preview changed assignment")
	}
	for _, want := range []string{"committed", "already-committed"} {
		result := request(movePath, b, 200)
		if result["outcome"] != want {
			t.Fatal("recovery", result)
		}
	}
	a, e = db.Gateways.GetAssignment(ctx, from, second)
	check(e)
	dest, e := db.Gateways.GetAssignment(ctx, to, second)
	check(e)
	src, e := db.FleetRegistry.Get(ctx, from)
	check(e)
	u, e := db.Users.Get(ctx, second)
	check(e)
	mounted, _ := src.Heartbeat["mountedCustomers"].([]any)
	if a != nil || dest == nil || dest.Epoch != 5 || dest.Source != "repair" || u.Gateway.GatewayID != to || len(mounted) != 1 || mounted[0] != "neighbor" {
		t.Fatal("incomplete recovery")
	}
}
