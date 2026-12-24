package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func (d *deploymentReconciler) observePodBlockers(ctx context.Context) error {
	if !d.cache.HasSynced() {
		return nil
	}
	runtimes, err := d.store.FleetRegistry.List(ctx, "cluster")
	if err != nil {
		return err
	}
	ids := make([]string, len(runtimes))
	for i, r := range runtimes {
		ids[i] = r.GatewayID
	}
	roots, err := d.store.Gateways.GetRoots(ctx, ids)
	if err != nil {
		return err
	}
	var failures []error
	for _, rt := range runtimes {
		id := rt.GatewayID
		root := roots[id]
		if root.GatewayClass != "isolated" || root.DesiredStatus != "running" {
			continue
		}
		old := textField(rt.LastError, "message")
		if old != "" && !strings.HasPrefix(old, "home claim ") && !strings.HasPrefix(old, "the isolated gateway image ") && !strings.HasPrefix(old, "the gateway pod cannot be scheduled:") {
			continue
		}
		reason, err := d.podBlocker(ctx, root)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s pod observation: %w", id, err))
			continue
		}
		reason = strings.Join(strings.Fields(reason), " ")
		if old == reason {
			continue
		}
		last := map[string]any{"message": nil, "at": nil}
		if reason != "" {
			last["message"], last["at"] = reason, d.now().UnixMilli()
		}
		if err := d.store.FleetRegistry.Patch(ctx, id, map[string]any{"lastError": last}, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (d *deploymentReconciler) podBlockerNamespaces(ctx context.Context) []string {
	if ctx != nil {
		if ns, ok := ctx.Value(gatewayNamespaceContextKey{}).(string); ok && strings.TrimSpace(ns) != "" {
			ns = strings.TrimSpace(ns)
			out := []string{ns}
			for _, candidate := range d.gatewayNamespaces() {
				if candidate != ns {
					out = append(out, candidate)
				}
			}
			return out
		}
	}
	if namespaces := d.gatewayNamespaces(); len(namespaces) > 0 {
		return namespaces
	}
	return []string{d.effectiveGatewayNS(ctx)}
}

func (d *deploymentReconciler) podBlocker(ctx context.Context, root platformstate.GatewayRoot) (string, error) {
	id := root.GatewayID
	pending := ""
	claimNS := ""
	if root.Allocation == nil || root.Allocation.EphemeralHomeGiB == nil {
		name := "octogee-gateway-" + id + "-data"
		var claim map[string]any
		for _, ns := range d.podBlockerNamespaces(ctx) {
			foundClaim, ok, err := d.k8s.GetResource(ctx, "v1", "PersistentVolumeClaim", ns, name)
			if err != nil {
				return "", err
			}
			if !ok {
				continue
			}
			if claimNS != "" {
				return "", fmt.Errorf("home claim %s exists in multiple namespaces (%s and %s)", name, claimNS, ns)
			}
			claim = foundClaim
			claimNS = ns
		}
		if claimNS == "" {
			return "home claim " + name + " is missing", nil
		}
		if nestedMap(claim, "status")["phase"] == "Pending" {
			meta := nestedMap(claim, "metadata")
			var events kube.K8sList[struct {
				clusterEvent
				EventTime string
			}]
			if err := d.k8s.List(ctx, "/api/v1/namespaces/"+claimNS+"/events", map[string]string{"fieldSelector": "involvedObject.kind=PersistentVolumeClaim,involvedObject.name=" + name}, &events); err != nil {
				return "", err
			}
			var latest, warning string
			var last, failed time.Time
			for _, ev := range events.Items {
				if uid := ev.InvolvedObject.UID; uid != "" && meta["uid"] != uid {
					continue
				}
				at, _ := time.Parse(time.RFC3339Nano, valueOr(ev.LastTimestamp, valueOr(ev.EventTime, ev.Metadata.CreationTimestamp)))
				if latest == "" || at.After(last) {
					latest, last = ev.Message, at
				}
				if ev.Type == "Warning" && (warning == "" || at.After(failed)) {
					warning, failed = ev.Reason+": "+ev.Message, at
				}
			}
			if warning != "" {
				return "home claim " + name + " cannot bind: " + warning, nil
			}
			created, e := time.Parse(time.RFC3339Nano, textField(meta, "creationTimestamp"))
			if elapsed := d.now().Sub(created); e == nil && elapsed >= 5*time.Minute {
				pending = fmt.Sprintf("home claim %s has been pending for %d minutes", name, elapsed/time.Minute)
				if latest != "" {
					pending += ": " + latest
				}
			}
		}
	}
	var pods []kube.K8sObject
	var listNamespaces []string
	if claimNS != "" {
		if d.cache != nil && d.cache.NamespaceName() == claimNS {
			pods = d.cache.ListGatewayPods(id)
		} else {
			listNamespaces = []string{claimNS}
		}
	} else {
		cacheNS := ""
		if d.cache != nil {
			cacheNS = d.cache.NamespaceName()
			pods = append(pods, d.cache.ListGatewayPods(id)...)
		}
		for _, ns := range d.podBlockerNamespaces(ctx) {
			if ns != "" && ns != cacheNS {
				listNamespaces = append(listNamespaces, ns)
			}
		}
	}
	if len(listNamespaces) > 0 && d.k8s != nil {
		for _, ns := range listNamespaces {
			list, err := d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+id)
			if err != nil {
				return "", err
			}
			if list == nil || list.Items == nil || list.Metadata.Continue != "" {
				return "", errors.New("incomplete gateway pod observation")
			}
			pods = append(pods, list.Items...)
		}
	}
	for _, pod := range pods {
		if revision := pod.Metadata.Labels["gateway-instance"]; revision != "" && revision != id {
			continue
		}
		conditions, _ := pod.Status["conditions"].([]any)
		for _, item := range conditions {
			condition, _ := item.(map[string]any)
			if condition["type"] != "PodScheduled" || condition["status"] != "False" || condition["reason"] != "Unschedulable" {
				continue
			}
			nodes, err := d.k8s.ListResources(ctx, "v1", "Node", "", "kubernetes.io/arch=amd64")
			if err != nil {
				return "", err
			}
			if len(nodes.Items) == 0 {
				return "the isolated gateway image is linux/amd64 only, and this cluster has no amd64 node", nil
			}
			return "the gateway pod cannot be scheduled: " + valueOr(textField(condition, "message"), "Unschedulable"), nil
		}
	}
	return pending, nil
}
