package adminapi

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestClosingIsolatedClusterGateway(t *testing.T) {
	uid := "u-closing"
	cluster := "cluster"
	gceVM := "gce-vm"
	root := &platformstate.GatewayRoot{
		GatewayID:    "warmb-s-1",
		GatewayClass: "isolated",
		OwnerUID:     &uid,
	}
	rtCluster := &platformstate.FleetRegistryRecord{GatewayID: "warmb-s-1", Runtime: &cluster}
	rtVM := &platformstate.FleetRegistryRecord{GatewayID: "warmb-s-1", Runtime: &gceVM}
	ownerScheduled := &platformstate.PlatformUserRecord{
		UID:              uid,
		AccountLifecycle: &platformstate.AccountLifecycle{Status: "deletion_scheduled"},
	}
	ownerErasing := &platformstate.PlatformUserRecord{
		UID:              uid,
		AccountLifecycle: &platformstate.AccountLifecycle{Status: "erasing"},
	}
	ownerActive := &platformstate.PlatformUserRecord{
		UID:              uid,
		AccountLifecycle: &platformstate.AccountLifecycle{Status: "active"},
	}

	if !ClosingIsolatedClusterGateway(root, rtCluster, ownerScheduled, "account-lifecycle", "account-lifecycle") {
		t.Fatal("expected closing isolated cluster gateway with deletion_scheduled owner to be allowed")
	}
	if !ClosingIsolatedClusterGateway(root, nil, ownerErasing, "account-lifecycle", "account-lifecycle") {
		t.Fatal("expected closing isolated cluster gateway with nil registry and erasing owner to be allowed")
	}
	if ClosingIsolatedClusterGateway(root, rtVM, ownerScheduled, "account-lifecycle", "account-lifecycle") {
		t.Fatal("gce-vm gateway must not bypass computer-stop retirement checks")
	}
	if ClosingIsolatedClusterGateway(root, rtCluster, ownerActive, "account-lifecycle", "account-lifecycle") {
		t.Fatal("active account must not bypass convergence/heartbeat checks")
	}
	if ClosingIsolatedClusterGateway(root, rtCluster, ownerScheduled, "operator-1", "account-lifecycle") {
		t.Fatal("non-account-lifecycle actor must not bypass convergence/heartbeat checks")
	}
	if ClosingIsolatedClusterGateway(root, rtCluster, ownerScheduled, "account-lifecycle", "operator") {
		t.Fatal("non-account-lifecycle source must not bypass convergence/heartbeat checks")
	}
	if ClosingIsolatedClusterGateway(root, rtCluster, nil, "account-lifecycle", "account-lifecycle") {
		t.Fatal("nil owner must not bypass convergence/heartbeat checks")
	}
	otherOwner := *ownerScheduled
	otherOwner.UID = "u-other"
	if ClosingIsolatedClusterGateway(root, rtCluster, &otherOwner, "account-lifecycle", "account-lifecycle") {
		t.Fatal("mismatched owner UID must not bypass convergence/heartbeat checks")
	}
	shared := *root
	shared.GatewayClass = "shared"
	if ClosingIsolatedClusterGateway(&shared, rtCluster, ownerScheduled, "account-lifecycle", "account-lifecycle") {
		t.Fatal("shared gateway must not bypass convergence/heartbeat checks")
	}
}
