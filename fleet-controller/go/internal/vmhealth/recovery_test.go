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

func TestNativeReturnHeldOnlyForCommittedInstance(t *testing.T) {
	kind := "gce-vm"
	at := int64(200)
	rt := &platformstate.FleetRegistryRecord{
		Runtime: &kind, GatewayID: "gw",
		VM:             map[string]any{"startedAt": 100, "instanceId": "42", "status": "RUNNING"},
		VMInstance:     map[string]any{"replicas": 1, "ownerUid": "u", "builderSlug": "alice"},
		VMBootRecovery: map[string]any{"instanceId": "42", "ready": false, "observedAt": 201, "bundleVersion": "unavailable", "retainedPoints": 1, "freeBytes": int64(3 << 30), "currentPointId": "boot-" + strings.Repeat("d", 32)},
	}
	op := &platformstate.OperationRecord{ID: "op", Kind: "migrate-user", Status: "running", Input: map[string]any{"fromGatewayId": "gw", "source": "builder-activation-lease", "uid": "u", "userSlug": "alice"}, Output: map[string]any{"returnInstance": "42"}}
	rt.VMHome = map[string]any{"returnOperationId": "op", "checkpointRequestedAt": at, "parkRequestedAt": at}
	if !ReturnCheckpointBlocked(rt, op) {
		t.Fatal("pre-cutover guest accepted")
	}
	op.CutoverCommittedAt = &at
	if ReturnCheckpointBlocked(rt, op) {
		t.Fatal("matching checkpoint hold not readable")
	}
	for _, change := range []map[string]any{{"returnOperationId": "other"}, {"checkpointRequestedAt": 199}, {"parkRequestedAt": 201}} {
		guest := *rt
		guest.VMHome = maps.Clone(rt.VMHome)
		maps.Copy(guest.VMHome, change)
		if !ReturnCheckpointBlocked(&guest, op) {
			t.Fatal("foreign hold accepted")
		}
	}
	delete(op.Input, "source")
	if !ReturnCheckpointBlocked(rt, op) {
		t.Fatal("absent authority accepted")
	}
	operator := "operator"
	op.Origin = &operator
	if ReturnCheckpointBlocked(rt, op) {
		t.Fatal("authorized operator move blocked")
	}
	op.Output["returnInstance"] = "43"
	if !ReturnCheckpointBlocked(rt, op) {
		t.Fatal("replacement accepted")
	}
	op.Output["returnInstance"] = "42"
	rt.VMHome = map[string]any{"checkpointAcknowledgedAt": at}
	if !ReturnCheckpointBlocked(rt, op) {
		t.Fatal("missing checkpoint")
	}
	rt.VMHome["lastCheckpoint"] = map[string]any{"instanceId": "42", "completedAt": 202}
	if ReturnCheckpointBlocked(rt, op) {
		t.Fatal("held sample during thaw rejected")
	}
	op.Status = "succeeded"
	if !ReturnCheckpointBlocked(rt, op) {
		t.Fatal("successful return without suspension")
	}
	rt.VMInstance["replicas"] = 0
	rt.VM["status"], rt.VM["stopReason"] = "SUSPENDED", "idle"
	if ReturnCheckpointBlocked(rt, op) {
		t.Fatal("committed return rejected")
	}
}

func TestHeldAndPromotedCandidateBootRecoveryBlocked(t *testing.T) {
	kind := "gce-vm"
	pointID := "boot-" + strings.Repeat("e", 32)
	sample := map[string]any{
		"instanceId":     "42",
		"bundleVersion":  "unavailable",
		"ready":          false,
		"observedAt":     float64(100),
		"currentPointId": pointID,
		"retainedPoints": float64(1),
		"freeBytes":      float64(49 << 30),
	}
	baseHeld := func() *platformstate.FleetRegistryRecord {
		return &platformstate.FleetRegistryRecord{
			GatewayID:  "ceckert-m-d1654314",
			Runtime:    &kind,
			Lifecycle:  "provisioning",
			VM:         map[string]any{"instanceId": "42", "startedAt": 80, "status": "RUNNING"},
			VMInstance: map[string]any{"ownerUid": "u-1", "builderSlug": "alice", "replicas": 1},
			VMHome: map[string]any{
				"durableRebuildCandidate": map[string]any{
					"phase":           "preparing",
					"uid":             "u-1",
					"sourceGatewayId": "src-1",
					"instanceId":      "42",
				},
			},
			VMBootRecovery: maps.Clone(sample),
		}
	}

	rt := baseHeld()
	if !BootRecoveryBlocked(rt) {
		t.Fatal("ordinary BootRecoveryBlocked accepted unavailable candidate")
	}
	if HeldCandidateBootRecoveryBlocked(rt) {
		t.Fatal("held preparing candidate with valid unavailable sample was blocked")
	}
	legacy := baseHeld()
	legacy.VMBootRecovery["retainedPoints"] = float64(0)
	legacy.VMBootRecovery["currentPointId"] = nil
	if !BootRecoveryBlocked(legacy) || HeldCandidateBootRecoveryBlocked(legacy) {
		t.Fatal("legacy 0-point held sample should be allowed on held candidate only")
	}

	badSample := func(name string, mutate func(map[string]any)) {
		t.Helper()
		bad := baseHeld()
		mutate(bad.VMBootRecovery)
		if !HeldCandidateBootRecoveryBlocked(bad) {
			t.Errorf("%s: accepted corrupt sample", name)
		}
	}
	badSample("wrong bundleVersion", func(s map[string]any) { s["bundleVersion"] = "installed" })
	badSample("missing startedAt mismatch", func(s map[string]any) { s["observedAt"] = float64(79) })
	badSample("low freeBytes", func(s map[string]any) { s["freeBytes"] = float64(1 << 30) })
	badSample("wrong instance", func(s map[string]any) { s["instanceId"] = "41" })
	badSample("two points", func(s map[string]any) { s["retainedPoints"] = float64(2) })
	badSample("zero points non-nil id", func(s map[string]any) { s["retainedPoints"] = float64(0) })
	badSample("bad point id", func(s map[string]any) { s["currentPointId"] = "bad" })
	badSample("extra field", func(s map[string]any) { s["operationId"] = "extra" })

	badRecord := func(name string, mutate func(*platformstate.FleetRegistryRecord)) {
		t.Helper()
		bad := baseHeld()
		mutate(bad)
		if !HeldCandidateBootRecoveryBlocked(bad) {
			t.Errorf("%s: accepted unsafe held candidate record", name)
		}
	}
	badRecord("serving lifecycle", func(r *platformstate.FleetRegistryRecord) { r.Lifecycle = "serving" })
	badRecord("promoted phase", func(r *platformstate.FleetRegistryRecord) {
		r.VMHome["durableRebuildCandidate"].(map[string]any)["phase"] = "promoted"
	})
	badRecord("missing candidate marker", func(r *platformstate.FleetRegistryRecord) { r.VMHome = nil })
	badRecord("candidate instance mismatch", func(r *platformstate.FleetRegistryRecord) {
		r.VMHome["durableRebuildCandidate"].(map[string]any)["instanceId"] = "41"
	})
	badRecord("missing candidate instanceId", func(r *platformstate.FleetRegistryRecord) {
		delete(r.VMHome["durableRebuildCandidate"].(map[string]any), "instanceId")
	})
	badRecord("nil vmInstance", func(r *platformstate.FleetRegistryRecord) { r.VMInstance = nil })
	badRecord("owner mismatch", func(r *platformstate.FleetRegistryRecord) { r.VMInstance["ownerUid"] = "other" })
	badRecord("stop on park", func(r *platformstate.FleetRegistryRecord) { r.VMStopOnPark = map[string]any{"at": 90} })
	badRecord("retired home", func(r *platformstate.FleetRegistryRecord) {
		r.VMHome["durableRebuildRetiredHome"] = map[string]any{"uid": "u-1"}
	})
	badRecord("return operation", func(r *platformstate.FleetRegistryRecord) { r.VMHome["returnOperationId"] = "op-ret" })
	badRecord("checkpoint hold", func(r *platformstate.FleetRegistryRecord) { r.VMHome["checkpointRequestedAt"] = 90 })
	badRecord("park requested", func(r *platformstate.FleetRegistryRecord) { r.VMHome["parkRequestedAt"] = 90 })
	badRecord("missing vm startedAt", func(r *platformstate.FleetRegistryRecord) { delete(r.VM, "startedAt") })
	badRecord("non-gce runtime", func(r *platformstate.FleetRegistryRecord) {
		cluster := "cluster"
		r.Runtime = &cluster
	})

	committedAt := int64(200)
	basePromoted := func() (*platformstate.FleetRegistryRecord, *platformstate.OperationRecord) {
		r := baseHeld()
		r.Lifecycle = "serving"
		r.VMHome["durableRebuildCandidate"].(map[string]any)["phase"] = "promoted"
		op := &platformstate.OperationRecord{
			ID:                 "op-rebuild-1",
			Kind:               "migrate-user",
			Status:             "running",
			CutoverCommittedAt: &committedAt,
			Input: map[string]any{
				"durableRebuild":   true,
				"source":           "operator-durable-rebuild",
				"uid":              "u-1",
				"fromGatewayId":    "src-1",
				"toGatewayId":      "ceckert-m-d1654314",
				"targetInstanceId": "42",
			},
			RestoreAttempt: map[string]any{"phase": "acknowledged"},
			Output:         map[string]any{"rebuildVersion": "1", "phase": "acknowledged"},
		}
		return r, op
	}
	if !PromotedCandidateBootRecoveryBlocked(rt, func() *platformstate.OperationRecord { _, op := basePromoted(); return op }()) {
		t.Fatal("preparing candidate matched PromotedCandidateBootRecoveryBlocked")
	}
	for _, phase := range []string{"acknowledged", "activated", "serving"} {
		r, op := basePromoted()
		op.Output["phase"] = phase
		if !BootRecoveryBlocked(r) {
			t.Fatalf("%s: strict BootRecoveryBlocked accepted unavailable promoted sample", phase)
		}
		if PromotedCandidateBootRecoveryBlocked(r, op) {
			t.Fatalf("%s: promoted candidate blocked during active rebuild activation", phase)
		}
	}
	for name, mutate := range map[string]func(*platformstate.FleetRegistryRecord, *platformstate.OperationRecord){
		"complete phase": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.Output["phase"] = "complete"
		},
		"succeeded op": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.Status = "succeeded"
		},
		"uncommitted": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.CutoverCommittedAt = nil
		},
		"cancelled": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			cancelAt := int64(210)
			op.CancellationRequestedAt = &cancelAt
		},
		"superseded": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.SupersededBy = map[string]any{"operationId": "op-other"}
		},
		"wrong gateway": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.Input["toGatewayId"] = "other-gw"
		},
		"wrong target instance": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			op.Input["targetInstanceId"] = "43"
		},
		"shared rebuild": func(_ *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) {
			delete(op.Output, "rebuildVersion")
			op.Output["sharedRebuildVersion"] = "1"
		},
		"retired home present": func(r *platformstate.FleetRegistryRecord, _ *platformstate.OperationRecord) {
			r.VMHome["durableRebuildRetiredHome"] = map[string]any{"uid": "u-1"}
		},
		"nil vmInstance": func(r *platformstate.FleetRegistryRecord, _ *platformstate.OperationRecord) {
			r.VMInstance = nil
		},
		"corrupt sample": func(r *platformstate.FleetRegistryRecord, _ *platformstate.OperationRecord) {
			r.VMBootRecovery["bundleVersion"] = "installed"
		},
	} {
		r, op := basePromoted()
		mutate(r, op)
		if !PromotedCandidateBootRecoveryBlocked(r, op) {
			t.Errorf("%s: promoted guard accepted invalid state", name)
		}
	}
}
