package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func testRebuild(t *testing.T, d *deploymentReconciler, payload map[string]any, checks []any) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid = "u-rebuild"
	const slug = "rebuild"
	const id = "gw-rebuild"
	build := payload["openclawSourceSha"].(string)
	target := adminapi.ResolvedGatewayRelease{SourceSHA: strings.Repeat("b", 40), ManifestDigest: "sha256:" + strings.Repeat("c", 64), PayloadHash: helm.CanonicalFingerprint(payload), OpenClawUpstreamRef: "refs/heads/fixture", OpenClawSourceSHA: build, Payload: payload, Artifact: payload}
	at := time.UnixMilli(10000000)
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"test-rebuild": map[string]any{"sizingTier": "s", "isolation": "isolated", "computer": map[string]any{"runtime": "gce-vm", "machineType": "shape", "provisioningModel": "STANDARD", "bootDisk": map[string]any{"sizeGb": 60, "type": "pd-ssd"}}}}}, ""))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "test-rebuild", "allocation": map[string]any{"leaseId": "active", "generation": 2, "claimedByUid": uid}}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: target.PayloadHash}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Rebuild"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}, "home": map[string]any{"homeDisk": map[string]any{"id": "456"}}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "active", "generation": 2, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at.UnixMilli()}, "vm": map[string]any{"status": "RUNNING", "instanceId": "767654", "startedAt": 100, "instanceName": "original"}, "vmImages": map[string]any{"instanceId": "767654", "containers": checks, "observedAt": at.UnixMilli()}, "openclawHealthyBuild": build}))
	rev := strings.Repeat("d", 40)
	mutate := false
	calls := 0
	workspace := func(commit string) map[string]any {
		return map[string]any{"gatewayId": id, "assignmentEpoch": 3, "commits": map[string]any{"workspace": commit}}
	}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, RebuildPreflight: func(_ context.Context, ip, targetID string, b map[string]any) (map[string]any, error) {
		calls++
		scope := nestedMap(b, "isolatedCandidate")
		if ip != "10.1.2.7" || targetID != b["gatewayId"] || b["uid"] != uid || b["slug"] != slug || b["expectedSystemConfigCommit"] != rev || scope["fromGatewayId"] != id || scope["targetInstanceId"] != "71211" || nestedMap(scope, "targetRelease")["payloadHash"] != target.PayloadHash {
			t.Fatalf("incorrect preflight %v", b)
		}
		if mutate {
			check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(strings.Repeat("e", 40))}, nil))
		}
		return map[string]any{"configRevision": rev, "skippedSettings": []any{map[string]any{"path": "agents.defaults.thinkingDefault", "reason": "target_rejected"}}}, nil
	}, Now: func() time.Time { return at }, InternalServiceKey: "fixture", ReleaseAuthority: fixtureAuthority{target}, ReviewBuilderOwnerProduct: func(context.Context, string) (bool, error) { return true, nil }, Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
		return adminapi.VerifiedIdentity{OwnerID: uid}, nil
	}}}).Handler()
	api := func(method, suffix string, body map[string]any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest(method, "/internal/builder-owner-rebuild/"+suffix, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("X-Octogee-Owner-Rebuild-Service", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s expected %d, got %d %s", suffix, want, rec.Code, rec.Body.String())
		}
		return result
	}
	source := api(http.MethodGet, "source", nil, 200)
	running := nestedMap(source, "running")
	if running["payloadHash"] != target.PayloadHash || running["openclawVersion"] != "2026.12.13" || source["sourceGatewayId"] != id || source["sourceAssignmentEpoch"] != float64(3) {
		t.Fatalf("wrong source %+v", source)
	}
	body := map[string]any{"sourceSha": target.SourceSHA, "manifestDigest": target.ManifestDigest, "sourceGatewayId": id, "sourceAssignmentEpoch": 2, "sourcePayloadHash": target.PayloadHash}
	api("POST", "prepare", body, 409)
	body["sourceAssignmentEpoch"] = 3
	body["sourcePayloadHash"] = strings.Repeat("f", 64)
	api("POST", "prepare", body, 409)
	body["sourcePayloadHash"] = target.PayloadHash
	first := api("POST", "prepare", body, 202)
	second := api("POST", "prepare", body, 202)
	candidate := textField(first, "toGatewayId")
	if candidate == "" || candidate == id || second["toGatewayId"] != candidate {
		t.Fatal("candidate changed", first, second)
	}
	rt, err := db.FleetRegistry.Get(ctx, candidate)
	check(err)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	if nestedMap(rt.VMHome, "durableRebuildCandidate")["phase"] != "preparing" || u.Home.HomeDisk["id"] != "456" || u.Gateway.GatewayID != id {
		t.Fatal("source custody changed")
	}
	machine := &candidateMachine{}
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
	if nestedMap(marker, "home")["id"] != "71212" || marker["instanceId"] != "71211" || machine.writes != 1 {
		t.Fatal("fresh destination custody missing", marker)
	}
	if at.UnixMilli() != 10000000 {
		t.Fatal("wrong time")
	}
	report := map[string]any{"status": "ready", "configuredBuilder": map[string]any{"state": "claimed", "generation": 2}, "startedAt": at.UnixMilli(), "lastHeartbeatAt": at.UnixMilli(), "mountedCustomers": []string{}, "openclawProcess": map[string]any{"state": "serving"}}
	check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"vmImages": map[string]any{"instanceId": "71211", "observedAt": at.UnixMilli(), "containers": checks}, "heartbeat": report}, nil))
	if err := observe(); err == nil {
		t.Fatal("admitted a destination with active effects")
	}
	report["openclawProcess"] = map[string]any{"state": "held", "migrationId": nil}
	check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report}, nil))
	check(observe())
	check(observe())
	root, err := db.Gateways.GetRoot(ctx, candidate)
	check(err)
	u, err = db.Users.Get(ctx, uid)
	check(err)
	if root.LiveRelease == nil || *root.LiveRelease != 1 || u.Home.HomeDisk["id"] != "456" || u.Gateway.GatewayID != id || machine.writes != 1 {
		t.Fatal("destination admission changed original custody")
	}
	selection := map[string]any{"toGatewayId": candidate, "manifestDigest": target.ManifestDigest, "sourceSha": target.SourceSHA}
	if blocked := api("POST", "preview", selection, 200); blocked["status"] != "blocked" || calls != 0 {
		t.Fatalf("missing checkpoints: %v", blocked)
	}
	check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": workspace(rev), "scheduleCheckpoint": map[string]any{"gatewayId": id, "assignmentEpoch": 3, "snapshot": map[string]any{"version": 1, "agentIds": []string{"octogee-rebuild-coach"}, "jobs": []any{map[string]any{"id": "held", "agentId": "octogee-rebuild-coach"}}, "scratch": []any{}, "operationId": "checkpoint"}}}, nil))
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at.UnixMilli(), "configStatus": map[string]any{"state": "clean", "acceptedCommit": rev}}}, nil))
	preview := api("POST", "preview", selection, 200)
	opID := textField(preview, "previewId")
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
	journal, err := db.Journal.GetOperation(ctx, opID)
	check(err)
	if journal == nil || journal.Input["durableRebuild"] != true || nestedMap(journal.Input, "approvedDurableInputs")["configRevision"] != rev {
		t.Fatalf("missing approval %v", journal)
	}
	at = at.Add(31 * time.Minute)
	api(http.MethodGet, "source", nil, 409)
	api("POST", "prepare", body, 409)
}

type candidateMachine struct{ firstVMFixture }

func (m *candidateMachine) PlaceAcrossZones(_ context.Context, zones []string, opts compute.VmCreateOpts, allow bool) (*compute.VmDescription, error) {
	if allow || opts.Labels["purpose"] != "octogee-rebuild-candidate" || opts.HomeDiskSource != "" || opts.HomeDiskSizeGiB != 30 || opts.Metadata["gateway-id"] == "gw-rebuild" || !strings.HasPrefix(opts.Name, "octogee-computer-test-rebuild-") {
		return nil, context.Canceled
	}
	m.writes++
	at := time.UnixMilli(10000000).UTC().Format(time.RFC3339Nano)
	m.state = compute.VmDescription{ID: "71211", Name: opts.Name, Zone: zones[0], InternalIP: "10.1.2.7", Status: "RUNNING", LastStartTimestamp: at, CreationTimestamp: at, Metadata: opts.Metadata, Labels: opts.Labels, MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel, ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	m.home = map[string]any{"projectId": "project", "zone": zones[0], "name": opts.Name + "-home", "id": "71212", "source": "projects/project/zones/zone/disks/" + opts.Name + "-home", "diskType": "pd-balanced", "sizeGb": 30}
	return &m.state, nil
}
