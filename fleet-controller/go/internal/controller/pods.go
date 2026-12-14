package controller

import (
	"context"
	"errors"
	"fmt"

	"sort"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func podConditionReady(pod kube.K8sObject) bool {
	if pod.Metadata.DeletionTimestamp != "" || pod.Status["phase"] != "Running" {
		return false
	}
	conditions, _ := pod.Status["conditions"].([]any)
	for _, c := range conditions {
		cond, _ := c.(map[string]any)
		if cond["type"] == "Ready" && cond["status"] == "True" {
			return true
		}
	}
	return false
}

func observeSurgePods(id string, pods []kube.K8sObject) ([]surge.SurgePod, error) {
	out := make([]surge.SurgePod, 0, len(pods))
	for _, p := range pods {
		if p.Metadata.UID == "" || p.Metadata.Name == "" || p.Metadata.Labels["gateway-id"] != id || p.Metadata.DeletionTimestamp != "" || p.Status["phase"] != "Running" {
			return nil, errors.New("waiting for a stable pod set")
		}
		pod := surge.SurgePod{UID: p.Metadata.UID, Name: p.Metadata.Name, PodIP: textField(p.Status, "podIP"), Ready: podConditionReady(p)}
		containers, _ := p.Spec["containers"].([]any)
		statuses, _ := p.Status["containerStatuses"].([]any)
		for _, v := range containers {
			c, _ := v.(map[string]any)
			if c["name"] == "gateway" {
				pod.Image = textField(c, "image")
			}
			if c["name"] == "gateway-edge" {
				pod.EdgeImage = textField(c, "image")
			}
		}
		for _, v := range statuses {
			c, _ := v.(map[string]any)
			state, _ := c["state"].(map[string]any)
			switch c["name"] {
			case "gateway":
				pod.GatewayContainerID = textField(c, "containerID")
				pod.GatewayContainerRunning = state["running"] != nil
				pod.ObservedGatewayImage = textField(c, "imageID")
			case "gateway-edge":
				if state["running"] != nil {
					pod.EdgeContainerID = textField(c, "containerID")
					pod.ObservedEdgeImage = textField(c, "imageID")
				}
			}
		}
		if pod.PodIP == "" || !pod.GatewayContainerRunning || surge.ImmutableImage(pod.Image) == "" || surge.ImmutableImage(pod.Image) != surge.ImmutableImage(pod.ObservedGatewayImage) || surge.ImmutableImage(pod.EdgeImage) == "" || surge.ImmutableImage(pod.EdgeImage) != surge.ImmutableImage(pod.ObservedEdgeImage) {
			return nil, fmt.Errorf("waiting for installed container images on %s", pod.Name)
		}
		out = append(out, pod)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out, nil
}

func expiredServingSharedHeartbeat(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64) int64 {
	if root.GatewayClass != "shared" || (root.DesiredStatus != "running" && root.DesiredStatus != "draining") ||
		root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt == nil ||
		rt.GatewayID != root.GatewayID || rt.Release != root.DesiredRelease || rt.Lifecycle != "serving" {
		return 0
	}
	at := number(rt.Heartbeat["lastHeartbeatAt"])
	if at <= 0 || now-at <= surge.GatewayUnreachableAfterMs {
		return 0
	}
	return at
}

func (d *deploymentReconciler) sharedReadiness(ctx context.Context, root platformstate.GatewayRoot, payload map[string]any) error {
	id := root.GatewayID
	pods := d.cache.ListGatewayPods(id)
	if len(pods) == 0 {
		return nil
	}
	if d.k8s == nil || d.surge == nil {
		return errors.New("shared readiness client unavailable")
	}
	observed, err := observeSurgePods(id, pods)
	if err != nil {
		return err
	}
	if len(observed) > 2 {
		return errors.New("ambiguous surge roster")
	}
	edge, _ := payload["gatewayEdgeImage"].(map[string]any)
	tag := textField(payload, "imageTag")
	image := textField(payload, "imageRepository") + ":" + tag
	edgeImage := textField(edge, "imageRepository") + ":" + textField(edge, "imageTag")
	var target, source *surge.SurgePod
	for i := range observed {
		p := &observed[i]
		if p.Ready {
			if source != nil {
				return errors.New("multiple ready pods")
			}
			source = p
		} else if p.Image == image && p.EdgeImage == edgeImage && target == nil {
			target = p
		} else {
			return errors.New("ambiguous or stale standby pod")
		}
	}
	if target == nil {
		return nil
	}
	if source != nil {
		rows, err := d.store.Gateways.ListAssignments(ctx, id, 0)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return d.assignedSurge(ctx, &sharedSession{db: d.store, root: root, rows: rows, target: target.UID, now: d.now}, payload, observed, *source, *target)
		}
	}
	check := func(ctx context.Context) ([]platformstate.GatewayAssignment, int64, error) {
		var expiredAt int64
		var assignments []platformstate.GatewayAssignment
		err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "surge.verify-shared-roster", ReadOnly: true}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || current.RuntimeRestartFence != nil || current.RetirementClaim != nil {
				return errors.New("gateway changed during surge")
			}
			assignments, err = tx.Gateways.ListAssignments(ctx, id, 0)
			if err != nil {
				return err
			}
			if source == nil && len(assignments) > 0 {
				rt, err := tx.FleetRegistry.Get(ctx, id)
				if err != nil {
					return err
				}
				expiredAt = expiredServingSharedHeartbeat(*current, rt, d.now().UnixMilli())
			}
			for _, row := range assignments {
				u, err := tx.Users.Get(ctx, row.UID)
				if err != nil {
					return err
				}
				if u == nil || value(u.Slug) != row.Slug || u.Gateway == nil || u.Gateway.GatewayID != id || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil {
					return errors.New("assignment ownership changed during surge")
				}
			}
			return nil
		})
		if err == nil {
			_, err = d.freshPods(ctx, id, observed)
		}
		return assignments, expiredAt, err
	}
	return d.surge.ReleaseSharedIfSettled(ctx, id, *target, source, tag, check)
}
