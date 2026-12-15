package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func testIsolatedRepairs(t *testing.T, db *platformstate.Store) {
	type rec = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const from, id, uid, slug = "shared-park", "gw-park", "u-park", "park"
	opID := "builder-activate-gw-park-g1"
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &opID}))
	disk := rec{"id": "42", "name": "disk", "zone": "zone", "projectId": "p", "source": "projects/p/zones/zone/disks/disk"}
	checkpoint := rec{"generation": "1", "name": "20260919T000000Z.tar.gz", "size": 123, "sha256": strings.Repeat("a", 64), "instanceId": "123", "completedAt": 90}
	check(db.Users.Patch(ctx, uid, rec{"gateway": rec{"gatewayId": from, "gatewayAssignedAt": 1}, "home": rec{"homeDisk": disk, "homeCheckpoint": checkpoint}}, nil))
	lease := rec{"leaseId": "lease", "generation": 1, "sourceGatewayId": from, "sourceAssignmentEpoch": 1, "targetGatewayId": id, "status": "activating", "activationOperationId": opID, "builderSlug": slug, "cause": "manual", "requestedAt": 2, "entitlementTier": "small", "sizingTier": "s"}
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "allocation": rec{"leaseId": "lease", "generation": 1, "claimedByUid": uid}}))
	hb := rec{"status": "ready", "lastHeartbeatAt": 100, "mountedCustomers": []any{}, "migratingIn": []any{}}
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{}, "heartbeat": hb, "vm": rec{"instanceName": "name", "zone": "zone", "instanceId": "123", "status": "RUNNING", "startedAt": 5}}))
	var diag kube.GatewayPodDiagnostics
	var calls int
	var onObservation func()
	keys := &observedKeys{}
	srv := NewServer(ServerDeps{Store: db, GatewayGitKeys: keys, Now: func() time.Time { return time.UnixMilli(200) }, ReadSizingKey: func(context.Context, string) (string, error) { return "small", nil },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
		ObserveGatewayPods: func(_ context.Context, gateway string) (kube.GatewayPodDiagnostics, error) {
			calls++
			if onObservation != nil {
				onObservation()
			}
			if gateway != id {
				t.Fatal("wrong diagnostic target")
			}
			return diag, nil
		}})
	defer srv.Shutdown(ctx)
	request := func(path string, body rec, want int, part string) {
		t.Helper()
		data, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest("POST", "/api/admin"+path, strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer operator")
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		if out.Code != want || !strings.Contains(out.Body.String(), part) {
			t.Fatalf("%s want %d %q, got %d %s", path, want, part, out.Code, out.Body.String())
		}
	}
	const rollback = "/users/u-park/activation-lease/fail-and-park"
	const repark = "/users/u-park/isolated-gateway/repark"
	const recover = "/isolated-gateways/gw-park/recover-unreachable"
	failBody := rec{"leaseId": "lease", "generation": 1, "targetGatewayId": id, "message": "failed"}
	parkBody := rec{"gatewayId": id, "generation": 1, "builderSlug": slug}
	recoverBody := rec{"leaseId": "lease", "ownerUid": uid, "generation": 1, "authoritativeGatewayId": from}
	request(rollback, failBody, 409, "placement-owner")
	check(db.Config.PatchOrchestrator(ctx, rec{"placementAutomationOwner": "client", "placementAutomationYieldedAt": 10, "sizingProfiles": rec{"small": rec{"sizingTier": "s", "isolation": "isolated", "computer": rec{"runtime": "gce-vm"}}}}, ""))
	for _, path := range []string{repark, rollback, recover} {
		request(path, rec{}, 400, "generation")
	}
	request(rollback+"?dryRun=true", failBody, 200, `"parked":false`)
	request(rollback, failBody, 200, `"parked":false`)
	request(recover, recoverBody, 409, "became ready")
	recoverBody["sourceUnavailable"] = true
	request(recover, recoverBody, 409, "source-unavailable")
	delete(recoverBody, "sourceUnavailable")
	step := func(name, status string, at int) rec { return rec{"name": name, "status": status, "completedAt": at} }
	steps := []any{step("quiesce-source", "done", 20), step("verify-target", "failed", 30), step("rollback:unmount-target", "done", 40), step("rollback:resume-ingress", "done", 50)}
	input := rec{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "builder-activation-lease"}
	handoff := rec{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": id, "stageAfterCutover": true, "migrationId": fmt.Sprintf("mig-%s:scheduler:1:claim:10", opID)}
	check(db.Journal.CreateOperation(ctx, rec{"id": opID, "kind": "migrate-user", "status": "failed", "createdBy": "fixture", "createdAt": 1, "input": input, "steps": steps, "inputUid": uid, "startedAt": 10, "attempts": 1, "completedAt": 70, "schedulerHandoff": handoff, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 60, "rolledBack": true}))
	op, err := db.Journal.GetOperation(ctx, opID)
	check(err)
	w := httptest.NewRecorder()
	handleLookupOperations(&ServerDeps{Store: db, Now: time.Now})(w, httptest.NewRequest("GET", "/operations/lookup?ids="+opID, nil))
	var lookup struct {
		Operations []struct {
			ID                    string
			SourceRecoveryPending *bool
		}
	}
	check(json.Unmarshal(w.Body.Bytes(), &lookup))
	if w.Code != 200 || len(lookup.Operations) != 1 || lookup.Operations[0].ID != opID || lookup.Operations[0].SourceRecoveryPending == nil || *lookup.Operations[0].SourceRecoveryPending {
		t.Fatal("Product cannot distinguish a released rollback from missing recovery evidence")
	}
	if rollbackUnmount(op) != 40 {
		t.Fatal("lost rollback evidence")
	}
	op.RolledBack = nil
	if pending := viewOperation(*op).SourceRecoveryPending; pending == nil || !*pending || rollbackUnmount(op) != 0 {
		t.Fatal("unresolved source recovery was accepted")
	}
	rolled := true
	op.RolledBack = &rolled
	op.Steps = append(op.Steps, steps[2])
	if rollbackUnmount(op) != 0 {
		t.Fatal("duplicate unmount accepted")
	}
	request(rollback+"?dryRun=true", failBody, 200, `"dryRun":true`)
	status := func(want string) {
		t.Helper()
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if root.DesiredStatus != want {
			t.Fatalf("status %s want %s", root.DesiredStatus, want)
		}
	}
	status("running")
	request(rollback, failBody, 200, `"parked":true`)
	status("paused")
	request(rollback, failBody, 200, `"parked":true`)
	receipt, err := db.Users.GetPlacementReceipt(ctx, uid, "lease", 1, "activation-failed")
	check(err)
	if receipt["operationId"] != opID || receipt["retirementOperationId"] != nil {
		t.Fatalf("bad receipt %v", receipt)
	}
	request(repark, parkBody, 200, `"parked":false`)
	lease["status"] = "parked"
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{Statuses: []string{"failed"}}))
	check(db.Gateways.PatchRoot(ctx, id, rec{"desiredStatus": "running"}, nil))
	request(repark+"?dryRun=true", parkBody, 200, `"dryRun":true`)
	status("running")
	request(repark, parkBody, 200, `"parked":true`)
	status("paused")
	request(recover+"?dryRun=true", recoverBody, 200, `"dryRun":true`)
	if calls != 0 {
		t.Fatal("dry run made pod observations")
	}
	request(recover, recoverBody, 200, "observation-unknown")
	diag = kube.GatewayPodDiagnostics{Status: "ready", TotalPods: 1}
	request(recover, recoverBody, 200, "pods-present")
	diag = kube.GatewayPodDiagnostics{Status: "missing"}
	// A user moving during the pod observation invalidates the reservation.
	onObservation = func() { check(db.Gateways.PatchAssignment(ctx, from, uid, rec{"state": "quiescing"}, nil)) }
	request(recover, recoverBody, 409, "authoritative gateway changed")
	pending, err := db.Journal.GetRecoveryReceipt(ctx, "builder-recover-gw-park-g1")
	check(err)
	if pending["status"] != "pending" || pending["recovery_receipt"] != nil {
		t.Fatal("stale pod observation completed recovery")
	}
	onObservation = nil
	check(db.Gateways.PatchAssignment(ctx, from, uid, rec{"state": "serving"}, nil))
	request(recover, recoverBody, 200, `"state":"recovered"`)
	request(recover, recoverBody, 200, `"state":"recovered"`)
	proof, err := db.Journal.GetRecoveryReceipt(ctx, "builder-recover-gw-park-g1")
	check(err)
	if proof["status"] != "succeeded" || proof["recovery_receipt"] == nil {
		t.Fatal("no recovery proof", proof)
	}
	bad, err := db.Journal.GetOperation(ctx, "builder-recover-gw-park-g1")
	check(err)
	if bad != nil {
		t.Fatal("recovery enqueued an orphan operation")
	}

	const retirement = "/isolated-gateways/gw-park/retire-owned"
	b := rec{"ownerUid": uid, "generation": 1, "leaseId": "lease", "reason": "owned-gateway-not-kept", "expectedDesiredStatus": "paused", "expectedUpdatedAt": 200}
	request(retirement, b, 409, "remains entitled")
	b["reason"] = "builder-returned"
	for _, tc := range []struct {
		key   string
		value any
		want  int
		part  string
	}{
		{"ownerUid", "someone", 409, "gateway-not-owned"},
		{"generation", 2, 409, "retirement-blocked"},
		{"leaseId", "stale", 409, "retirement-blocked"},
		{"telemetryFenceOperationId", "not-my-operation", 400, "not an operation"},
		{"authoritativeGatewayId", from, 409, "authoritative assignment"},
		{"zeroWorkloadRecoveryOperationId", "other", 409, "receipt unavailable"},
		{"telemetryFenceStatus", "succeeded", 400, "telemetry fence"},
	} {
		old, ok := b[tc.key]
		b[tc.key] = tc.value
		request(retirement+"?dryRun=true", b, tc.want, tc.part)
		if ok {
			b[tc.key] = old
		} else {
			delete(b, tc.key)
		}
	}
	b["reason"] = "activation-failed"
	b["zeroWorkloadRecoveryOperationId"] = "builder-recover-gw-park-g1"
	b["telemetryFenceOperationId"] = opID
	b["telemetryFenceStatus"] = "terminal-failure"
	request(retirement, b, 409, "park the isolated computer")
	check(db.FleetRegistry.Patch(ctx, id, rec{"vm": rec{"instanceName": "name", "zone": "zone", "instanceId": "123", "status": "SUSPENDED", "updatedAt": 190}}, nil))
	check(db.Journal.PatchOperation(ctx, opID, rec{"schedulerHandoffReleased": false}, nil))
	request(retirement, b, 409, "source-recovery-pending")
	check(db.Journal.PatchOperation(ctx, opID, rec{"schedulerHandoffReleased": true}, nil))
	request(retirement+"?dryRun=true", b, 200, `"dryRun":true`)
	status("paused")
	const retirementID = "placement-retire-u-park-gw-park-g1"
	for range 2 {
		request(retirement, b, 200, retirementID)
	}
	status("retired")
	claimed, err := db.Journal.GetOperation(ctx, retirementID)
	check(err)
	if claimed == nil || claimed.Kind != "retire-gateway" || claimed.Status != "pending" || claimed.Input["uid"] != uid || claimed.Input["userSlug"] != slug || claimed.Input["reason"] != "activation-failed" || ptrStringValue(claimed.Origin) != "automatic" {
		t.Fatal("missing retirement authority")
	}
	const rearm = "/isolated-gateways/gw-park/retirement/rearm"
	const cleanup = "/isolated-gateways/gw-park/delete-retired"
	target := rec{"ownerUid": uid, "allocationGeneration": 1}
	request(cleanup, rec{"ownerUid": uid, "allocationGeneration": 2}, 409, "retired allocation")
	request(rearm, target, 409, "not failed retryably")
	check(db.Journal.PatchOperation(ctx, retirementID, rec{"status": "failed", "startedAt": 201, "completedAt": 203, "error": "bad identity"}, nil))
	request(rearm, target, 409, "not failed retryably")
	check(db.Journal.PatchOperation(ctx, retirementID, rec{"error": "reaped: controller restarted"}, nil))
	list := httptest.NewRequest("GET", "/api/admin/isolated-gateways/retired", nil)
	list.Header.Set("Authorization", "Bearer operator")
	out := httptest.NewRecorder()
	srv.Handler().ServeHTTP(out, list)
	for _, fragment := range []string{`"failedRetryably":true`, `"allocationGeneration":1`, `"ownerGatewayId":"shared-park"`, `"placementRetirement":true`, `"activationLeases":[`} {
		if out.Code != 200 || !strings.Contains(out.Body.String(), fragment) {
			t.Fatal("retired listing omitted", fragment, out.Body.String())
		}
	}
	request(rearm, target, 200, retirementID)
	claimed, err = db.Journal.GetOperation(ctx, retirementID)
	check(err)
	if claimed.StartedAt != nil || claimed.CompletedAt != nil || claimed.Status != "pending" || claimed.Error != nil {
		t.Fatal("stale retirement state retained")
	}
	check(db.Journal.PatchOperation(ctx, retirementID, rec{"status": "succeeded", "startedAt": 204, "completedAt": 205}, nil))
	request(cleanup, target, 409, "runtime still present")
	check(db.FleetRegistry.Delete(ctx, id))
	check(db.Journal.PatchOperation(ctx, opID, rec{"schedulerHandoffReleased": false}, nil))
	request(cleanup, target, 409, "handoff incomplete")
	check(db.Journal.PatchOperation(ctx, opID, rec{"schedulerHandoffReleased": true}, nil))
	request(cleanup+"?dryRun=true", target, 200, "dryRun")
	if keys.calls != 0 {
		t.Fatal("released keys before validating retirement")
	}
	request(cleanup, target, 412, "Git keys not released")
	status("retired")
	keys.release = true
	keys.before = func() { check(db.Gateways.PatchRoot(ctx, id, rec{"updatedAt": 222}, nil)) }
	request(cleanup, target, 409, "retired allocation")
	status("retired")
	keys.before = nil
	request(cleanup, target, 200, `"deleted":true`)
	absent, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	proof, err = db.Journal.GetRecoveryReceipt(ctx, "builder-recover-gw-park-g1")
	check(err)
	if absent != nil || proof != nil || keys.calls != 3 {
		t.Fatal("retired cleanup not committed")
	}

}

func TestVerifiedEphemeralReturn(t *testing.T) {
	step := func(name string) any { return map[string]any{"name": name, "status": "done"} }
	op := platformstate.OperationRecord{ID: "return", Input: map[string]any{"uid": "u", "userSlug": "slug", "fromGatewayId": "gw", "toGatewayId": "shared"}, Steps: []any{step("final-sync-state"), step("verify-target"), step("cutover-firestore")}}
	if verifiedEphemeralReturn(op, 2) {
		t.Fatal("missing source flush accepted")
	}
	first, started, attempt := int64(12), int64(20), 2
	op.FirstStartedAt, op.StartedAt, op.CutoverCommittedAt, op.Attempts = &first, &started, &started, &attempt
	op.SchedulerHandoff = map[string]any{"uid": "u", "slug": "slug", "fromGatewayId": "gw", "toGatewayId": "shared", "migrationId": "mig-return:scheduler:1:claim:12", "forwardRecovery": map[string]any{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": 1}}
	if !verifiedEphemeralReturn(op, 2) || verifiedEphemeralReturn(op, 3) {
		t.Fatal("flushed source epoch not checked")
	}
	op.Input["durableRecovery"] = true
	op.AttemptHistory = []any{map[string]any{"steps": []any{step("exclude-old-writer"), step("restore-target"), step("stage-durable-scheduler")}}}
	if verifiedEphemeralReturn(op, 2) {
		t.Fatal("scheduler activation missing")
	}
	op.Steps = append(op.Steps, step("activate-scheduler"))
	if !verifiedEphemeralReturn(op, 2) {
		t.Fatal("carried recovery proof not honored")
	}
}

type observedKeys struct {
	calls   int
	release bool
	before  func()
}

func (s *observedKeys) ReleaseGatewayGitKeys(_ context.Context, id string) (map[string]any, string, error) {
	s.calls++
	if !s.release {
		return nil, "keys present", nil
	}
	if s.before != nil {
		s.before()
	}
	return map[string]any{"gatewayId": id}, "", nil
}

func TestOperationRecoveryView(t *testing.T) {
	op := platformstate.OperationRecord{Kind: "migrate-user", Status: "failed", Input: map[string]any{"source": "builder-activation-lease"}, Output: map[string]any{"sharedMoveVersion": "1"}}
	yes, at := true, int64(5)
	op.RolledBack = &yes
	op.SchedulerHandoffReleased = &yes
	if p := viewOperation(op).SourceRecoveryPending; p == nil || !*p {
		t.Fatal("missing release time must block cleanup")
	}
	op.SchedulerHandoffReleasedAt = &at
	if p := viewOperation(op).SourceRecoveryPending; p == nil || *p {
		t.Fatal("complete release should reach guarded cleanup")
	}
	op.CutoverCommittedAt = &at
	if p := viewOperation(op).SourceRecoveryPending; p == nil || !*p {
		t.Fatal("post-cutover failure must block cleanup")
	}
	if viewOperation(platformstate.OperationRecord{Kind: "erase-user"}).SourceRecoveryPending != nil {
		t.Fatal("non-migration annotated")
	}
}
