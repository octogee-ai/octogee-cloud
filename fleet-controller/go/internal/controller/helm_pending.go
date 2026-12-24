package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type pendingRelease struct {
	version              int
	rootRevision, status string
	since                time.Time
}

type pendingReleases map[string]pendingRelease

func sharedRebuildUses(op platformstate.OperationRecord, id string) bool {
	return op.Kind == "migrate-user" && (op.Status == "running" || op.Status == "pending") && (op.Input["source"] == "continuous-placement-policy" || isOperatorSharedRebuildOp(op)) && op.Input["plannedSharedRestore"] != nil && op.Input["durableRebuild"] == true && slices.Contains(resources(op), "g:"+id)
}

func (d *deploymentReconciler) checkMoveWrite(ctx context.Context, id string, replacesPod bool) error {
	moves, err := d.store.Journal.ListOperationsByKind(ctx, "migrate-user", "pending", "running")
	if err != nil {
		return err
	}
	for _, op := range moves {
		if sharedRebuildUses(op, id) {
			return errors.New("shared rebuild owns deployment")
		}
		if replacesPod && op.Status == "running" && slices.Contains(resources(op), "g:"+id) {
			return errors.New("user move owns deployment")
		}
	}
	return ctx.Err()
}

func (d *deploymentReconciler) holdPending(ctx context.Context, root platformstate.GatewayRoot, rel *kube.DecodedHelmRelease, pending pendingReleases) (bool, error) {
	return d.holdPendingInNamespace(ctx, root, d.gatewayNS(), rel, pending)
}

func (d *deploymentReconciler) holdPendingInNamespace(ctx context.Context, root platformstate.GatewayRoot, targetNS string, rel *kube.DecodedHelmRelease, pending pendingReleases) (bool, error) {
	id := root.GatewayID
	if rel == nil || !helm.PendingStatus(rel.Status) {
		delete(pending, id)
		return false, nil
	}
	if root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredRelease < 1 || root.LatestRelease < root.DesiredRelease || rel.Version <= 0 || rel.Name != helm.ReleaseNameForGateway(id) {
		delete(pending, id)
		return true, nil
	}
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil || rt == nil || value(rt.Runtime) != "cluster" || rt.Lifecycle == "failed" || rt.Lifecycle == "retired" {
		delete(pending, id)
		return true, err
	}
	now := d.now()
	last := pending[id]
	if last.version != rel.Version || last.rootRevision != root.Revision || last.status != rel.Status || now.Before(last.since) {
		pending[id] = pendingRelease{version: rel.Version, rootRevision: root.Revision, status: rel.Status, since: now}
		return true, nil
	}
	if now.Sub(last.since) < parsePositiveDurationMs(d.env, "HELM_RECOVERY_STALE_MS", 15*time.Minute) {
		return true, nil
	}
	last.since = now
	pending[id] = last
	if root.GatewayClass == "shared" {
		if err := d.checkMoveWrite(ctx, id, false); err != nil {
			return true, err
		}
	}
	if err := d.checkWrite(ctx, root); err != nil {
		return true, err
	}
	if targetNS == "" {
		targetNS = d.gatewayNS()
	}
	if _, err := d.runner.RecoverRelease(ctx, targetNS, id); err != nil {
		return true, err
	}
	delete(pending, id)
	return true, nil
}
