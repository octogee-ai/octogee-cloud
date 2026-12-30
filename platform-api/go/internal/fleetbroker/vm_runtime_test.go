package fleetbroker

import (
	"context"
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
	body := `{"images":{"containers":[{"name":"gateway","running":true,"imageReference":"repo:latest","digests":["repo@sha256:` + strings.Repeat("a", 64) + `"]},{"name":"gateway-edge","running":false,"imageReference":"","digests":[]}]},"disk":{"sizeBytes":100,"freeBytes":90,"bootSizeBytes":50,"bootFreeBytes":4},"preempted":true,"bootRecovery":{"currentPointId":null,"ready":true,"retainedPoints":0,"freeBytes":90,"bundleVersion":"v1"}}`
	for _, bad := range []string{strings.Replace(body, "gateway-edge", "gateway", 1), strings.Replace(body, "repo@sha256:", "bad:", 1), strings.Replace(body, "100", "0", 1), strings.Replace(body, `"bootFreeBytes":4`, `"bootFreeBytes":51`, 1), strings.Replace(body, `"bootSizeBytes":50,`, "", 1)} {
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
	if rt.VMDisk["bootSizeBytes"] != int64(50) || rt.VMDisk["bootFreeBytes"] != int64(4) {
		t.Errorf("boot disk space was not recorded: %#v", rt.VMDisk)
	}
	// An agent from an older image reports the state disk alone.
	rt.VMDisk = nil
	postFleet(t, d, b, "/vm-runtime", `{"disk":{"sizeBytes":100,"freeBytes":90}}`, 200)
	if _, reported := rt.VMDisk["bootFreeBytes"]; rt.VMDisk["freeBytes"] != int64(90) || reported {
		t.Errorf("state disk report from an older agent: %#v", rt.VMDisk)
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

type patchCountingStore struct {
	*mockFleetStore
	patches int
}

func (s *patchCountingStore) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}

func (s *patchCountingStore) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}

func (s *patchCountingStore) PatchFleetRegistry(ctx context.Context, gwID string, patch map[string]any, rev string) error {
	s.patches++
	return s.mockFleetStore.PatchFleetRegistry(ctx, gwID, patch, rev)
}

func TestVmRuntimeThrottlesUnchangedServingReports(t *testing.T) {
	base, b := snapshotFixture()
	s := &patchCountingStore{mockFleetStore: base}
	b.PodName, b.PodUID = "octogee-gateway-gw1-vm-123", "123"
	nowMs := int64(10_000)
	d := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(nowMs) }}
	rt := s.fleet["gw1"]
	mode := "gce-vm"
	rt.Runtime = &mode
	rt.VM = map[string]any{"instanceId": "123"}
	rt.Lifecycle = "serving"
	s.bundle = map[string]any{"gatewayId": "gw1", "version": "v1", "revision": "5"}

	digest := "repo@sha256:" + strings.Repeat("a", 64)
	body := `{"images":{"containers":[{"name":"gateway","running":true,"imageReference":"repo:latest","digests":["` + digest + `"]},{"name":"gateway-edge","running":false,"imageReference":"","digests":[]}]},"disk":{"sizeBytes":100000000000,"freeBytes":50000000000},"bootRecovery":{"currentPointId":null,"ready":true,"retainedPoints":0,"freeBytes":50000000000,"bundleVersion":"v1"}}`

	postFleet(t, d, b, "/vm-runtime", body, 200)
	if s.patches != 1 {
		t.Fatalf("expected initial patch, got %d", s.patches)
	}

	nowMs += 30_000
	postFleet(t, d, b, "/vm-runtime", body, 200)
	if s.patches != 1 {
		t.Fatalf("expected unchanged serving report within throttle window to skip patch, got %d", s.patches)
	}

	nowMs += 60_000
	postFleet(t, d, b, "/vm-runtime", body, 200)
	if s.patches != 2 {
		t.Fatalf("expected vmImages heartbeat refresh at 90s, got %d", s.patches)
	}
	if rt.VMBootRecovery["observedAt"] != int64(10_000) {
		t.Fatalf("expected unchanged bootRecovery to stay throttled until 600s, got %v", rt.VMBootRecovery["observedAt"])
	}

	nowMs += 30_000
	changedBody := strings.Replace(body, `"running":false`, `"running":true`, 1)
	changedBody = strings.Replace(changedBody, `"imageReference":"","digests":[]`, `"imageReference":"repo:edge","digests":["`+digest+`"]`, 1)
	postFleet(t, d, b, "/vm-runtime", changedBody, 200)
	if s.patches != 3 {
		t.Fatalf("expected changed container state to patch immediately, got %d", s.patches)
	}

	nowMs += 5_000
	agentDigest := "repo@sha256:" + strings.Repeat("b", 64)
	withAgent := strings.Replace(changedBody, `"containers":[`, `"agent":{"name":"agent","running":true,"imageReference":"`+agentDigest+`","digests":["`+agentDigest+`"]},"containers":[`, 1)
	postFleet(t, d, b, "/vm-runtime", withAgent, 200)
	if s.patches != 4 {
		t.Fatalf("expected new agent image report to bypass throttle and patch immediately, got %d", s.patches)
	}
	if asObject(rt.VMImages["agent"])["imageReference"] != agentDigest {
		t.Fatalf("expected persisted agent image %q, got %#v", agentDigest, rt.VMImages["agent"])
	}
	badAgent := strings.Replace(withAgent, `"name":"agent"`, `"name":"other"`, 1)
	postFleet(t, d, b, "/vm-runtime", badAgent, 400)
}
