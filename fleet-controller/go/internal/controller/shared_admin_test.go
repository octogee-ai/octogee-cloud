package controller

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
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
	request := sharedAdminRequest(t, srv, check)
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

func sharedAdminRequest(t *testing.T, srv *adminapi.Server, check func(error)) func(string, recoveryMap, int) recoveryMap {
	return func(path string, body recoveryMap, want int) recoveryMap {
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
}

func testSharedRoll(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const from, to = "shared-lost", "shared-peer"
	now := time.Now()
	at := now.UnixMilli()
	check(db.Config.PatchOrchestrator(ctx, recoveryMap{"placementAutomationOwner": "client", "placementAutomationYieldedAt": at}, ""))
	defer func() {
		check(db.Config.PatchOrchestrator(ctx, recoveryMap{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	}()
	diag := kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, ObserveGatewayPods: func(_ context.Context, id string) (kube.GatewayPodDiagnostics, error) {
		if id != from {
			t.Fatalf("wrong gateway %s", id)
		}
		return diag, nil
	}, InternalServiceKey: "fixture", Now: func() time.Time { return now }})
	defer srv.Shutdown(ctx)
	request := sharedAdminRequest(t, srv, check)
	for _, gw := range []string{from, to} {
		check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.FleetRegistry.Create(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "runtime": "cluster", "release": 1, "lifecycle": "serving", "heartbeat": recoveryMap{"status": "ready", "lastHeartbeatAt": at, "mountedCustomers": []any{}}, "kubernetes": recoveryMap{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": at}, "helm": recoveryMap{}, "lastError": recoveryMap{}}))
	}
	live := recoveryMap{"imageTag": "live", "imageRepository": "repo"}
	bad := recoveryMap{"imageTag": "broken", "imageRepository": "repo"}
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: to, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: live, PayloadHash: helm.CanonicalFingerprint(live)}))
	_, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: to, ExpectedLatestRelease: 1, CreatedAt: 2, CreatedBy: "fixture", UpdatedBy: "fixture", Activate: true, Payload: bad, PayloadHash: helm.CanonicalFingerprint(bad)})
	check(err)
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": "roll-original", "kind": "rollout", "status": "running", "createdAt": 2, "startedAt": 3, "gatewayId": to, "input": recoveryMap{"gatewayId": to, "targetRelease": 2}, "steps": []any{}}))
	path := "/shared-gateways/" + from + "/roll-recovery"
	b := recoveryMap{"targetGatewayId": to, "expectedLiveRelease": 1, "expectedDesiredRelease": 2}
	if request(path, b, 409)["code"] != "observation-unknown" {
		t.Fatal("unknown observation lost")
	}
	diag = kube.GatewayPodDiagnostics{Status: kube.PodStatusNotReady, TotalPods: 1}
	request(path, b, 409)
	diag = kube.GatewayPodDiagnostics{Status: kube.PodStatusMissing}
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": "roll-busy", "kind": "migrate-user", "status": "pending", "createdAt": 3, "gatewayId": to, "input": recoveryMap{"fromGatewayId": to}, "steps": []any{}}))
	if request(path, b, 409)["reasonCode"] != "roll-not-eligible" {
		t.Fatal("migration not detected")
	}
	check(db.Journal.PatchOperation(ctx, "roll-busy", recoveryMap{"status": "failed", "completedAt": 4}, nil))
	request(path+"?dryRun=true", b, 200)
	stage := func(latest, desired int) {
		t.Helper()
		r, e := db.Gateways.GetRoot(ctx, to)
		check(e)
		if r.LatestRelease != latest || r.DesiredRelease != desired || r.LiveRelease == nil || *r.LiveRelease != 1 {
			t.Fatalf("unexpected root %+v", r)
		}
	}
	stage(2, 2)
	first := request(path, b, 200)
	diag.Status = kube.PodStatusUnknown
	replay := request(path, b, 200)
	if first["kind"] != "scheduled" || replay["kind"] != "already-scheduled" || first["operationId"] != replay["operationId"] {
		t.Fatalf("recovery replay mismatch %+v %+v", first, replay)
	}
	stage(3, 2)
	get := func(id string) platformstate.OperationRecord {
		row, e := db.Journal.GetOperation(ctx, id)
		check(e)
		return *row
	}
	op := get(first["operationId"].(string))
	d := deploymentReconciler{store: db, now: func() time.Time { return now }}
	check(d.advanceOperation(ctx, get("roll-original")))
	if get("roll-original").Status != "failed" {
		t.Fatal("original rollout still blocks recovery")
	}
	check(d.advanceOperation(ctx, op))
	stage(3, 3)
	check(d.advanceOperation(ctx, get(op.ID)))
	if get(op.ID).Status != "running" {
		t.Fatal("marked complete before heartbeat")
	}
	release, e := db.Gateways.GetRelease(ctx, to, 3)
	check(e)
	if release.PayloadHash != helm.CanonicalFingerprint(live) || release.SourceRelease == nil || *release.SourceRelease != 1 {
		t.Fatal("replacement payload mismatch")
	}
}
