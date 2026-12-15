package kube

import (
	"context"
	"errors"
	"strings"
	"time"
)

// A terminated container can restart in a running pod. Both writers must have
// actually exited in a terminal pod during this allocation.
func writerTerminated(status map[string]any, since, through int64) bool {
	if status["phase"] != "Failed" && status["phase"] != "Succeeded" {
		return false
	}
	statuses, _ := status["containerStatuses"].([]any)
	finished := map[string]bool{}
	for _, raw := range statuses {
		c, _ := raw.(map[string]any)
		name, _ := c["name"].(string)
		if name != "gateway" && name != "gateway-edge" {
			continue
		}
		state, _ := c["state"].(map[string]any)
		term, _ := state["terminated"].(map[string]any)
		id, _ := term["containerID"].(string)
		stamp, _ := term["finishedAt"].(string)
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if finished[name] || len(state) != 1 || strings.TrimSpace(id) == "" || err != nil || at.UnixMilli() < since || at.UnixMilli() > through {
			return false
		}
		finished[name] = true
	}
	return len(finished) == 2
}

type WriterObservation struct {
	Missing, Terminal      bool
	ProviderID, InstanceID string
}

// ObserveWriter uses a direct API read. A filtered informer snapshot, an
// incomplete list, or a deletion timestamp cannot prove that a writer is gone.
func (c *Client) ObserveWriter(ctx context.Context, gateway, name, uid string, since, through int64, needNode bool) (WriterObservation, error) {
	var unknown WriterObservation
	if c == nil || c.Namespace == "" || gateway == "" || name == "" || uid == "" || since <= 0 || through < since {
		return unknown, errors.New("invalid writer observation scope")
	}
	path, err := ResourcePath("v1", "Pod", c.Namespace, "")
	if err != nil {
		return unknown, err
	}
	var list K8sList[K8sObject]
	// An unbound writer cannot be excluded by absence. Limit this initial
	// placement read to the expected pod name.
	query := map[string]string{}
	if needNode {
		query["fieldSelector"] = "metadata.name=" + name
	}
	if err := c.List(ctx, path, query, &list); err != nil {
		return unknown, err
	}
	if list.Items == nil || list.Metadata.ResourceVersion == "" || list.Metadata.Continue != "" {
		return unknown, errors.New("incomplete writer observation")
	}
	var pod *K8sObject
	for i := range list.Items {
		item := &list.Items[i]
		m := item.Metadata
		if m.Namespace != c.Namespace || m.Name == "" || strings.TrimSpace(m.UID) == "" {
			return unknown, errors.New("incomplete pod identity")
		}
		if m.UID != uid {
			continue
		}
		if pod != nil || m.Name != name || m.Labels["app"] != "octogee-gateway" || gatewayLabel(m.Labels) != gateway || m.Labels["octogee.io/gateway-id"] != "" && m.Labels["octogee.io/gateway-id"] != gateway {
			return unknown, errors.New("ambiguous writer identity")
		}
		pod = item
	}
	if pod == nil {
		return WriterObservation{Missing: !needNode}, nil
	}
	if writerTerminated(pod.Status, since, through) {
		return WriterObservation{Terminal: true}, nil
	}
	nodeName, _ := pod.Spec["nodeName"].(string)
	if !needNode || nodeName == "" {
		return unknown, nil
	}
	// A reused node name is not evidence of where this pod started.
	started, _ := pod.Status["startTime"].(string)
	start, err := time.Parse(time.RFC3339Nano, started)
	if err != nil || start.UnixMilli() > through {
		return unknown, nil
	}
	var nodes K8sList[K8sObject]
	if err := c.List(ctx, "/api/v1/nodes", map[string]string{"fieldSelector": "metadata.name=" + nodeName}, &nodes); err != nil {
		return unknown, err
	}
	if len(nodes.Items) != 1 || nodes.Metadata.ResourceVersion == "" || nodes.Metadata.Continue != "" {
		return unknown, nil
	}
	node := nodes.Items[0]
	created, err := time.Parse(time.RFC3339Nano, node.Metadata.CreationTimestamp)
	if node.Metadata.Name != nodeName || node.Metadata.UID == "" || err != nil || created.After(start) {
		return unknown, nil
	}
	facts := ParseNodeFacts(node)
	if facts.InstanceID == nil || facts.ProviderID == "" {
		return unknown, nil
	}
	return WriterObservation{ProviderID: facts.ProviderID, InstanceID: *facts.InstanceID}, nil
}
