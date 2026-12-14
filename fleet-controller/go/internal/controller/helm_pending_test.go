package controller

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"testing"
	"time"
)

type stuckRunner struct {
	helm.Runner
	attempts int
	err      error
}

func (r *stuckRunner) RecoverRelease(context.Context, string, string) (string, error) {
	r.attempts++
	return "", r.err
}
func testPendingRecovery(t *testing.T, db *platformstate.Store, id string) {
	ctx := t.Context()
	root, err := db.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil {
		t.Fatal(err)
	}
	now := time.Now()
	runner := &stuckRunner{}
	d := deploymentReconciler{store: db, runner: runner, now: func() time.Time { return now }}
	state := pendingReleases{}
	rel := kube.DecodedHelmRelease{Name: helm.ReleaseNameForGateway(id), Version: 3, Status: "pending-upgrade"}
	verify := func(after int, status string, wantCalls int, wantHeld, wantError bool) {
		t.Helper()
		now = now.Add(time.Duration(after) * time.Minute)
		rel.Status = status
		held, err := d.holdPending(ctx, *root, &rel, state)
		if held != wantHeld || (err != nil) != wantError || runner.attempts != wantCalls {
			t.Fatal(held, err, runner.attempts, state)
		}
	}
	verify(0, "pending-upgrade", 0, true, false)
	verify(14, "pending-upgrade", 0, true, false)
	verify(1, "deployed", 0, false, false)
	verify(5, "pending-install", 0, true, false)
	rel.Version++
	verify(15, "pending-install", 0, true, false)
	runner.err = context.DeadlineExceeded
	verify(15, "pending-install", 1, true, true)
	runner.err = nil
	verify(14, "pending-install", 1, true, false)
	verify(1, "pending-install", 2, true, false)
	root.Revision = "stale"
	verify(1, "pending-install", 2, true, false)
	verify(15, "pending-install", 2, true, true)
	root.RuntimeRestartFence = map[string]any{"id": "restart"}
	verify(15, "pending-install", 2, true, false)
	if len(state) != 0 {
		t.Fatal(state)
	}

	op := platformstate.OperationRecord{Kind: "migrate-user", Status: "running", Input: map[string]any{"source": "continuous-placement-policy", "plannedSharedRestore": map[string]any{"targetPodUid": "pod"}, "durableRebuild": true, "fromGatewayId": id, "toGatewayId": "shared-restore"}}
	if !sharedRebuildUses(op, id) || !sharedRebuildUses(op, "shared-restore") || sharedRebuildUses(op, "shared-spare") {
		t.Fatal("rebuild lock handling")
	}
}
