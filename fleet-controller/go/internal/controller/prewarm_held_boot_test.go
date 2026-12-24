package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func TestResumedByOperationHeldBootPrewarm(t *testing.T) {
	runtimeKind := "gce-vm"
	startedOp := int64(300)
	priorSample := map[string]any{
		"instanceId":     "123",
		"observedAt":     int64(180),
		"retainedPoints": int64(1),
		"ready":          false,
		"freeBytes":      int64(3 << 30),
		"bundleVersion":  "unavailable",
		"currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	rt := &platformstate.FleetRegistryRecord{
		GatewayID: "gw-held",
		Runtime:   &runtimeKind,
		VM: map[string]any{
			"instanceId": "123",
			"status":     "RUNNING",
			"startedAt":  int64(310),
		},
		VMHome: map[string]any{
			"checkpointAcknowledgedAt": int64(170),
			"lastCheckpoint":           map[string]any{"instanceId": "123", "completedAt": int64(175)},
		},
		VMBootRecovery: maps.Clone(priorSample),
	}
	baseOp := platformstate.OperationRecord{
		ID:        "prewarm-op",
		Kind:      "prewarm-gateway",
		Status:    "running",
		StartedAt: &startedOp,
		Output: map[string]any{
			"prewarmState":       "booting",
			"previousInstanceId": "123",
		},
	}

	// 1. Pre-fix in-flight warm-return operation (no priorBootSample in Output) with stale frozen sample.
	if !resumedByOperation(baseOp, rt, 320) {
		t.Fatal("expected pre-fix warm-return prewarm with stale frozen sample to be recognized")
	}

	// 2. Pre-fix fallback must reject a stale sample predating checkpointAcknowledgedAt or with low disk space.
	beforeAck := maps.Clone(priorSample)
	beforeAck["observedAt"] = int64(160)
	rtBad := *rt
	rtBad.VMBootRecovery = beforeAck
	if resumedByOperation(baseOp, &rtBad, 320) {
		t.Fatal("accepted stale sample predating checkpointAcknowledgedAt without priorBootSample")
	}
	lowDisk := maps.Clone(priorSample)
	lowDisk["freeBytes"] = int64(1 << 20)
	rtBad.VMBootRecovery = lowDisk
	if resumedByOperation(baseOp, &rtBad, 320) {
		t.Fatal("accepted low-disk stale sample without priorBootSample")
	}

	// 3. Post-fix warm-return operation with recorded priorBootSample matches exact fingerprint when stale.
	withPrior := baseOp
	withPrior.Output = maps.Clone(baseOp.Output)
	withPrior.Output["priorBootSample"] = helm.CanonicalFingerprint(priorSample)
	if !resumedByOperation(withPrior, rt, 320) {
		t.Fatal("expected post-fix warm-return prewarm with matching priorBootSample to be recognized")
	}
	mutatedStale := maps.Clone(priorSample)
	mutatedStale["observedAt"] = int64(181)
	rtBad.VMBootRecovery = mutatedStale
	if resumedByOperation(withPrior, &rtBad, 320) {
		t.Fatal("accepted mutated stale sample when priorBootSample was recorded")
	}

	// 4. Current-boot held-prelaunch UnavailableBootSample self-heals pre-fix ops and satisfies post-fix ops.
	freshHeld := maps.Clone(priorSample)
	freshHeld["observedAt"] = int64(325)
	rtFresh := *rt
	rtFresh.VMBootRecovery = freshHeld
	if !vmhealth.UnavailableBootSample(&rtFresh, 330) {
		t.Fatal("fixture freshHeld should be a valid UnavailableBootSample")
	}
	if !resumedByOperation(baseOp, &rtFresh, 330) {
		t.Fatal("expected pre-fix in-flight op to self-heal on current-boot UnavailableBootSample")
	}
	if !resumedByOperation(withPrior, &rtFresh, 330) {
		t.Fatal("expected post-fix op to accept current-boot UnavailableBootSample")
	}
	if !awaitingResumedGuestReport(withPrior, &rtFresh, 330) {
		t.Fatal("expected current-boot UnavailableBootSample within 20m to keep timeout active")
	}
	deadline := int64(310) + guestResumeReportBound.Milliseconds()
	if awaitingResumedGuestReport(withPrior, &rtFresh, deadline) {
		t.Fatal("expected 20m rollback deadline to expire when held guest never verifies")
	}
}

func TestPostgresHeldPrelaunchPrewarmAndWake(t *testing.T) {
	t.Parallel()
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-held-prewarm-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_held_prewarm_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	id, uid, slug, source := "gw-alice", "u-alice", "alice", "shared-warm"
	home := rec{"id": "33", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home"}
	alloc := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-g3", "generation": 3, "claimedByUid": uid}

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

	container := func(name, repo, digest string, running bool) rec {
		ref := "registry/" + repo + "@" + digest
		return rec{"name": name, "running": running, "imageReference": ref, "digests": []any{ref}}
	}

	returnID := "builder-return-" + id + "-g3"
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 190, "updatedBy": returnID,
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
		"sizingTier": "s", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": alloc,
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
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed-returned-owner"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: source, UID: uid, Slug: slug, State: "serving", Epoch: 2,
			Source: "migrate-user", CreatedAt: 150, UpdatedAt: 150, UpdatedByOperationID: &returnID,
		}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, rec{
			"openclaw": rec{"status": "complete"},
			"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 150},
			"home":     rec{"homeDisk": home},
		}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"leaseId": "lease-g3", "generation": 3, "targetGatewayId": id, "status": "parked",
	}, platformstate.ActivationLeaseFence{HasLeaseID: false}))

	// Committed warm suspended return leaving frozen-return vmBootRecovery (ready=false, bundleVersion="unavailable").
	check(db.Journal.CreateOperation(ctx, rec{
		"id": returnID, "kind": "migrate-user", "origin": "automatic", "status": "succeeded",
		"createdAt": 110, "startedAt": 120, "cutoverCommittedAt": 150, "completedAt": 190,
		"schedulerHandoffReleased": true, "createdBy": "glm-controller-placement-policy",
		"gatewayId": source, "inputUid": uid,
		"input":  rec{"uid": uid, "userSlug": slug, "source": "builder-activation-lease", "fromGatewayId": id, "toGatewayId": source},
		"output": rec{"returnInstance": "123", "nativeSourcePark": rec{"parked": "suspended"}},
		"steps":  []any{},
	}))

	frozenSample := rec{
		"instanceId": "123", "observedAt": 175, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat": rec{"status": "booting", "lastHeartbeatAt": 170},
		"vm": rec{
			"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2",
			"status": "SUSPENDED", "stopReason": "idle", "startedAt": 50, "provisioningModel": "STANDARD",
		},
		"vmInstance":     rec{"replicas": 0, "ownerUid": uid, "builderSlug": slug},
		"vmHome":         rec{"checkpointAcknowledgedAt": 150, "lastCheckpoint": rec{"instanceId": "123", "completedAt": 165}},
		"vmBootRecovery": maps.Clone(frozenSample),
		"vmImages": rec{
			"instanceId": "123", "observedAt": 175,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest1, false),
				container("gateway-edge", "gateway-edge", digest1, false),
			},
		},
	}))

	now := int64(300)
	guest := &warmVM{
		testVM: testVM{state: compute.VmDescription{
			ID: "123", Name: "name", Zone: "zone", InternalIP: "10.1.1.2",
			Status:            "SUSPENDED",
			ProvisioningModel: compute.ProvisioningStandard,
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
				"gateway-image":     "registry/octogee-gateway-builder@" + digest1,
			},
		}},
		disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"},
	}
	podUID := compute.GatewayVMPodName(id, "123")
	heldGen := 3
	heldMigration := ""
	key := testFleetKey(t)

	d := deploymentReconciler{
		store:              db,
		k8s:                kube.NewClient("fixture", &vmChartTransport{}),
		vm:                 guest,
		surge:              prelaunchClient(t, id, key, podUID, "aaaaaaa-oc2026.12.13", &heldGen, &podUID, &heldMigration),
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
	guest.resumedAt = d.now
	check(db.Gateways.PutVMRuntime(ctx, id, rec{
		"gatewayId": id, "renderedAt": 50,
		"builderIdentity": rec{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease-g3", "generation": 3},
	}))

	// --- Phase 1: Self-heal an already-in-flight pre-fix running prewarm (without priorBootSample in Output) ---
	note := "Parked computer prewarm"
	_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
		GatewayID: id, ExpectedLatestRelease: 1, CreatedAt: now, CreatedBy: "inflight-prewarm",
		SourceRelease: new(1), Note: &note, Payload: payload2, PayloadHash: helm.CanonicalFingerprint(payload2),
		Activate: true, UpdatedBy: "inflight-prewarm",
	})
	check(err)
	check(db.Gateways.PatchRoot(ctx, id, rec{"desiredStatus": "running", "updatedBy": "inflight-prewarm", "updatedAt": now}, nil))
	root2, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rtBefore, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	rel2, err := db.Gateways.GetRelease(ctx, id, 2)
	check(err)
	ownerRec, err := db.Users.Get(ctx, uid)
	check(err)
	opts2, _, err := d.vmReleaseOptions(ctx, *root2, rtBefore, rel2)
	check(err)
	bundle2, err := d.renderVMRelease(ctx, *root2, rtBefore, ownerRec, opts2, "10.0.0.1", rec{
		"gatewayId": id, "builderIdentity": rec{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease-g3", "generation": 3},
	})
	check(err)
	check(db.Gateways.PutVMRuntime(ctx, id, bundle2))

	now = 320
	guest.state.Status = "RUNNING"
	guest.state.LastStartTimestamp = time.UnixMilli(310).UTC().Format(time.RFC3339Nano)
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vm": rec{
			"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2",
			"status": "RUNNING", "stopReason": nil, "startedAt": 310, "provisioningModel": "STANDARD",
		},
		"vmInstance": rec{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
	}, nil))
	// Pre-fix Output intentionally omits priorBootSample.
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "inflight-prewarm", "kind": "prewarm-gateway", "status": "running",
		"createdAt": 295, "startedAt": 300, "firstStartedAt": 300, "lastProgressAt": 300,
		"createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "gatewayId": id, "generation": 3, "sourceSha": sha2,
			"mode": "guest-release", "environmentRollout": true, "payload": payload2,
		},
		"output": rec{
			"retainedVersion": retainedPrewarmVersion, "bundleHash": helm.CanonicalFingerprint(bundle2),
			"prewarmState": "booting", "previousInstanceId": "123", "release": 2, "previousRelease": 1,
			"sourceGatewayId": source, "sourceAssignmentEpoch": 2,
			"guestDisks": rec{"bootDiskId": "55", "bootImageId": "77", "homeDiskId": "33"},
		},
		"steps": []any{},
	}))

	loadOp := func(opID string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		return *op
	}
	tick := func(opID string) {
		t.Helper()
		if at := loadOp(opID).NextAttemptAt; at != nil && *at > now {
			now = *at
		}
		check(d.operationTick(ctx))
	}

	// Stale pre-resume sample: must wait cleanly without failing or publishing.
	tick("inflight-prewarm")
	if got := loadOp("inflight-prewarm"); got.Status != "running" || got.Output["prewarmState"] != "booting" || len(guest.events) != 0 {
		t.Fatalf("stale pre-resume sample should wait in booting, got status=%s state=%v events=%v", got.Status, got.Output["prewarmState"], guest.events)
	}

	// Resumed VM boots in held prelaunch and emits fresh UnavailableBootSample + booting heartbeat + running containers.
	now = 350
	heldSample := maps.Clone(frozenSample)
	heldSample["observedAt"] = now
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": heldSample,
		"heartbeat": rec{
			"status": "booting", "startedAt": 315, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": 3},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2, true),
				container("gateway-edge", "gateway-edge", digest2, true),
			},
		},
	}, nil))

	for range 5 {
		tick("inflight-prewarm")
	}
	inflightDone := loadOp("inflight-prewarm")
	if inflightDone.Status != "succeeded" || inflightDone.Output["prewarmState"] != "parked" || strings.Join(guest.events, ",") != "publish,suspend" {
		t.Fatalf("in-flight prewarm did not self-heal and park: events=%v op=%+v", guest.events, inflightDone)
	}

	// --- Phase 2: Fresh background prewarm-gateway from suspended state (sha3) -> park -> customer demand wake -> isolatedEndpoint ---
	guest.events = nil
	now = 500
	release3 := adminapi.ResolvedGatewayRelease{
		Payload: payload3, Artifact: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
		SourceSHA: sha3, ManifestDigest: digest3,
	}
	check(db.Config.PatchOrchestrator(ctx, rec{
		"sizingProfiles": rec{
			"retained": rec{
				"isolation": "isolated", "sizingTier": "s",
				"computer": rec{
					"runtime": "gce-vm", "homeSizeGiB": 40, "machineType": "e2-standard-4",
					"provisioningModel": "STANDARD", "bootDisk": rec{"type": "pd-balanced", "sizeGb": 40},
				},
			},
		},
	}, ""))
	adminHandler := adminapi.NewServer(adminapi.ServerDeps{
		Store:              db,
		ReleaseAuthority:   fixtureAuthority{release3},
		InternalServiceKey: "fixture",
		Now:                d.now,
		ReadSizingKey:      func(context.Context, string) (string, error) { return "retained", nil },
		VerifyHome:         d.verifyHome,
	}).Handler()

	req := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+id+"/prewarm-guest-release",
		strings.NewReader(`{"uid":"`+uid+`","environmentRollout":true,"sourceSha":"`+sha3+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	adminHandler.ServeHTTP(w, req)
	if w.Code != 202 {
		t.Fatalf("enqueue second prewarm failed %d: %s", w.Code, w.Body.String())
	}
	var enqueueReply rec
	check(json.Unmarshal(w.Body.Bytes(), &enqueueReply))
	secondOpID := textField(enqueueReply, "operationId")

	// Claim + resume + recordVM("start").
	for range 3 {
		now += 10
		tick(secondOpID)
	}
	claimed := loadOp(secondOpID)
	if claimed.Output["priorBootSample"] == nil || strings.Join(guest.events, ",") != "resume" {
		t.Fatalf("fresh warm prewarm did not record priorBootSample or resume: output=%v events=%v", claimed.Output, guest.events)
	}
	// Stale boot sample from previous prewarm must not publish before fresh boot observation.
	now += 10
	tick(secondOpID)
	if len(guest.events) != 1 || loadOp(secondOpID).Output["prewarmState"] != "booting" {
		t.Fatalf("published before fresh held boot sample: events=%v state=%v", guest.events, loadOp(secondOpID).Output["prewarmState"])
	}

	// Emit fresh held-prelaunch observation for release 3.
	resumedRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	started3 := number(resumedRT.VM["startedAt"])
	now = started3 + 20
	heldSample3 := maps.Clone(frozenSample)
	heldSample3["observedAt"] = now
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": heldSample3,
		"heartbeat": rec{
			"status": "booting", "startedAt": started3 + 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": 3},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest3, true),
				container("gateway-edge", "gateway-edge", digest3, true),
			},
		},
	}, nil))
	for range 5 {
		now += 5
		tick(secondOpID)
	}
	secondDone := loadOp(secondOpID)
	if secondDone.Status != "succeeded" || secondDone.Output["prewarmState"] != "parked" || strings.Join(guest.events, ",") != "resume,publish,suspend" {
		t.Fatalf("fresh held prewarm did not complete and park: events=%v op=%+v", guest.events, secondDone)
	}

	parkedRoot, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	parkedRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	parkedOwner, err := db.Users.Get(ctx, uid)
	check(err)
	if !vmhealth.BootRecoveryBlocked(parkedRT) || parkedRT.VM["status"] != "SUSPENDED" || parkedRT.VM["stopReason"] != nil {
		t.Fatalf("unexpected post-prewarm VM state: vm=%v blocked=%v", parkedRT.VM, vmhealth.BootRecoveryBlocked(parkedRT))
	}
	if ok, err := adminapi.FrozenReturn(ctx, db, parkedRoot, parkedRT, parkedOwner, now); err != nil || !ok {
		t.Fatalf("FrozenReturn rejected prewarmed suspended guest: ok=%v err=%v", ok, err)
	}

	// Verify rollback guard: a subsequent failed/rolled-back prewarm after secondDone must NOT pass FrozenReturn.
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "later-rolled-back-prewarm", "kind": "prewarm-gateway", "status": "failed", "rolledBack": true,
		"createdAt": now + 1, "startedAt": now + 2, "completedAt": now + 3,
		"createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input":  rec{"uid": uid, "gatewayId": id, "generation": 3, "mode": "guest-release", "environmentRollout": true, "payload": payload3},
		"output": rec{"prewarmState": "parked"}, "steps": []any{},
	}))
	if ok, err := adminapi.FrozenReturn(ctx, db, parkedRoot, parkedRT, parkedOwner, now+10); err != nil || ok {
		t.Fatalf("FrozenReturn accepted guest after subsequent rolled-back prewarm: ok=%v err=%v", ok, err)
	}
	// Clean up the synthetic rolled-back record (mark unstarted superseded so it doesn't represent a started failure).
	check(db.Journal.PatchOperation(ctx, "later-rolled-back-prewarm", rec{"startedAt": platformstate.Clear, "rolledBack": platformstate.Clear, "output": rec{"prewarmState": "superseded"}}, nil))

	// Customer demand arrives: request lease generation 4 -> /home/prepare -> /isolated-gateway/allocate -> wakeRetained -> isolatedEndpoint.
	now += 50
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"status": "requested", "leaseId": "lease-g4", "generation": 4,
		"sourceGatewayId": source, "sourceAssignmentEpoch": 2,
		"entitlementTier": "retained", "sizingTier": "s", "builderSlug": slug,
	}, platformstate.ActivationLeaseFence{Statuses: []string{"parked"}}))

	prepReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/home/prepare",
		strings.NewReader(`{"leaseId":"lease-g4","generation":4,"sourceGatewayId":"`+source+`","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"}`))
	prepReq.Header.Set("Content-Type", "application/json")
	prepReq.Header.Set("X-Internal-Service-Key", "fixture")
	prepRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(prepRec, prepReq)
	if prepRec.Code != 200 {
		t.Fatalf("/home/prepare failed after held prewarm %d: %s", prepRec.Code, prepRec.Body.String())
	}

	allocReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate",
		strings.NewReader(`{"leaseId":"lease-g4","generation":4,"sourceGatewayId":"`+source+`","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"}`))
	allocReq.Header.Set("Content-Type", "application/json")
	allocReq.Header.Set("X-Internal-Service-Key", "fixture")
	allocRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(allocRec, allocReq)
	if allocRec.Code != 200 || !strings.Contains(allocRec.Body.String(), `"outcome":"resumed"`) {
		t.Fatalf("/allocate failed after held prewarm %d: %s", allocRec.Code, allocRec.Body.String())
	}

	wakingRoot, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	wakingRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	now += 10
	check(d.observeVM(ctx, *wakingRoot, wakingRT))

	wokenRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if wokenRT.VM["status"] != "RUNNING" || guest.state.Status != "RUNNING" || number(wokenRT.VMInstance["replicas"]) != 1 {
		t.Fatalf("wakeRetained did not resume prewarmed VM: vm=%v guest=%s", wokenRT.VM, guest.state.Status)
	}

	// Woken VM boots in held prelaunch for generation 4 and emits fresh current-boot UnavailableBootSample.
	heldGen = 4
	wakeStarted := number(wokenRT.VM["startedAt"])
	now = wakeStarted + 25
	wakeSample := maps.Clone(frozenSample)
	wakeSample["observedAt"] = now
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": wakeSample,
		"heartbeat": rec{
			"status": "booting", "startedAt": wakeStarted + 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": 4},
		},
		"vmImages": rec{
			"instanceId": "123", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest3, true),
				container("gateway-edge", "gateway-edge", digest3, true),
			},
		},
	}, nil))

	// Non-held isolatedMovePod (migrationID == "") must remain strict and refuse while held.
	if _, err := d.isolatedMovePod(ctx, *wakingRoot, true); err == nil {
		t.Fatal("isolatedMovePod without migrationID accepted held-prelaunch UnavailableBootSample")
	}

	// Builder activation (migrationID != "") must accept the woken held-prelaunch VM with UnavailableBootSample.
	pod, err := d.isolatedEndpoint(ctx, *wakingRoot, true, "mig-builder-activate-g4")
	check(err)
	if pod.UID != podUID || pod.PodIP != guest.state.InternalIP || !pod.Ready {
		t.Fatalf("unexpected isolatedEndpoint pod: %+v", pod)
	}
}

func TestPostgresRolledBackActivationPrewarmAndDrainSupersede(t *testing.T) {
	t.Parallel()
	testRolledBackPrewarmDrain(t, false)
}

func TestPostgresTargetlessParkedLeaseDrain(t *testing.T) {
	t.Parallel()
	testRolledBackPrewarmDrain(t, true)
}

func testRolledBackPrewarmDrain(t *testing.T, targetless bool) {
	t.Helper()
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-rollback-prewarm-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_rollback_prewarm_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	id, uid, slug, source := "gw-bob", "u-bob", "bob", "shared-warm"
	home := rec{"id": "44", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home-bob"}
	alloc := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-g3", "generation": 3, "claimedByUid": uid}

	digest1 := "sha256:" + strings.Repeat("1", 64)
	digest2 := "sha256:" + strings.Repeat("2", 64)
	digest3 := "sha256:" + strings.Repeat("3", 64)
	tagFor := func(d string) string { return "aaaaaaa-oc2026.12.15@" + d }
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

	container := func(name, repo, digest string, running bool) rec {
		ref := "registry/" + repo + "@" + digest
		return rec{"name": name, "running": running, "imageReference": ref, "digests": []any{ref}}
	}

	activateID := "builder-activate-" + id + "-g3"
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 200, "updatedBy": activateID,
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
		"sizingTier": "s", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": alloc,
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "draining",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
	}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Bob"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed-rollback-parked-owner"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: source, UID: uid, Slug: slug, State: "serving", Epoch: 2,
			Source: "migrate-user", CreatedAt: 150, UpdatedAt: 180, UpdatedByOperationID: &activateID,
		}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, rec{
			"openclaw": rec{"status": "complete"},
			"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 150},
			"home":     rec{"homeDisk": home},
		}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"leaseId": "lease-g3", "generation": 3, "targetGatewayId": id, "status": "parked", "parkedAt": 200, "failedAt": 200,
		"lastError": rec{"at": 200, "code": "activation-migration-failed", "operationId": activateID},
	}, platformstate.ActivationLeaseFence{HasLeaseID: false}))

	// Failed rolled-back activation + FinishRollbackPark placement receipt + held UnavailableBootSample.
	check(db.Journal.CreateOperation(ctx, rec{
		"id": activateID, "kind": "migrate-user", "origin": "automatic", "status": "failed", "rolledBack": true,
		"createdAt": 100, "startedAt": 120, "completedAt": 180,
		"createdBy": "glm-controller-placement-policy", "gatewayId": id, "inputUid": uid,
		"input": rec{"uid": uid, "userSlug": slug, "source": "builder-activation-lease", "fromGatewayId": "shared-old", "toGatewayId": id},
		"steps": []any{},
	}))
	check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
		"kind": "activation-failed", "leaseId": "lease-g3", "generation": 3,
		"gatewayId": id, "operationId": activateID, "retirementOperationId": nil,
		"operatorTerminated": false, "at": 200,
	}))

	heldSample := rec{
		"instanceId": "456", "observedAt": 195, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("b", 32),
	}
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat": rec{"status": "booting", "lastHeartbeatAt": 195},
		"vm": rec{
			"instanceName": "name-bob", "zone": "zone", "instanceId": "456", "internalIp": "10.1.1.3",
			"status": "SUSPENDED", "stopReason": "idle", "startedAt": 50, "updatedAt": 200, "provisioningModel": "STANDARD",
		},
		"vmInstance":     rec{"replicas": 0, "ownerUid": uid, "builderSlug": slug},
		"vmHome":         rec{},
		"vmBootRecovery": maps.Clone(heldSample),
		"vmImages": rec{
			"instanceId": "456", "observedAt": 195,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest1, true),
				container("gateway-edge", "gateway-edge", digest1, true),
			},
		},
	}))

	now := int64(300)
	guest := &warmVM{
		testVM: testVM{state: compute.VmDescription{
			ID: "456", Name: "name-bob", Zone: "zone", InternalIP: "10.1.1.3",
			Status:            "SUSPENDED",
			ProvisioningModel: compute.ProvisioningStandard,
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
				"gateway-image":     "registry/octogee-gateway-builder@" + digest1,
			},
		}},
		disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"},
	}
	podUID := compute.GatewayVMPodName(id, "456")
	heldGen := 3
	heldMigration := ""
	key := testFleetKey(t)

	d := deploymentReconciler{
		store:              db,
		k8s:                kube.NewClient("fixture", &vmChartTransport{}),
		vm:                 guest,
		surge:              prelaunchClient(t, id, key, podUID, "aaaaaaa-oc2026.12.15", &heldGen, &podUID, &heldMigration),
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
	guest.resumedAt = d.now
	check(db.Gateways.PutVMRuntime(ctx, id, rec{
		"gatewayId": id, "renderedAt": 50,
		"builderIdentity": rec{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease-g3", "generation": 3},
	}))

	loadOp := func(opID string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		return *op
	}
	tick := func(opID string) {
		t.Helper()
		if at := loadOp(opID).NextAttemptAt; at != nil && *at > now {
			now = *at
		}
		check(d.operationTick(ctx))
	}

	// 1. An untouched pending background prewarm on a draining Shared source stays pending in prewarmGuest,
	//    and is atomically superseded when enqueue-migration enqueues the owner's Shared drain.
	const drainTarget = "shared-next"
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": drainTarget, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: drainTarget, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
	}))
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": drainTarget, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat":  rec{"status": "ready", "lastHeartbeatAt": now},
		"kubernetes": rec{"status": "ready", "observedAt": now, "totalPods": 1, "readyPods": 1},
	}))
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "prewarm-draining", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": 290, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "gatewayId": id, "generation": 3, "sourceSha": sha2,
			"mode": "guest-release", "environmentRollout": true, "payload": payload2,
		},
		"steps": []any{},
	}))
	aRow, err := db.Gateways.GetAssignment(ctx, source, uid)
	check(err)
	drainMove := adminapi.SharedDrainMove(*aRow, drainTarget, 10)
	drainMove.Pair = ""
	if targetless {
		// A newer request returned to parked without ever receiving a target.
		// A separately queued release is not evidence of a guest upgrade.
		check(db.Journal.PatchOperation(ctx, "prewarm-draining", rec{
			"stallPark": rec{"reason": "repeated-failure", "parkedAt": 292}, "attempts": 6,
		}, nil))
		rel, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID: id, ExpectedLatestRelease: 1, CreatedAt: 295, CreatedBy: "fixture",
			Payload: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
			Activate: true, UpdatedBy: "fixture",
		})
		check(err)
		check(db.Journal.CreateOperation(ctx, rec{
			"id": "independent-release", "kind": "rollout", "status": "pending",
			"createdAt": 295, "createdBy": "fixture", "gatewayId": id, "steps": []any{},
			"input": rec{"gatewayId": id, "targetRelease": rel, "sourceSha": sha3},
		}))
		original := loadOp("prewarm-draining")
		other := loadOp("independent-release")
		for _, lease := range []rec{
			{"leaseId": "fresh", "generation": 4, "status": "requested"},
			{"leaseId": "fresh", "generation": 4, "status": "parked", "pendingDemand": rec{"cause": "message"}},
			{"leaseId": "old", "generation": 3, "status": "parked"},
			{"leaseId": "fresh", "generation": 4, "status": "parked", "targetGatewayId": "other"},
		} {
			check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
			if _, err := drainMove.Enqueue(ctx, db, now, false); err == nil {
				t.Fatalf("allowed drain with conflicting lease: %v", lease)
			}
		}
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "fresh", "generation": 4, "status": "parked", "parkedAt": 299,
		}, platformstate.ActivationLeaseFence{}))
		deny := func(label string, m adminapi.PlacementMove) {
			t.Helper()
			if _, err := m.Enqueue(ctx, db, now, false); err == nil {
				t.Fatalf("allowed drain with %s", label)
			}
		}
		ordinary := drainMove
		ordinary.Drain = false
		deny("non-drain placement", ordinary)
		vm, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		active := maps.Clone(vm.VM)
		active["status"] = "RUNNING"
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": active}, nil))
		deny("running guest", drainMove)
		check(db.FleetRegistry.Patch(ctx, id, rec{"vm": vm.VM}, nil))
		for _, key := range []string{"prewarm-draining", "independent-release"} {
			check(db.Journal.PatchOperation(ctx, key, rec{"startedAt": 298}, nil))
			deny("started "+key, drainMove)
			check(db.Journal.PatchOperation(ctx, key, rec{"startedAt": platformstate.Clear}, nil))
		}
		for field, value := range (rec{"generation": 2, "environmentRollout": false, "operatorMove": "move", "gatewayId": "other"}) {
			input := maps.Clone(original.Input)
			input[field] = value
			check(db.Journal.PatchOperation(ctx, original.ID, rec{"input": input}, nil))
			deny("changed "+field, drainMove)
		}
		check(db.Journal.PatchOperation(ctx, original.ID, rec{"input": original.Input}, nil))
		original, other = loadOp(original.ID), loadOp(other.ID)
		if _, err := drainMove.Enqueue(ctx, db, now, true); err != nil {
			t.Fatalf("targetless drain preview: %v", err)
		}
		preview, err := db.Journal.GetOperation(ctx, drainMove.ID)
		check(err)
		if preview != nil || loadOp("prewarm-draining").Revision != original.Revision {
			t.Fatal("refusal or preview changed the journal")
		}
		if out, err := drainMove.Enqueue(ctx, db, now, false); err != nil || out["outcome"] != "created" {
			t.Fatalf("targetless drain: %v %v", out, err)
		}
		if op := loadOp("prewarm-draining"); op.Status != "failed" || op.Output["prewarmState"] != "superseded" || op.NextAttemptAt != nil {
			t.Fatal("old prewarm not superseded")
		}
		if op := loadOp(drainMove.ID); op.Status != "pending" || op.Kind != "migrate-user" {
			t.Fatal("drain migration not queued")
		}
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if loadOp("independent-release").Revision != other.Revision || root.DesiredRelease != rel ||
			root.LiveRelease == nil || *root.LiveRelease != 1 || root.DesiredStatus != "paused" || len(guest.events) != 0 {
			t.Fatal("drain modified the parked computer or settled an unrelated release")
		}
		if out, err := drainMove.Enqueue(ctx, db, now, false); err != nil || out["outcome"] != "already-enqueued" {
			t.Fatalf("expected idempotent drain, got %v %v", out, err)
		}
		return
	}
	if out, err := drainMove.Enqueue(ctx, db, now, false); err != nil || out["outcome"] != "created" {
		t.Fatalf("expected Shared drain to supersede untouched pending prewarm, got out=%v err=%v", out, err)
	}
	if got := loadOp("prewarm-draining"); got.Status != "failed" || got.Output["prewarmState"] != "superseded" {
		t.Fatalf("expected draining source enqueue to supersede pending prewarm, got status=%s output=%v err=%v", got.Status, got.Output, got.Error)
	}
	check(db.Journal.PatchOperation(ctx, drainMove.ID, rec{"status": "succeeded", "completedAt": now}, nil))

	// 2. Flip Shared source to running and run prewarm #1 directly from FinishRollbackPark (stopReason="idle").
	check(db.Gateways.PatchRoot(ctx, source, rec{"desiredStatus": "running"}, nil))
	now = 320
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "prewarm-after-rollback-1", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": 315, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "gatewayId": id, "generation": 3, "sourceSha": sha2,
			"mode": "guest-release", "environmentRollout": true, "payload": payload2,
		},
		"steps": []any{},
	}))
	for range 3 {
		now += 10
		tick("prewarm-after-rollback-1")
	}
	if got := loadOp("prewarm-after-rollback-1"); got.Status != "running" || got.Output["priorBootSample"] == nil || strings.Join(guest.events, ",") != "resume" {
		t.Fatalf("prewarm #1 after rollback-park did not start and resume: status=%s output=%v events=%v", got.Status, got.Output, guest.events)
	}
	resumedRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	started2 := number(resumedRT.VM["startedAt"])
	now = started2 + 20
	sample2 := maps.Clone(heldSample)
	sample2["observedAt"] = now
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": sample2,
		"heartbeat": rec{
			"status": "booting", "startedAt": started2 + 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": 3},
		},
		"vmImages": rec{
			"instanceId": "456", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest2, true),
				container("gateway-edge", "gateway-edge", digest2, true),
			},
		},
	}, nil))
	for range 5 {
		now += 5
		tick("prewarm-after-rollback-1")
	}
	if got := loadOp("prewarm-after-rollback-1"); got.Status != "succeeded" || got.Output["prewarmState"] != "parked" {
		t.Fatalf("prewarm #1 after rollback-park did not succeed: status=%s output=%v err=%v", got.Status, got.Output, got.Error)
	}

	// 3. Prewarm #2 (Digest A -> Digest B) on the prewarmed rollback-parked VM (stopReason=nil) + customer wake.
	guest.events = nil
	now += 50
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "prewarm-after-rollback-2", "kind": "prewarm-gateway", "status": "pending",
		"createdAt": now - 5, "createdBy": "fixture", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "gatewayId": id, "generation": 3, "sourceSha": sha3,
			"mode": "guest-release", "environmentRollout": true, "payload": payload3,
		},
		"steps": []any{},
	}))
	for range 3 {
		now += 10
		tick("prewarm-after-rollback-2")
	}
	if got := loadOp("prewarm-after-rollback-2"); got.Status != "running" || strings.Join(guest.events, ",") != "resume" {
		t.Fatalf("prewarm #2 after rollback-park did not resume: status=%s output=%v events=%v", got.Status, got.Output, guest.events)
	}
	resumedRT3, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	started3 := number(resumedRT3.VM["startedAt"])
	now = started3 + 20
	sample3 := maps.Clone(heldSample)
	sample3["observedAt"] = now
	check(db.FleetRegistry.Patch(ctx, id, rec{
		"vmBootRecovery": sample3,
		"heartbeat": rec{
			"status": "booting", "startedAt": started3 + 5, "lastHeartbeatAt": now,
			"mountedCustomers":  []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": 3},
		},
		"vmImages": rec{
			"instanceId": "456", "observedAt": now,
			"containers": []any{
				container("gateway", "octogee-gateway-builder", digest3, true),
				container("gateway-edge", "gateway-edge", digest3, true),
			},
		},
	}, nil))
	for range 5 {
		now += 5
		tick("prewarm-after-rollback-2")
	}
	if got := loadOp("prewarm-after-rollback-2"); got.Status != "succeeded" || got.Output["prewarmState"] != "parked" {
		t.Fatalf("prewarm #2 after rollback-park did not succeed: status=%s output=%v err=%v", got.Status, got.Output, got.Error)
	}

	// Customer demand wake on the prewarmed rollback-parked VM (generation 3 -> 4).
	check(db.Config.PatchOrchestrator(ctx, rec{
		"sizingProfiles": rec{
			"retained": rec{
				"isolation": "isolated", "sizingTier": "s",
				"computer": rec{
					"runtime": "gce-vm", "homeSizeGiB": 40, "machineType": "e2-standard-4",
					"provisioningModel": "STANDARD", "bootDisk": rec{"type": "pd-balanced", "sizeGb": 40},
				},
			},
		},
	}, ""))
	release3 := adminapi.ResolvedGatewayRelease{
		Payload: payload3, Artifact: payload3, PayloadHash: helm.CanonicalFingerprint(payload3),
		SourceSHA: sha3, ManifestDigest: digest3,
	}
	adminHandler := adminapi.NewServer(adminapi.ServerDeps{
		Store:              db,
		ReleaseAuthority:   fixtureAuthority{release3},
		InternalServiceKey: "fixture",
		Now:                d.now,
		ReadSizingKey:      func(context.Context, string) (string, error) { return "retained", nil },
		VerifyHome:         d.verifyHome,
	}).Handler()

	now += 50
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"status": "requested", "leaseId": "lease-g4", "generation": 4,
		"sourceGatewayId": source, "sourceAssignmentEpoch": 2,
		"entitlementTier": "retained", "sizingTier": "s", "builderSlug": slug,
	}, platformstate.ActivationLeaseFence{Statuses: []string{"parked"}}))

	prepReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/home/prepare",
		strings.NewReader(`{"leaseId":"lease-g4","generation":4,"sourceGatewayId":"`+source+`","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"}`))
	prepReq.Header.Set("Content-Type", "application/json")
	prepReq.Header.Set("X-Internal-Service-Key", "fixture")
	prepRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(prepRec, prepReq)
	if prepRec.Code != 200 {
		t.Fatalf("/home/prepare failed after rollback-park prewarm %d: %s", prepRec.Code, prepRec.Body.String())
	}

	allocReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate",
		strings.NewReader(`{"leaseId":"lease-g4","generation":4,"sourceGatewayId":"`+source+`","sourceAssignmentEpoch":2,"sizingKey":"retained","sizingTier":"s"}`))
	allocReq.Header.Set("Content-Type", "application/json")
	allocReq.Header.Set("X-Internal-Service-Key", "fixture")
	allocRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(allocRec, allocReq)
	if allocRec.Code != 200 || !strings.Contains(allocRec.Body.String(), `"outcome":"resumed"`) {
		t.Fatalf("/allocate failed after rollback-park prewarm %d: %s", allocRec.Code, allocRec.Body.String())
	}

	wakingRoot, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	wakingRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	now += 10
	check(d.observeVM(ctx, *wakingRoot, wakingRT))
	wokenRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if wokenRT.VM["status"] != "RUNNING" || guest.state.Status != "RUNNING" || number(wokenRT.VMInstance["replicas"]) != 1 {
		t.Fatalf("wakeRetained did not resume rollback-parked prewarmed VM: vm=%v guest=%s", wokenRT.VM, guest.state.Status)
	}
}
