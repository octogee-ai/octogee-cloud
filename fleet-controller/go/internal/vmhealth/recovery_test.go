package vmhealth

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"

	"maps"
	"math"
	"strings"
	"testing"
)

func TestBootRecoveryBlocked(t *testing.T) {
	kind := "gce-vm"
	rt := platformstate.FleetRegistryRecord{Runtime: &kind, VM: map[string]any{"instanceId": "42", "startedAt": 80}}
	if BootRecoveryBlocked(&rt) {
		t.Fatal("guest without telemetry was blocked")
	}
	healthy := map[string]any{"instanceId": "42", "bundleVersion": "installed", "ready": true, "observedAt": float64(100), "currentPointId": "boot-" + strings.Repeat("a", 32), "retainedPoints": float64(1), "freeBytes": float64(2 << 30)}
	for name, change := range map[string]map[string]any{
		"native": {}, "legacy": {"currentPointId": nil, "retainedPoints": 0},
		"unavailable": {"ready": false}, "active": {"operationId": "repair"},
		"previous instance": {"instanceId": "41"}, "previous boot": {"observedAt": 79},
		"negative": {"observedAt": -1}, "invalid timestamp": {"observedAt": "100"},
		"missing point": {"currentPointId": nil}, "unexpected point": {"retainedPoints": 0},
		"bad point": {"currentPointId": "bad"}, "many points": {"retainedPoints": 2},
		"fractional timestamp": {"observedAt": 100.25}, "fractional free bytes": {"freeBytes": float64(3<<30) + 0.5},
		"overflow": {"freeBytes": int64(1 << 53)}, "unsafe timestamp": {"observedAt": float64(1 << 53)},
		"nan": {"freeBytes": math.NaN()}, "infinite": {"observedAt": math.Inf(1)},
		"fractional": {"retainedPoints": 1.2}, "low space": {"freeBytes": 1}, "invalid version": {"bundleVersion": ""},
	} {
		rt.VMBootRecovery = maps.Clone(healthy)
		maps.Copy(rt.VMBootRecovery, change)
		want := name != "native" && name != "legacy"
		if BootRecoveryBlocked(&rt) != want {
			t.Errorf("%s: expected blocked=%v", name, want)
		}
	}
	rt.VMBootRecovery = healthy
	kind = "cluster"
	if !BootRecoveryBlocked(&rt) {
		t.Fatal("accepted a VM sample on a pod")
	}
}

func TestFrozenCheckpointRecovery(t *testing.T) {
	kind := "gce-vm"
	sample := map[string]any{"ready": false, "observedAt": 150, "instanceId": "42", "bundleVersion": "unavailable", "freeBytes": int64(3 << 30), "currentPointId": "boot-" + strings.Repeat("a", 32), "retainedPoints": 1}
	for name, change := range map[string]map[string]any{
		"held": {}, "active": {"operationId": "repair"}, "previous boot": {"observedAt": 49}, "other guest": {"instanceId": "41"},
		"absent point": {"currentPointId": nil, "retainedPoints": 0}, "wrong bundle": {"bundleVersion": "other"}, "extra point": {"retainedPoints": 2}, "low space": {"freeBytes": 1}, "before hold": {"observedAt": 99},
	} {
		r := &platformstate.FleetRegistryRecord{Runtime: &kind, VM: map[string]any{"status": "RUNNING", "instanceId": "42", "startedAt": 50}, VMHome: map[string]any{"parkRequestedAt": 100, "checkpointRequestedAt": 100}, VMBootRecovery: maps.Clone(sample)}
		maps.Copy(r.VMBootRecovery, change)
		blocked := name != "held"
		if !BootRecoveryBlocked(r) || ParkCheckpointBlocked(r) != blocked || !SuspendedCheckpointBlocked(r) {
			t.Errorf("%s: unsafe hold", name)
		}
		r.VM["status"], r.VM["stopReason"] = "SUSPENDED", "idle"
		r.VMInstance = map[string]any{"replicas": 0}
		last := map[string]any{"completedAt": 120, "instanceId": "42"}
		r.VMHome = map[string]any{"lastCheckpoint": last}
		if !SuspendedCheckpointBlocked(r) {
			t.Fatal("missing ACK")
		}
		r.VMHome["checkpointAcknowledgedAt"] = 100
		if SuspendedCheckpointBlocked(r) != blocked || !ParkCheckpointBlocked(r) {
			t.Errorf("%s: unsafe wake", name)
		}
		last["instanceId"] = "41"
		if !SuspendedCheckpointBlocked(r) {
			t.Fatal("different guest checkpoint")
		}
	}
}
