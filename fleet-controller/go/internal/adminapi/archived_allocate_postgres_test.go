package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type archivedReleaseAuthority map[string]*ResolvedGatewayRelease

func (a archivedReleaseAuthority) ResolveBySourceSHA(_ context.Context, sha string) (*ResolvedGatewayRelease, error) {
	return a[sha], nil
}

func archivedGuestPayload(repoPrefix, tag, digest, sha string) map[string]any {
	image := func(name string) map[string]any {
		return map[string]any{
			"imageRepository": repoPrefix + "/" + name,
			"imageTag":        tag + "@" + digest,
		}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{
		"isolated": image("octogee-gateway-builder"),
	}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = sha
	return payload
}

func TestPostgresAllocateArchivedBuilderReleaseUpgrade(t *testing.T) {
	type rec = map[string]any
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	const (
		legacyRepo  = "us-central1-docker.pkg.dev/octogee/octogee"
		runtimeRepo = "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime"
		tagV1       = "7ac36ca-oc2026.12.19"
		tagV2       = "8144ec1-oc2026.12.25"
	)
	digestV1 := "sha256:" + strings.Repeat("1", 64)
	digestV2 := "sha256:" + strings.Repeat("2", 64)
	shaV1 := strings.Repeat("a", 40)
	shaV2 := strings.Repeat("b", 40)

	legacyPayload := archivedGuestPayload(legacyRepo, tagV1, digestV1, shaV1)
	splitSameDigestPayload := archivedGuestPayload(runtimeRepo, tagV1, digestV1, shaV1)
	runtimeNewerPayload := archivedGuestPayload(runtimeRepo, tagV2, digestV2, shaV2)

	check(db.Config.PatchOrchestrator(ctx, rec{
		"sizingProfiles": rec{
			"small": rec{
				"isolation":  "isolated",
				"sizingTier": "s",
				"computer": rec{
					"runtime":           "gce-vm",
					"desktop":           "omarchy",
					"machineType":       "e2-standard-4",
					"provisioningModel": "STANDARD",
					"homeSizeGiB":       30,
					"bootDisk":          rec{"type": "pd-balanced", "sizeGb": 40},
				},
			},
		},
	}, ""))

	now := int64(100_000)
	authority := archivedReleaseAuthority{
		shaV2: {
			SourceSHA:   shaV2,
			Artifact:    runtimeNewerPayload,
			Payload:     runtimeNewerPayload,
			PayloadHash: helm.CanonicalFingerprint(runtimeNewerPayload),
		},
	}
	srv := NewServer(ServerDeps{
		Store:            db,
		Identity:         stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
		Now:              func() time.Time { return time.UnixMilli(now) },
		ReadSizingKey:    func(context.Context, string) (string, error) { return "small", nil },
		ReleaseAuthority: authority,
	})
	defer srv.Shutdown(context.Background())

	allocate := func(uid, query string, body rec) (int, rec) {
		t.Helper()
		raw, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate"+query, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		var out rec
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	seed := func(suffix string, parkedPayload, sharedPayload map[string]any) (uid, slug, sharedID, parkedID string) {
		t.Helper()
		uid, slug = "u-arch-"+suffix, "arch"+suffix
		sharedID, parkedID = "shared-arch"+suffix, "gw-arch-"+suffix
		archiveOp := "archive-op-" + suffix
		disk := rec{"id": "11", "name": "home-" + suffix, "zone": "zone", "projectId": "project", "source": "projects/project/zones/zone/disks/home-" + suffix, "sizeGb": 30}

		check(db.Gateways.CreateRoot(ctx, rec{
			"gatewayId": sharedID, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: sharedID, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: sharedPayload, PayloadHash: helm.CanonicalFingerprint(sharedPayload),
		}))

		check(db.Gateways.CreateRoot(ctx, rec{
			"gatewayId": parkedID, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused",
			"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
			"sizingTier": "s", "sizingProfile": "small", "ownerUid": uid, "builderSlug": slug,
			"allocation": rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-1", "generation": 1, "claimedByUid": uid},
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: parkedID, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: parkedPayload, PayloadHash: helm.CanonicalFingerprint(parkedPayload),
		}))
		check(db.FleetRegistry.Create(ctx, rec{
			"gatewayId": parkedID, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
			"helm": rec{}, "lastError": rec{}, "heartbeat": rec{},
			"vmSpec": rec{"desktop": "omarchy"},
		}))
		check(db.Journal.CreateOperation(ctx, rec{
			"id": archiveOp, "kind": "gateway-vm", "status": "succeeded", "createdAt": 10, "createdBy": "fixture",
			"gatewayId": parkedID, "inputUid": uid, "steps": []any{},
			"input":  rec{"action": "archive", "uid": uid, "gatewayId": parkedID},
			"output": rec{"zeroProvisionedDisks": true},
		}))

		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: sharedID, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
		}))
		check(db.Users.Patch(ctx, uid, rec{
			"gateway": rec{"gatewayId": sharedID, "gatewayAssignedAt": 1},
			"home": rec{
				"homeDisk": disk,
				"homeArchive": rec{
					"phase": "archived", "operationId": archiveOp, "gatewayId": parkedID, "desktop": "omarchy",
					"snapshot": rec{"id": "246", "projectId": "project", "sourceDiskId": "11", "sourceDisk": disk["source"]},
				},
				"homeMigration": rec{
					"phase":       "complete",
					"preparedFor": rec{"leaseId": "lease-2", "generation": 2, "sizingKey": "small"},
				},
			},
		}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-2", "generation": 2, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": sharedID, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
		return uid, slug, sharedID, parkedID
	}

	t.Run("upgrades stale legacy repo release on wake and supports replay", func(t *testing.T) {
		uid, _, sharedID, parkedID := seed("stale", legacyPayload, splitSameDigestPayload)
		reqBody := rec{
			"leaseId": "lease-2", "generation": 2, "sourceGatewayId": sharedID,
			"sourceAssignmentEpoch": 1, "sizingKey": "small", "sizingTier": "s",
		}

		// Dry run must validate without mutating gateway releases or status.
		code, out := allocate(uid, "?dryRun=true", reqBody)
		if code != 200 {
			t.Fatalf("dryRun allocate failed: %d %+v", code, out)
		}
		beforeRoot, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if beforeRoot.LatestRelease != 1 || beforeRoot.DesiredRelease != 1 || beforeRoot.DesiredStatus != "paused" {
			t.Fatalf("dryRun mutated archived gateway: %+v", beforeRoot)
		}

		// Real wake appends release 2 matching Shared while keeping LiveRelease=1 until first boot proves it.
		code, out = allocate(uid, "", reqBody)
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("allocate failed: %d %+v", code, out)
		}
		afterRoot, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if afterRoot.DesiredStatus != "running" || afterRoot.LatestRelease != 2 || afterRoot.DesiredRelease != 2 || afterRoot.LiveRelease == nil || *afterRoot.LiveRelease != 1 {
			t.Fatalf("unexpected gateway release state after wake: desiredStatus=%s latest=%d desired=%d live=%v", afterRoot.DesiredStatus, afterRoot.LatestRelease, afterRoot.DesiredRelease, afterRoot.LiveRelease)
		}
		rel2, err := db.Gateways.GetRelease(ctx, parkedID, 2)
		check(err)
		if rel2 == nil || rel2.SourceRelease == nil || *rel2.SourceRelease != 1 || !SameGuestImages(rel2.Payload, splitSameDigestPayload) || rel2.PayloadHash != helm.CanonicalFingerprint(rel2.Payload) {
			t.Fatalf("unexpected appended release 2: %+v", rel2)
		}

		// Idempotent replay succeeds across archived, restoring, and restored phases for this lease.
		code, out = allocate(uid, "", reqBody)
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("replay in archived phase failed: %d %+v", code, out)
		}
		u, err := db.Users.Get(ctx, uid)
		check(err)
		for _, phase := range []string{"restoring", "restored"} {
			archive := rec{}
			for k, v := range u.Home.HomeArchive {
				archive[k] = v
			}
			archive["phase"] = phase
			archive["targetGatewayId"] = parkedID
			archive["leaseId"] = "lease-2"
			archive["generation"] = 2
			check(db.Users.Patch(ctx, uid, rec{"home": rec{"homeArchive": archive}}, nil))
			code, out = allocate(uid, "", reqBody)
			if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
				t.Fatalf("replay in %s phase failed: %d %+v", phase, code, out)
			}
		}

		// Replay must refuse if HomeArchive belongs to a different generation.
		u, err = db.Users.Get(ctx, uid)
		check(err)
		wrongGen := rec{}
		for k, v := range u.Home.HomeArchive {
			wrongGen[k] = v
		}
		wrongGen["generation"] = 1
		check(db.Users.Patch(ctx, uid, rec{"home": rec{"homeArchive": wrongGen}}, nil))
		code, out = allocate(uid, "", reqBody)
		if code != 409 {
			t.Fatalf("expected 409 for mismatched archive generation during replay, got %d %+v", code, out)
		}
	})

	t.Run("retry after failed archived upgrade reuses matching release or appends newer release", func(t *testing.T) {
		uid, slug, sharedID, parkedID := seed("retry", legacyPayload, splitSameDigestPayload)
		reqBody := func(lease string, gen int) rec {
			return rec{
				"leaseId": lease, "generation": gen, "sourceGatewayId": sharedID,
				"sourceAssignmentEpoch": 1, "sizingKey": "small", "sizingTier": "s",
			}
		}
		code, out := allocate(uid, "", reqBody("lease-2", 2))
		if code != 200 || out["outcome"] != "resumed" {
			t.Fatalf("initial wake failed: %d %+v", code, out)
		}

		// Simulate provisioning failure during restore before VM creation: phase=restoring, parked paused, LiveRelease=1, DesiredRelease=2.
		u, err := db.Users.Get(ctx, uid)
		check(err)
		restoring := rec{}
		for k, v := range u.Home.HomeArchive {
			restoring[k] = v
		}
		restoring["phase"] = "restoring"
		restoring["targetGatewayId"] = parkedID
		restoring["leaseId"] = "lease-2"
		restoring["generation"] = 2
		check(db.Users.Patch(ctx, uid, rec{"home": rec{
			"homeArchive":   restoring,
			"homeMigration": rec{"phase": "complete", "preparedFor": rec{"leaseId": "lease-3", "generation": 3, "sizingKey": "small"}},
		}}, nil))
		check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
			"leaseId": "lease-2", "generation": 2, "kind": "activation-failed", "at": now,
			"builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small",
			"gatewayId": parkedID, "sharedGatewayId": sharedID, "requestedAt": now - 10, "wakeDurationMs": 10,
			"operatorTerminated": false,
		}))
		check(db.Gateways.PatchRoot(ctx, parkedID, rec{"desiredStatus": "paused"}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-3", "generation": 3, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": sharedID, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))

		// Retry with same Shared release reuses desired release 2 without appending a duplicate release 3.
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("retry wake failed: %d %+v", code, out)
		}
		root, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.LatestRelease != 2 || root.DesiredRelease != 2 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("expected retry to reuse release 2, got latest=%d desired=%d live=%v", root.LatestRelease, root.DesiredRelease, root.LiveRelease)
		}

		// Immediate idempotent replay of lease 3 must return resumed.
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("immediate replay of lease 3 failed: %d %+v", code, out)
		}

		// Even if homeArchive is still restoring under older generation 2 while root.Allocation already matches lease 3, replay must still return resumed.
		check(db.Users.Patch(ctx, uid, rec{"home": rec{"homeArchive": restoring}}, nil))
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("replay with older restoring archive generation failed: %d %+v", code, out)
		}
		// Restore rearmed lease 3 state before failing gen 3.
		rearmed3 := rec{}
		for k, v := range restoring {
			rearmed3[k] = v
		}
		rearmed3["leaseId"], rearmed3["generation"] = "lease-3", 3
		check(db.Users.Patch(ctx, uid, rec{"home": rec{"homeArchive": rearmed3}}, nil))

		// Now roll Shared forward to runtimeNewerPayload, fail gen 3, and wake gen 4: must append release 3.
		_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID: sharedID, ExpectedLatestRelease: 1, CreatedAt: now, CreatedBy: "fixture",
			Payload: runtimeNewerPayload, PayloadHash: helm.CanonicalFingerprint(runtimeNewerPayload),
			Activate: true, UpdatedBy: "fixture",
		})
		check(err)
		check(db.Gateways.PatchRoot(ctx, sharedID, rec{"liveRelease": 2}, nil))
		check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
			"leaseId": "lease-3", "generation": 3, "kind": "activation-failed", "at": now + 1,
			"builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small",
			"gatewayId": parkedID, "sharedGatewayId": sharedID, "requestedAt": now, "wakeDurationMs": 1,
			"operatorTerminated": false,
		}))
		check(db.Gateways.PatchRoot(ctx, parkedID, rec{"desiredStatus": "paused"}, nil))
		check(db.Users.Patch(ctx, uid, rec{"home": rec{
			"homeMigration": rec{"phase": "complete", "preparedFor": rec{"leaseId": "lease-4", "generation": 4, "sizingKey": "small"}},
		}}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-4", "generation": 4, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": sharedID, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))

		code, out = allocate(uid, "", reqBody("lease-4", 4))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("retry wake onto newer Shared release failed: %d %+v", code, out)
		}
		root, err = db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.LatestRelease != 3 || root.DesiredRelease != 3 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("expected retry onto newer Shared release to append release 3, got latest=%d desired=%d live=%v", root.LatestRelease, root.DesiredRelease, root.LiveRelease)
		}
		rel3, err := db.Gateways.GetRelease(ctx, parkedID, 3)
		check(err)
		if rel3 == nil || !SameGuestImages(rel3.Payload, runtimeNewerPayload) {
			t.Fatalf("release 3 did not match newer Shared payload: %+v", rel3)
		}
	})

	t.Run("retry after failed activation with restored VM before admission", func(t *testing.T) {
		uid, slug, sharedID, parkedID := seed("restored", legacyPayload, splitSameDigestPayload)
		reqBody := func(lease string, gen int) rec {
			return rec{
				"leaseId": lease, "generation": gen, "sourceGatewayId": sharedID,
				"sourceAssignmentEpoch": 1, "sizingKey": "small", "sizingTier": "s",
			}
		}
		code, out := allocate(uid, "", reqBody("lease-2", 2))
		if code != 200 || out["outcome"] != "resumed" {
			t.Fatalf("initial wake failed: %d %+v", code, out)
		}

		// Simulate firstBoot restoring the disk and creating VM 731 (phase=restored), then lease 2 failing before admission (LiveRelease=1, DesiredRelease=2).
		restoredDisk := rec{
			"id": "717", "name": "home-restore-717", "zone": "zone", "projectId": "project",
			"source": "projects/project/zones/zone/disks/home-restore-717", "sizeGb": 30,
		}
		u, err := db.Users.Get(ctx, uid)
		check(err)
		restored := rec{}
		for k, v := range u.Home.HomeArchive {
			restored[k] = v
		}
		restored["phase"] = "restored"
		restored["targetGatewayId"] = parkedID
		restored["leaseId"] = "lease-2"
		restored["generation"] = 2
		restored["restoredInstanceId"] = "731"
		restored["restoredDisk"] = restoredDisk
		check(db.FleetRegistry.Patch(ctx, parkedID, rec{
			"vm":         rec{"instanceId": "731", "instanceName": "octogee-computer-test-" + uid, "zone": "zone", "internalIp": "10.1.1.3", "status": "TERMINATED"},
			"vmInstance": rec{"ownerUid": uid, "builderSlug": slug, "replicas": 0},
		}, nil))
		check(db.Users.Patch(ctx, uid, rec{"home": rec{
			"homeDisk":      restoredDisk,
			"homeArchive":   restored,
			"homeMigration": rec{"phase": "complete", "preparedFor": rec{"leaseId": "lease-3", "generation": 3, "sizingKey": "small"}},
		}}, nil))
		check(db.Gateways.PatchRoot(ctx, parkedID, rec{"desiredStatus": "paused"}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-3", "generation": 3, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": sharedID, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))

		// Without a confirmed activation-failed receipt, rearmRestore must refuse.
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 409 {
			t.Fatalf("expected 409 without activation-failed receipt, got %d %+v", code, out)
		}

		// Record activation-failed receipt for lease 2, then verify a recovery-blocked VM is refused without committing any mutation.
		check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
			"leaseId": "lease-2", "generation": 2, "kind": "activation-failed", "at": now,
			"builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small",
			"gatewayId": parkedID, "sharedGatewayId": sharedID, "requestedAt": now - 10, "wakeDurationMs": 10,
			"operatorTerminated": false,
		}))
		check(db.FleetRegistry.Patch(ctx, parkedID, rec{
			"vmBootRecovery": rec{
				"instanceId": "731", "bundleVersion": "v1", "ready": false,
				"observedAt": now, "retainedPoints": 0, "currentPointId": nil, "freeBytes": int64(4 << 30),
			},
		}, nil))
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 409 {
			t.Fatalf("expected 409 when restored VM boot recovery is blocked, got %d %+v", code, out)
		}
		blockedRoot, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		blockedUser, err := db.Users.Get(ctx, uid)
		check(err)
		if blockedRoot.DesiredStatus != "paused" || blockedRoot.LatestRelease != 2 || blockedRoot.DesiredRelease != 2 || blockedRoot.Allocation.LeaseID != "lease-2" || blockedRoot.Allocation.Generation != 2 ||
			blockedUser.ActivationLease["status"] != "requested" || blockedUser.ActivationLease["targetGatewayId"] != nil ||
			blockedUser.Home.HomeArchive["leaseId"] != "lease-2" || rollbackNumber(blockedUser.Home.HomeArchive["generation"]) != 2 {
			t.Fatalf("blocked restored-upgrade retry mutated state: root=%+v lease=%+v archive=%+v", blockedRoot, blockedUser.ActivationLease, blockedUser.Home.HomeArchive)
		}
		check(db.FleetRegistry.Patch(ctx, parkedID, rec{"vmBootRecovery": platformstate.Clear}, nil))

		// Retry under lease 3 once boot recovery is unblocked.
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("restored-upgrade retry wake failed: %d %+v", code, out)
		}
		root, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.DesiredStatus != "running" || root.LatestRelease != 2 || root.DesiredRelease != 2 || root.LiveRelease == nil || *root.LiveRelease != 1 || root.Allocation.LeaseID != "lease-3" || root.Allocation.Generation != 3 {
			t.Fatalf("unexpected gateway state after restored-upgrade retry: %+v", root)
		}
		u, err = db.Users.Get(ctx, uid)
		check(err)
		if u.Home.HomeArchive["phase"] != "restored" || u.Home.HomeArchive["leaseId"] != "lease-3" || rollbackNumber(u.Home.HomeArchive["generation"]) != 3 {
			t.Fatalf("homeArchive not rearmed for lease 3: %+v", u.Home.HomeArchive)
		}

		// Immediate idempotent replay of lease 3 succeeds.
		code, out = allocate(uid, "", reqBody("lease-3", 3))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("replay of restored-upgrade lease 3 failed: %d %+v", code, out)
		}

		// If Shared rolls forward before another failed retry, gen 4 appends release 3.
		_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID: sharedID, ExpectedLatestRelease: 1, CreatedAt: now, CreatedBy: "fixture",
			Payload: runtimeNewerPayload, PayloadHash: helm.CanonicalFingerprint(runtimeNewerPayload),
			Activate: true, UpdatedBy: "fixture",
		})
		check(err)
		check(db.Gateways.PatchRoot(ctx, sharedID, rec{"liveRelease": 2}, nil))
		check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
			"leaseId": "lease-3", "generation": 3, "kind": "activation-failed", "at": now + 1,
			"builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small",
			"gatewayId": parkedID, "sharedGatewayId": sharedID, "requestedAt": now, "wakeDurationMs": 1,
			"operatorTerminated": false,
		}))
		check(db.Gateways.PatchRoot(ctx, parkedID, rec{"desiredStatus": "paused"}, nil))
		check(db.Users.Patch(ctx, uid, rec{"home": rec{
			"homeMigration": rec{"phase": "complete", "preparedFor": rec{"leaseId": "lease-4", "generation": 4, "sizingKey": "small"}},
		}}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-4", "generation": 4, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": sharedID, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))

		code, out = allocate(uid, "", reqBody("lease-4", 4))
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("restored-upgrade retry onto newer Shared release failed: %d %+v", code, out)
		}
		root, err = db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.LatestRelease != 3 || root.DesiredRelease != 3 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("expected restored-upgrade retry to append release 3, got latest=%d desired=%d live=%v", root.LatestRelease, root.DesiredRelease, root.LiveRelease)
		}
		rel3, err := db.Gateways.GetRelease(ctx, parkedID, 3)
		check(err)
		if rel3 == nil || !SameGuestImages(rel3.Payload, runtimeNewerPayload) {
			t.Fatalf("release 3 did not match newer Shared payload: %+v", rel3)
		}
	})

	t.Run("already matching archived builder stays unchanged", func(t *testing.T) {
		uid, _, sharedID, parkedID := seed("match", splitSameDigestPayload, splitSameDigestPayload)
		code, out := allocate(uid, "", rec{
			"leaseId": "lease-2", "generation": 2, "sourceGatewayId": sharedID,
			"sourceAssignmentEpoch": 1, "sizingKey": "small", "sizingTier": "s",
		})
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("matching archived allocate failed: %d %+v", code, out)
		}
		root, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.LatestRelease != 1 || root.DesiredRelease != 1 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("matching archived gateway should not append a release: latest=%d desired=%d live=%v", root.LatestRelease, root.DesiredRelease, root.LiveRelease)
		}
	})

	t.Run("explicit sourceSha override upgrades archived builder", func(t *testing.T) {
		uid, _, sharedID, parkedID := seed("override", splitSameDigestPayload, splitSameDigestPayload)
		code, out := allocate(uid, "", rec{
			"leaseId": "lease-2", "generation": 2, "sourceGatewayId": sharedID,
			"sourceAssignmentEpoch": 1, "sizingKey": "small", "sizingTier": "s",
			"sourceSha": shaV2,
		})
		if code != 200 || out["outcome"] != "resumed" || out["gatewayId"] != parkedID {
			t.Fatalf("override archived allocate failed: %d %+v", code, out)
		}
		root, err := db.Gateways.GetRoot(ctx, parkedID)
		check(err)
		if root.LatestRelease != 2 || root.DesiredRelease != 2 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("override archived gateway should append release 2: latest=%d desired=%d live=%v", root.LatestRelease, root.DesiredRelease, root.LiveRelease)
		}
		rel2, err := db.Gateways.GetRelease(ctx, parkedID, 2)
		check(err)
		if rel2 == nil || !SameGuestImages(rel2.Payload, runtimeNewerPayload) {
			t.Fatalf("override release 2 did not match sourceSha artifact: %+v", rel2)
		}
	})
}
