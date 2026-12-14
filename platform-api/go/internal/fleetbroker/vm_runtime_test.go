package fleetbroker

import (
	"strings"
	"testing"
	"time"
)

func TestOpenClawBoot(t *testing.T) {
	s, b := snapshotFixture()
	d := FleetDeps{Store: s}
	build := strings.Repeat("a", 40)
	body := `{"revisionId":"gw1","releaseKey":"release-1","openclawBuild":"` + build + `"}`
	claim := postFleet(t, d, b, "/openclaw-boot/claim", body, 200)
	if claim["action"] != "start" {
		t.Errorf("wrong claim %#v", claim)
	}
	for _, invalid := range []string{strings.Replace(body, "gw1", "gw2", 1), strings.Replace(body, "release-1", "", 1), strings.Replace(body, build, "bad", 1)} {
		postFleet(t, d, b, "/openclaw-boot/healthy", invalid, 403)
	}
	if s.fleet["gw1"].OpenClawHealthyBuild != nil {
		t.Error("invalid boot persisted")
	}
	postFleet(t, d, b, "/openclaw-boot/healthy", body, 204)
	if s.fleet["gw1"].OpenClawHealthyBuild != build {
		t.Error("missing healthy build")
	}
	s.roots["gw1"].RuntimeRestartFence = map[string]any{"kind": "source-recovery"}
	postFleet(t, d, b, "/openclaw-boot/healthy", body, 409)
	delete(s.fleet, "gw1")
	postFleet(t, d, b, "/openclaw-boot/claim", body, 409)
}

func TestVmRuntimeObservations(t *testing.T) {
	s, b := snapshotFixture()
	b.PodName, b.PodUID = "octogee-gateway-gw1-vm-123", "123"
	d := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000) }}
	rt := s.fleet["gw1"]
	mode := "gce-vm"
	rt.Runtime = &mode
	rt.VM = map[string]any{"instanceId": "123"}
	rt.Lifecycle = "provisioning"
	rt.VMHome = map[string]any{"checkpointRequestedAt": 100, "lastCheckpoint": map[string]any{"completedAt": 200}}
	postFleet(t, d, b, "/vm-runtime", "{}", 404)
	s.bundle = map[string]any{"gatewayId": "gw1", "version": "v1", "revision": "5"}
	body := `{"images":{"containers":[{"name":"gateway","running":true,"imageReference":"repo:latest","digests":["repo@sha256:` + strings.Repeat("a", 64) + `"]},{"name":"gateway-edge","running":false,"imageReference":"","digests":[]}]},"disk":{"sizeBytes":100,"freeBytes":90},"preempted":true,"bootRecovery":{"currentPointId":null,"ready":true,"retainedPoints":0,"freeBytes":90,"bundleVersion":"v1"}}`
	for _, bad := range []string{strings.Replace(body, "gateway-edge", "gateway", 1), strings.Replace(body, "repo@sha256:", "bad:", 1), strings.Replace(body, "100", "0", 1)} {
		postFleet(t, d, b, "/vm-runtime", bad, 400)
	}
	output := postFleet(t, d, b, "/vm-runtime", body, 200)
	if asObject(output["bundle"])["version"] != "v1" || asObject(output["bundle"])["revision"] != nil || asObject(output["homeCheckpoint"])["completedAt"] != nil {
		t.Errorf("runtime mismatch: %v", output)
	}
	for _, report := range []map[string]any{rt.VMImages, rt.VMPreemption, rt.VMBootRecovery, rt.VMDisk} {
		if report["instanceId"] != "123" {
			t.Errorf("report mismatch: %#v", report)
		}
	}
	if len(rt.VMImages["containers"].([]any)) != 2 {
		t.Fatal("missing images")
	}
	cursor := VmCheckpointCursor(rt, "123")
	rt.VMHome["checkpointAcknowledgedAt"] = 300
	rt.VMImages = map[string]any{"instanceId": "123", "observedAt": 2000}
	postFleet(t, d, b, "/vm-runtime", body, 200)
	if rt.VMImages["observedAt"] != 2000 || VmCheckpointCursor(rt, "123") == cursor {
		t.Error("stale observation or cursor")
	}
	output = postFleet(t, d, b, "/vm-runtime", `{"checkScheduledHomeCheckpoint":true}`, 200)
	signal := asObject(output["homeCheckpoint"])
	if signal["deferScheduled"] != true || signal["completedAt"] != float64(200) {
		t.Errorf("checkpoint signal %v", signal)
	}
	rt.VMHome["restoreCheckpoint"] = map[string]any{}
	postFleet(t, d, b, "/vm-runtime", "{}", 409)
	rt.VM["instanceId"] = "456"
	postFleet(t, d, b, "/vm-runtime", body, 403)
}
