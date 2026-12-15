package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const sourceRepairNote = "Stopped-source PostgreSQL repair"

func drainingRepairInput(in recoveryMap) bool {
	return nestedMap(in, "root")["desiredStatus"] == "draining" && in["pairedRelease"] == nil
}

// Helm still describes the old init image and version environment variable.
// A normal upsert here would create a new pod and sever rollback custody.
// Keep observing the pod but hold template writes for this draining release.
// This also handles a previous controller that finished restart and left the
// real rollout pending behind parked moves.
func (d *deploymentReconciler) holdDrainingRepair(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease) (bool, error) {
	if root.GatewayClass != "shared" || root.DesiredStatus != "draining" || rel == nil || value(rel.Note) != sourceRepairNote {
		return false, nil
	}
	op, err := d.store.Journal.GetOperation(ctx, rel.CreatedBy)
	if err != nil {
		return true, err
	}
	if op == nil || op.Kind != "restart-gateway" || op.Input["gatewayId"] != root.GatewayID {
		return true, sourcerecovery.ErrConflict
	}
	in := nestedMap(op.Input, "sourceRecovery")
	if !drainingRepairInput(in) {
		return false, nil
	}
	if root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease || op.Status == "running" {
		return true, nil
	}
	if op.Status != "succeeded" || d.registry == nil {
		return true, sourcerecovery.ErrConflict
	}
	r := sourceRepair{d: d, op: *op, gw: root.GatewayID, input: in, images: nestedMap(in, "images"), payload: nestedMap(in, "payload")}
	if err := r.verifyRegistry(ctx, d.registry); err != nil {
		return true, err
	}
	return true, r.settleDraining(ctx)
}

func (r *sourceRepair) settleDraining(ctx context.Context) error {
	if r.d.surge == nil || r.d.k8s == nil {
		return sourcerecovery.ErrConflict
	}
	w, err := r.workload(ctx)
	if err != nil {
		return err
	}
	proof := r.op.SourceRuntimeRecovery
	if w.pod.Metadata.UID != proof["podUid"] || !sourcerecovery.Same(w.identity(), proof["workload"]) ||
		!podReady(r.gw, w.pod, r.payload) || r.op.Status == "running" && w.dep.Spec["paused"] != true {
		return sourcerecovery.ErrConflict
	}
	for _, obj := range []kube.K8sObject{w.dep, w.rs} {
		if _, err := recoveryPatch(obj, true, r.images, r.images); err != nil {
			return err
		}
	}
	pods, err := observeSurgePods(r.gw, []kube.K8sObject{w.pod})
	if err != nil {
		return err
	}
	r.pod = w.pod.Metadata
	management, err := r.probe(ctx, true)
	if err != nil {
		return err
	}
	if !sourcerecovery.Same(proof["managementHealth"], management) {
		return sourcerecovery.ErrConflict
	}
	h, err := r.d.surge.ReadPodHealth(ctx, pods[0], r.gw)
	if err != nil {
		return err
	}
	if _, err := r.d.freshPods(ctx, r.gw, pods); err != nil {
		return err
	}
	return r.commitDraining(ctx, pods[0], h)
}

func (r *sourceRepair) commitDraining(ctx context.Context, pod surge.SurgePod, h *surge.SurgePodHealth) error {
	conflict := sourcerecovery.ErrConflict
	if !drainingRepairInput(r.input) || h == nil || h.StartedAt <= 0 || h.Status != "ready" || !h.HandoffReleased || len(h.MigratingIn) != 0 ||
		h.TerminalTarget != nil || !pod.Ready || pod.UID == "" || pod.UID != r.op.SourceRuntimeRecovery["podUid"] || pod.GatewayContainerID == "" || pod.EdgeContainerID == "" {
		return fmt.Errorf("draining source source health: %w", conflict)
	}
	return r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-source.complete-draining-repair"}, func(tx *platformstate.Store) error {
		now := r.d.now().UnixMilli()
		root, err := tx.Gateways.GetRoot(ctx, r.gw)
		if err != nil {
			return err
		}
		if root == nil || root.GatewayClass != "shared" || root.DesiredStatus != "draining" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil || root.OwnerUID != nil || root.Allocation != nil || root.BuilderSlug != nil ||
			root.LiveRelease == nil || *root.LiveRelease >= root.DesiredRelease || root.LatestRelease != root.DesiredRelease {
			return fmt.Errorf("draining source draining root: %w", conflict)
		}
		rel, err := tx.Gateways.GetRelease(ctx, r.gw, root.DesiredRelease)
		if err != nil {
			return err
		}
		if rel == nil || rel.CreatedBy != r.op.ID || value(rel.Note) != sourceRepairNote || rel.SourceRelease == nil || *rel.SourceRelease != *root.LiveRelease || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
			return fmt.Errorf("draining source repaired release: %w", conflict)
		}
		old, err := tx.Gateways.GetRelease(ctx, r.gw, *root.LiveRelease)
		if err != nil {
			return err
		}
		if old == nil || old.PayloadHash != helm.CanonicalFingerprint(old.Payload) || !reportedRelease(old, h.Version) && !reportedRelease(rel, h.Version) {
			return fmt.Errorf("draining source reported release: %w", conflict)
		}
		if err := adminapi.CheckSourcePair(ctx, tx, root, rel.Payload, now); err != nil {
			return err
		}
		rt, err := tx.FleetRegistry.Get(ctx, r.gw)
		if err != nil {
			return err
		}
		if rt == nil || value(rt.Runtime) != "cluster" || rt.Release != *root.LiveRelease && rt.Release != root.DesiredRelease ||
			rt.OpenClawHealthyBuild != rel.Payload["openclawSourceSha"] || rt.Heartbeat["status"] != "ready" || rt.Heartbeat["version"] != h.Version ||
			number(rt.Heartbeat["lastHeartbeatAt"]) < h.StartedAt || number(rt.Heartbeat["lastHeartbeatAt"]) > now+15000 || now-number(rt.Heartbeat["lastHeartbeatAt"]) > 180000 {
			return fmt.Errorf("draining source heartbeat or build: %w", conflict)
		}
		op, err := tx.Journal.GetOperation(ctx, r.op.ID)
		if err != nil {
			return err
		}
		if op == nil || op.Revision != r.op.Revision || op.Kind != "restart-gateway" || value(op.GatewayID) != r.gw || op.Input["gatewayId"] != r.gw ||
			op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.SourceRecoverySupersededBy != nil || op.Error != nil || op.RolledBack != nil || op.StallPark != nil {
			return fmt.Errorf("draining source repair operation: %w", conflict)
		}
		release := nestedMap(op.SourceRuntimeRecovery, "release")
		// Validate the exact proposed terminal receipt before any writes.
		final := *op
		if op.Status == "running" && op.CompletedAt == nil {
			final.Status = "succeeded"
			final.CompletedAt = &now
			final.Output = recoveryMap{"gatewayId": r.gw, "release": release, "drainingPodUid": pod.UID}
		}
		if final.Status != "succeeded" || final.CompletedAt == nil || *final.CompletedAt > now || textField(release, "operationId") == "" {
			return fmt.Errorf("draining source completion: %w", conflict)
		}
		rows, err := tx.Gateways.ListAssignments(ctx, r.gw, 0)
		if err != nil {
			return err
		}
		owners, _ := nestedMap(op.Input, "sourceRecovery")["assignments"].([]any)
		if len(rows) == 0 || len(rows) != len(owners) || !(&sharedSession{rows: rows}).exactRoster(h.MountedCustomers) {
			return fmt.Errorf("draining source mounted roster: %w", conflict)
		}
		for _, a := range rows {
			if a.State != "serving" || a.SharedSurgeForwardRecovery != nil || !adminapi.MatchesRepairReceipt(final, *rel, a, pod.UID) {
				return fmt.Errorf("draining source doctor or assignment: %w", conflict)
			}
			u, err := tx.Users.Get(ctx, a.UID)
			if err != nil {
				return err
			}
			if u == nil || value(u.Slug) != a.Slug || u.Gateway == nil || u.Gateway.GatewayID != r.gw || u.Fences.Migration != nil || u.Fences.SourceTransferFence != nil || u.Fences.RestoreFence != nil {
				return fmt.Errorf("draining source owner: %w", conflict)
			}
		}
		roll, err := tx.Journal.GetOperation(ctx, textField(release, "operationId"))
		if err != nil {
			return err
		}
		if roll == nil || roll.Kind != "rollout" || value(roll.Origin) != "operator" || value(roll.CreatedBy) != op.ID || roll.CreatedAt != rel.CreatedAt ||
			roll.CompletedAt != nil || roll.CancellationRequestedAt != nil || roll.SupersededBy != nil || roll.StallPark != nil || roll.RolledBack != nil || roll.Error != nil || len(roll.Steps) != 0 ||
			value(roll.GatewayID) != r.gw || roll.Input["gatewayId"] != r.gw || number(roll.Input["targetRelease"]) != int64(rel.Release) || roll.Input["imageTag"] != rel.Payload["imageTag"] ||
			roll.Input["imageRepository"] != nil && roll.Input["imageRepository"] != rel.Payload["imageRepository"] {
			return fmt.Errorf("draining source rollout: %w", conflict)
		}
		start := now
		if roll.Status == "running" && roll.StartedAt != nil {
			start = *roll.StartedAt
		} else if roll.Status != "pending" || roll.StartedAt != nil || roll.FirstStartedAt != nil {
			return fmt.Errorf("draining source claim: %w", conflict)
		}
		if start < roll.CreatedAt || start > now {
			return fmt.Errorf("draining source start time: %w", conflict)
		}
		if _, err := observedSharedWriter(*root, rt, rel, pod, now); err != nil {
			return err
		}
		if op.Status == "running" {
			if err := tx.Journal.PatchOperation(ctx, op.ID, recoveryMap{"status": final.Status, "completedAt": now, "output": final.Output}, opFence(*op)); err != nil {
				return err
			}
		}
		if err := tx.Gateways.PatchRoot(ctx, r.gw, recoveryMap{"liveRelease": rel.Release}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, r.gw, recoveryMap{"release": rel.Release, "lifecycle": "serving"}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
			return err
		}

		out := recoveryMap{"gatewayId": r.gw, "release": rel.Release, "imageTag": rel.Payload["imageTag"], "inPlaceSource": recoveryMap{"podUid": pod.UID, "podName": pod.Name, "reportedVersion": h.Version, "gatewayImageId": pod.ObservedGatewayImage, "edgeImageId": pod.ObservedEdgeImage, "gatewayContainerId": pod.GatewayContainerID, "edgeContainerId": pod.EdgeContainerID, "startedAt": h.StartedAt}}
		patch := recoveryMap{"status": "succeeded", "startedAt": start, "completedAt": now, "lastProgressAt": now, "waitingOn": platformstate.Clear, "nextAttemptAt": platformstate.Clear, "output": out, "steps": []any{recoveryMap{"name": "release-roll", "status": "done", "startedAt": start, "completedAt": now, "mode": "in-place-draining-source"}}}
		if roll.FirstStartedAt == nil {
			patch["firstStartedAt"] = start
		}
		return tx.Journal.PatchOperation(ctx, roll.ID, patch, opFence(*roll))
	})
}

func reportedRelease(rel *platformstate.GatewayRelease, version string) bool {
	tag := textField(rel.Payload, "imageTag")
	ref, _, _ := strings.Cut(tag, "@")
	return version != "" && (version == tag || version == ref)
}

// Kubernetes cannot update a running pod's GATEWAY_IMAGE_TAG. Accept that
// historical label only on the unchanged containers that attested it.
func (d *deploymentReconciler) drainingSourceVersion(ctx context.Context, root platformstate.GatewayRoot, pod surge.SurgePod, version string) (bool, error) {
	rel, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil || rel == nil || value(rel.Note) != sourceRepairNote || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return false, err
	}
	op, err := d.store.Journal.GetOperation(ctx, rel.CreatedBy)
	if err != nil || op == nil || op.Status != "succeeded" || op.Kind != "restart-gateway" || op.SourceRuntimeRecovery["podUid"] != pod.UID || op.Input["gatewayId"] != root.GatewayID {
		return false, err
	}
	roll, err := d.store.Journal.GetOperation(ctx, textField(nestedMap(op.SourceRuntimeRecovery, "release"), "operationId"))
	if err != nil || roll == nil || roll.Status != "succeeded" || roll.Kind != "rollout" || value(roll.CreatedBy) != op.ID || roll.Input["gatewayId"] != root.GatewayID || number(roll.Input["targetRelease"]) != int64(rel.Release) {
		return false, err
	}
	p := nestedMap(roll.Output, "inPlaceSource")
	return p["podUid"] == pod.UID && p["podName"] == pod.Name && p["reportedVersion"] == version && p["gatewayImageId"] == pod.ObservedGatewayImage && p["edgeImageId"] == pod.ObservedEdgeImage && p["gatewayContainerId"] == pod.GatewayContainerID && p["edgeContainerId"] == pod.EdgeContainerID, nil
}
