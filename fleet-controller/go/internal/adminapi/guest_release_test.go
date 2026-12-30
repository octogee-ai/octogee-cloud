package adminapi

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRetainedGuestRequiresCurrentBootAndBothImageDigests(t *testing.T) {
	kind := "gce-vm"
	rel := 2
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	sha := strings.Repeat("b", 40)
	base := "registry/project/repo/"
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": base + name, "imageTag": tag}
	}
	payload := image("octogee-gateway")
	payload["openclawSourceSha"] = sha
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": base + repo + ":" + tag, "digests": []any{base + repo + "@sha256:" + strings.Repeat("1", 64)}}
	}
	gateway, edge := container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")
	root := platformstate.GatewayRoot{GatewayID: "g", GatewayClass: "isolated", DesiredStatus: "paused", LiveRelease: &rel, DesiredRelease: rel}
	rt := &platformstate.FleetRegistryRecord{Release: rel, Runtime: &kind, VM: map[string]any{"status": "SUSPENDED", "instanceId": "v", "startedAt": 11}, VMImages: map[string]any{"instanceId": "v", "observedAt": 12, "containers": []any{gateway, edge}}}
	valid := func() bool { return GuestInstalled(root, rt, payload, 100) }
	if !valid() {
		t.Fatal("retained guest not installed")
	}
	rt.VMImages["observedAt"] = 10
	if valid() {
		t.Fatal("old boot was accepted")
	}
	rt.VMImages["observedAt"] = 12
	edge["digests"] = []any{"registry/project/previous/gateway-edge@sha256:" + strings.Repeat("1", 64)}
	if !valid() {
		t.Fatal("identical image first pulled from another repository was rejected")
	}
	edge["digests"] = []any{base + "gateway-edge@sha256:" + strings.Repeat("2", 64)}
	if valid() {
		t.Fatal("different image digest was accepted")
	}
	edge["digests"] = []any{}
	if valid() {
		t.Fatal("missing digest was accepted")
	}
	rt.VMImages["containers"] = []any{gateway, gateway}
	if valid() {
		t.Fatal("missing edge was accepted")
	}
	rt.VMImages["containers"] = []any{gateway, container("gateway-edge", "gateway-edge")}
	root.DesiredStatus = "running"
	rt.VM["status"] = "RUNNING"
	if valid() {
		t.Fatal("no recent heartbeat")
	}
	rt.Lifecycle = "serving"
	rt.OpenClawHealthyBuild = sha
	rt.Heartbeat = map[string]any{"status": "ready", "lastHeartbeatAt": 99}
	if !valid() {
		t.Fatal("healthy active guest not recognized")
	}
}
