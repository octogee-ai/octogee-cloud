package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"io"
	"maps"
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
	env := func(want int, expected string) {
		t.Helper()
		data, e := json.Marshal(body)
		check(e)
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/durable-rebuild/environment", strings.NewReader(string(data)))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &out) != nil || expected != "" && out["status"] != expected {
			t.Fatalf("environment reply %d %s", rec.Code, rec.Body.String())
		}
	}
	env(200, "use-live-deploy")
	first := api("POST", "prepare", body, 202)
	env(409, "")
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
	machine.source = compute.VmDescription{ID: "767654", Name: "original", Zone: "zone", InternalIP: "10.1.2.6", Status: "RUNNING", Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}}
	machine.sourceHome = map[string]any{"projectId": "project", "zone": "zone", "name": "original-home", "id": "456", "source": "projects/project/zones/zone/disks/original-home", "diskType": "pd-balanced", "sizeGb": 30}
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": machine.sourceHome}}, nil))
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": map[string]any{"status": "RUNNING", "instanceId": "767654", "startedAt": 100, "instanceName": "original", "zone": "zone", "internalIp": "10.1.2.6"}, "vmInstance": map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1}}, nil))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	prev := d.surge
	defer func() { d.surge = prev }()
	agent := "octogee-rebuild-coach"
	stale := true
	activated, reserved, wrongTarget := false, false, true
	d.surge = &surge.SurgeRuntimeClient{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		action := strings.Split(req.URL.Path, "/")[1]
		mig := "mig-" + opID
		if req.Header.Get("X-Fleet-Controller-Signature") == "" || b["slug"] != slug || b["migrationId"] != mig && b["migrationId"] != mig+"-declarations" {
			t.Fatal("bad request", b)
		}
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
			}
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
			if b["phase"] == "export" {
				response["snapshot"] = map[string]any{"version": 1, "operationId": mig, "agentIds": []any{agent}, "jobs": []any{map[string]any{"id": "held", "agentId": agent}}, "scratch": []any{}}
			}
			if b["phase"] == "stage" && len(nestedMap(b, "snapshot")["jobs"].([]any)) != 0 {
				t.Fatal("held job was staged")
			}
		case "flush":
			cp := workspace(rev)
			cp["observedAt"] = at.UnixMilli()
			check(db.Users.Patch(ctx, uid, map[string]any{"workspaceCheckpoint": cp}, nil))
			response["ok"], response["workspaceCheckpoint"], response["systemConfigCommit"] = true, true, rev
		case "hold-surge-openclaw":
			if b["reserveTarget"] != true || b["targetPodUid"] != "octogee-gateway-"+candidate+"-vm-71211" {
				t.Fatal(b)
			}
			source, e := db.Gateways.GetAssignment(ctx, id, uid)
			check(e)
			if source.State != "serving" || machine.source.Status != "RUNNING" {
				t.Fatal("source closed before reservation")
			}
			if wrongTarget {
				response["targetPodUid"], response["operation"], response["role"], response["mode"], response["phase"] = "different-instance", "hold", "target", "held", "held"
				wrongTarget = false
				break
			}
			reserved = true
			report["openclawProcess"] = map[string]any{"state": "held", "migrationId": mig}
			check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report}, nil))
			response["targetPodUid"], response["operation"], response["role"], response["mode"], response["phase"] = b["targetPodUid"], "hold", "target", "held", "held"
		case "resume-restore":
			snap := nestedMap(b, "snapshot")
			if _, ok := snap["persona"]; !ok || snap["gatewayId"] != candidate || snap["runtimeMutationFenced"] != true || textField(snap, "contextTemplateKey") == "" || nestedMap(snap, "planInputs") == nil {
				t.Fatal("missing complete target snapshot")
			}
			if machine.source.Status != "TERMINATED" || nestedMap(nestedMap(b, "snapshot"), "restoreAuthority")["operationId"] != opID || nestedMap(b, "workspaceCommits")["workspace"] != rev {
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
			for kind, row := range map[string]map[string]any{"agent": fresh, "gateway-state": state} {
				check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: kind, AgentID: textField(row, "agentId"), GatewayID: &candidate, Generation: &gen, AssignmentEpoch: &epoch, StoreID: textField(row, "storeId"), Schema: textField(row, "schema"), RecordedAt: at.UnixMilli()}))
			}
			attempt["freshRuntimeStoreReceipt"] = map[string]any{"state": state, "anchors": []any{fresh}, "auxiliary": []any{}, "sourceAnchors": []any{}, "roster": []any{agent}, "podUid": "71211", "reservedAt": at.UnixMilli(), "boundAt": at.UnixMilli()}
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"restoreAttempt": attempt}, opFence(*recorded)))
			report["openclawProcess"], report["configStatus"] = map[string]any{"state": "serving", "migrationId": mig}, map[string]any{"runtimeReady": true}
			check(db.FleetRegistry.Patch(ctx, candidate, map[string]any{"heartbeat": report, "openclawHealthyBuild": build}, nil))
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
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}
	for _, phase := range []string{"reserving", "reserving", "quiescing", "saved", "holding", "holding", "restored", "staged", "acknowledged", "activated", "serving", "complete"} {
		if selected := selectOperations([]platformstate.OperationRecord{*journal}, at.UnixMilli()); len(selected) != 1 {
			t.Fatal("rebuild worker not selected")
		}
		err := d.advanceOperation(ctx, *journal)
		if phase == "reserving" && !wrongTarget {
			if err != errRebuildAck {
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
		if journal.Output["phase"] != phase {
			t.Fatalf("got %v wanted %s", journal.Output, phase)
		}
		owner, e := db.Users.Get(ctx, uid)
		check(e)
		if journal.CutoverCommittedAt == nil && (owner.Gateway.GatewayID != id || owner.Home.HomeDisk["id"] != "456") {
			t.Fatal("source custody lost early")
		}
	}
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	if journal.Status != "succeeded" || owner.Gateway.GatewayID != candidate || owner.Home.HomeDisk["id"] != "71212" || owner.Fences.ComputerRecovery != nil || owner.Fences.RestoreFence != nil || owner.ActivationLease["targetGatewayId"] != candidate || journal.Output["heldSchedules"] != float64(1) {
		t.Fatalf("cutover incomplete %+v %+v", owner.Gateway, journal.Output)
	}
	at = at.Add(31 * time.Minute)
	api(http.MethodGet, "source", nil, 409)
	api("POST", "prepare", body, 409)
}

type candidateMachine struct {
	firstVMFixture
	source     compute.VmDescription
	sourceHome map[string]any
}

func (m *candidateMachine) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	if name == "original" {
		vm := m.source
		return &vm, nil
	}
	return m.firstVMFixture.Get(ctx, zone, name)
}
func (m *candidateMachine) Stop(_ context.Context, zone, name string) error {
	if zone != "zone" || name != "original" {
		return context.Canceled
	}
	m.source.Status = "TERMINATED"
	return nil
}
func (m *candidateMachine) VerifiedGuestDisks(_ context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	if vm.Name == "original" {
		return compute.GuestDisks{Home: m.sourceHome, BootImageID: "101", BootDiskID: "457"}, nil
	}
	return compute.GuestDisks{Home: m.home, BootImageID: "101", BootDiskID: "71213"}, nil
}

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
