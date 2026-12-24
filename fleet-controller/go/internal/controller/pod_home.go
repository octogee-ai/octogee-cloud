package controller

import (
	"context"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"math"
)

func podHomeSize(root platformstate.GatewayRoot, profiles map[string]any) (int, error) {
	name := value(root.SizingProfile)
	if _, ok := profiles[name]; !ok {
		root.SizingProfile = nil
	}
	var eligible = make(map[string]any)
	for key, v := range profiles {
		p, _ := v.(map[string]any)
		if nestedMap(p, "computer")["runtime"] == "cluster" {
			eligible[key] = v
		}
	}
	c, err := gatewayComputer(root, eligible, false)
	if err != nil {
		return 0, err
	}
	n, ok := c["homeSizeGiB"].(float64)
	if !ok || n < 1 || n > math.MaxInt32 || n != math.Trunc(n) {
		return 0, errors.New("invalid isolated pod home size")
	}
	return int(n), nil
}

func (d *deploymentReconciler) ensurePodHome(ctx context.Context, root platformstate.GatewayRoot) error {
	return d.ensurePodHomeInNamespace(ctx, root, d.gatewayNS())
}

func (d *deploymentReconciler) ensurePodHomeInNamespace(ctx context.Context, root platformstate.GatewayRoot, ns string) error {
	if ns == "" {
		ns = d.gatewayNS()
	}
	id := root.GatewayID
	name := "octogee-gateway-" + id + "-data"
	const kind = "PersistentVolumeClaim"
	existing, ok, err := d.k8s.GetResource(ctx, "v1", kind, ns, name)
	if err != nil {
		return err
	}
	if ok {
		meta := nestedMap(existing, "metadata")
		modes, _ := nestedMap(existing, "spec")["accessModes"].([]any)
		if meta["name"] != name || meta["namespace"] != ns || nestedMap(meta, "labels")["octogee.ai/gateway-id"] != id || meta["deletionTimestamp"] != nil || len(modes) != 1 || modes[0] != "ReadWriteOncePod" {
			return fmt.Errorf("isolated gateway %s needs its own ReadWriteOncePod home", id)
		}
		return nil
	}
	if root.LiveRelease != nil {
		return fmt.Errorf("refusing to replace missing home claim %s of a served gateway", name)
	}
	cfg, err := d.store.Config.GetOrchestrator(ctx)
	if err != nil {
		return err
	}
	if cfg == nil {
		return errors.New("missing pod home sizing configuration")
	}
	size, err := podHomeSize(root, cfg.SizingProfiles)
	if err != nil {
		return err
	}
	path, err := kube.ResourcePath("v1", kind, ns, "")
	if err != nil {
		return err
	}
	manifest := map[string]any{
		"apiVersion": "v1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{"app.kubernetes.io/managed-by": "glm-controller", "octogee.ai/gateway-id": id}},
		"spec":     map[string]any{"accessModes": []string{"ReadWriteOncePod"}, "resources": map[string]any{"requests": map[string]any{"storage": fmt.Sprintf("%dGi", size)}}},
	}
	if err := d.checkWrite(ctx, root); err != nil {
		return err
	}
	return d.k8s.Create(ctx, path, manifest, nil)
}
