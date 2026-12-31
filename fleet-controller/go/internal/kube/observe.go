package kube

import (
	"context"
	"errors"
	"time"
)

func gatewayLabel(labels map[string]string) string {
	if id := labels["gateway-id"]; id != "" {
		return id
	}
	return labels["octogee.io/gateway-id"]
}
func (c *Client) ObserveGatewayPods(ctx context.Context, id string) (GatewayPodDiagnostics, error) {
	if c == nil {
		return GatewayPodDiagnostics{Status: PodStatusUnknown}, errors.New("gateway identity unavailable")
	}
	return c.ObserveGatewayPodsInNamespace(ctx, c.Namespace, id)
}

func (c *Client) ObserveGatewayPodsInNamespace(ctx context.Context, namespace, id string) (GatewayPodDiagnostics, error) {
	unknown := GatewayPodDiagnostics{Status: PodStatusUnknown}
	if c == nil || namespace == "" || id == "" {
		return unknown, errors.New("gateway identity unavailable")
	}
	all, err := c.ListResources(ctx, "v1", "Pod", namespace, "app=octogee-gateway")
	if err != nil {
		return unknown, err
	}
	if all.Items == nil || all.Metadata.Continue != "" || all.Metadata.ResourceVersion == "" {
		return unknown, errors.New("incomplete gateway pod observation")
	}
	var pods []K8sObject
	for _, p := range all.Items {
		labels := p.Metadata.Labels
		gateway := gatewayLabel(labels)
		if gateway == "" && labels["octogee.ai/pool-state"] == "standby" {
			continue
		}
		if gateway == "" || labels["octogee.io/gateway-id"] != "" && labels["octogee.io/gateway-id"] != gateway {
			return unknown, errors.New("ambiguous gateway pod identity")
		}
		if gateway == id {
			pods = append(pods, p)
		}
	}
	return BuildGatewayPodDiagnostics(pods, nil, nil, time.Now().UnixMilli()), nil
}

// GatewayTopology returns the node and pod identities from one completed informer snapshot.
func (f *FleetInformerCache) GatewayTopology() ([]K8sObject, []K8sObject, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil, nil, false
	}
	nodes := make([]K8sObject, 0, len(f.nodes))
	pods := make([]K8sObject, 0, len(f.pods))
	for _, n := range f.nodes {
		nodes = append(nodes, n)
	}
	for _, p := range f.pods {
		pods = append(pods, p)
	}
	return nodes, pods, true
}
