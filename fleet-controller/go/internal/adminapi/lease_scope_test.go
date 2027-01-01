package adminapi

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestIsolatedRebuildSourceLease(t *testing.T) {
	const id = "gw-test-live"
	uid, rt := "fixture", "gce-vm"
	for _, tc := range []struct {
		name, state, key string
		gen              int
		back, ok         bool
	}{
		{"active", "active", "operator-a", 1, false, true},
		{"absent", "", "", 0, false, true},
		{"parked on another allocation", "parked", "automatic", 1, false, false},
		{"failed generation", "failed", "operator-a", 2, false, false},
		{"requested return", "parked", "operator-a", 1, true, false},
		{"same parked", "parked", "operator-a", 1, false, true},
		{"same failed", "failed", "operator-a", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &platformstate.PlatformUserRecord{UID: uid, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: id}}
			if tc.state != "" {
				u.ActivationLease = map[string]any{"leaseId": tc.key, "status": tc.state, "generation": tc.gen, "targetGatewayId": id}
			}
			if tc.back {
				u.ActivationLease["returnRequestedAt"] = int64(15)
			}
			root := &platformstate.GatewayRoot{GatewayID: id, OwnerUID: &uid, GatewayClass: "isolated", Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "operator-a", Generation: 1}}
			owner := rebuildOwner{user: u, source: root, assignment: platformstate.GatewayAssignment{UID: uid, GatewayID: id, State: "serving"}, runtime: &platformstate.FleetRegistryRecord{Runtime: &rt, VM: map[string]any{"status": "RUNNING", "instanceId": "123"}}}
			got, err := owner.sourceIdentity(t.Context(), nil, 20)
			if (err == nil) != tc.ok || tc.ok && got["sourceInstanceId"] != "123" {
				t.Fatalf("admission returned %v, %v", got, err)
			}
		})
	}
}
