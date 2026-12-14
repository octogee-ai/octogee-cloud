package controller

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"testing"
)

func TestExpiredServingSharedHeartbeat(t *testing.T) {
	const at int64 = 1800000000000
	const now = at + surge.GatewayUnreachableAfterMs + 1
	live := 3
	root := platformstate.GatewayRoot{GatewayID: "gw", GatewayClass: "shared", DesiredStatus: "running", LiveRelease: &live, DesiredRelease: live}
	rt := platformstate.FleetRegistryRecord{GatewayID: "gw", Lifecycle: "serving", Release: live, Heartbeat: map[string]any{"lastHeartbeatAt": float64(at)}}
	if expiredServingSharedHeartbeat(root, &rt, now) != at || expiredServingSharedHeartbeat(root, &rt, now-1) != 0 {
		t.Fatal("heartbeat expiry boundary")
	}
	root.DesiredStatus = "draining"
	if expiredServingSharedHeartbeat(root, &rt, now) != at {
		t.Fatal("draining must recover its serving roster")
	}
	for _, change := range []func(*platformstate.GatewayRoot, *platformstate.FleetRegistryRecord){
		func(r *platformstate.GatewayRoot, _ *platformstate.FleetRegistryRecord) { r.LiveRelease = nil },
		func(r *platformstate.GatewayRoot, f *platformstate.FleetRegistryRecord) {
			r.DesiredRelease++
			f.Release++
		},
		func(r *platformstate.GatewayRoot, _ *platformstate.FleetRegistryRecord) { r.DesiredStatus = "stopped" },
		func(r *platformstate.GatewayRoot, _ *platformstate.FleetRegistryRecord) { r.GatewayClass = "isolated" },
		func(_ *platformstate.GatewayRoot, f *platformstate.FleetRegistryRecord) { f.Heartbeat = nil },
		func(_ *platformstate.GatewayRoot, f *platformstate.FleetRegistryRecord) { f.Lifecycle = "provisioning" },
		func(_ *platformstate.GatewayRoot, f *platformstate.FleetRegistryRecord) { f.Release-- },
	} {
		r, f := root, rt
		change(&r, &f)
		if expiredServingSharedHeartbeat(r, &f, now) != 0 {
			t.Fatal("stale or unproven authority")
		}
	}
}
