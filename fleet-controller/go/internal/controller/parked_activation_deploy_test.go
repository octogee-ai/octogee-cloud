package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestSelectOperationsAllowsTargetRolloutForStallParkedIsolatedMove(t *testing.T) {
	targetID := "residentretained-m-732cd511"
	sourceID := "shared-20908a366510"
	uid := "u-resident"
	laneVM := "builder-vm"
	laneCluster := "cluster"
	started := int64(100)

	parkedMove := platformstate.OperationRecord{
		ID:        "builder-activate-" + targetID + "-g26",
		Kind:      "migrate-user",
		Status:    "running",
		CreatedAt: 100,
		StartedAt: &started,
		GatewayID: &targetID,
		InputUID:  &uid,
		Input: map[string]any{
			"uid":           uid,
			"userSlug":      "resident",
			"source":        "builder-activation-lease",
			"fromGatewayId": sourceID,
			"toGatewayId":   targetID,
		},
		StallPark: map[string]any{"parkedAt": int64(150), "claimStartedAt": started},
	}
	targetRollout := platformstate.OperationRecord{
		ID:          "rollout-target-24",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   200,
		GatewayID:   &targetID,
		RolloutLane: &laneVM,
		Input:       map[string]any{"gatewayId": targetID, "targetRelease": 24},
	}
	secondTargetRollout := platformstate.OperationRecord{
		ID:          "rollout-target-25",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   210,
		GatewayID:   &targetID,
		RolloutLane: &laneCluster,
		Input:       map[string]any{"gatewayId": targetID, "targetRelease": 25},
	}
	sourceRollout := platformstate.OperationRecord{
		ID:          "rollout-shared-source",
		Kind:        "rollout",
		Status:      "pending",
		CreatedAt:   220,
		GatewayID:   &sourceID,
		RolloutLane: &laneCluster,
		Input:       map[string]any{"gatewayId": sourceID, "targetRelease": 2},
	}
	userErase := platformstate.OperationRecord{
		ID:        "erase-owner",
		Kind:      "erase-user",
		Status:    "pending",
		CreatedAt: 230,
		InputUID:  &uid,
		Input:     map[string]any{"uid": uid, "deletionId": "del-1"},
	}

	selected := selectWithTargets([]platformstate.OperationRecord{
		parkedMove, targetRollout, secondTargetRollout, sourceRollout, userErase,
	}, 300, nil)
	if len(selected) != 1 || selected[0].ID != targetRollout.ID {
		t.Fatalf("expected only targetRollout to be selected alongside stall-parked move, got %+v", selected)
	}

	// Once targetRollout is running, subsequent ticks must continue selecting it.
	runningRollout := targetRollout
	rolloutStart := int64(250)
	runningRollout.Status = "running"
	runningRollout.StartedAt = &rolloutStart
	selected = selectWithTargets([]platformstate.OperationRecord{
		parkedMove, runningRollout, secondTargetRollout, sourceRollout,
	}, 310, nil)
	if len(selected) != 1 || selected[0].ID != runningRollout.ID {
		t.Fatalf("expected running targetRollout to remain runnable, got %+v", selected)
	}

	// When the move is resumed (no longer stall-parked), target rollouts must be blocked.
	activeMove := parkedMove
	activeMove.StallPark = map[string]any{"parkedAt": int64(150), "claimStartedAt": started, "resumedAt": int64(320)}
	activeMove.Output = map[string]any{"sharedMoveVersion": "1"}
	selected = selectWithTargets([]platformstate.OperationRecord{
		activeMove, targetRollout,
	}, 330, nil)
	if len(selected) != 1 || selected[0].ID != activeMove.ID {
		t.Fatalf("expected active move to block targetRollout, got %+v", selected)
	}
}

func TestPostgresDeployToStallParkedActivationTarget(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type rec = map[string]any
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-parked-activation-deploy-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_parked_deploy_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	id := "residentretained-m-732cd511"
	source := "shared-20908a366510"
	uid := "u-resident"
	slug := "resident"
	gen := 26
	leaseID := "lease-g26"
	moveID := fmt.Sprintf("builder-activate-%s-g%d", id, gen)
	migID := "mig-" + moveID
	podUID := compute.GatewayVMPodName(id, "123")

	digest1 := "sha256:" + strings.Repeat("1", 64)
	digest2 := "sha256:" + strings.Repeat("2", 64)
	digest3 := "sha256:" + strings.Repeat("3", 64)
	tagFor := func(d string) string { return "aaaaaaa-oc2026.12.13@" + d }
	payloadFor := func(d, sha string) rec {
		img := func(name string) rec { return rec{"imageRepository": "registry/" + name, "imageTag": tagFor(d)} }
		p := img("octogee-gateway")
		p["profileImages"] = rec{"isolated": img("octogee-gateway-builder")}
		p["gatewayEdgeImage"] = img("gateway-edge")
		p["openclawSourceSha"] = sha
		return p
	}
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)
	payload1 := payloadFor(digest1, sha1)
	payload2 := payloadFor(digest2, sha2)
	payload3 := payloadFor(digest3, sha3)

	container := func(name, repo, digest string) rec {
		ref := "registry/" + repo + "@" + digest
		return rec{"name": name, "running": true, "imageReference": ref, "digests": []any{ref}}
	}

	home := rec{"id": "33", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home"}
	alloc := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": leaseID, "generation": gen, "claimedByUid": uid}

	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "glm-controller-disposable-gateway",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
		"sizingTier": "m", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": alloc,
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
	}))

	epoch := 4
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Resident"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed-parked-activation"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: source, UID: uid, Slug: slug, State: "quiescing", Epoch: epoch,
			Source: "migrate-user", CreatedAt: 50, UpdatedAt: 110, UpdatedByOperationID: &moveID,
		}); err != nil {
			return err
		}
		if err := tx.Users.Patch(ctx, uid, rec{
			"openclaw": rec{"status": "complete"},
			"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 50},
			"home":     rec{"homeDisk": home},
		}, nil); err != nil {
			return err
		}
		return tx.Users.SetFence(ctx, uid, "migration", rec{"operationId": moveID, "state": "moving", "phase": "transferring", "startedAt": 100}, "absent")
	}))
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"leaseId": leaseID, "generation": gen, "sourceGatewayId": source, "sourceAssignmentEpoch": epoch,
		"targetGatewayId": id, "status": "activating", "activationOperationId": moveID, "builderSlug": slug,
	}, platformstate.ActivationLeaseFence{HasLeaseID: false}))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{
		Kind: "agent", AgentID: "octogee-" + slug + "-coach",
		GatewayID: &source, AssignmentEpoch: &epoch,
		StoreID: "11111111-2222-4333-8444-555555555555", Schema: "agent_resident", RecordedAt: 50,
	}))

	// Running builder-activate operation stall-parked at final-sync-state.
	check(db.Journal.CreateOperation(ctx, rec{
		"id": moveID, "kind": "migrate-user", "origin": "automatic", "status": "running",
		"createdAt": 95, "startedAt": 100, "firstStartedAt": 100, "lastProgressAt": 150,
		"createdBy": "glm-controller-placement-policy", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "userSlug": slug, "source": "builder-activation-lease",
			"fromGatewayId": source, "toGatewayId": id,
		},
		"output": rec{"sharedMoveVersion": "1"},
		"schedulerHandoff": rec{
			"uid": uid, "slug": slug, "fromGatewayId": source, "toGatewayId": id,
			"migrationId": migID + ":scheduler:1:claim:100",
		},
		"stallPark": rec{"parkedAt": 150, "claimStartedAt": 100, "reason": "repeated-failure"},
		"steps":     []any{rec{"name": "final-sync-state", "status": "running", "startedAt": 120}},
	}))

	heldSample := rec{
		"instanceId": "123", "observedAt": 140, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat": rec{
			"status": "booting", "startedAt": 85, "lastHeartbeatAt": 140,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "hydrated", "migrationId": migID},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vm": rec{
			"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2",
			"status": "RUNNING", "startedAt": 80, "provisioningModel": "STANDARD",
		},
		"vmInstance":     rec{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
		"vmHome":         rec{"checkpointAcknowledgedAt": 40, "lastCheckpoint": rec{"instanceId": "123", "completedAt": 45}},
		"vmBootRecovery": heldSample,
		"vmImages": rec{
			"instanceId": "123", "observedAt": 140,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest1),
				container("gateway-edge", "gateway-edge", digest1),
			},
		},
	}))
	check(db.Gateways.PutVMRuntime(ctx, id, rec{
		"gatewayId": id, "renderedAt": 82,
		"builderIdentity": rec{"ownerUid": uid, "builderSlug": slug, "leaseId": leaseID, "generation": gen},
	}))

	now := int64(200)
	guest := &warmVM{
		testVM: testVM{state: compute.VmDescription{
			ID: "123", Name: "name", Zone: "zone", InternalIP: "10.1.1.2",
			Status:            "RUNNING",
			ProvisioningModel: compute.ProvisioningStandard,
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
				"gateway-image":     "registry/octogee-gateway-builder@" + digest1,
			},
		}},
		disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"},
	}

	prelaunchState := "hydrated"
	key := testFleetKey(t)
	surgeClient := &surge.SurgeRuntimeClient{
		PrivateKey: key,
		Now:        func() time.Time { return time.UnixMilli(now) },
		Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch req.URL.Path {
			case "/health":
				fmt.Fprintf(w, `{"podUid":%q,"status":"booting","rsyncAttemptFencing":true}`, podUID)
			case "/surge-ready":
				w.WriteHeader(503)
				fmt.Fprintf(w, `{"handoffReleased":false,"openclawUp":false,"prelaunchState":%q}`, prelaunchState)
			case "/fleet-state/" + id:
				process := rec{"state": prelaunchState, "migrationId": migID}
				_ = json.NewEncoder(w).Encode(rec{
					"podUid": podUID, "gatewayId": id, "startedAt": 100, "status": "booting",
					"version": "aaaaaaa-oc2026.12.13", "customers": []string{}, "migratingIn": []string{slug},
					"configuredBuilder": rec{"state": "claimed", "generation": gen},
					"openclawProcess":   process,
				})
			default:
				t.Fatalf("unexpected surge probe %s", req.URL.Path)
			}
			return w.Result(), nil
		}),
	}

	d := deploymentReconciler{
		store:              db,
		k8s:                kube.NewClient("fixture", &vmChartTransport{}),
		vm:                 guest,
		surge:              surgeClient,
		chart:              "../../../../charts/octogee-gateway",
		chartFP:            strings.Repeat("1", 64),
		namespace:          "fixture",
		releaseEnvironment: "test",
		now:                func() time.Time { return time.UnixMilli(now) },
		env: map[string]string{
			"GATEWAY_VALUES_FILE":            values,
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
		},
	}

	releases := map[string]adminapi.ResolvedGatewayRelease{
		sha2: {Payload: payload2, Artifact: payload2, PayloadHash: helm.CanonicalFingerprint(payload2), SourceSHA: sha2, ManifestDigest: digest2},
		sha3: {Payload: payload3, Artifact: payload3, PayloadHash: helm.CanonicalFingerprint(payload3), SourceSHA: sha3, ManifestDigest: digest3},
	}
	auditor := &adminapi.MutationAuditor{Store: db, Now: d.now}
	handler := adminapi.NewServer(adminapi.ServerDeps{
		Store:              db,
		Auditor:            auditor,
		ReleaseAuthority:   multiReleaseAuthority(releases),
		InternalServiceKey: "fixture",
		Now:                d.now,
	}).Handler()

	deploy := func(sha, idem string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/gateways/"+id+"/deploy", strings.NewReader(`{"sourceSha":"`+sha+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var out rec
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, textField(out, "operationId")
	}
	resumeParked := func(idem string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/operations/"+moveID+"/resume-parked", strings.NewReader(`{"reason":"target upgraded"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// 1. Deploy release 2 (held/activating prelaunch path) while moveID is stall-parked.
	code, rollout2ID := deploy(sha2, "deploy-r2")
	if code != 202 || rollout2ID == "" {
		t.Fatalf("expected 202 from deploy release 2, got %d op=%q", code, rollout2ID)
	}

	// 2. Premature resume-parked while liveRelease (1) != desiredRelease (2) must return 409 without burning IdempotencyScope.
	if rCode, body := resumeParked("resume-early-1"); rCode != 409 || !strings.Contains(body, "rollout is still in progress") {
		t.Fatalf("expected 409 refusing premature resume-parked, got %d: %s", rCode, body)
	}

	// 3. Stage VM bundle for release 2 and claim rollout operation (still waiting on guest convergence).
	now += 10
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	check(d.operationTick(ctx))

	roll2, err := db.Journal.GetOperation(ctx, rollout2ID)
	check(err)
	if roll2.Status != "running" || value(roll2.WaitingOn) != "gateway-convergence" {
		t.Fatalf("expected rollout2 running & waiting on gateway-convergence, got %+v", roll2)
	}

	// Guest restarts container on release 2 in held/activating mode (booting + hydrated + UnavailableBootSample).
	now += 20
	heldSample2 := rec{
		"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": heldSample2,
		"heartbeat": rec{
			"status": "booting", "startedAt": now - 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "hydrated", "migrationId": migID},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2),
				container("gateway-edge", "gateway-edge", digest2),
			},
		},
	}, nil))

	// Tick 1 publishes gateway-image metadata; Tick 2 promotes liveRelease = 2.
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	if guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+digest2 {
		t.Fatalf("expected gateway-image metadata published for release 2, got %q", guest.state.Metadata["gateway-image"])
	}
	now += 5
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))

	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	if root.LiveRelease == nil || *root.LiveRelease != 2 {
		t.Fatalf("expected liveRelease=2 after held convergence, got %v", root.LiveRelease)
	}
	// Before operationTick settles rollout2, resume-parked must still refuse so rollout2 isn't starved.
	if rCode, _ := resumeParked("resume-early-2"); rCode != 409 {
		t.Fatalf("expected 409 while rollout operation is still running, got %d", rCode)
	}
	check(d.operationTick(ctx))
	roll2, err = db.Journal.GetOperation(ctx, rollout2ID)
	check(err)
	if roll2.Status != "succeeded" {
		t.Fatalf("expected rollout2 succeeded on held guest, got %+v", roll2)
	}

	// 4. Also exercise ready-guest path (release 2 -> 3) while moveID remains stall-parked.
	now += 20
	code, rollout3ID := deploy(sha3, "deploy-r3")
	if code != 202 || rollout3ID == "" {
		t.Fatalf("expected 202 from deploy release 3, got %d op=%q", code, rollout3ID)
	}
	root, err = db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))

	now += 20
	bundle3, _, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	readySample := rec{
		"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": true,
		"freeBytes": int64(3 << 30), "bundleVersion": bundle3["version"], "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery":       readySample,
		"openclawHealthyBuild": sha3,
		"heartbeat":            rec{"status": "ready", "startedAt": now - 5, "lastHeartbeatAt": now},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest3),
				container("gateway-edge", "gateway-edge", digest3),
			},
		},
	}, nil))
	// Publish metadata + promote liveRelease = 3 + complete rollout3.
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	now += 5
	rt, err = db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *root, rt))
	for range 2 {
		now += 5
		check(d.operationTick(ctx))
	}
	roll3, err := db.Journal.GetOperation(ctx, rollout3ID)
	check(err)
	if roll3.Status != "succeeded" {
		t.Fatalf("expected rollout3 succeeded, got %+v", roll3)
	}

	// 5. Resume the stall-parked builder-activate operation and verify ReadMove accepts release 3.
	now += 10
	if rCode, body := resumeParked("resume-now"); rCode != 202 {
		t.Fatalf("expected 202 from resume-parked after rollout completion, got %d: %s", rCode, body)
	}
	resumedOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if isParked(*resumedOp) {
		t.Fatalf("expected operation %s to be unparked, got stallPark=%v", moveID, resumedOp.StallPark)
	}
	moveState, err := migration.ReadMove(ctx, db, *resumedOp)
	check(err)
	if moveState.Request.ToRelease != 3 || *moveState.Target.LiveRelease != 3 {
		t.Fatalf("expected ReadMove target release 3, got req=%d live=%v", moveState.Request.ToRelease, moveState.Target.LiveRelease)
	}
}

type multiReleaseAuthority map[string]adminapi.ResolvedGatewayRelease

func (m multiReleaseAuthority) ResolveBySourceSHA(_ context.Context, sha string) (*adminapi.ResolvedGatewayRelease, error) {
	rel, ok := m[sha]
	if !ok {
		return nil, fmt.Errorf("unknown sha %s", sha)
	}
	return &rel, nil
}
