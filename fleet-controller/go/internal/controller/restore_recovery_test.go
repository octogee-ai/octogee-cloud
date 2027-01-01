package controller

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestRestoreWorkerSelection(t *testing.T) {
	queued := platformstate.OperationRecord{Kind: "restart-gateway", ID: "restart", Status: "pending", Input: recoveryMap{"gatewayId": "shared-a", "restoreRecovery": recoveryMap{}}}
	if len(selectOperations([]platformstate.OperationRecord{queued}, 100)) != 1 {
		t.Fatal("restore recovery not selected")
	}
	queued.Input["sourceRecovery"] = recoveryMap{}
	if len(selectOperations([]platformstate.OperationRecord{queued}, 100)) != 0 {
		t.Fatal("selected conflicting restart modes")
	}
	queued.Kind = "migrate-user"
	queued.Input = recoveryMap{"uid": "user", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}
	queued.SchedulerHandoff = recoveryMap{"forwardRecovery": recoveryMap{}}
	if len(selectOperations([]platformstate.OperationRecord{queued}, 100)) != 0 {
		t.Fatal("claimed unresolved legacy handoff")
	}
}

func testRestoreRecovery(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const gw, uid, slug, move = "shared-restore", "restore-user", "restore", "return-held"
	now := time.Now().UnixMilli()
	sha := strings.Repeat("c", 40)
	payload := recoveryMap{"imageRepository": "repo/gateway", "imageTag": "ccccccc@sha256:" + strings.Repeat("1", 64), "gatewayEdgeImage": recoveryMap{"imageRepository": "repo/edge", "imageTag": "ccccccc@sha256:" + strings.Repeat("2", 64)}}
	auth := fixtureAuthority{release: adminapi.ResolvedGatewayRelease{SourceSHA: sha, Payload: payload}}
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": gw, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Slug: slug, Epoch: 8, State: "serving", Source: "migrate-user", CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": gw, "gatewayAssignedAt": 2}}, nil))
	m := recoveryMap{"uid": uid, "slug": slug, "fromGatewayId": "return-builder", "toGatewayId": gw}
	intent := recoveryMap{"phase": "dispatched", "uid": uid, "slug": slug, "operationId": move, "fromGatewayId": "return-builder", "gatewayId": gw, "assignmentEpoch": 8, "attemptId": "a1", "claimStartedAt": 2, "dispatchedAt": 3}
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": move, "kind": "migrate-user", "createdAt": 1, "status": "pending", "inputUid": uid, "input": m, "steps": []any{}, "cutoverCommittedAt": 2, "schedulerHandoff": m, "restoreAttempt": intent}))
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, Identity: fixtureAdminIdentity(), ReleaseAuthority: auth})
	defer srv.Shutdown(ctx)
	request := func(attempt, query string, want int) string {
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+gw+"/recover-restore"+query, strings.NewReader(`{"sourceSha":"`+sha+`","operationId":"`+move+`","reauthorizeAttemptId":"`+attempt+`"}`))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("want %d got %d %s", want, rec.Code, rec.Body.String())
		}
		var result recoveryMap
		check(json.Unmarshal(rec.Body.Bytes(), &result))
		return textField(result, "operationId")
	}
	request("stale", "", 409)
	check(db.Users.SetFence(ctx, uid, "restoreFence", intent, "absent"))
	request("a1", "?dryRun=true", 200)
	id := request("a1", "", 202)
	op, e := db.Journal.GetOperation(ctx, id)
	check(e)
	if op == nil || op.Kind != "restart-gateway" {
		t.Fatal("wrong operation")
	}
	check(db.Journal.PatchOperation(ctx, id, recoveryMap{"startedAt": now, "status": "running"}, opFence(*op)))
	op, e = db.Journal.GetOperation(ctx, id)
	check(e)
	d := &deploymentReconciler{store: db, now: time.Now, env: map[string]string{"BUILD_SHA": sha}}
	r := newRestoreRepair(d, *op)
	check(r.verifyRestoreRelease(ctx, auth))
	containers, statuses := []any{}, []any{}
	for _, name := range []string{"gateway", "gateway-edge"} {
		image := textField(r.images, name)
		containers = append(containers, recoveryMap{"name": name, "image": image, "volumeMounts": []any{recoveryMap{"name": "data", "mountPath": "/home/node"}}})
		statuses = append(statuses, recoveryMap{"name": name, "imageID": image, "ready": true})
	}
	pod := kube.K8sObject{Metadata: kube.ObjectMeta{Name: "pod", UID: "pod-1", ResourceVersion: "1", Labels: map[string]string{"gateway-instance": gw}}, Spec: recoveryMap{"volumes": []any{recoveryMap{"name": "data", "emptyDir": recoveryMap{}}}, "containers": containers}, Status: recoveryMap{"phase": "Running", "containerStatuses": statuses, "conditions": []any{recoveryMap{"type": "Ready", "status": "True"}}}}
	pod.Spec["volumes"] = nil
	if _, e = r.restoreTransition(ctx, pod); e == nil {
		t.Fatal("missing retained storage accepted")
	}
	pod.Spec["volumes"] = []any{recoveryMap{"name": "data", "emptyDir": recoveryMap{}}}
	statuses[1].(recoveryMap)["imageID"] = "unknown"
	_, e = r.restoreTransition(ctx, pod)
	check(e)
	root, e := db.Gateways.GetRoot(ctx, gw)
	check(e)
	if root.RuntimeRestartFence["attemptId"] != id {
		t.Fatal("unproven image cleared restart fence")
	}
	pod.Metadata.UID = "different"
	if _, e = r.restoreTransition(ctx, pod); e == nil {
		t.Fatal("changed pod accepted")
	}
	pod.Metadata.UID = "pod-1"
	statuses[1].(recoveryMap)["imageID"] = r.images["gateway-edge"]
	_, e = r.restoreTransition(ctx, pod)
	check(e)
	complete, e := db.Journal.GetOperation(ctx, id)
	check(e)
	user, e := db.Users.Get(ctx, uid)
	check(e)
	prior, e := db.Journal.GetOperation(ctx, move)
	check(e)
	root, e = db.Gateways.GetRoot(ctx, gw)
	check(e)
	if complete.Status != "succeeded" || complete.RestoreRuntimeRecovery["podUid"] != "pod-1" || user.Fences.RestoreFence["reauthorizedBy"] != id || prior.RestoreAttempt["reauthorizedBy"] != id || root.RuntimeRestartFence != nil {
		t.Fatal("recovery lost paired restore authority")
	}
}
