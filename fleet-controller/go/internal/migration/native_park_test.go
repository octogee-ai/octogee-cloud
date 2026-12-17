package migration

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func TestObservedNativePark(t *testing.T) {
	type row = map[string]any
	kind, at := "gce-vm", int64(200)
	rt := &platformstate.FleetRegistryRecord{
		GatewayID: "gw", Runtime: &kind,
		VM:             row{"instanceId": "42", "startedAt": 100, "status": "SUSPENDED"},
		VMInstance:     row{"ownerUid": "u", "builderSlug": "alice", "replicas": 1},
		VMHome:         row{"checkpointAcknowledgedAt": at, "lastCheckpoint": row{"instanceId": "42", "completedAt": 201}},
		VMBootRecovery: row{"ready": false, "observedAt": 201, "bundleVersion": "unavailable", "instanceId": "42", "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("d", 32)},
	}
	prev := row{"name": retireNativeStep, "status": "done", "completedAt": 202}
	park := row{"name": parkNativeStep, "status": "running", "startedAt": 202}
	op := &platformstate.OperationRecord{
		ID: "op", Kind: "migrate-user", Status: "running", CutoverCommittedAt: &at,
		Input:  row{"uid": "u", "userSlug": "alice", "fromGatewayId": "gw", "source": "builder-activation-lease"},
		Output: row{"returnInstance": "42"}, Steps: []any{prev, park},
	}
	if !observedNativePark(rt, op) || !vmhealth.ReturnCheckpointBlocked(rt, op) || !vmhealth.SuspendedCheckpointBlocked(rt) {
		t.Fatal("only the pending move should be able to inspect the frozen guest")
	}
	for _, tc := range []struct {
		fields row
		key    string
		wrong  any
	}{
		{rt.VM, "status", "TERMINATED"}, {rt.VM, "stopReason", "operator"}, {rt.VMInstance, "replicas", 0},
		{rt.VMHome, "checkpointAcknowledgedAt", 199}, {rt.VMHome, "returnOperationId", "op"},
		{rt.VMHome, "lastCheckpoint", row{"instanceId": "41", "completedAt": 201}}, {rt.VMHome, "lastCheckpoint", row{"instanceId": "42", "completedAt": 199}},
		{rt.VMBootRecovery, "observedAt", 199}, {rt.VMBootRecovery, "instanceId", "41"}, {rt.VMBootRecovery, "retainedPoints", 0},
		{op.Input, "uid", "another"}, {op.Input, "userSlug", "another"}, {op.Input, "fromGatewayId", "another"},
		{op.Output, "returnInstance", "41"}, {op.Output, "nativeSourcePark", row{"parked": "suspended"}},
		{prev, "status", "failed"}, {prev, "name", restoreStep}, {park, "name", restoreStep}, {park, "startedAt", 203}, {park, "status", "done"},
	} {
		old := tc.fields[tc.key]
		tc.fields[tc.key] = tc.wrong
		if observedNativePark(rt, op) {
			t.Errorf("admitted invalid %s = %v", tc.key, tc.wrong)
		}
		tc.fields[tc.key] = old
	}
	op.Status = "succeeded"
	if observedNativePark(rt, op) {
		t.Fatal("completed operation cannot record another park")
	}
	op.Status = "running"
	rt.VM["status"] = "TERMINATED"
	park["name"] = stopNativeStep
	if observedNativePark(rt, op) {
		t.Fatal("termination without confirmed cleanup failures")
	}
}

func TestObservedNativeParkAfterSchedulerRestoreAndGraceWindow(t *testing.T) {
	if cleanupGraceMs != 5_000 {
		t.Fatalf("cleanupGraceMs = %d, want 5000", cleanupGraceMs)
	}
	type row = map[string]any
	kind, at := "gce-vm", int64(200)
	rt := &platformstate.FleetRegistryRecord{
		GatewayID: "gw", Runtime: &kind,
		VM:             row{"instanceId": "42", "startedAt": 100, "status": "SUSPENDED"},
		VMInstance:     row{"ownerUid": "u", "builderSlug": "alice", "replicas": 1},
		VMHome:         row{"checkpointAcknowledgedAt": at, "lastCheckpoint": row{"instanceId": "42", "completedAt": 201}},
		VMBootRecovery: row{"ready": false, "observedAt": 201, "bundleVersion": "unavailable", "instanceId": "42", "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("d", 32)},
	}
	retire := row{"name": retireNativeStep, "status": "done", "startedAt": 201, "completedAt": 202}
	restoreRunning := row{"name": restoreStep, "status": "running", "startedAt": 202}
	op := &platformstate.OperationRecord{
		ID: "op", Kind: "migrate-user", Status: "running", CutoverCommittedAt: &at,
		Input:  row{"uid": "u", "userSlug": "alice", "fromGatewayId": "gw", "source": "builder-activation-lease"},
		Output: row{"returnInstance": "42"}, Steps: []any{retire, restoreRunning},
	}
	if !retiredBeforeRestore(*op) {
		t.Fatal("expected retiredBeforeRestore to accept restore after retire")
	}
	retire["name"] = retryNativeStep
	if !retiredBeforeRestore(*op) {
		t.Fatal("expected retiredBeforeRestore to accept restore after retry")
	}
	retire["status"] = "failed"
	if retiredBeforeRestore(*op) {
		t.Fatal("accepted restore after failed retire")
	}
	retire["name"], retire["status"] = retireNativeStep, "done"

	restoreDone := row{"name": restoreStep, "status": "done", "startedAt": 202, "completedAt": 205}
	park := row{"name": parkNativeStep, "status": "running", "startedAt": 205}
	op.Steps = []any{retire, restoreDone, park}
	if !observedNativePark(rt, op) {
		t.Fatal("expected observedNativePark to accept park after retire and restore")
	}
	retire["status"] = "failed"
	if observedNativePark(rt, op) {
		t.Fatal("accepted park without completed retirement before restore")
	}
}
