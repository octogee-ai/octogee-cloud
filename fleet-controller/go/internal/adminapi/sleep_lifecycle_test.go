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

func TestInvalidateSnapshotOnReleaseChangeDecision(t *testing.T) {
	snapRef := "ps-gw-1"
	snapRel := int64(2)

	// No sleep row, matching release, or awake without snapshot must be pure
	// no-ops (verified with a nil-session Store that would panic on any DB call).
	noDB := &platformstate.Store{SleepState: &platformstate.SleepStateRepo{}}
	for _, tc := range []struct {
		name string
		ss   *platformstate.GatewaySleepState
		rel  int
		want bool
	}{
		{name: "nil sleep state", ss: nil, rel: 2, want: false},
		{name: "matching snapshot release", ss: &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateSleeping, SnapshotRef: &snapRef, SnapshotRelease: &snapRel}, rel: 2, want: false},
		{name: "awake without snapshot", ss: &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateAwake}, rel: 3, want: false},
		{name: "sleeping with stale snapshot release", ss: &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateSleeping, SnapshotRef: &snapRef, SnapshotRelease: &snapRel}, rel: 3, want: true},
		{name: "sleeping without snapshot ref", ss: &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateSleeping}, rel: 3, want: true},
		{name: "awake with lingering snapshot ref", ss: &platformstate.GatewaySleepState{SleepState: platformstate.SleepStateAwake, SnapshotRef: &snapRef, SnapshotRelease: &snapRel}, rel: 3, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldInvalidateSnapshotOnReleaseChange(tc.ss, tc.rel); got != tc.want {
				t.Fatalf("shouldInvalidateSnapshotOnReleaseChange = %v, want %v", got, tc.want)
			}
			if !tc.want {
				if err := invalidateSnapshotOnReleaseChange(t.Context(), noDB, "gw-1", tc.ss, tc.rel, 1000); err != nil {
					t.Fatalf("invalidateSnapshotOnReleaseChange no-op returned error: %v", err)
				}
			}
		})
	}
}

func TestPostgresGatewayReleaseMutationsInvalidateSleepingSnapshotWithoutReadAfterWrite(t *testing.T) {
	p := newGatewayReleasePort(t)
	ctx := t.Context()
	p.user("uid-sleep-rel", "sleeprel", "", nil)
	p.isolated("builder-sleep-rel", "uid-sleep-rel", "sleeprel", nil)
	p.release("builder-sleep-rel", 1, "abc1234")
	p.appendRelease("builder-sleep-rel", 1, "deadbee")

	putToSleep := func(snapRef string, snapRelease int64) {
		t.Helper()
		_, err := p.db.SleepState.EnsureAwake(ctx, "builder-sleep-rel", platformstate.SleepDriverGKEPodSnapshot, "http://10.4.0.10:3001", 1000)
		p.check(err)
		epoch, err := p.db.SleepState.BeginSleepPrep(ctx, "builder-sleep-rel", "leader-1", 2000, 3000)
		p.check(err)
		p.check(p.db.SleepState.CommitSleeping(ctx, "builder-sleep-rel", epoch, snapRef, "sha256:snap", snapRelease, nil, map[string]string{"ch-1": "post-9"}, 2500))
	}

	// 1. PATCH desiredRelease to a release different from snapshot_release invalidates snapshot without read-after-write.
	putToSleep("ps-rel-2", 2)
	status, body := p.call("PATCH", "/gateways/builder-sleep-rel", `{"desiredRelease":1}`)
	if status != 202 {
		t.Fatalf("PATCH desiredRelease=1: status=%d body=%v", status, body)
	}
	ss, err := p.db.SleepState.Get(ctx, "builder-sleep-rel")
	p.check(err)
	if ss == nil || ss.SleepState != platformstate.SleepStateSleeping || ss.WakeMode != platformstate.WakeModeColdUpgrade || ss.SnapshotRef != nil || ss.LastSeenPosts["ch-1"] != "post-9" {
		t.Fatalf("sleep state after PATCH release change = %+v", ss)
	}

	// 2. POST /deploy appends release 3 and invalidates sleeping snapshot without read-after-write.
	epoch, err := p.db.SleepState.BeginWake(ctx, "builder-sleep-rel", "leader-1", 4000, 5000)
	p.check(err)
	p.check(p.db.SleepState.CommitAwake(ctx, "builder-sleep-rel", epoch, "http://10.4.0.11:3001", 4500))
	putToSleep("ps-rel-1", 1)

	status, body = p.call("POST", "/gateways/builder-sleep-rel/deploy", `{"sourceSha":"`+strings.Repeat("b", 40)+`"}`)
	if status != 202 || body["release"] != float64(3) {
		t.Fatalf("POST deploy: status=%d body=%v", status, body)
	}
	ss, err = p.db.SleepState.Get(ctx, "builder-sleep-rel")
	p.check(err)
	if ss == nil || ss.WakeMode != platformstate.WakeModeColdUpgrade || ss.SnapshotRef != nil {
		t.Fatalf("sleep state after deploy = %+v", ss)
	}

	// 3. POST /releases/1/rollback appends release 4 and invalidates sleeping snapshot without read-after-write.
	epoch, err = p.db.SleepState.BeginWake(ctx, "builder-sleep-rel", "leader-1", 6000, 7000)
	p.check(err)
	p.check(p.db.SleepState.CommitAwake(ctx, "builder-sleep-rel", epoch, "http://10.4.0.12:3001", 6500))
	putToSleep("ps-rel-3", 3)

	status, body = p.call("POST", "/gateways/builder-sleep-rel/releases/1/rollback", `{}`)
	if status != 202 || body["release"] != float64(4) {
		t.Fatalf("POST rollback: status=%d body=%v", status, body)
	}
	ss, err = p.db.SleepState.Get(ctx, "builder-sleep-rel")
	p.check(err)
	if ss == nil || ss.WakeMode != platformstate.WakeModeColdUpgrade || ss.SnapshotRef != nil {
		t.Fatalf("sleep state after rollback = %+v", ss)
	}
}
