package migration

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestReboundRequestedLease(t *testing.T) {
	base := platformstate.PlatformUserRecord{
		ActivationLease: platformstate.UserActivationLease{
			"status":                "requested",
			"leaseId":               "lease-1",
			"generation":            float64(3),
			"sourceGatewayId":       "shared-old",
			"sourceAssignmentEpoch": float64(7),
			"targetGatewayId":       nil,
			"entitlementTier":       "builder-m",
			"sizingTier":            "m",
		},
	}
	next, fence, ok := ReboundRequestedLease(base, "shared-old", "shared-new", 7, 8)
	if !ok {
		t.Fatal("expected requested lease to rebind on Shared-to-Shared cutover")
	}
	if next["sourceGatewayId"] != "shared-new" || next["sourceAssignmentEpoch"] != 8 || next["status"] != "requested" || next["targetGatewayId"] != nil || next["leaseId"] != "lease-1" || next["generation"] != float64(3) {
		t.Fatalf("unexpected rebound lease: %#v", next)
	}
	if base.ActivationLease["sourceGatewayId"] != "shared-old" || base.ActivationLease["sourceAssignmentEpoch"] != float64(7) {
		t.Fatal("ReboundRequestedLease mutated caller lease map")
	}
	if !fence.HasLeaseID || fence.LeaseID == nil || *fence.LeaseID != "lease-1" || !fence.HasGeneration || fence.Generation == nil || *fence.Generation != 3 || len(fence.Statuses) != 1 || fence.Statuses[0] != "requested" {
		t.Fatalf("unexpected lease fence: %#v", fence)
	}

	for _, tc := range []struct {
		name string
		key  string
		val  any
	}{
		{"parked status", "status", "parked"},
		{"failed status", "status", "failed"},
		{"target already set", "targetGatewayId", "builder-1"},
		{"different source gateway", "sourceGatewayId", "shared-other"},
		{"different source epoch", "sourceAssignmentEpoch", float64(6)},
		{"missing leaseId", "leaseId", ""},
		{"zero generation", "generation", float64(0)},
	} {
		u := platformstate.PlatformUserRecord{ActivationLease: platformstate.UserActivationLease{}}
		for k, v := range base.ActivationLease {
			u.ActivationLease[k] = v
		}
		u.ActivationLease[tc.key] = tc.val
		if _, _, got := ReboundRequestedLease(u, "shared-old", "shared-new", 7, 8); got {
			t.Fatalf("%s: expected false, got true", tc.name)
		}
	}

	// Verify integer (int / int64) epoch 0 and generation work identically to float64.
	intLease := platformstate.PlatformUserRecord{
		ActivationLease: platformstate.UserActivationLease{
			"status":                "requested",
			"leaseId":               "lease-zero",
			"generation":            int64(1),
			"sourceGatewayId":       "shared-old",
			"sourceAssignmentEpoch": 0,
			"targetGatewayId":       nil,
		},
	}
	nextZero, fenceZero, ok := ReboundRequestedLease(intLease, "shared-old", "shared-new", 0, 1)
	if !ok || nextZero["sourceGatewayId"] != "shared-new" || nextZero["sourceAssignmentEpoch"] != 1 || fenceZero.Generation == nil || *fenceZero.Generation != 1 {
		t.Fatalf("expected int epoch 0 lease to rebind, got ok=%v next=%#v fence=%#v", ok, nextZero, fenceZero)
	}
	if !SharedLeaseAllowsSharedMove(intLease.ActivationLease, "shared-old", 0) {
		t.Fatal("expected targetless requested lease with epoch 0 to be allowed")
	}
	if SharedLeaseAllowsSharedMove(intLease.ActivationLease, "shared-old", 1) {
		t.Fatal("expected epoch mismatch to be rejected")
	}
	// Legacy requested lease omitting sourceGatewayId/sourceAssignmentEpoch remains allowed when targetless.
	if !SharedLeaseAllowsSharedMove(platformstate.UserActivationLease{"status": "requested", "leaseId": "legacy", "generation": 1}, "shared-old", 4) {
		t.Fatal("expected legacy targetless requested lease without source fields to be allowed")
	}
	if SharedLeaseAllowsSharedMove(platformstate.UserActivationLease{"status": "requested", "leaseId": "targeted", "generation": 1, "targetGatewayId": "builder-1"}, "shared-old", 4) {
		t.Fatal("expected requested lease with targetGatewayId set to be rejected")
	}
}
