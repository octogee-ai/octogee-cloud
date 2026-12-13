package adminapi

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"testing"
	"time"
)

func TestFleetCLIPlacement(t *testing.T) {
	slug, uid, id := "alice", "u-alice", "shared-green"
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running"}
	rt := platformstate.FleetRegistryRecord{GatewayID: id, Heartbeat: map[string]any{"lastHeartbeatAt": float64(1), "version": "1234-build", "mountedCustomers": []any{slug}, "status": "ready"}}
	u := platformstate.PlatformUserRecord{UID: uid, Slug: &slug, Admitted: true, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "stale"}}
	row := platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, State: "serving", Epoch: 3}
	view := placementView([]platformstate.GatewayRoot{root}, []platformstate.FleetRegistryRecord{rt}, []platformstate.PlatformUserRecord{u}, []platformstate.GatewayAssignment{row}, nil, nil, nil, time.UnixMilli(100))
	user := view["users"].([]map[string]any)[0]
	if user["id"] != uid || user["name"] != &slug || user["assignedGatewayId"] != id || user["mountedGatewayId"] != id || user["driftState"] != "healthy" || user["rosterEpoch"] != 3 {
		t.Fatal(user)
	}
	for _, tc := range []struct {
		desired, want string
		at            int64
	}{{"running", "ready", 2}, {"running", "unreachable", 180002}, {"paused", "paused", 180002}, {"retired", "retired", 3}} {
		root.DesiredStatus = tc.desired
		status, tag, _, mounts := gatewayTelemetry(root, rt, tc.at)
		if status != tc.want || tag != "1234-build" || len(mounts) != 1 {
			t.Fatal(tc, status, tag, mounts)
		}
	}
}
