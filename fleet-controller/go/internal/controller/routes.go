package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func vmRoutes(records []platformstate.FleetRegistryRecord) (map[string]string, error) {
	out := map[string]string{}
	for _, r := range records {
		if value(r.Runtime) != "gce-vm" || r.VM["status"] != "RUNNING" || r.VMHome["idleSleep"] != nil || r.IdleCoachPending() {
			continue
		}
		ip := net.ParseIP(textField(r.VM, "internalIp"))
		if r.GatewayID == "" || textField(r.VM, "instanceId") == "" || ip == nil || ip.IsUnspecified() || ip.IsLoopback() || !ip.IsPrivate() {
			return nil, fmt.Errorf("incomplete VM route for %s", r.GatewayID)
		}
		out[r.GatewayID] = ip.String()
	}
	return out, nil
}
func (d *deploymentReconciler) publishVMRoutes(ctx context.Context) error {
	name := d.env["GATEWAY_VM_ROUTES_CONFIGMAP"]
	if name == "" || d.k8s == nil {
		return nil
	}
	d.routesMu.Lock()
	defer d.routesMu.Unlock()
	rows, err := d.store.FleetRegistry.List(ctx, "gce-vm")
	if err != nil {
		return err
	}
	routes, err := vmRoutes(rows)
	if err != nil {
		return err
	}
	data, err := json.Marshal(routes)
	if err != nil {
		return err
	}
	return d.writeVMRoutes(ctx, name, string(data))
}

func (d *deploymentReconciler) writeVMRoutes(ctx context.Context, name, data string) error {
	current, exists, err := d.k8s.GetResource(ctx, "v1", "ConfigMap", d.namespace, name)
	if err != nil {
		return err
	}
	var out kube.K8sObject
	if exists {
		// The TypeScript controller used kubectl apply. Update only our
		// route key at the observed version, even when kubectl owns it.
		meta := nestedMap(current, "metadata")
		labels := nestedMap(meta, "labels")
		version := textField(meta, "resourceVersion")
		if meta["name"] != name || meta["namespace"] != d.namespace || version == "" || meta["deletionTimestamp"] != nil ||
			labels["app.kubernetes.io/managed-by"] != "glm-controller" || labels["octogee.ai/controller"] != "cowboy" {
			return errors.New("VM route ConfigMap ownership changed")
		}
		if nestedMap(current, "data")["routes.json"] == data {
			return nil
		}
		path, err := kube.ResourcePath("v1", "ConfigMap", d.namespace, name)
		if err != nil {
			return err
		}
		patch := map[string]any{"metadata": map[string]string{"resourceVersion": version}, "data": map[string]string{"routes.json": data}}
		if err := d.k8s.PatchJSONMerge(ctx, path, patch, &out); err != nil {
			return err
		}
	} else {
		path, err := kube.ResourcePath("v1", "ConfigMap", d.namespace, "")
		if err != nil {
			return err
		}
		manifest := map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": name, "namespace": d.namespace, "labels": map[string]string{"app.kubernetes.io/managed-by": "glm-controller", "octogee.ai/controller": "cowboy"}},
			"data":     map[string]string{"routes.json": data},
		}
		if err := d.k8s.Create(ctx, path, manifest, &out); err != nil {
			return err
		}
	}
	if out.Metadata.ResourceVersion == "" {
		return nil
	}
	prompt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	consumers, err := d.k8s.ListResources(prompt, "v1", "Pod", d.namespace, "octogee.ai/vm-route-consumer=true")
	if err != nil {
		return nil
	}
	for _, pod := range consumers.Items {
		path, err := kube.ResourcePath("v1", "Pod", d.namespace, pod.Metadata.Name)
		if err != nil {
			continue
		}
		_ = d.k8s.PatchJSONMerge(prompt, path, map[string]any{"metadata": map[string]any{"resourceVersion": pod.Metadata.ResourceVersion, "annotations": map[string]string{"octogee.ai/vm-routes-version": out.Metadata.ResourceVersion}}}, nil)
	}
	return nil
}
func verifyPinnedBundle(root platformstate.GatewayRoot, bundle map[string]any, rel *platformstate.GatewayRelease, bridge string) error {
	identity, _ := bundle["builderIdentity"].(map[string]any)
	if value(root.OwnerUID) == "" || value(root.BuilderSlug) == "" || identity["ownerUid"] != *root.OwnerUID || identity["builderSlug"] != *root.BuilderSlug || bundle["gatewayId"] != root.GatewayID {
		return errors.New("VM bundle owner mismatch")
	}
	if root.Allocation != nil && (identity["leaseId"] != root.Allocation.LeaseID || number(identity["generation"]) != int64(root.Allocation.Generation)) {
		return errors.New("VM runtime allocation superseded")
	}
	if rel == nil || rel.GatewayID != root.GatewayID || rel.Release != root.DesiredRelease || helm.CanonicalFingerprint(rel.Payload) != rel.PayloadHash {
		return errors.New("VM release unavailable")
	}
	aliases, _ := bundle["hostAliases"].(map[string]any)
	if len(aliases) == 0 || net.ParseIP(bridge) == nil {
		return errors.New("VM bridge unavailable")
	}
	for _, v := range aliases {
		if v != bridge {
			return errors.New("VM bridge changed")
		}
	}
	profiles, _ := rel.Payload["profileImages"].(map[string]any)
	gateway, _ := profiles["isolated"].(map[string]any)
	if gateway == nil {
		gateway, _ = profiles["builder"].(map[string]any)
	}
	edge, _ := rel.Payload["gatewayEdgeImage"].(map[string]any)
	required := map[string]map[string]any{"gateway": gateway, "gateway-edge": edge}
	containers, _ := bundle["containers"].([]any)
	for _, item := range containers {
		c, _ := item.(map[string]any)
		name := textField(c, "name")
		if name != "gateway" && name != "gateway-edge" {
			continue
		}
		image := required[name]
		ref := surge.ImmutableImage(textField(image, "imageRepository") + ":" + textField(image, "imageTag"))
		if ref == "" || surge.ImmutableImage(textField(c, "image")) != ref {
			return errors.New("VM bundle differs from desired release")
		}
		delete(required, name)
	}
	if len(required) > 0 {
		return errors.New("incomplete VM bundle")
	}
	if raw, ok := bundle["openshell"]; ok && raw != nil {
		if _, err := decodeOpenShellAny(raw); err != nil {
			return fmt.Errorf("invalid VM bundle openshell config: %w", err)
		}
	}
	return nil
}
func (d *deploymentReconciler) bridgeIP(ctx context.Context) (string, error) {
	if d.k8s == nil {
		return "", errors.New("Kubernetes unavailable")
	}
	name := valueOr(d.env["GATEWAY_VM_BRIDGE_SERVICE"], "octogee-vm-bridge")
	svc, ok, err := d.k8s.GetResource(ctx, "v1", "Service", d.namespace, name)
	if err != nil {
		return "", err
	}
	status, _ := svc["status"].(map[string]any)
	lb, _ := status["loadBalancer"].(map[string]any)
	items, _ := lb["ingress"].([]any)
	if !ok || len(items) == 0 {
		return "", errors.New("VM bridge not provisioned")
	}
	entry, _ := items[0].(map[string]any)
	ip := net.ParseIP(textField(entry, "ip"))
	if ip == nil || !ip.IsPrivate() {
		return "", errors.New("VM bridge has no private address")
	}
	return ip.String(), nil
}
func (d *deploymentReconciler) checkPinnedVM(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, bridge string) error {
	bundle, _, err := tx.Gateways.GetVMRuntime(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return err
	}
	return verifyPinnedBundle(root, bundle, rel, bridge)
}
