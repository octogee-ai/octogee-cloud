package adminapi

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPrewarmBackoffWindows(t *testing.T) {
	payload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "2844aa8-oc2026.12.14@sha256:" + strings.Repeat("a", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "2844aa8@sha256:" + strings.Repeat("b", 64)},
		"openclawSourceSha": "5fff6050c8995bc660ae88bf6d75570cf2f41a1d",
	}
	root := platformstate.GatewayRoot{
		Allocation: &platformstate.IsolatedGatewayAllocation{Generation: 2},
		UpdatedAt:  1000,
	}
	owner := platformstate.PlatformUserRecord{UID: "u1", UpdatedAt: 1000}
	next := releaseDecision{State: "pending", Action: "prewarm", Reason: "ready"}
	completed := int64(10_000)
	baseOp := func(status string, out map[string]any) platformstate.OperationRecord {
		return platformstate.OperationRecord{
			Kind:        "prewarm-gateway",
			Status:      status,
			CreatedAt:   9_000,
			CompletedAt: &completed,
			Input:       map[string]any{"generation": float64(2), "uid": "u1", "payload": payload, "environmentRollout": true},
			Output:      out,
		}
	}
	snap := func(now int64) *fleetSnapshot {
		return &fleetSnapshot{now: now, target: &ResolvedGatewayRelease{Payload: payload}}
	}

	if got := snap(completed+29_999).prewarmBackoff(root, owner, baseOp("failed", nil), next); got.State != "failed" {
		t.Fatalf("failed prewarm within 30s should back off, got %+v", got)
	}
	if got := snap(completed+30_000).prewarmBackoff(root, owner, baseOp("failed", nil), next); got != next {
		t.Fatalf("failed prewarm at 30s should retry, got %+v", got)
	}
	rolledBack := baseOp("failed", map[string]any{"prewarmState": "parked"})
	rolledBack.RolledBack = new(true)
	if got := snap(completed+15*60_000-1).prewarmBackoff(root, owner, rolledBack, next); got.State != "failed" {
		t.Fatalf("rolled-back prewarm should leave room for other work, got %+v", got)
	}
	if got := snap(completed+15*60_000).prewarmBackoff(root, owner, rolledBack, next); got != next {
		t.Fatalf("rolled-back prewarm should retry after the pause, got %+v", got)
	}
	ineligible := baseOp("succeeded", map[string]any{"prewarmState": "ineligible"})
	if got := snap(completed+59_999).prewarmBackoff(root, owner, ineligible, next); got.State != "blocked" {
		t.Fatalf("ineligible prewarm within 60s should block, got %+v", got)
	}
	if got := snap(completed+60_000).prewarmBackoff(root, owner, ineligible, next); got != next {
		t.Fatalf("ineligible prewarm at 60s should retry, got %+v", got)
	}
}

func TestPausedAssessmentAllowsPrewarmForRequestedDemand(t *testing.T) {
	livePayload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "1111111-oc2026.12.15@sha256:" + strings.Repeat("a", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "1111111@sha256:" + strings.Repeat("b", 64)},
		"openclawSourceSha": strings.Repeat("1", 40),
	}
	targetPayload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "2222222-oc2026.12.15@sha256:" + strings.Repeat("c", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "2222222@sha256:" + strings.Repeat("d", 64)},
		"openclawSourceSha": strings.Repeat("2", 40),
	}
	slug, uid, gwID, sharedID, runtime := "retained", "u1", "retained-m-12345678", "shared-a", "gce-vm"
	liveNum := 5
	root := platformstate.GatewayRoot{
		GatewayID:      gwID,
		GatewayClass:   "isolated",
		DesiredStatus:  "paused",
		OwnerUID:       &uid,
		BuilderSlug:    &slug,
		DesiredRelease: liveNum,
		LatestRelease:  liveNum,
		LiveRelease:    &liveNum,
		Allocation:     &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "lease-25", Generation: 25},
	}
	makeSnap := func(lease platformstate.UserActivationLease) (*fleetSnapshot, releaseWork) {
		owner := platformstate.PlatformUserRecord{
			UID:             uid,
			Slug:            &slug,
			Admitted:        true,
			Gateway:         &platformstate.IsolatedGatewayMirror{GatewayID: sharedID},
			Home:            platformstate.UserHomeState{HomeDisk: map[string]any{"id": "disk-1"}},
			ActivationLease: lease,
		}
		snap := &fleetSnapshot{
			now:    100_000,
			target: &ResolvedGatewayRelease{Payload: targetPayload},
			users:  map[string]platformstate.PlatformUserRecord{uid: owner},
			runtimes: map[string]*platformstate.FleetRegistryRecord{
				gwID: {GatewayID: gwID, Runtime: &runtime, Release: liveNum, VM: map[string]any{"status": "SUSPENDED", "instanceId": "inst-1"}},
			},
			releases: map[string]map[int]platformstate.GatewayRelease{
				gwID: {liveNum: {GatewayID: gwID, Release: liveNum, Payload: livePayload, PayloadHash: helm.CanonicalFingerprint(livePayload)}},
			},
		}
		w := releaseWork{
			byGateway: map[string]platformstate.OperationRecord{},
			byOwner:   map[string]platformstate.OperationRecord{},
			serving:   map[string][]platformstate.GatewayAssignment{uid: {{UID: uid, Slug: slug, GatewayID: sharedID, State: "serving"}}},
			assigned:  map[string]bool{},
			shared:    map[string]bool{sharedID: true},
			replacing: map[string]bool{},
			resumable: map[string]bool{},
		}
		return snap, w
	}

	snap, w := makeSnap(platformstate.UserActivationLease{"status": "requested", "generation": float64(30), "sourceGatewayId": sharedID})
	if got := snap.assessment(root, w); got.Action != "prewarm" || got.State != "pending" {
		t.Fatalf("expected requested demand on outdated retained VM to allow prewarm, got %+v", got)
	}

	snap, w = makeSnap(platformstate.UserActivationLease{"status": "provisioning", "generation": float64(30), "targetGatewayId": gwID})
	if got := snap.assessment(root, w); got.State != "deferred" || got.Action != "none" {
		t.Fatalf("expected provisioning lease to defer prewarm, got %+v", got)
	}
}

func TestParkedOperatorAllocationAfterHoldRelease(t *testing.T) {
	const id, uid, slug, shared = "vm-a", "u", "alice", "shared-a"
	owner := platformstate.PlatformUserRecord{UID: uid, Slug: new(slug), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: shared},
		ActivationLease: platformstate.UserActivationLease{"status": "parked", "leaseId": "customer", "generation": float64(2), "targetGatewayId": id}}
	owner.OpenClaw.ManagedBy = "cowboy"
	owner.Home.HomeDisk = map[string]any{"id": "123"}
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", DesiredStatus: "paused", OwnerUID: new(uid), BuilderSlug: new(slug), LiveRelease: new(1), DesiredRelease: 1, LatestRelease: 1,
		Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "operator-prior", Generation: 2}}
	tag := "v1@sha256:" + strings.Repeat("a", 64)
	payload := map[string]any{"imageRepository": "repo/gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "repo/edge", "imageTag": tag}, "openclawSourceSha": strings.Repeat("b", 40)}
	s := fleetSnapshot{
		fleetRequest: fleetRequest{target: &ResolvedGatewayRelease{Payload: payload}},
		users:        map[string]platformstate.PlatformUserRecord{uid: owner},
		runtimes:     map[string]*platformstate.FleetRegistryRecord{id: {Release: 1, Runtime: new("gce-vm"), VM: map[string]any{"instanceId": "321", "status": "SUSPENDED"}}},
		releases:     map[string]map[int]platformstate.GatewayRelease{id: {1: {GatewayID: id, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}}},
	}
	work := releaseWork{shared: map[string]bool{shared: true}, serving: map[string][]platformstate.GatewayAssignment{uid: {{GatewayID: shared, UID: uid, Slug: slug, State: "serving"}}}}
	if d := s.assessment(root, work); d.State != "deferred" || d.Action != "none" {
		t.Fatalf("operator prewarm after hold release: %+v", d)
	}
	root.Allocation.LeaseID = "customer"
	if d := s.assessment(root, work); d.State != "pending" || d.Action != "prewarm" {
		t.Fatalf("customer prewarm suppressed: %+v", d)
	}
}
