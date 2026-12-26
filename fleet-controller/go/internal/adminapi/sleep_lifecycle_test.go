package adminapi

import (
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestSleepingGatewayStatusAndSleepProjection(t *testing.T) {
	const now = int64(1798216900000)
	snapRef := "podsnapshot-gw-1"
	snapRel := int64(4)
	owner := "u-sleep"
	slug := "alice"

	root := platformstate.GatewayRoot{
		GatewayID:      "gw-sleep-1",
		GatewayClass:   "isolated",
		ImageProfile:   "isolated",
		DesiredStatus:  "running",
		OwnerUID:       &owner,
		BuilderSlug:    &slug,
		DesiredRelease: 4,
		LatestRelease:  4,
	}
	// Stale heartbeat (10 minutes old) + helm replicas == 0 would previously
	// render "unreachable" or "booting".
	rt := platformstate.FleetRegistryRecord{
		GatewayID: root.GatewayID,
		Helm:      map[string]any{"replicas": float64(0), "imageTag": "abc1234-oc2026.12.25"},
		Heartbeat: map[string]any{
			"status":           "ready",
			"lastHeartbeatAt":  float64(now - 600_000),
			"mountedCustomers": []any{"alice"},
		},
	}
	ss := &platformstate.GatewaySleepState{
		GatewayID:         root.GatewayID,
		SleepState:        platformstate.SleepStateSleeping,
		SleepDriver:       platformstate.SleepDriverGKEPodSnapshot,
		SleepEpoch:        12,
		SnapshotRef:       &snapRef,
		SnapshotRelease:   &snapRel,
		WakeMode:          platformstate.WakeModeSnapshot,
		LastActivityAt:    now - 900_000,
		LastStateChangeAt: now - 600_000,
	}

	// 1. gateway_summary.go
	entry := map[string]any{}
	enrichGatewaySummary(entry, root, rt, nil, nil, now, ss)
	if entry["status"] != "sleeping" {
		t.Fatalf("gateway summary status = %v, want sleeping", entry["status"])
	}
	sleepObj, ok := entry["sleep"].(map[string]any)
	if !ok || sleepObj["state"] != "sleeping" || sleepObj["driver"] != "gke-pod-snapshot" || sleepObj["hasSnapshot"] != true {
		t.Fatalf("gateway summary sleep sub-object = %#v", entry["sleep"])
	}

	// 2. placement_view.go
	snap := placementSnapshot{
		roots:       []platformstate.GatewayRoot{root},
		runtimes:    []platformstate.FleetRegistryRecord{rt},
		sleepStates: map[string]*platformstate.GatewaySleepState{root.GatewayID: ss},
		now:         time.UnixMilli(now),
	}
	view, err := snap.view()
	if err != nil {
		t.Fatal(err)
	}
	gws := view["gateways"].([]map[string]any)
	if len(gws) != 1 || gws[0]["status"] != "sleeping" {
		t.Fatalf("placement view gateway = %#v, want status=sleeping", gws)
	}
	if pSleep, ok := gws[0]["sleep"].(map[string]any); !ok || pSleep["state"] != "sleeping" || pSleep["epoch"] != int64(12) {
		t.Fatalf("placement view sleep sub-object = %#v", gws[0]["sleep"])
	}
}

func TestReleaseStatusAndAssessmentForSleepingGateways(t *testing.T) {
	const now = int64(1798216900000)
	liveRel := 4
	snapRelCurrent := int64(4)
	snapRelOld := int64(3)
	owner := "u-1"
	slug := "alice"

	root := platformstate.GatewayRoot{
		GatewayID:           "gw-iso-1",
		GatewayClass:        "isolated",
		ImageProfile:        "isolated",
		ConfigSchemaVersion: 1,
		DesiredStatus:       "running",
		OwnerUID:            &owner,
		BuilderSlug:         &slug,
		DesiredRelease:      4,
		LatestRelease:       4,
		LiveRelease:         &liveRel,
	}
	// Stale heartbeat (hours old) — must NOT be flagged as heartbeat-stale!
	rt := platformstate.FleetRegistryRecord{
		GatewayID: root.GatewayID,
		Runtime:   new("cluster"),
		Release:   4,
		Lifecycle: "serving",
		Heartbeat: map[string]any{
			"status":          "ready",
			"version":         "tag-v4",
			"lastHeartbeatAt": float64(now - 3_600_000),
		},
	}
	shared := releaseRoot("shared-a", "running")
	sharedRT := platformstate.FleetRegistryRecord{
		GatewayID: shared.GatewayID,
		Release:   4,
		Lifecycle: "serving",
		Heartbeat: map[string]any{"status": "ready", "version": "tag-v4", "lastHeartbeatAt": float64(now - 1000)},
	}
	tags := map[string]string{shared.GatewayID: "tag-v4", root.GatewayID: "tag-v4"}

	// 1. release_status.go: sleeping-current counts as converged with zero blockers.
	currentSS := &platformstate.GatewaySleepState{
		GatewayID:       root.GatewayID,
		SleepState:      platformstate.SleepStateSleeping,
		SnapshotRelease: &snapRelCurrent,
		WakeMode:        platformstate.WakeModeSnapshot,
	}
	gotCurrent := projectReleaseStatus(
		[]platformstate.GatewayRoot{shared, root},
		[]platformstate.FleetRegistryRecord{sharedRT, rt},
		tags,
		now,
		map[string]*platformstate.GatewaySleepState{root.GatewayID: currentSS},
	)
	if gotCurrent.Gateways[0].Observation != "sleeping-current" || gotCurrent.Summary.Status != "converged" || len(gotCurrent.Summary.Blockers) != 0 {
		t.Fatalf("sleeping-current release status = %+v", gotCurrent)
	}

	// 2. release_status.go: sleeping-behind when snapshot_release < desired_release or cold_upgrade.
	behindSS := &platformstate.GatewaySleepState{
		GatewayID:       root.GatewayID,
		SleepState:      platformstate.SleepStateSleeping,
		SnapshotRelease: &snapRelOld,
		WakeMode:        platformstate.WakeModeColdUpgrade,
	}
	gotBehind := projectReleaseStatus(
		[]platformstate.GatewayRoot{shared, root},
		[]platformstate.FleetRegistryRecord{sharedRT, rt},
		tags,
		now,
		map[string]*platformstate.GatewaySleepState{root.GatewayID: behindSS},
	)
	if gotBehind.Gateways[0].Observation != "sleeping-behind" {
		t.Fatalf("sleeping-behind observation = %q, want sleeping-behind", gotBehind.Gateways[0].Observation)
	}

	// 3. assessment.go: sleeping-current & sleeping-behind instead of blocked.
	livePayload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "1111111-oc2026.12.25@sha256:" + strings.Repeat("a", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "1111111@sha256:" + strings.Repeat("b", 64)},
		"openclawSourceSha": strings.Repeat("1", 40),
	}
	newerPayload := map[string]any{
		"imageRepository":   "reg/gw",
		"imageTag":          "2222222-oc2026.12.25@sha256:" + strings.Repeat("c", 64),
		"gatewayEdgeImage":  map[string]any{"imageRepository": "reg/edge", "imageTag": "2222222@sha256:" + strings.Repeat("d", 64)},
		"openclawSourceSha": strings.Repeat("2", 40),
	}
	user := platformstate.PlatformUserRecord{UID: owner, Slug: &slug, Admitted: true}
	w := releaseWork{
		byGateway: map[string]platformstate.OperationRecord{},
		byOwner:   map[string]platformstate.OperationRecord{},
	}
	snap := &fleetSnapshot{
		now:         now,
		target:      &ResolvedGatewayRelease{Payload: livePayload},
		users:       map[string]platformstate.PlatformUserRecord{owner: user},
		runtimes:    map[string]*platformstate.FleetRegistryRecord{root.GatewayID: &rt},
		sleepStates: map[string]*platformstate.GatewaySleepState{root.GatewayID: currentSS},
		releases: map[string]map[int]platformstate.GatewayRelease{
			root.GatewayID: {liveRel: {GatewayID: root.GatewayID, Release: liveRel, Payload: livePayload, PayloadHash: helm.CanonicalFingerprint(livePayload)}},
		},
	}
	if d := snap.assessment(root, w); d.State != "sleeping-current" {
		t.Fatalf("assessment for current sleeping gateway = %+v, want sleeping-current", d)
	}

	snap.target = &ResolvedGatewayRelease{Payload: newerPayload}
	if d := snap.assessment(root, w); d.State != "sleeping-behind" {
		t.Fatalf("assessment for outdated sleeping gateway = %+v, want sleeping-behind", d)
	}
}
