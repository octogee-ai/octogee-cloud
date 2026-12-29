package vmhealth

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRepeatedInitFailure(t *testing.T) {
	mode := "gce-vm"
	failure := map[string]any{"bundleVersion": "v2", "renderedAt": 30, "failures": 5, "error": "exited 1: Permission denied"}
	rt := &platformstate.FleetRegistryRecord{Runtime: &mode, VM: map[string]any{"instanceId": "123", "startedAt": 20, "status": "RUNNING"}, VMImages: map[string]any{"instanceId": "123", "observedAt": 40, "initFailure": failure}}
	bundle := map[string]any{"version": "v2", "renderedAt": 30}
	if got := RepeatedInitFailure(rt, bundle, 40); got != "init failed 5 times in a row: exited 1: Permission denied" {
		t.Fatalf("unexpected failure %q", got)
	}
	for _, tt := range []struct {
		row map[string]any
		key string
		bad any
	}{
		{failure, "failures", 4}, {failure, "bundleVersion", "v1"}, {failure, "renderedAt", 29}, {failure, "error", nil},
		{rt.VM, "instanceId", "456"}, {rt.VM, "startedAt", 41}, {rt.VM, "status", "SUSPENDED"}, {rt.VMImages, "observedAt", 41}, {rt.VMImages, "initFailure", nil},
	} {
		orig := tt.row[tt.key]
		tt.row[tt.key] = tt.bad
		if got := RepeatedInitFailure(rt, bundle, 40); got != "" {
			t.Errorf("%s=%v still fails the guest: %s", tt.key, tt.bad, got)
		}
		tt.row[tt.key] = orig
	}
}
