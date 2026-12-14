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
	onRecovery func()
	attempts   int
	err        error
}

func (r *stuckRunner) RecoverRelease(context.Context, string, string) (string, error) {
	r.attempts++
	if r.onRecovery != nil {
		r.onRecovery()
	}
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
	t.Run("rollback-coordination", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runner := &stuckRunner{err: context.Canceled}
		d := deploymentReconciler{store: db, runner: runner, now: func() time.Time { return now }}
		rollback := kube.DecodedHelmRelease{Name: helm.ReleaseNameForGateway(id), Version: 3, Status: "pending-rollback"}
		pending := pendingReleases{id: {version: 3, status: rollback.Status, rootRevision: root.Revision, since: now.Add(-time.Hour)}}
		// A busy retirement defers rollback without losing evidence.
		release := d.tryGatewayMutation(id)
		if _, e := d.convergeGateway(ctx, *root, nil, &rollback, pending, nil); e != nil || runner.attempts != 0 || len(pending) != 1 {
			t.Fatal("recovery raced teardown", e)
		}
		release()
		runner.onRecovery = func() {
			cancel()
			if d.tryGatewayMutation(id) != nil {
				t.Fatal("leadership cancellation released an active rollback")
			}
			other := d.tryGatewayMutation(id + "-other")
			if other == nil {
				t.Fatal("unrelated gateway blocked")
			}
			other()
		}
		if stage, e := d.convergeGateway(ctx, *root, nil, &rollback, pending, nil); stage != "pending-helm" || e != context.Canceled || runner.attempts != 1 {
			t.Fatalf("rollback result %s %v", stage, e)
		}
		if _, e := d.convergeGateway(ctx, *root, nil, &rollback, pending, nil); e != context.Canceled {
			t.Fatal("cancelled leader allowed to retry", e)
		}
		release = d.tryGatewayMutation(id)
		if release == nil {
			t.Fatal("failed rollback blocked next leader")
		}
		release()
		if err := d.advanceOperation(ctx, platformstate.OperationRecord{Kind: "retire-gateway", Status: "pending", Input: map[string]any{"gatewayId": id}}); err != context.Canceled {
			t.Fatal("cancelled leader attempted retirement", err)
		}
	})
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
