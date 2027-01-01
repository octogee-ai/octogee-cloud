package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func testRebuild(t *testing.T, d *deploymentReconciler, payload map[string]any, checks []any) {
	t.Run("paused-candidate", func(t *testing.T) { testPausedRebuildCandidate(t, d) })
	for _, name := range []string{"native", "wake", "late-report", "rollback", "recreate", "flush-refused", "closed-project"} {
		t.Run(name, func(t *testing.T) { testRebuildSource(t, d, payload, checks, name) })
	}
}

type pausedCandidateVM struct {
	testVM
	stops int
}

func (v *pausedCandidateVM) Stop(_ context.Context, zone, name string) error {
	if zone != v.state.Zone || name != v.state.Name {
		return context.Canceled
	}
	v.stops++
	v.state.Status = "TERMINATED"
	return nil
}

func testPausedRebuildCandidate(t *testing.T, d *deploymentReconciler) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, slug := "u-paused-cand", "pausedcand"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Paused"}, CreatedAt: 1, ProvisioningStartedAt: 2}))

	seed := func(id, vmID, vmName, desiredStatus, providerStatus string) (*platformstate.GatewayRoot, *pausedCandidateVM) {
		alloc := map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "rebuild-lease-" + id, "generation": 1, "claimedByUid": uid}
		check(db.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "desiredStatus": desiredStatus, "configSchemaVersion": 1,
			"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s",
			"ownerUid": uid, "builderSlug": slug, "allocation": alloc,
		}))
		check(db.FleetRegistry.Create(ctx, map[string]any{
			"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "provisioning",
			"helm": map[string]any{}, "lastError": map[string]any{},
			"heartbeat":  map[string]any{"status": "unknown", "mountedCustomers": []string{}, "migratingIn": []string{}},
			"vm":         map[string]any{"instanceId": vmID, "instanceName": vmName, "zone": "zone", "internalIp": "10.1.9.2", "status": "RUNNING"},
			"vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
			"vmHome":     map[string]any{"durableRebuildCandidate": map[string]any{"phase": "preparing", "uid": uid}},
		}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		machine := &pausedCandidateVM{testVM: testVM{state: compute.VmDescription{
			ID: vmID, Name: vmName, Zone: "zone", InternalIP: "10.1.9.2", Status: providerStatus,
			Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid},
		}}}
		return root, machine
	}

	oldVM, oldNow := d.vm, d.now
	defer func() { d.vm, d.now = oldVM, oldNow }()
	d.now = func() time.Time { return time.UnixMilli(5000) }

	// 1. Paused preparing candidate with RUNNING GCE VM is stopped and recorded TERMINATED.
	root1, vm1 := seed("gw-paused-running", "81001", "octogee-computer-test-rebuild-paused1", "paused", "RUNNING")
	d.vm = vm1
	rt1, err := db.FleetRegistry.Get(ctx, root1.GatewayID)
	check(err)
	check(d.observeVM(ctx, *root1, rt1))
	rt1, err = db.FleetRegistry.Get(ctx, root1.GatewayID)
	check(err)
	if vm1.stops != 1 || rt1.VM["status"] != "TERMINATED" || rt1.VM["stopReason"] != "operator" {
		t.Fatalf("expected stopped candidate VM: stops=%d vm=%v", vm1.stops, rt1.VM)
	}

	// 2. Paused preparing candidate whose GCE VM is already TERMINATED refreshes stale RUNNING status and allows retirement.
	root2, vm2 := seed("gw-paused-stopped", "81002", "octogee-computer-test-rebuild-paused2", "paused", "TERMINATED")
	d.vm = vm2
	rt2, err := db.FleetRegistry.Get(ctx, root2.GatewayID)
	check(err)
	check(d.observeVM(ctx, *root2, rt2))
	rt2, err = db.FleetRegistry.Get(ctx, root2.GatewayID)
	check(err)
	if vm2.stops != 0 || rt2.VM["status"] != "TERMINATED" {
		t.Fatalf("expected observed TERMINATED status: stops=%d vm=%v", vm2.stops, rt2.VM)
	}
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "retire-paused-candidate"}, func(tx *platformstate.Store) error {
		cur, err := tx.Gateways.GetRoot(ctx, root2.GatewayID)
		if err != nil {
			return err
		}
		return adminapi.ClaimRetirement(ctx, tx, cur, "op-retire-paused-cand", "operator", 6000, map[string]any{})
	}))

	// 3. Running preparing candidate whose GCE VM stopped persists TERMINATED rather than staying stale RUNNING.
	root3, vm3 := seed("gw-running-stopped", "81003", "octogee-computer-test-rebuild-stopped3", "running", "TERMINATED")
	d.vm = vm3
	rt3, err := db.FleetRegistry.Get(ctx, root3.GatewayID)
	check(err)
	check(d.observeVM(ctx, *root3, rt3))
	rt3, err = db.FleetRegistry.Get(ctx, root3.GatewayID)
	check(err)
	if vm3.stops != 0 || rt3.VM["status"] != "TERMINATED" {
		t.Fatalf("expected observed TERMINATED on stopped running candidate: stops=%d vm=%v", vm3.stops, rt3.VM)
	}
}
func testRebuildSource(t *testing.T, d *deploymentReconciler, payload map[string]any, checks []any, mode string) {
	shared, rollback, recreate := mode == "wake", mode == "rollback" || mode == "recreate", mode == "recreate"
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, slug, id := "u-rebuild", "rebuild", "gw-rebuild"
	srcID := "767654"
	var homeID any = "456"
	vmID, home := "71211", "71212"
	if mode == "closed-project" {
		uid, slug, id, srcID, vmID, home = "u-closed", "closed", "gw-closed", "767659", "71811", "71812"
	}
	if mode == "flush-refused" {
		uid, slug, id, srcID, vmID, home = "u-flush", "flush", "gw-flush", "767658", "71711", "71712"
	}
	if mode == "late-report" {
		suffix := fixtureSuffix()
		uid, slug, id, srcID, vmID, home = "u-late"+suffix, "zlate"+suffix, "gw-late"+suffix, "767657", "71611", "71612"
	}
	if rollback {
		uid, slug, id, srcID, vmID, home = "u-undo", "undo", "gw-undo", "767655", "71411", "71412"
	}
	if recreate {
		uid, slug, id, srcID, vmID, home = "u-redo", "redo", "gw-redo", "767656", "71511", "71512"
	}
	if shared {
		uid, slug, id, homeID, vmID, home = "u-wake", "wake", "shared-wake", nil, "71311", "71312"
	}
	rev := strings.Repeat("d", 40)
	agent := "octogee-" + slug + "-coach"
	build := payload["openclawSourceSha"].(string)
	target := adminapi.ResolvedGatewayRelease{SourceSHA: strings.Repeat("b", 40), ManifestDigest: "sha256:" + strings.Repeat("c", 64), PayloadHash: helm.CanonicalFingerprint(payload), OpenClawUpstreamRef: "refs/heads/fixture", OpenClawSourceSHA: build, Payload: payload, Artifact: payload}
	at := time.UnixMilli(10000000)
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"test-rebuild": map[string]any{"sizingTier": "s", "isolation": "isolated", "computer": map[string]any{"runtime": "gce-vm", "machineType": "shape", "provisioningModel": "STANDARD", "bootDisk": map[string]any{"sizeGb": 60, "type": "pd-ssd"}}}}}, ""))
	if shared {
		seedWake(t, db, payload, at.UnixMilli(), rev)
	} else {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "test-rebuild", "allocation": map[string]any{"leaseId": "active", "generation": 2, "claimedByUid": uid}}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: target.PayloadHash}))
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Rebuild"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1}))
		check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}, "home": map[string]any{"homeDisk": map[string]any{"id": "456"}}}, nil))
		check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "active", "generation": 2, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
		check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at.UnixMilli()}, "vm": map[string]any{"status": "RUNNING", "instanceId": srcID, "startedAt": 100, "instanceName": "original"}, "vmImages": map[string]any{"instanceId": srcID, "containers": checks, "observedAt": at.UnixMilli()}, "openclawHealthyBuild": build}))
	}
	if recreate {
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": map[string]any{"durableRebuildCandidate": map[string]any{"phase": "promoted", "uid": uid, "sourceGatewayId": "gw-earlier", "home": map[string]any{"id": "456"}, "instanceId": srcID}}}, nil))
	}
	deletedAgent := projectCoachID(slug, "removed")
	hasDeletedProject := mode == "closed-project" || mode == "rollback"
	if hasDeletedProject {
		check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.remove-project"}, func(tx *platformstate.Store) error {
			return tx.AgentStores.RetireProject(ctx, uid, deletedAgent)
		}))
	}
	mutate, review := false, true
	calls := 0
	workspace := func(commit string) map[string]any {
		return map[string]any{"gatewayId": id, "assignmentEpoch": 3, "commits": map[string]any{"workspace": commit}}
	}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Auditor: &adminapi.MutationAuditor{Store: db, Now: func() time.Time { return at }}, RebuildPreflight: func(_ context.Context, ip, targetID string, b map[string]any) (map[string]any, error) {
		calls++
		scope := nestedMap(b, "isolatedCandidate")
		if ip != "10.1.2.7" || targetID != b["gatewayId"] || b["uid"] != uid || b["slug"] != slug || b["expectedSystemConfigCommit"] != rev || scope["fromGatewayId"] != id || scope["targetInstanceId"] != vmID || nestedMap(scope, "targetRelease")["payloadHash"] != target.PayloadHash {
			t.Fatalf("incorrect preflight %v", b)
		}
		if mutate {
			check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(strings.Repeat("e", 40))}, nil))
		}
		if shared && !review {
			return map[string]any{"configRevision": rev, "skippedSettings": []any{}}, nil
		}
		return map[string]any{"configRevision": rev, "skippedSettings": []any{map[string]any{"path": "agents.defaults.thinkingDefault", "reason": "target_rejected"}}}, nil
	}, Now: func() time.Time { return at }, ReleaseAuthority: fixtureAuthority{target}, ReviewBuilderOwnerProduct: func(context.Context, string) (bool, error) { return true, nil }, Identity: adminapi.IdentityProviderFunc{Fn: func(_ context.Context, token string) (adminapi.VerifiedIdentity, error) {
		switch token {
		case "fixture":
			return adminapi.VerifiedIdentity{OwnerID: uid}, nil
		case "fixture-admin":
			return adminapi.VerifiedIdentity{OwnerID: "operator", Email: "operator@example.com", Operator: true, OperatorOnly: true}, nil
		default:
			return adminapi.VerifiedIdentity{}, errors.New("unauthorized")
		}
	}}}).Handler()
	api := func(method, suffix string, body map[string]any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest(method, "/internal/builder-owner-rebuild/"+suffix, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("X-Octogee-Owner-Rebuild-Service", "fixture")
		if shared {
			req = httptest.NewRequest(method, "/api/admin/users/"+uid+"/durable-rebuild/"+suffix, strings.NewReader(string(raw)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer fixture-admin")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s expected %d, got %d %s", suffix, want, rec.Code, rec.Body.String())
		}
		return result
	}
	var first, second, body map[string]any
	if shared {
		body = map[string]any{"sourceSha": target.SourceSHA, "manifestDigest": target.ManifestDigest, "sourceGatewayId": id, "sourceAssignmentEpoch": 3, "sizingProfile": "test-rebuild", "generation": 2, "leaseId": "requested"}
		body["generation"] = 1
		api("POST", "wake", body, 409)
		body["generation"] = 2
		first = api("POST", "wake", body, 202)
		second = api("POST", "wake", body, 202)
	} else {
		source := api(http.MethodGet, "source", nil, 200)
		running := nestedMap(source, "running")
		if running["payloadHash"] != target.PayloadHash || running["openclawVersion"] != "2026.12.13" || source["sourceGatewayId"] != id || source["sourceAssignmentEpoch"] != float64(3) {
			t.Fatalf("wrong source %+v", source)
		}
		body = map[string]any{"sourceSha": target.SourceSHA, "manifestDigest": target.ManifestDigest, "sourceGatewayId": id, "sourceAssignmentEpoch": 2, "sourcePayloadHash": target.PayloadHash}
		api("POST", "prepare", body, 409)
		body["sourceAssignmentEpoch"] = 3
		body["sourcePayloadHash"] = strings.Repeat("f", 64)
		api("POST", "prepare", body, 409)
		body["sourcePayloadHash"] = target.PayloadHash
		env := func(want int, expected string) {
			t.Helper()
			data, e := json.Marshal(body)
			check(e)
			req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/durable-rebuild/environment", strings.NewReader(string(data)))
			req.Header.Set("Authorization", "Bearer fixture-admin")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var out map[string]any
			if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &out) != nil || expected != "" && out["status"] != expected {
				t.Fatalf("environment reply %d %s", rec.Code, rec.Body.String())
			}
		}
		env(200, "use-live-deploy")
		first = api("POST", "prepare", body, 202)
		env(409, "")
		second = api("POST", "prepare", body, 202)
	}
	candidate := textField(first, "toGatewayId")
	if candidate == "" || candidate == id || second["toGatewayId"] != candidate {
		t.Fatal("candidate changed", first, second)
	}
	rt, err := db.FleetRegistry.Get(ctx, candidate)
	check(err)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	if nestedMap(rt.VMHome, "durableRebuildCandidate")["phase"] != "preparing" || u.Home.HomeDisk["id"] != homeID || u.Gateway.GatewayID != id {
		t.Fatal("source custody changed")
	}
	machine := &candidateMachine{vmID: vmID, homeID: home}
	oldVM, oldNow, oldWrite, oldEnv := d.vm, d.now, d.beforeWrite, d.releaseEnvironment
	defer func() { d.vm, d.now, d.beforeWrite, d.releaseEnvironment = oldVM, oldNow, oldWrite, oldEnv }()
	d.vm, d.now, d.beforeWrite, d.releaseEnvironment = machine, func() time.Time { return at }, d.checkWrite, "test"
	check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"vmSpec": map[string]any{"zones": []string{"zone"}, "machineType": "e2-standard-4", "provisioningModel": "STANDARD", "diskSizeGb": 40, "bootDiskType": "pd-balanced", "homeDiskSizeGb": 30, "subnetwork": "fixture", "imageFamily": "family", "desktop": "x11", "serviceAccountEmail": "fixture"}}, nil))
	observe := func() error {
		root, err := db.Gateways.GetRoot(ctx, candidate)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, candidate)
		check(err)
		return d.observeVM(ctx, *root, rt)
	}
	check(observe())
	if err := observe(); err == nil {
		t.Fatal("admitted a destination without held guest evidence")
	}
	marker := nestedMap(rt.VMHome, "durableRebuildCandidate")
	if nestedMap(marker, "home")["id"] != home || marker["instanceId"] != vmID || machine.writes != 1 {
		t.Fatal("fresh destination custody missing", marker)
	}
	if at.UnixMilli() != 10000000 {
		t.Fatal("wrong time")
	}
	report := map[string]any{"status": "ready", "configuredBuilder": map[string]any{"state": "claimed", "generation": 2}, "startedAt": at.UnixMilli(), "lastHeartbeatAt": at.UnixMilli(), "mountedCustomers": []string{}, "openclawProcess": map[string]any{"state": "serving"}}
	check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"vmImages": map[string]any{"instanceId": vmID, "observedAt": at.UnixMilli(), "containers": checks}, "heartbeat": report}, nil))
	if err := observe(); err == nil {
		t.Fatal("admitted a destination with active effects")
	}
	report["openclawProcess"] = map[string]any{"state": "held", "migrationId": nil}
	patch := map[string]any{"heartbeat": report}
	if mode == "native" || mode == "rollback" {
		patch["vmBootRecovery"] = map[string]any{
			"instanceId": vmID, "bundleVersion": "unavailable", "ready": false,
			"observedAt": at.UnixMilli(), "retainedPoints": 1,
			"currentPointId": "boot-" + strings.Repeat("a", 32), "freeBytes": int64(49 << 30),
		}
	}
	check(db.FleetRegistry.Patch(ctx, candidate, patch, nil))
	check(observe())
	check(observe())
	root, err := db.Gateways.GetRoot(ctx, candidate)
	check(err)
	u, err = db.Users.Get(ctx, uid)
	check(err)
	if root.LiveRelease == nil || *root.LiveRelease != 1 || u.Home.HomeDisk["id"] != homeID || u.Gateway.GatewayID != id || machine.writes != 1 {
		t.Fatal("destination admission changed original custody")
	}
	var opID string
	var preview map[string]any
	if shared {
		if blocked := api("POST", "wake", body, 202); blocked["status"] != "blocked" {
			t.Fatal(blocked)
		}
		check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(rev), "scheduleCheckpoint": map[string]any{"gatewayId": id, "assignmentEpoch": 3, "snapshot": map[string]any{"version": 1, "agentIds": []string{agent}, "jobs": []any{}, "scratch": []any{}, "operationId": "checkpoint"}}}, nil))
		if blocked := api("POST", "wake", body, 202); blocked["status"] != "review-required" {
			t.Fatal(blocked)
		}
		review = false
		preview = api("POST", "wake", body, 202)
		opID = textField(preview, "operationId")
		if opID == "" || preview["status"] != "queued" || api("POST", "wake", body, 202)["operationId"] != opID {
			t.Fatal(preview)
		}
		preview["skippedSettings"] = []any{}
	} else {
		selection := map[string]any{"toGatewayId": candidate, "manifestDigest": target.ManifestDigest, "sourceSha": target.SourceSHA}
		if blocked := api("POST", "preview", selection, 200); blocked["status"] != "blocked" || calls != 0 {
			t.Fatalf("missing checkpoints: %v", blocked)
		}
		check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(rev), "scheduleCheckpoint": map[string]any{"gatewayId": id, "assignmentEpoch": 3, "snapshot": map[string]any{"version": 1, "agentIds": []string{agent}, "jobs": []any{map[string]any{"id": "held", "agentId": agent}}, "scratch": []any{}, "operationId": "checkpoint"}}}, nil))
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at.UnixMilli(), "configStatus": map[string]any{"state": "clean", "acceptedCommit": rev}}}, nil))
		preview = api("POST", "preview", selection, 200)
		opID = textField(preview, "previewId")
		if preview["status"] != "ready" || len(opID) != 72 || len(preview["skippedSettings"].([]any)) != 1 || len(preview["heldSchedules"].([]any)) != 1 || calls != 1 {
			t.Fatalf("invalid preview %+v", preview)
		}
		selection["previewId"] = opID
		mutate = true
		api("POST", "confirm", selection, 409)
		if prior, e := db.Journal.GetOperation(ctx, opID); e != nil || prior != nil {
			t.Fatal("accepted stale preview")
		}
		mutate = false
		check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(rev)}, nil))
		for range 2 {
			if receipt := api("POST", "confirm", selection, 202); receipt["operationId"] != opID {
				t.Fatal(receipt)
			}
		}
		if calls != 3 {
			t.Fatal("command replay repeated preflight")
		}
		if lookup := api("GET", "operations/"+opID, nil, 200); lookup["status"] != "pending" || lookup["toGatewayId"] != candidate {
			t.Fatal(lookup)
		}
	}
	journal, err := db.Journal.GetOperation(ctx, opID)
	check(err)
	if journal == nil || journal.Input["durableRebuild"] != true || nestedMap(journal.Input, "approvedDurableInputs")["configRevision"] != rev {
		t.Fatalf("missing approval %v", journal)
	}
	pod := &wakePod{uid: "wake-pod"}
	if shared {
		old := d.k8s
		defer func() { d.k8s = old }()
		d.k8s = kube.NewClient("fixture", pod)
	} else {
		machine.source = compute.VmDescription{ID: srcID, Name: "original", Zone: "zone", InternalIP: "10.1.2.6", Status: "RUNNING", Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}}
		machine.sourceHome = map[string]any{"projectId": "project", "zone": "zone", "name": "original-home", "id": "456", "source": "projects/project/zones/zone/disks/original-home", "diskType": "pd-balanced", "sizeGb": 30}
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": machine.sourceHome}}, nil))
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": map[string]any{"status": "RUNNING", "instanceId": srcID, "startedAt": 100, "instanceName": "original", "zone": "zone", "internalIp": "10.1.2.6"}, "vmInstance": map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1}}, nil))
		if recreate {
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmSpec": rt.VMSpec}, nil))
		}
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	prev := d.surge
	defer func() { d.surge = prev }()
	unmounted, stillMounted := false, shared
	stale := true
	flushCalls, unreserves, resumed := 0, 0, false
	activated, reserved, wrongTarget := false, false, true
	d.surge = &surge.SurgeRuntimeClient{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/fleet-state/") && shared {
			customers := []any{"neighbor"}
			if !unmounted || stillMounted {
				customers = append(customers, slug)
			}
			// Only the first post-unmount observation is stale. Ownership
			// checks before unmount must not consume it.
			if unmounted {
				stillMounted = false
			}
			raw, _ := json.Marshal(map[string]any{"gatewayId": id, "podUid": pod.uid, "startedAt": 100, "customers": customers, "migratingIn": []any{}, "status": "ready"})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		}
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		mig := "mig-" + opID
		if req.Header.Get("X-Fleet-Controller-Signature") == "" || b["slug"] != slug || b["migrationId"] != mig && b["migrationId"] != mig+"-declarations" {
			t.Fatal("bad request", b)
		}
		status := http.StatusOK
		response := map[string]any{"slug": slug, "migrationId": mig}
		switch action {
		case "resume-fresh-target":
			response["phase"], response["assignmentEpoch"] = b["phase"], 4
			if b["phase"] == "check-support" {
				response["supported"] = true
			} else {
				response["resumed"] = true
			}
			if b["phase"] == "activate" {
				activated = true
				if mode == "native" {
					// An ordinary allocated report can race the activation acknowledgment.
					reportAllocatedStores(t, db, uid)
				}
			}
		case "unmount":
			a := nestedMap(b, "agentStoreErasure")
			ids, _ := a["agentIds"].([]any)
			if !shared || a["podUid"] != "wake-pod" || len(ids) != 2 || ids[0] != agent || ids[1] != "octogee-wake-proj-old-coach" || a["durableSource"] != nil {
				t.Fatal(a)
			}
			response["agentStoreErasure"] = a
			unmounted = true
		case "quiesce":
			if !reserved || b["schedulerHandoff"] != true || b["schedulerMigrationId"] != mig {
				t.Fatal("quiescing without a reservation or scheduler hold")
			}
			response["drained"], response["runningCount"] = true, 0
		case "scheduler":
			if b["phase"] == "hold" {
				t.Fatal("duplicate scheduler hold")
			}
			response["operationId"], response["phase"], response["drained"], response["agentIds"] = b["migrationId"], b["phase"], true, []any{agent}
			if b["phase"] == "resume" {
				machine.schedulerResumes++
			}
			if b["phase"] == "export" {
				response["snapshot"] = map[string]any{"version": 1, "operationId": mig, "agentIds": []any{agent}, "jobs": []any{map[string]any{"id": "held", "agentId": agent}}, "scratch": []any{}}
			}
			if hasDeletedProject && b["phase"] == "export" {
				// Export includes old on-disk directories, but the regular
				// schedule checkpoint only names configured agents.
				response["agentIds"] = []any{agent, deletedAgent}
				snapshot := nestedMap(response, "snapshot")
				snapshot["agentIds"], snapshot["retainedJobIds"] = response["agentIds"], []any{}
			}
			if mode == "closed-project" && b["phase"] == "stage" {
				if !sameAgentSet([]any{agent}, b["agentIds"]) || !sameAgentSet([]any{agent}, nestedMap(b, "snapshot")["agentIds"]) {
					t.Fatal("staged an agent outside the approved checkpoint")
				}
			}
			if shared && b["phase"] == "export" {
				nestedMap(response, "snapshot")["jobs"] = []any{}
			}
			if b["phase"] == "stage" && len(nestedMap(b, "snapshot")["jobs"].([]any)) != 0 {
				t.Fatal("held job was staged")
			}
		case "flush":
			if mode == "flush-refused" {
				flushCalls++
				status, response["ok"] = http.StatusInternalServerError, false
				if flushCalls == 1 {
					response["migrationId"] = "other-claim"
				}
				break
			}
			cp := workspace(rev)
			cp["observedAt"] = at.UnixMilli()
			check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": cp}, nil))
			response["ok"], response["workspaceCheckpoint"], response["systemConfigCommit"] = true, true, rev
			if shared {
				if b["reason"] != "shared-durable-rebuild" {
					t.Fatal(b)
				}
				delete(response, "workspaceCheckpoint")
			}
		case "unreserve-surge-openclaw":
			if b["targetPodUid"] != "octogee-gateway-"+candidate+"-vm-"+vmID || b["receivingPodUid"] != b["targetPodUid"] || machine.schedulerResumes != unreserves {
				t.Fatal("target release must precede source resume")
			}
			unreserves++
			if reserved {
				reserved = false
				report["openclawProcess"] = map[string]any{"state": "held"}
				check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report}, nil))
			}
			response["targetPodUid"], response["operation"], response["role"], response["mode"], response["phase"] = b["targetPodUid"], "unreserve", "normal", "held", "held"
		case "hold-surge-openclaw":
			if b["reserveTarget"] != true || b["targetPodUid"] != "octogee-gateway-"+candidate+"-vm-"+vmID {
				t.Fatal(b)
			}
			source, e := db.Gateways.GetAssignment(ctx, id, uid)
			check(e)
			if source.State != "serving" || !shared && machine.source.Status != "RUNNING" {
				t.Fatal("source closed before reservation")
			}
			if wrongTarget {
				response["targetPodUid"], response["operation"], response["role"], response["mode"], response["phase"] = "different-instance", "hold", "target", "held", "held"
				wrongTarget = false
				break
			}
			reserved = true
			report["openclawProcess"] = map[string]any{"state": "held", "migrationId": mig}
			if shared {
				nestedMap(report, "openclawProcess")["state"] = "hydrated"
			}
			check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report}, nil))
			response["targetPodUid"], response["operation"], response["role"], response["mode"], response["phase"] = b["targetPodUid"], "hold", "target", "held", "held"
		case "resume-restore":
			snap := nestedMap(b, "snapshot")
			if _, ok := snap["persona"]; !ok || snap["gatewayId"] != candidate || snap["runtimeMutationFenced"] != true || textField(snap, "contextTemplateKey") == "" || nestedMap(snap, "planInputs") == nil {
				t.Fatal("missing complete target snapshot")
			}
			if shared && !unmounted || !shared && machine.source.Status != "TERMINATED" || nestedMap(nestedMap(b, "snapshot"), "restoreAuthority")["operationId"] != opID || nestedMap(b, "workspaceCommits")["workspace"] != rev {
				t.Fatal("restore before exclusion")
			}
			response["restored"], response["configOmissions"] = true, preview["skippedSettings"]
			if stale {
				stale = false
				break
			}
			recorded, e := db.Journal.GetOperation(ctx, opID)
			check(e)
			attempt := maps.Clone(recorded.RestoreAttempt)
			gen, epoch := 2, 4
			fresh := map[string]any{"agentId": agent, "storeId": "12345678-1234-1234-1234-000000009900", "schema": "agent_test_rebuild"}
			state := map[string]any{"storeId": "12345678-1234-1234-1234-000000009901", "schema": "gateway_test_rebuild"}
			if mode == "late-report" {
				fresh["storeId"], state["storeId"] = "12345678-1234-1234-1234-000000009920", "12345678-1234-1234-1234-000000009921"
				fresh["schema"], state["schema"] = "agent_test_"+slug, "gateway_test_late"
			}
			if shared {
				fresh["storeId"], state["storeId"] = "12345678-1234-1234-1234-000000009910", "12345678-1234-1234-1234-000000009911"
				fresh["schema"], state["schema"] = "agent_test_wake", "gateway_test_wake"
			}
			for kind, row := range map[string]map[string]any{"agent": fresh, "gateway-state": state} {
				check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: kind, AgentID: textField(row, "agentId"), GatewayID: &candidate, Generation: &gen, AssignmentEpoch: &epoch, StoreID: textField(row, "storeId"), Schema: textField(row, "schema"), RecordedAt: at.UnixMilli()}))
			}
			attempt["freshRuntimeStoreReceipt"] = map[string]any{"state": state, "anchors": []any{fresh}, "auxiliary": []any{}, "sourceAnchors": []any{}, "roster": []any{agent}, "podUid": vmID, "reservedAt": at.UnixMilli(), "boundAt": at.UnixMilli()}
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"restoreAttempt": attempt}, opFence(*recorded)))
			report["openclawProcess"], report["configStatus"] = map[string]any{"state": "serving", "migrationId": mig}, map[string]any{"runtimeReady": true}
			check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report, "openclawHealthyBuild": build}, nil))
		case "resume":
			if mode == "flush-refused" {
				if reserved || machine.schedulerResumes != unreserves || !strings.HasSuffix(req.URL.Path, "/"+id) {
					t.Fatal("source ingress resumed before target release and scheduler")
				}
				if !resumed {
					resumed = true
					return nil, io.ErrUnexpectedEOF // Ingress resumed, but its reply was lost.
				}
			}
			response["resumed"] = true
		case "verify":
			response["ready"] = true
			if !activated {
				response["configTransferMode"] = "configured-builder-system-config"
				response["checks"] = map[string]bool{"customerDir": true, "configuredBuilderOverlay": true, "mountMarked": true, "workspaceGit": true, "gitRemote": true}
			} else {
				response["prelaunchState"], response["role"], response["phase"], response["handoffReleased"], response["terminalTarget"] = "serving", "normal", "running", true, map[string]any{"migrationId": mig}
			}
		default:
			t.Fatal(action)
		}
		data, e := json.Marshal(response)
		check(e)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}
	for _, phase := range []string{"reserving", "reserving", "quiescing", "saved", "holding", "holding"} {
		if selected := selectOperations([]platformstate.OperationRecord{*journal}, at.UnixMilli()); len(selected) != 1 {
			t.Fatal("rebuild worker not selected")
		}
		if shared && phase == "holding" && journal.Output["phase"] == "saved" {
			pod.uid = "another-pod"
			if err := d.durableRebuildStep(ctx, *journal); err == nil || unmounted {
				t.Fatal("unmounted a different pod")
			}
			pod.uid = "wake-pod"
			if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildAck) || !unmounted {
				t.Fatal("accepted stale mount evidence", err)
			}
			held, e := db.Journal.GetOperation(ctx, opID)
			check(e)
			if held.RestoreAttempt != nil || held.Output["phase"] != "saved" {
				t.Fatal("dispatched without source exclusion")
			}
		}
		var sawSource, sawTarget bool
		if mode == "native" && phase == "quiescing" {
			// Both independent observations must start before either can return.
			target, source := make(chan struct{}, 1), make(chan struct{}, 1)
			machine.observeDisk = func(name string) error {
				entered, other := target, source
				if name == "original" {
					entered, other = source, target
					sawSource = true
				} else if name == machine.state.Name {
					sawTarget = true
				} else {
					return errors.New("unexpected rebuild guest")
				}
				entered <- struct{}{}
				select {
				case <-other:
					return nil
				case <-time.After(2 * time.Second):
					return errors.New("disk proof waited for its peer")
				}
			}
		}
		err := d.durableRebuildStep(ctx, *journal)
		if machine.observeDisk != nil && (!sawSource || !sawTarget) {
			t.Fatalf("missing pre-checkpoint disk observations: source=%t target=%t", sawSource, sawTarget)
		}
		machine.observeDisk = nil
		if phase == "reserving" && !wrongTarget {
			if !errors.Is(err, errRebuildAck) {
				t.Fatal("missing target identity proof accepted", err)
			}
		} else if phase == "holding" && !stale {
			if err != errRebuildStores {
				t.Fatal("missing store proof accepted", err)
			}
		} else if err != nil {
			t.Fatalf("before %s: %v", phase, err)
		}
		journal, err = db.Journal.GetOperation(ctx, opID)
		check(err)
		if mode == "closed-project" && phase == "quiescing" {
			testRejectedIsolatedDepartures(t, d.rebuildRun(*journal), deletedAgent)
		}
		if mode == "closed-project" && phase == "saved" {
			transfer, err := db.ScheduleTransfers.Get(ctx, uid, "mig-"+opID)
			check(err)
			if !sameAgentSet(journal.SourceRuntimeRecovery["departedAgentIds"], []any{deletedAgent}) ||
				transfer == nil || !sameAgentSet(transfer.NativeExport["agentIds"], []any{agent}) {
				t.Fatal("did not separate the deleted agent from the transfer")
			}
			hash := transfer.NativeExport["departedAgentIdsHash"]
			transfer.NativeExport["departedAgentIdsHash"] = helm.CanonicalFingerprint([]string{projectCoachID(slug, "other")})
			check(db.ScheduleTransfers.Put(ctx, *transfer))
			if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildOwner) || machine.source.Status != "RUNNING" {
				t.Fatalf("mismatched departure fingerprint did not block source exclusion: %v", err)
			}
			transfer.NativeExport["departedAgentIdsHash"] = hash
			check(db.ScheduleTransfers.Put(ctx, *transfer))
			check(db.Users.AddAgents(ctx, uid, []string{deletedAgent}))
			if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildApproval) || machine.source.Status != "RUNNING" {
				t.Fatalf("re-registered project did not block source exclusion: %v", err)
			}
			check(db.Users.RemoveAgents(ctx, uid, []string{deletedAgent}))
		}
		if mode == "flush-refused" && phase == "quiescing" {
			// A wake lease is valid only on a Shared source. A native VM
			// with that contradictory input cannot even attempt a flush.
			nativeInput := journal.Input
			wakeInput := maps.Clone(nativeInput)
			wakeInput["wakeLease"] = map[string]any{"leaseId": "wake", "generation": 1}
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"input": wakeInput}, opFence(*journal)))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildOwner) || flushCalls != 0 {
				t.Fatal("native source accepted a wake lease", err)
			}
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"input": nativeInput}, opFence(*journal)))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			for range 3 {
				at = at.Add(time.Second)
				if err := d.runOperation(ctx, *journal); err == nil {
					t.Fatal("missing retry for an ambiguous response or transient refusal")
				}
				journal, err = db.Journal.GetOperation(ctx, opID)
				check(err)
				if !reserved || resumed || journal.Status != "running" {
					t.Fatal("released the source before three confirmed refusals")
				}
			}
			// Stop after the third confirmed refusal. A previous worker must
			// not mistake the persisted claim for a generic approval decline.
			at = at.Add(time.Second)
			check(d.durableRebuildStep(ctx, *journal))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if journal.Output["phase"] != "resume-after-flush-refusal" || number(journal.Output["sourceFlushRefusals"]) != 3 || !reserved || resumed {
				t.Fatalf("unsafe restart point after flush refusals: %+v", journal.Output)
			}
			proof := journal.Output
			incomplete := maps.Clone(proof)
			delete(incomplete, "sourceFlushRefusals")
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"output": incomplete}, opFence(*journal)))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if err := d.runOperation(ctx, *journal); err == nil || !reserved || resumed || machine.schedulerResumes != 0 {
				t.Fatal("allowed recovery without the source refusal evidence")
			}
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"output": proof}, opFence(*journal)))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			at = at.Add(time.Second)
			if err := d.runOperation(ctx, *journal); !errors.Is(err, io.ErrUnexpectedEOF) || !resumed || reserved {
				t.Fatalf("expected a lost acknowledgement after source ingress resumed: %v", err)
			}
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			owner, err := db.Users.Get(ctx, uid)
			check(err)
			source, err := db.Gateways.GetAssignment(ctx, id, uid)
			check(err)
			if journal.Status != "running" || journal.CompletedAt != nil || journal.RolledBack != nil || journal.Output["durableRebuildFlushDeclineCompleted"] != nil ||
				owner.Fences.Migration["operationId"] != opID || source.State != "quiescing" {
				t.Fatal("lost acknowledgement prematurely released the migration or published a receipt")
			}
			// Even after the candidate's TTL it must remain protected until
			// source resumption is confirmed by a worker with a fresh journal.
			rt, err = db.FleetRegistry.Get(ctx, candidate)
			check(err)
			expiry := &deploymentReconciler{store: db, namespace: "fixture", releaseEnvironment: "test", now: func() time.Time { return at.Add(time.Hour) }}
			claimed, err := expiry.maybeRetireRebuildCandidate(ctx, *root, rt)
			check(err)
			if claimed {
				t.Fatal("retired the candidate before receiving the source acknowledgement")
			}
			at = at.Add(time.Second)
			selected := selectOperations([]platformstate.OperationRecord{*journal}, at.UnixMilli())
			if len(selected) != 1 {
				t.Fatal("restarted worker did not select the pending source resume")
			}
			restarted := &deploymentReconciler{store: db, now: d.now, vm: machine, surge: d.surge, releaseEnvironment: "test"}
			check(restarted.runOperation(ctx, selected[0]))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if journal.Status != "failed" || !strings.Contains(value(journal.Error), "source flush failed") || journal.CutoverCommittedAt != nil || journal.RestoreAttempt != nil || activated || unreserves != 2 || machine.schedulerResumes != 2 || flushCalls != 4 {
				t.Fatalf("failed to resume original Builder after flush refusal: %+v", journal)
			}
			owner, err = db.Users.Get(ctx, uid)
			check(err)
			source, err = db.Gateways.GetAssignment(ctx, id, uid)
			check(err)
			if owner.Fences.Migration != nil || owner.Gateway.GatewayID != id || owner.Home.HomeDisk["id"] != homeID || source.State != "serving" || source.Epoch != 3 || machine.source.Status != "RUNNING" {
				t.Fatal("source was not restored with its original home and assignment")
			}
			rt, err = db.FleetRegistry.Get(ctx, candidate)
			check(err)
			claimed, err = expiry.maybeRetireRebuildCandidate(ctx, *root, rt)
			check(err)
			if !claimed {
				t.Fatal("unused destination cannot be retired")
			}
			retire, err := db.Journal.GetOperation(ctx, expiredRebuildPreparationOperationID(candidate))
			check(err)
			if retire == nil || retire.Status != "pending" || value(retire.GatewayID) != candidate {
				t.Fatal("expected a retirement claim for the unreserved candidate")
			}
			guest := &candidateCleanupVM{testVM: testVM{state: machine.state}, disks: compute.GuestDisks{Home: machine.home}}
			k := &noopRetireKube{}
			expiry.vm, expiry.runner, expiry.k8s = guest, k, kube.NewClient("fixture", k)
			dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
			expiry.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"}
			check(expiry.advanceOperation(ctx, *retire))
			retire, err = db.Journal.GetOperation(ctx, retire.ID)
			check(err)
			if retire.Status != "succeeded" || len(guest.deletedVMs) != 1 || guest.deletedVMs[0] != machine.state.Zone+"/"+machine.state.Name || len(guest.erasedDisks) != 1 || guest.erasedDisks[0] != machine.home["source"] {
				t.Fatalf("candidate cleanup after lost acknowledgement: %s %s", retire.Status, value(retire.Error))
			}
			return
		}
		if rollback && phase == "holding" {
			if hasDeletedProject {
				// Re-registration must not prevent recovery while the original
				// stores are intact and the target has no fresh-store receipt.
				if !sameAgentSet(journal.SourceRuntimeRecovery["departedAgentIds"], []any{deletedAgent}) {
					t.Fatal("rollback did not start with a saved departure")
				}
				check(db.Users.AddAgents(ctx, uid, []string{deletedAgent}))
			}
			testRebuildRollback(t, d, handler, machine, journal, checks, &at, recreate)
			return
		}
		if shared && phase == "holding" {
			pod.uid = "replaced-after-exclusion"
		}
		if journal.Output["phase"] != phase {
			t.Fatalf("got %v wanted %s", journal.Output, phase)
		}
		owner, e := db.Users.Get(ctx, uid)
		check(e)
		// Session state reads the user marker, not the gateway assignment.
		// The composer must queue as soon as the source stops serving.
		marker := owner.Fences.Migration
		if phase == "reserving" {
			if marker["state"] != "preparing" {
				t.Fatalf("queued before reservation: %v", marker)
			}
		} else if marker["state"] != "moving" || marker["phase"] != "transferring" || marker["operationId"] != opID || number(marker["startedAt"]) != *journal.StartedAt {
			t.Fatalf("composer not queued in %s: %v", phase, marker)
		}
		// Simulate resuming an older controller's move on either side of
		// the source checkpoint. The next step must repair the marker.
		if (mode == "native" && phase == "quiescing") || (mode == "late-report" && phase == "saved") {
			legacy := map[string]any{"operationId": opID, "startedAt": marker["startedAt"], "state": "preparing"}
			check(db.Users.SetFence(ctx, uid, "migration", legacy, marker))
		}
		if journal.CutoverCommittedAt == nil && (owner.Gateway.GatewayID != id || owner.Home.HomeDisk["id"] != homeID) {
			t.Fatal("source custody lost early")
		}
	}
	assertStepSequence(t, journal.Steps, []struct{ name, status string }{
		{"reserve-target", "done"},
		{"quiesce-source", "done"},
		{"exclude-source", "done"},
		{"restore-target", "running"},
	})
	if shared || mode == "late-report" {
		// A destination is assigned for restore before ownership cuts over.
		at = at.Add(time.Second)
	}
	if mode == "native" {
		recovery := d.rebuildRun(*journal)
		check(recovery.tx(ctx, nil))
		checkRecoveryObservationOrder(t, recovery, machine)
	}
	if mode == "closed-project" {
		for _, want := range []string{"restored", "staged"} {
			check(d.durableRebuildStep(ctx, *journal))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if journal.Output["phase"] != want {
				t.Fatalf("wanted %s before cutover, got %v", want, journal.Output)
			}
		}
		check(db.Users.AddAgents(ctx, uid, []string{deletedAgent}))
		if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildApproval) {
			t.Fatalf("re-registered project did not block staged cutover: %v", err)
		}
		journal, err = db.Journal.GetOperation(ctx, opID)
		check(err)
		if journal.CutoverCommittedAt != nil || journal.Output["phase"] != "staged" {
			t.Fatal("a blocked cutover advanced the operation")
		}
		check(db.Users.RemoveAgents(ctx, uid, []string{deletedAgent}))
	}
	if mode == "late-report" {
		gen, epoch := 2, 4
		fallback := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-unmatched-route", GatewayID: &candidate, Generation: &gen, RecordedAt: at.UnixMilli(), StoreID: "12345678-1234-1234-1234-000000009922", Schema: "agent_test_fallback"}
		rejectExtra := func(t *testing.T, row platformstate.AgentStoreRecord) {
			t.Helper()
			check(db.AgentStores.Put(ctx, uid, row))
			if err := d.durableRebuildStep(ctx, *journal); !errors.Is(err, errRebuildStores) {
				t.Fatalf("unexpected store accepted: %v", err)
			}
			check(db.AgentStores.Delete(ctx, uid, row.AgentID))
		}
		// Cover the second ordering: the ordinary report arrives after
		// the serving milestone, before the scheduler is released.
		for _, phase := range []string{"restored", "staged", "acknowledged", "activated", "serving"} {
			check(d.durableRebuildStep(ctx, *journal))
			journal, err = db.Journal.GetOperation(ctx, opID)
			check(err)
			if journal.Output["phase"] != phase {
				t.Fatalf("expected %s, got %v", phase, journal.Output)
			}
			if phase == "restored" {
				extra := fallback
				extra.AssignmentEpoch = &epoch
				rejectExtra(t, extra)
				rejectStoreChange(t, d, uid, *journal, func(row *platformstate.AgentStoreRecord) { row.AssignmentEpoch = nil })
			}
		}
		reportAllocatedStores(t, db, uid)
		wrong := 9
		for name, change := range map[string]func(*platformstate.AgentStoreRecord){
			"epoch":      func(row *platformstate.AgentStoreRecord) { row.AssignmentEpoch = &wrong },
			"generation": func(row *platformstate.AgentStoreRecord) { row.Generation = &wrong },
			"schema":     func(row *platformstate.AgentStoreRecord) { row.Schema += "_other" },
			"store":      func(row *platformstate.AgentStoreRecord) { row.StoreID = "12345678-1234-1234-1234-000000009999" },
			"stale":      func(row *platformstate.AgentStoreRecord) { row.RecordedAt-- },
		} {
			t.Run(name, func(t *testing.T) { rejectStoreChange(t, d, uid, *journal, change) })
		}
		// The gateway starts its own fallback agent after activation. It
		// is absent from the user's restored roster and from the receipt.
		for name, change := range map[string]func(*platformstate.AgentStoreRecord){
			"unexpected-project": func(row *platformstate.AgentStoreRecord) { row.AgentID = "octogee-" + slug + "-proj-new-coach" },
			"other-gateway":      func(row *platformstate.AgentStoreRecord) { row.GatewayID = &id },
			"other-generation":   func(row *platformstate.AgentStoreRecord) { row.Generation = &wrong },
			"assignment-bound":   func(row *platformstate.AgentStoreRecord) { row.AssignmentEpoch = &epoch },
			"stale-fallback":     func(row *platformstate.AgentStoreRecord) { row.RecordedAt-- },
			"reserved-schema":    func(row *platformstate.AgentStoreRecord) { row.Schema = "public" },
		} {
			t.Run(name, func(t *testing.T) { other := fallback; change(&other); rejectExtra(t, other) })
		}
		// AgentStores.List orders by store key. The fallback sorts after
		// _gateway-state and before octogee-zlate-coach, exercising both
		// collision orders without manufacturing an unsorted result.
		restored, err := db.AgentStores.List(ctx, uid)
		check(err)
		if len(restored) != 2 || restored[0].Kind != "gateway-state" || restored[1].AgentID <= fallback.AgentID {
			t.Fatal("expected restored stores on both sides of the fallback")
		}
		for _, row := range restored {
			t.Run(row.Kind+"-id-collision", func(t *testing.T) {
				other := fallback
				other.StoreID = row.StoreID
				rejectExtra(t, other)
			})
			t.Run(row.Kind+"-schema-collision", func(t *testing.T) {
				other := fallback
				other.Schema = row.Schema
				rejectExtra(t, other)
			})
		}
		check(db.AgentStores.Put(ctx, uid, fallback))
	}
	if err := d.advanceOperation(ctx, *journal); err != nil {
		t.Fatalf("complete rebuild in single tick: %v", err)
	}
	journal, err = db.Journal.GetOperation(ctx, opID)
	check(err)
	if journal.Output["phase"] != "complete" || journal.SchedulerHandoffReleased == nil || !*journal.SchedulerHandoffReleased {
		t.Fatalf("got %v wanted complete", journal.Output)
	}
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	held := float64(1)
	if shared {
		held = 0
		if len(owner.Agents.AgentIDs) != 1 || owner.Agents.AgentIDs[0] != agent || owner.ActivationLease["status"] != "active" || owner.ActivationLease["activeAt"] == nil || nestedMap(journal.RestoreAttempt, "sharedSourceExclusion")["podUid"] != "wake-pod" || api("POST", "wake", body, 202)["operationId"] != opID {
			t.Fatal("wake proof or lease missing")
		}
	}
	if journal.Status != "succeeded" || owner.Fences.Migration != nil || owner.Gateway.GatewayID != candidate || owner.Home.HomeDisk["id"] != home || owner.Fences.ComputerRecovery != nil || owner.Fences.RestoreFence != nil || owner.ActivationLease["targetGatewayId"] != candidate || journal.Output["heldSchedules"] != held {
		t.Fatalf("cutover incomplete %+v %+v", owner.Gateway, journal.Output)
	}
	if mode == "native" {
		finalCand, e := db.FleetRegistry.Get(ctx, candidate)
		check(e)
		if !vmhealth.BootRecoveryBlocked(finalCand) || !vmhealth.PromotedCandidateBootRecoveryBlocked(finalCand, journal) {
			t.Fatal("stale unavailable sample must stay blocked after completion")
		}
	}
	assertStepSequence(t, journal.Steps, []struct{ name, status string }{
		{"reserve-target", "done"},
		{"quiesce-source", "done"},
		{"exclude-source", "done"},
		{"restore-target", "done"},
		{"stage-scheduler", "done"},
		{"cutover-firestore", "done"},
		{"activate-scheduler", "done"},
		{"activate-target", "done"},
		{"restore-durable-schedule-declarations", "done"},
	})
	if !shared {
		at = at.Add(31 * time.Minute)
		api(http.MethodGet, "source", nil, 409)
		api("POST", "prepare", body, 409)
	}
	if mode == "late-report" || shared {
		t.Run("return", func(t *testing.T) { testReturnFromRebuiltBuilder(t, db, owner, journal, machine) })
	}
}

// Once the original writer has been stopped, its exclusion must be
// observed after target disk verification, even if that verification stalls.
func checkRecoveryObservationOrder(t *testing.T, recovery *rebuildRun, machine *candidateMachine) {
	t.Helper()
	if recovery.op.SourceRuntimeRecovery == nil || machine.source.Status != "TERMINATED" {
		t.Fatal("expected checkpointed, stopped source")
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var targetStarted, sourceObserved bool
		machine.onSourceGet = func() { sourceObserved = true }
		machine.observeDisk = func(name string) error {
			if name == machine.state.Name {
				targetStarted = true
				<-release
			}
			return nil
		}
		defer func() { machine.onSourceGet, machine.observeDisk = nil, nil }()
		done := make(chan error, 1)
		go func() {
			_, err := recovery.proof(t.Context(), false)
			done <- err
		}()
		synctest.Wait()
		if !targetStarted {
			t.Error("target verification never started")
		}
		if sourceObserved {
			t.Error("source observed before target verification completed")
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !sourceObserved {
			t.Error("source writer exclusion was never observed")
		}
	})
}

type candidateMachine struct {
	onSourceGet  func()
	observeDisk  func(string) error
	vmID, homeID string
	boot         time.Time
	firstVMFixture
	source                                  compute.VmDescription
	sourceHome                              map[string]any
	sourceGone, impostor, homeAttached      bool
	getErr, createErr                       error
	clock                                   *time.Time
	recreated                               *compute.VmDescription
	recreatedHome, deleted                  string
	recreatedDisks                          compute.GuestDisks
	recreations, attempts, schedulerResumes int
	afterCreate                             func()
}

func (m *candidateMachine) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	if name == "original" && m.onSourceGet != nil {
		m.onSourceGet()
	}
	if name == "original" && m.getErr != nil {
		return nil, m.getErr
	}
	if name == "original" && m.impostor {
		vm := m.source
		vm.ID, vm.CreationTimestamp = "999", m.clock.UTC().Format(time.RFC3339Nano)
		return &vm, nil
	}
	if name == "original" && m.sourceGone {
		return nil, nil
	}
	if name == "original" {
		vm := m.source
		return &vm, nil
	}
	if name == m.deleted {
		return nil, nil
	}
	if m.recreated != nil && name == m.recreated.Name {
		vm := *m.recreated
		return &vm, nil
	}
	return m.firstVMFixture.Get(ctx, zone, name)
}
func (m *candidateMachine) List(ctx context.Context, zone string, labels map[string]string) ([]compute.VmDescription, error) {
	if labels["purpose"] != "octogee-computer" {
		return m.firstVMFixture.List(ctx, zone, labels)
	}
	if m.recreated == nil {
		return nil, nil
	}
	return []compute.VmDescription{*m.recreated}, nil
}
func (m *candidateMachine) VerifyDetachedOwnerHome(_ context.Context, home map[string]any, uid string) error {
	if m.homeAttached || m.recreated != nil || home["id"] != m.sourceHome["id"] || home["source"] != m.sourceHome["source"] || uid != m.source.Metadata["octogee-owner-uid"] {
		return context.Canceled
	}
	return nil
}
func (m *candidateMachine) Stop(_ context.Context, zone, name string) error {
	if zone == "zone" && name == m.state.Name && m.source.Status == "TERMINATED" {
		m.state.Status = "TERMINATED"
		return nil
	}
	if zone != "zone" || name != "original" {
		return context.Canceled
	}
	m.source.Status = "TERMINATED"
	return nil
}
func (m *candidateMachine) Start(_ context.Context, zone, name string) error {
	if name != "original" || zone != "zone" || m.state.Status != "TERMINATED" {
		return context.Canceled
	}
	m.source.Status, m.source.LastStartTimestamp = "RUNNING", m.boot.UTC().Format(time.RFC3339Nano)
	return nil
}
func (m *candidateMachine) VerifiedGuestDisks(_ context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	if m.observeDisk != nil {
		if err := m.observeDisk(vm.Name); err != nil {
			return compute.GuestDisks{}, err
		}
	}
	if vm.Name == "original" {
		return compute.GuestDisks{Home: m.sourceHome, BootImageID: "101", BootDiskID: "457"}, nil
	}
	if m.recreated != nil && vm.Name == m.recreated.Name {
		return m.recreatedDisks, nil
	}
	return compute.GuestDisks{Home: m.home, BootImageID: "101", BootDiskID: "71213"}, nil
}

func (m *candidateMachine) PlaceAcrossZones(_ context.Context, zones []string, opts compute.VmCreateOpts, allow bool) (*compute.VmDescription, error) {
	if opts.HomeDiskSource != "" {
		m.attempts++
		if m.createErr != nil {
			return nil, m.createErr
		}
		if allow || len(zones) != 1 || zones[0] != "zone" || opts.HomeDiskSource != m.sourceHome["source"] || opts.HomeDiskSizeGiB != 0 || opts.Labels["purpose"] != "octogee-computer" || opts.BootImage != "projects/project/global/images/sample" || opts.Metadata["gateway-id"] != m.source.Metadata["gateway-id"] {
			return nil, context.Canceled
		}
		m.recreations++
		at := m.clock.UTC().Format(time.RFC3339Nano)
		m.recreatedHome = opts.HomeDiskSource
		m.recreatedDisks = compute.GuestDisks{Home: maps.Clone(m.sourceHome), BootImageID: "101", BootDiskID: "458"}
		m.recreated = &compute.VmDescription{ID: "71599", Name: opts.Name, Zone: zones[0], InternalIP: "10.1.2.9", Status: "RUNNING", LastStartTimestamp: at, CreationTimestamp: at, Metadata: opts.Metadata, Labels: opts.Labels, MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel, ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
		if hook := m.afterCreate; hook != nil {
			m.afterCreate = nil
			hook()
		}
		vm := *m.recreated
		return &vm, nil
	}
	if allow || opts.Labels["purpose"] != "octogee-rebuild-candidate" || opts.HomeDiskSource != "" || opts.HomeDiskSizeGiB != 30 || opts.Metadata["gateway-id"] == "gw-rebuild" || !strings.HasPrefix(opts.Name, "octogee-computer-test-rebuild-") {
		return nil, context.Canceled
	}
	m.writes++
	at := time.UnixMilli(10000000).UTC().Format(time.RFC3339Nano)
	m.state = compute.VmDescription{ID: m.vmID, Name: opts.Name, Zone: zones[0], InternalIP: "10.1.2.7", Status: "RUNNING", LastStartTimestamp: at, CreationTimestamp: at, Metadata: opts.Metadata, Labels: opts.Labels, MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel, ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	m.home = map[string]any{"projectId": "project", "zone": zones[0], "name": opts.Name + "-home", "id": m.homeID, "source": "projects/project/zones/zone/disks/" + opts.Name + "-home", "diskType": "pd-balanced", "sizeGb": 30}
	return &m.state, nil
}

func reportAllocatedStores(t *testing.T, db *platformstate.Store, uid string) {
	t.Helper()
	ctx := t.Context()
	rows, err := db.AgentStores.List(ctx, uid)
	if err != nil || len(rows) != 2 {
		t.Fatalf("restored stores: %d, %v", len(rows), err)
	}
	for _, row := range rows {
		row.AssignmentEpoch = nil
		if err := db.AgentStores.Put(ctx, uid, row); err != nil {
			t.Fatal(err)
		}
	}
}

func rejectStoreChange(t *testing.T, d *deploymentReconciler, uid string, op platformstate.OperationRecord, change func(*platformstate.AgentStoreRecord)) {
	t.Helper()
	ctx := t.Context()
	rows, err := d.store.AgentStores.List(ctx, uid)
	if err != nil || len(rows) != 2 {
		t.Fatalf("restored stores: %d, %v", len(rows), err)
	}
	row := rows[0]
	change(&row)
	if err := d.store.AgentStores.Put(ctx, uid, row); err != nil {
		t.Fatal(err)
	}
	if err := d.durableRebuildStep(ctx, op); !errors.Is(err, errRebuildStores) {
		t.Fatalf("changed store not fenced: %v", err)
	}
	if err := d.store.AgentStores.Put(ctx, uid, rows[0]); err != nil {
		t.Fatal(err)
	}
}

func testReturnFromRebuiltBuilder(t *testing.T, db *platformstate.Store, owner *platformstate.PlatformUserRecord, rebuild *platformstate.OperationRecord, machine *candidateMachine) {
	instance := machine.vmID
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	from, uid, slug := owner.Gateway.GatewayID, owner.UID, *owner.Slug
	to := "shared-return" + slug
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "gatewayClass": "shared", "imageProfile": "standard"}))
	op := platformstate.OperationRecord{ID: "builder-return-" + from + "-g2", Kind: "migrate-user", Status: "pending", InputUID: &uid, GatewayID: &to, Input: map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": "builder-activation-lease"}}
	lease := maps.Clone(owner.ActivationLease)
	lease["status"], lease["returnOperationId"] = "returning", op.ID
	check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
	// A later attempted rebuild can quiesce and then resume the same assignment.
	check(db.Gateways.PatchAssignment(ctx, from, uid, map[string]any{"updatedByOperationId": "rebuild-" + strings.Repeat("c", 64), "updatedAt": *rebuild.CompletedAt + 100}, nil))
	s, err := migration.ReadMoveState(ctx, db, &op, false)
	check(err)
	pod, terminal := compute.GatewayVMPodName(from, instance), "mig-"+rebuild.ID
	verify := func(move migration.MoveState, guest string) error {
		return migration.VerifyPreviousBuilderDelivery(ctx, db, move, guest, terminal)
	}
	// An in-place release may have advanced on the same VM since promotion.
	s.Source.DesiredRelease++
	s.Source.LatestRelease, s.Source.LiveRelease = s.Source.DesiredRelease, &s.Source.DesiredRelease
	s.Request.FromRelease = s.Source.DesiredRelease
	check(verify(s, pod))
	if verify(s, compute.GatewayVMPodName(from, "999")) == nil {
		t.Fatal("accepted a different guest")
	}
	if rebuild.Input["sourceInstanceId"] != nil {
		operator := s
		allocation := *s.Source.Allocation
		allocation.LeaseID = "operator-rebuilt"
		operator.Source.Allocation = &allocation
		operator.Request.ReturnLease = allocation.LeaseID
		operator.User.ActivationLease = maps.Clone(s.User.ActivationLease)
		operator.User.ActivationLease["leaseId"] = allocation.LeaseID
		attempt := maps.Clone(rebuild.RestoreAttempt)
		scope := maps.Clone(nestedMap(attempt, "rebuildActivationScope"))
		scope["leaseId"] = allocation.LeaseID
		attempt["rebuildActivationScope"] = scope
		check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"restoreAttempt": attempt}, nil))
		operator.User.OpenClaw.ManagedBy = "operator"
		check(verify(operator, pod))
		operator.User.OpenClaw.ManagedBy = "cowboy"
		if verify(operator, pod) == nil {
			t.Fatal("accepted an operator lease for a non-operator assignment")
		}
		check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"restoreAttempt": rebuild.RestoreAttempt}, nil))
	}
	other := s
	other.Assignment.Epoch++
	other.Request.Epoch++
	if verify(other, pod) == nil {
		t.Fatal("accepted a later assignment")
	}
	other = s
	other.Assignment.CreatedAt++
	if verify(other, pod) == nil {
		t.Fatal("accepted another restore dispatch")
	}
	for _, mutation := range []struct {
		field, key string
		value      any
	}{
		{"freshRuntimeStoreReceipt", "podUid", "999"},
		{"durableRebuildHomePromotion", "targetHome", nil},
		{"rebuildActivationScope", "generation", 3},
	} {
		attempt := maps.Clone(rebuild.RestoreAttempt)
		part := maps.Clone(nestedMap(attempt, mutation.field))
		part[mutation.key] = mutation.value
		attempt[mutation.field] = part
		check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"restoreAttempt": attempt}, nil))
		if verify(s, pod) == nil {
			t.Fatalf("accepted mismatched %s", mutation.field)
		}
	}
	check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"restoreAttempt": rebuild.RestoreAttempt}, nil))
	handoff := maps.Clone(rebuild.SchedulerHandoff)
	handoff["migrationId"] = terminal + "-other"
	check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"schedulerHandoff": handoff}, nil))
	if verify(s, pod) == nil {
		t.Fatal("accepted another scheduler handoff")
	}
	check(db.Journal.PatchOperation(ctx, rebuild.ID, map[string]any{"schedulerHandoff": rebuild.SchedulerHandoff}, nil))
	check(verify(s, pod))
	transfer, err := db.ScheduleTransfers.Get(ctx, uid, terminal)
	check(err)
	snapshot := nestedMap(transfer.NativeExport, "snapshot")
	snapshot["operationId"] = terminal + "-other"
	check(db.ScheduleTransfers.Put(ctx, *transfer))
	if verify(s, pod) == nil {
		t.Fatal("accepted a transfer from another rebuild despite a valid journal")
	}
	snapshot["operationId"] = terminal
	check(db.ScheduleTransfers.Put(ctx, *transfer))
	check(verify(s, pod))
	if rebuild.Input["sourceInstanceId"] != nil {
		testRebuiltStoreReturn(t, db, machine, rebuild, op)
	}
}
