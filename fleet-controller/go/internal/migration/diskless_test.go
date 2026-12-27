package migration

import (
	"maps"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestDisklessWriterContinuity(t *testing.T) {
	size := 4
	pod := map[string]any{"podUid": "original", "podName": "builder-pod", "node": map[string]any{"providerId": "gce://project/zone/node", "instanceId": "123"}}
	builder := platformstate.GatewayRoot{GatewayID: "builder", Allocation: &platformstate.IsolatedGatewayAllocation{LeaseID: "lease", EphemeralHomeGiB: &size}, EphemeralWriter: pod}
	shared := platformstate.GatewayRoot{GatewayID: "shared"}
	op := platformstate.OperationRecord{Status: "running", Input: map[string]any{"source": "builder-activation-lease"}, Output: map[string]any{"disklessWriter": disklessPin(builder), "targetPodUid": "original", "sourcePodUid": "original"}}
	check := func(r platformstate.GatewayRoot, want bool) {
		t.Helper()
		if validDisklessMove(shared, r, op, HandoffRequest{Diskless: true, BuilderLease: "lease"}) != want || validDisklessMove(r, shared, op, HandoffRequest{Diskless: true, ReturnLease: "lease"}) != want {
			t.Fatal("writer continuity mismatch", r.EphemeralWriter)
		}
	}
	check(builder, true)
	unbound := builder
	unbound.EphemeralWriter = maps.Clone(pod)
	delete(unbound.EphemeralWriter, "node")
	check(unbound, false)
	op.Output["disklessWriter"] = disklessPin(unbound)
	check(unbound, true)
	check(builder, true)
	for _, key := range []string{"node", "exclusion", "podUid"} {
		malformed := unbound
		malformed.EphemeralWriter = maps.Clone(unbound.EphemeralWriter)
		malformed.EphemeralWriter[key] = nil
		check(malformed, false)
	}
	op.Output["disklessWriter"] = disklessPin(builder)
	for k, v := range map[string]any{"podUid": "replacement", "podName": "replacement", "node": map[string]any{"providerId": "gce://project/zone/node", "instanceId": "456"}, "exclusion": map[string]any{"method": "terminal-pod"}} {
		r := builder
		r.EphemeralWriter = maps.Clone(pod)
		r.EphemeralWriter[k] = v
		check(r, false)
	}
	size = 5
	check(builder, false)
	size = 4
	op.Input["durableRecovery"] = true
	check(builder, false)
	delete(op.Input, "durableRecovery")
	delete(op.Output, "disklessWriter")
	check(builder, false)
}

func TestDisklessCutoverNeedsOrderedVerification(t *testing.T) {
	op := platformstate.OperationRecord{}
	for _, name := range []string{flushStep, finalStep, verifyDisklessStep, cutoverDisklessStep} {
		status := "done"
		if name == cutoverDisklessStep {
			status = "running"
		}
		op.Steps = append(op.Steps, map[string]any{"name": name, "status": status})
	}
	if !verifiedDisklessCutover(op) {
		t.Fatal("valid proof refused")
	}
	for i := range op.Steps {
		step := op.Steps[i].(map[string]any)
		status := step["status"]
		step["status"] = "failed"
		if verifiedDisklessCutover(op) {
			t.Fatal("failed step accepted", step)
		}
		step["status"] = status
	}
	op.Steps[1], op.Steps[2] = op.Steps[2], op.Steps[1]
	if verifiedDisklessCutover(op) {
		t.Fatal("out of order verification accepted")
	}
}
