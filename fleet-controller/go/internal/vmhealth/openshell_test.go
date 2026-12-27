package vmhealth

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestOpenShellConvergence(t *testing.T) {
	mode := "gce-vm"
	rt := &platformstate.FleetRegistryRecord{Runtime: &mode, VM: map[string]any{"instanceId": "123", "startedAt": 10}, VMImages: map[string]any{"instanceId": "123", "observedAt": 40}}
	bundle := map[string]any{"version": "v2", "renderedAt": 30}
	if !OpenShellConverged(rt, bundle, 40) {
		t.Fatal("legacy VM blocked")
	}
	bundle["openshell"] = map[string]any{}
	if OpenShellConverged(rt, bundle, 40) {
		t.Fatal("missing acknowledgement")
	}
	report := map[string]any{"bundleVersion": "v2", "enabled": true, "ready": true, "available": true}
	rt.VMImages["openShell"] = report
	if !OpenShellConverged(rt, bundle, 40) {
		t.Fatal("fresh acknowledgement rejected")
	}
	for _, tt := range []struct {
		row map[string]any
		key string
		bad any
	}{
		{rt.VM, "instanceId", "456"}, {rt.VM, "startedAt", 41}, {bundle, "renderedAt", 41}, {rt.VMImages, "observedAt", 41},
		{report, "bundleVersion", "v1"}, {report, "enabled", false}, {report, "available", false}, {report, "ready", false},
	} {
		orig := tt.row[tt.key]
		tt.row[tt.key] = tt.bad
		if OpenShellConverged(rt, bundle, 40) {
			t.Errorf("accepted mismatched %s", tt.key)
		}
		tt.row[tt.key] = orig
	}
	if OpenShellConverged(rt, bundle, 180041) {
		t.Fatal("stale acknowledgement")
	}
	delete(bundle, "openshell")
	bundle["openShellWithdrawal"] = true
	if OpenShellConverged(rt, bundle, 40) {
		t.Fatal("enabled acknowledged as withdrawn")
	}
	report["enabled"] = false
	report["available"] = false
	if !OpenShellConverged(rt, bundle, 40) {
		t.Fatal("verified withdrawal needs no available service")
	}
}
