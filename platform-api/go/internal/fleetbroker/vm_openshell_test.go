package fleetbroker

import (
	"strings"
	"testing"
	"time"
)

func TestVmRuntimeOpenShellObservation(t *testing.T) {
	s, b := snapshotFixture()
	b.PodName, b.PodUID = "octogee-gateway-gw1-vm-123", "123"
	d := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000) }}
	rt := s.fleet["gw1"]
	mode := "gce-vm"
	rt.Runtime = &mode
	rt.VM = map[string]any{"instanceId": "123"}
	rt.Lifecycle = "serving"
	s.bundle = map[string]any{"gatewayId": "gw1", "version": "v1", "revision": "5", "openshell": map[string]any{}}
	const base = `{"images":{"containers":[{"name":"gateway","running":true,"imageReference":"repo:latest","digests":[]},{"name":"gateway-edge","running":true,"imageReference":"edge:latest","digests":[]}]`
	const sample = base + `,"openShell":{"bundleVersion":"v1","available":true,"enabled":true,"ready":true}}}`
	postFleet(t, d, b, "/vm-runtime", sample, 200)
	if asObject(rt.VMImages["openShell"])["ready"] != true {
		t.Fatal("missing OpenShell acknowledgement")
	}
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, `"ready":true`, `"ready":false`, 1), 200)
	if asObject(rt.VMImages["openShell"])["ready"] != false {
		t.Fatal("failure throttled")
	}
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, `"ready":true`, `"ready":"yes"`, 1), 400)
	postFleet(t, d, b, "/vm-runtime", sample, 200)
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, "v1", "v0", 1), 200)
	if rt.VMImages["openShell"] != nil {
		t.Fatal("stale acknowledgement retained")
	}
	postFleet(t, d, b, "/vm-runtime", sample, 200)
	postFleet(t, d, b, "/vm-runtime", base+"}}", 200)
	if rt.VMImages["openShell"] != nil {
		t.Fatal("legacy report retained acknowledgement")
	}
}

func TestVmRuntimeInitFailureObservation(t *testing.T) {
	s, b := snapshotFixture()
	b.PodName, b.PodUID = "octogee-gateway-gw1-vm-123", "123"
	d := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000) }}
	rt := s.fleet["gw1"]
	mode := "gce-vm"
	rt.Runtime = &mode
	rt.VM = map[string]any{"instanceId": "123"}
	rt.Lifecycle = "serving"
	s.bundle = map[string]any{"gatewayId": "gw1", "version": "v1", "revision": "5", "renderedAt": 900}
	const base = `{"images":{"containers":[{"name":"gateway","running":false,"imageReference":"","digests":[]},{"name":"gateway-edge","running":false,"imageReference":"","digests":[]}]`
	const sample = base + `,"initFailure":{"bundleVersion":"v1","renderedAt":900,"failures":4,"error":"exited 1: Bearer abcdefghijklmnop refused"}}}`
	postFleet(t, d, b, "/vm-runtime", sample, 200)
	failure := asObject(rt.VMImages["initFailure"])
	if text, _ := failure["error"].(string); !sameInt(failure["failures"], 4) || !strings.HasPrefix(text, "exited 1: ") || strings.Contains(text, "abcdefghijklmnop") {
		t.Fatalf("unexpected init failure: %v", failure)
	}
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, `"failures":4`, `"failures":5`, 1), 200)
	if !sameInt(asObject(rt.VMImages["initFailure"])["failures"], 5) {
		t.Fatal("repeated failure throttled")
	}
	for _, bad := range []string{`"failures":0`, `"failures":"5"`} {
		postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, `"failures":4`, bad, 1), 400)
	}
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, "exited 1", strings.Repeat("x", 2048), 1), 400)
	postFleet(t, d, b, "/vm-runtime", strings.Replace(sample, "900", "800", 1), 200)
	if rt.VMImages["initFailure"] != nil {
		t.Fatal("failure of an earlier bundle retained")
	}
	postFleet(t, d, b, "/vm-runtime", sample, 200)
	postFleet(t, d, b, "/vm-runtime", base+"}}", 200)
	if rt.VMImages["initFailure"] != nil {
		t.Fatal("failure retained after a clean report")
	}
}
