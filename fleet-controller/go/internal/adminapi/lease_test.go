package adminapi

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRetainedLeaseReturnRequiresCurrentOwner(t *testing.T) {
	id := "vm-a"
	uid := "u"
	user := &platformstate.PlatformUserRecord{UID: uid, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: id}, ActivationLease: platformstate.UserActivationLease{"leaseId": "lease", "generation": float64(2), "status": "active", "targetGatewayId": id}}
	root := &platformstate.GatewayRoot{GatewayID: id, GatewayClass: "isolated", OwnerUID: &uid, Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "lease", Generation: 2}}
	assignment := &platformstate.GatewayAssignment{GatewayID: id, UID: uid, State: "serving"}
	valid := func() bool { return leaseOwned(user, root, assignment, "lease", 2) }
	if !valid() {
		t.Fatal("serving lease rejected")
	}
	if leaseOwned(user, root, assignment, "lease", 1) {
		t.Fatal("stale generation admitted")
	}
	assignment.State = "quiescing"
	if valid() {
		t.Fatal("draining lease admitted")
	}
	assignment.State = "serving"
	root.Allocation.ClaimedByUID = "other"
	if valid() {
		t.Fatal("other owner admitted")
	}
	root.Allocation.ClaimedByUID = uid
	root.RetirementClaim = map[string]any{}
	if valid() {
		t.Fatal("retiring gateway admitted")
	}
}
