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
	unknown := GatewayPodDiagnostics{Status: PodStatusUnknown}
	if c == nil || c.Namespace == "" || id == "" {
		return unknown, errors.New("gateway identity unavailable")
	}
	all, err := c.ListResources(ctx, "v1", "Pod", c.Namespace, "app=octogee-gateway")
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
		if gateway == "" || labels["octogee.io/gateway-id"] != "" && labels["octogee.io/gateway-id"] != gateway {
			return unknown, errors.New("ambiguous gateway pod identity")
		}
		if gateway == id {
			pods = append(pods, p)
		}
	}
	return BuildGatewayPodDiagnostics(pods, nil, nil, time.Now().UnixMilli()), nil
}
