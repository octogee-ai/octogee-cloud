package publicroutes

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"testing"
	"time"
)

func controlTestRegistry(gwID string, now int64) platformstate.FleetRegistryRecord {
	return platformstate.FleetRegistryRecord{GatewayID: gwID, Release: 1, Lifecycle: "serving", Heartbeat: map[string]any{
		"status": "ready", "lastHeartbeatAt": now, "version": "abcdef1",
		"configStatus": map[string]any{
			"runtimeReady": true, "runtimeHealth": "healthy", "runtimeHealthCheckedAt": now, "observedAt": now,
			"dashboardControlObservedAt": now, "dashboardControlState": "ready",
			"dashboardControlProtocol": map[string]any{"protocol": "openclaw-dashboard-bridge", "version": 1},
		},
	}}
}

func TestControlReadinessDuringRoll(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	s := newFakePublicStore()
	live := 1
	root := &platformstate.GatewayRoot{GatewayID: "gw1", GatewayClass: "isolated", DesiredStatus: "running", LiveRelease: &live, DesiredRelease: 2}
	s.releases["gw1"] = []platformstate.GatewayRelease{{GatewayID: "gw1", Release: 1, Payload: map[string]any{"profileImages": map[string]any{"isolated": map[string]any{"imageTag": "abcdef1@sha256:123"}}}}}
	s.registry["gw1"] = controlTestRegistry("gw1", now.UnixMilli())
	check := func(want bool) {
		t.Helper()
		got, err := ControlServing(context.Background(), s, root, now, true)
		if err != nil || got != want {
			t.Fatalf("ready=%v want %v err %v", got, want, err)
		}
	}
	check(true)
	root.RuntimeRestartFence = map[string]any{}
	check(false)
	root.RuntimeRestartFence = nil
	s.registry["gw1"].Heartbeat["version"] = "abcdef2"
	check(false)
	root.DesiredRelease = 1
	check(true)
	for age, ready := range map[int64]bool{15000: true, 15001: false, -5000: true, -5001: false} {
		s.registry["gw1"] = controlTestRegistry("gw1", now.UnixMilli()-age)
		check(ready)
	}
	s.registry["gw1"] = controlTestRegistry("gw1", now.UnixMilli())
	delete(s.registry["gw1"].Heartbeat, "configStatus")
	check(false)
}
