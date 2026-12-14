package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const edgeIngressManager = "cowboy-fleet-ingress"

func ingressRules(raw string) ([]any, error) {
	invalid := errors.New("invalid gateway edge ingress base routes")
	var rules []any
	if json.Unmarshal([]byte(raw), &rules) != nil || len(rules) == 0 {
		return nil, invalid
	}
	for _, v := range rules {
		r, _ := v.(map[string]any)
		paths, _ := nestedMap(r, "http")["paths"].([]any)
		if textField(r, "host") == "" || len(paths) == 0 {
			return nil, invalid
		}
		for _, raw := range paths {
			p, _ := raw.(map[string]any)
			service := nestedMap(nestedMap(p, "backend"), "service")
			port := nestedMap(service, "port")
			if textField(p, "path") == "" || textField(p, "pathType") == "" || textField(service, "name") == "" || (textField(port, "name") == "") == (number(port["number"]) == 0) || number(port["number"]) < 0 || number(port["number"]) > 65535 {
				return nil, invalid
			}
		}
	}
	return rules, nil
}
func (d *deploymentReconciler) syncEdgeIngress(ctx context.Context) error {
	if d.k8s == nil || d.namespace == "" {
		return nil
	}
	name := valueOr(d.env["GATEWAY_EDGE_INGRESS_NAME"], "octogee-edge-ingress")
	routes := valueOr(d.env["EDGE_ROUTES_CONFIGMAP"], "octogee-edge-routes")
	cm, found, err := d.k8s.GetResource(ctx, "v1", "ConfigMap", d.namespace, routes)
	if err != nil || !found {
		return err
	}
	rules, err := ingressRules(textField(nestedMap(cm, "data"), "routes.json"))
	if err != nil {
		return err
	}
	const api = "networking.k8s.io/v1"
	path, err := kube.ResourcePath(api, "Ingress", d.namespace, name)
	if err != nil {
		return err
	}
	var live map[string]any
	found, err = d.k8s.Get(ctx, path, &live)
	if err != nil || !found {
		return err
	}
	meta := nestedMap(live, "metadata")
	if reflect.DeepEqual(rules, nestedMap(live, "spec")["rules"]) {
		managed, _ := meta["managedFields"].([]any)
		for _, v := range managed {
			f, _ := v.(map[string]any)
			if f["manager"] == edgeIngressManager && f["operation"] == "Apply" {
				return nil
			}
		}
	}
	if meta["name"] != name || textField(meta, "resourceVersion") == "" || meta["deletionTimestamp"] != nil {
		return errors.New("gateway edge ingress changed")
	}
	return d.k8s.ServerSideApply(ctx, path, map[string]any{"kind": "Ingress", "apiVersion": api, "metadata": map[string]any{"name": name, "namespace": d.namespace, "resourceVersion": meta["resourceVersion"]}, "spec": map[string]any{"rules": rules}}, edgeIngressManager, true, nil)
}
