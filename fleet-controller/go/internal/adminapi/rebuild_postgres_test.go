package adminapi

import (
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresRebuildCandidateOwnerAndRollbackHeldRecovery(t *testing.T) {
	ctx, db := t.Context(), postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		uid    = "u-admin-held-cand"
		slug   = "heldcand"
		srcID  = "heldcand-src-1"
		dstID  = "heldcand-m-d1654314"
		now    = int64(10_000_000)
		srcVM  = "767654"
		dstVM  = "5369097349434514282"
		diskID = "530293816876931946"
	)
	opID := "rebuild-" + strings.Repeat("c", 64)
	sha := strings.Repeat("a", 40)
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{
		"openclawSourceSha": sha,
		"imageRepository":   "reg/octogee-gateway",
		"imageTag":          tag,
		"profileImages": map[string]any{
			"isolated": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": tag},
		},
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag},
	}
	payloadHash := helm.CanonicalFingerprint(payload)
	targetRel := map[string]any{"release": 1, "openclawSourceSha": sha, "payloadHash": payloadHash}
	srcHome := map[string]any{
		"id": "111111111111111111", "name": "octogee-computer-test-heldcand-src-home",
		"zone": "us-central1-b", "projectId": "fixture-project", "sizeGb": 50, "diskType": "pd-balanced",
		"source": "projects/fixture-project/zones/us-central1-b/disks/octogee-computer-test-heldcand-src-home",
	}
	dstHome := map[string]any{
		"id": diskID, "name": "octogee-computer-test-heldcand-dst-home",
		"zone": "us-central1-b", "projectId": "fixture-project", "sizeGb": 50, "diskType": "pd-balanced",
		"source": "projects/fixture-project/zones/us-central1-b/disks/octogee-computer-test-heldcand-dst-home",
	}

	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Held"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": srcID, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1,
		"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s",
		"ownerUid": uid, "builderSlug": slug,
		"allocation": map[string]any{"kind": "disposable-builder", "leaseId": "lease-1", "generation": 2, "claimedByUid": uid},
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: srcID, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: payloadHash,
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: srcID, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, UpdatedByOperationID: &opID, CreatedAt: 1, UpdatedAt: 1,
	}))
	check(db.Users.Patch(ctx, uid, map[string]any{
		"gateway":  map[string]any{"gatewayId": srcID, "gatewayAssignedAt": 1},
		"openclaw": map[string]any{"status": "complete"},
		"home":     map[string]any{"homeDisk": srcHome},
	}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease-1", "generation": 2, "targetGatewayId": srcID, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId": srcID, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready"},
		"vm":         map[string]any{"instanceId": srcVM, "instanceName": "src-vm", "zone": "us-central1-b", "status": "RUNNING", "startedAt": 100},
		"vmInstance": map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1},
	}))

	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": dstID, "createdAt": now - 60_000, "createdBy": "fixture", "updatedAt": now - 60_000, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1,
		"gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s",
		"ownerUid": uid, "builderSlug": slug,
		"allocation": map[string]any{"kind": "disposable-builder", "leaseId": "lease-1", "generation": 2, "claimedByUid": uid},
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: dstID, Release: 1, CreatedAt: now - 60_000, CreatedBy: "fixture", Payload: payload, PayloadHash: payloadHash,
	}))
	unavailable := map[string]any{
		"instanceId": dstVM, "bundleVersion": "unavailable", "ready": false,
		"observedAt": float64(now), "currentPointId": "boot-" + strings.Repeat("b", 32),
		"retainedPoints": float64(1), "freeBytes": float64(49 << 30),
	}
	check(db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId": dstID, "runtime": "gce-vm", "createdAt": now - 60_000, "release": 1, "lifecycle": "provisioning",
		"helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready"},
		"vm":             map[string]any{"instanceId": dstVM, "instanceName": "dst-vm", "zone": "us-central1-b", "status": "RUNNING", "startedAt": now - 30_000},
		"vmInstance":     map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1},
		"vmBootRecovery": unavailable,
		"vmHome": map[string]any{
			"durableRebuildCandidate": map[string]any{
				"phase": "preparing", "uid": uid, "sourceGatewayId": srcID,
				"sourceAssignmentEpoch": 3, "targetRelease": targetRel,
				"instanceId": dstVM, "home": dstHome,
			},
		},
	}))

	dstRoot, err := db.Gateways.GetRoot(ctx, dstID)
	check(err)
	dstRT, err := db.FleetRegistry.Get(ctx, dstID)
	check(err)

	owner, err := RebuildCandidateOwner(ctx, db, *dstRoot, dstRT, now)
	if err != nil || owner == nil || owner.UID != uid {
		t.Fatalf("RebuildCandidateOwner blocked held candidate: owner=%+v err=%v", owner, err)
	}

	badRT := *dstRT
	badRT.VMInstance = nil
	if _, err := RebuildCandidateOwner(ctx, db, *dstRoot, &badRT, now); err == nil {
		t.Fatal("RebuildCandidateOwner accepted nil vmInstance")
	}

	// Verify RollbackScope.guest admits held unavailable target candidate and rejects unavailable source.
	check(db.Gateways.PatchRoot(ctx, dstID, map[string]any{"liveRelease": 1}, &platformstate.GatewayRootFence{Revision: dstRoot.Revision}))
	u, err := db.Users.Get(ctx, uid)
	check(err)
	op := &platformstate.OperationRecord{
		ID: opID,
		Input: map[string]any{
			"sourceInstanceId": srcVM,
			"targetInstanceId": dstVM,
		},
		SourceRuntimeRecovery: map[string]any{
			"source": map[string]any{"instanceId": srcVM, "name": "src-vm", "zone": "us-central1-b"},
			"target": map[string]any{"instanceId": dstVM, "name": "dst-vm", "zone": "us-central1-b"},
		},
	}
	scope := &RollbackScope{Op: op, User: u}
	if _, err := scope.guest(ctx, db, "target", dstID, false); err != nil {
		t.Fatalf("RollbackScope.guest blocked held target candidate: %v", err)
	}
	if _, err := scope.guest(ctx, db, "source", srcID, false); err != nil {
		t.Fatalf("RollbackScope.guest blocked healthy source VM: %v", err)
	}

	srcBadSample := maps.Clone(unavailable)
	srcBadSample["instanceId"] = srcVM
	srcRT, err := db.FleetRegistry.Get(ctx, srcID)
	check(err)
	check(db.FleetRegistry.Patch(ctx, srcID, map[string]any{"vmBootRecovery": srcBadSample}, &platformstate.FleetRegistryFence{Revision: srcRT.Revision}))
	if _, err := scope.guest(ctx, db, "source", srcID, false); err == nil {
		t.Fatal("RollbackScope.guest accepted unavailable source VM")
	}
}
