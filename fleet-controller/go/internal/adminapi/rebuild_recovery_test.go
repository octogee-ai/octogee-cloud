package adminapi

import (
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestAdminAPIHeldCandidateAndRollbackRecoveryGuards(t *testing.T) {
	uid, slug := "u-cand-1", "candslug"
	gw := "candslug-m-d1654314"
	kind := "gce-vm"
	const now int64 = 10_000_000

	root := platformstate.GatewayRoot{
		GatewayID:      gw,
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		CreatedAt:      now - 60_000,
		OwnerUID:       &uid,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease-1", Generation: 2, ClaimedByUID: uid},
	}
	sample := map[string]any{
		"instanceId":     "42",
		"bundleVersion":  "unavailable",
		"ready":          false,
		"observedAt":     float64(100),
		"currentPointId": "boot-" + strings.Repeat("a", 32),
		"retainedPoints": float64(1),
		"freeBytes":      float64(49 << 30),
	}
	baseRecord := func() *platformstate.FleetRegistryRecord {
		return &platformstate.FleetRegistryRecord{
			GatewayID:  gw,
			Runtime:    &kind,
			Release:    1,
			Lifecycle:  "provisioning",
			VM:         map[string]any{"instanceId": "42", "startedAt": 80, "status": "RUNNING"},
			VMInstance: map[string]any{"ownerUid": uid, "builderSlug": slug, "replicas": 1},
			VMHome: map[string]any{
				"durableRebuildCandidate": map[string]any{
					"phase":                 "preparing",
					"uid":                   uid,
					"sourceGatewayId":       "src-gw",
					"sourceAssignmentEpoch": float64(3),
					"instanceId":            "42",
				},
			},
			VMBootRecovery: maps.Clone(sample),
		}
	}

	rt := baseRecord()
	if rebuildCandidateRuntimeBlocked(root, rt, now) {
		t.Fatal("held preparing candidate with valid unavailable sample was blocked")
	}
	if rollbackGuestRecoveryBlocked("target", rt) {
		t.Fatal("rollback target guest with valid held unavailable sample was blocked")
	}
	if !rollbackGuestRecoveryBlocked("source", rt) {
		t.Fatal("rollback source guest must stay blocked on unavailable boot recovery sample")
	}

	for name, mutate := range map[string]func(*platformstate.FleetRegistryRecord){
		"nil vmInstance": func(r *platformstate.FleetRegistryRecord) {
			r.VMInstance = nil
		},
		"promoted phase": func(r *platformstate.FleetRegistryRecord) {
			r.VMHome["durableRebuildCandidate"].(map[string]any)["phase"] = "promoted"
		},
		"wrong bundleVersion": func(r *platformstate.FleetRegistryRecord) {
			r.VMBootRecovery["bundleVersion"] = "installed"
		},
		"serving lifecycle": func(r *platformstate.FleetRegistryRecord) {
			r.Lifecycle = "serving"
		},
	} {
		bad := baseRecord()
		mutate(bad)
		if !rebuildCandidateRuntimeBlocked(root, bad, now) {
			t.Errorf("%s: rebuildCandidateRuntimeBlocked accepted invalid record", name)
		}
		if _, err := RebuildCandidateOwner(t.Context(), nil, root, bad, now); err == nil {
			t.Errorf("%s: RebuildCandidateOwner unexpectedly succeeded", name)
		}
		if !rollbackGuestRecoveryBlocked("target", bad) {
			t.Errorf("%s: rollbackGuestRecoveryBlocked(target) accepted invalid record", name)
		}
	}
}
