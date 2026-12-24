package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type clusterEvent struct {
	Metadata                                             kube.ObjectMeta
	InvolvedObject                                       struct{ Kind, Name, Namespace, UID string }
	Reason, Type, Message, FirstTimestamp, LastTimestamp string
	Count                                                int
}

var disruptionCauses = map[string]string{
	"Preempting":           "kubelet_critical_preemption",
	"NodeShutdown":         "node_shutdown_unconfirmed",
	"Killing":              "pod_termination_observed",
	"FailedPreStopHook":    "prestop_hook_failure",
	"FailedScheduling":     "scheduler_pending",
	"TaintManagerEviction": "taint_manager_eviction",
	"Evicted":              "pod_evicted_unclassified",
}

type nodeView struct {
	name, uid, provider, instance, zone, capacity, compute string
	last                                                   int64
}
type podView struct {
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Node     string `json:"nodeName"`
	Phase    string `json:"phase"`
	Reason   string `json:"reason"`
	Gateway  string `json:"gatewayId"`
	Instance string `json:"gatewayInstance"`
	Class    string `json:"gatewayClass"`
	last     int64
}
type disruptionObserver struct {
	d            *deploymentReconciler
	metrics      *adminapi.MetricsRegistry
	cluster      string
	emit         func(string)
	onDisruption func()
	nodes        map[string]nodeView
	pods         map[string]podView
	seen         map[string]int64
}

func newDisruptionObserver(d *deploymentReconciler, metrics *adminapi.MetricsRegistry, cluster string, emit func(string)) *disruptionObserver {
	for _, capacity := range []string{"spot", "on-demand", "unknown"} {
		metrics.InitializeDisruptionObservation(adminapi.DisruptionObservationSample{Cause: disruptionCauses["Preempting"], Source: "kubernetes_event", CapacityClass: capacity, Namespace: d.gatewayNS()})
	}
	return &disruptionObserver{d: d, metrics: metrics, cluster: cluster, emit: emit, nodes: map[string]nodeView{}, pods: map[string]podView{}, seen: map[string]int64{}}
}

// Keep only the identities needed to join a late event after its pod or node disappears.
func (o *disruptionObserver) snapshot(now int64) bool {
	nodes, pods, ok := o.d.cache.GatewayTopology()
	if !ok {
		return false
	}
	cutoff := now - time.Hour.Milliseconds()
	for k, v := range o.nodes {
		if v.last < cutoff {
			delete(o.nodes, k)
		}
	}
	for k, v := range o.pods {
		if v.last < cutoff {
			delete(o.pods, k)
		}
	}
	for k, v := range o.seen {
		if v < cutoff {
			delete(o.seen, k)
		}
	}
	snap := adminapi.DisruptionSnapshotSample{NowMs: now}
	for _, n := range nodes {
		l := n.Metadata.Labels
		v := nodeView{name: n.Metadata.Name, uid: n.Metadata.UID, provider: textField(n.Spec, "providerID"), instance: n.Metadata.Annotations["container.googleapis.com/instance_id"], zone: l["topology.kubernetes.io/zone"], compute: l["cloud.google.com/compute-class"], last: now}
		if path := strings.Split(v.provider, "/"); v.zone == "" && len(path) > 3 {
			v.zone = path[3]
		}
		switch {
		case l["cloud.google.com/gke-spot"] == "true" || l["cloud.google.com/gke-provisioning"] == "spot":
			v.capacity = "spot"
			snap.SpotNodes++
		case l["cloud.google.com/gke-spot"] == "false" || l["cloud.google.com/gke-provisioning"] == "standard":
			v.capacity = "on-demand"
			snap.OnDemandNodes++
		default:
			v.capacity = "unknown"
			snap.UnknownNodes++
		}
		o.nodes[v.name] = v
	}
	for _, p := range pods {
		l := p.Metadata.Labels
		id := valueOr(l["gateway-id"], l["octogee.io/gateway-id"])
		if id == "" {
			continue
		}
		v := podView{Name: p.Metadata.Name, UID: p.Metadata.UID, Gateway: id, Instance: l["gateway-instance"], Class: l["gateway-class"], Node: textField(p.Spec, "nodeName"), Phase: textField(p.Status, "phase"), Reason: textField(p.Status, "reason"), last: now}
		o.pods[valueOr(v.UID, v.Name)] = v
		snap.GatewayPods++
		if v.Phase == "Pending" {
			snap.PendingGatewayPods++
		}
	}
	o.metrics.RecordDisruptionSnapshot(snap)
	return true
}

func (o *disruptionObserver) tick(ctx context.Context) error {
	now := o.d.now().UnixMilli()
	if o.d.cache == nil || o.d.k8s == nil || !o.snapshot(now) {
		return nil
	}
	q := map[string]string{"limit": "500"}
	cursors := map[string]bool{}
	records := map[string]map[string]any{}
	for {
		var list kube.K8sList[clusterEvent]
		if err := o.d.k8s.List(ctx, "/api/v1/events", q, &list); err != nil {
			return err
		}
		for _, evt := range list.Items {
			if err := o.observe(ctx, evt, now, records); err != nil {
				return err
			}
		}
		cursor := list.Metadata.Continue
		if cursor == "" {
			return nil
		}
		if cursors[cursor] {
			return errors.New("repeated Kubernetes event cursor")
		}
		cursors[cursor] = true
		q["continue"] = cursor
	}
}

func (o *disruptionObserver) observe(ctx context.Context, event clusterEvent, now int64, records map[string]map[string]any) error {
	obj := event.InvolvedObject
	cause := disruptionCauses[event.Reason]
	if cause == "" || obj.Name == "" || obj.Namespace != "" && !slices.Contains(o.d.gatewayNamespaces(), obj.Namespace) {
		return nil
	}
	key := valueOr(event.Metadata.UID, strings.Join([]string{event.Reason, obj.Namespace, obj.Name, event.Message}, "\x00"))
	if _, ok := o.seen[key]; ok {
		return nil
	}
	var node nodeView
	var pod podView
	switch obj.Kind {
	case "Node":
		node = o.nodes[obj.Name]
		if node.uid != "" && obj.UID != "" && obj.UID != node.uid {
			return nil
		}
		if node.name == "" {
			node.name = obj.Name
		}
	case "Pod":
		if obj.UID != "" {
			pod = o.pods[obj.UID]
		} else {
			for _, p := range o.pods {
				if p.Name == obj.Name && p.last > pod.last {
					pod = p
				}
			}
		}
		if pod.Name != obj.Name || pod.Gateway == "" {
			return nil
		}
		node = o.nodes[pod.Node]
	default:
		return nil
	}
	var affected []podView
	ids := map[string]bool{}
	for _, p := range o.pods {
		if node.name != "" && p.Node == node.name || pod.Name != "" && p.Name == pod.Name && p.UID == pod.UID {
			affected = append(affected, p)
			ids[p.Gateway] = true
		}
	}
	if len(affected) == 0 {
		return nil
	}
	slices.SortFunc(affected, func(a, b podView) int { return strings.Compare(a.UID, b.UID) })
	var gateways []map[string]any
	for id := range ids {
		if records[id] == nil {
			record, err := o.gateway(ctx, id)
			if err != nil {
				return err
			}
			records[id] = record
		}
		gateways = append(gateways, records[id])
	}
	slices.SortFunc(gateways, func(a, b map[string]any) int {
		return strings.Compare(textField(a, "gatewayId"), textField(b, "gatewayId"))
	})
	confidence, severity := "observed", "INFO"
	if event.Reason == "NodeShutdown" {
		confidence = "unconfirmed"
	}
	if event.Reason == "NodeShutdown" || event.Reason == "Preempting" || event.Reason == "FailedPreStopHook" {
		severity = "WARNING"
	}
	capacity := valueOr(node.capacity, "unknown")
	fields := map[string]any{"uid": key, "reason": event.Reason, "type": event.Type, "message": event.Message, "namespace": obj.Namespace, "objectKind": obj.Kind, "objectName": obj.Name, "objectUid": obj.UID, "firstTimestamp": event.FirstTimestamp, "lastTimestamp": event.LastTimestamp, "count": event.Count}
	eventNS := valueOr(obj.Namespace, o.d.gatewayNS())
	body, err := json.Marshal(map[string]any{"schema": "octogee.disruption.v1", "recordType": "disruption_observation", "observedAt": time.UnixMilli(now).UTC().Format(time.RFC3339Nano), "environment": o.d.releaseEnvironment, "cluster": o.cluster, "namespace": eventNS, "source": "kubernetes_event", "cause": cause, "confidence": confidence, "severity": severity, "event": fields, "nodeName": node.name, "nodeUid": node.uid, "providerId": node.provider, "gceInstanceId": node.instance, "zone": node.zone, "capacityClass": capacity, "computeClass": node.compute, "affectedPods": affected, "affectedGateways": gateways})
	if err != nil {
		return err
	}
	o.seen[key] = now
	o.metrics.RecordDisruptionObservation(adminapi.DisruptionObservationSample{Cause: cause, Source: "kubernetes_event", CapacityClass: capacity, Namespace: eventNS, NowMs: now})
	o.emit(string(body))
	if o.onDisruption != nil && isEvictionDisruptionReason(event.Reason) {
		o.onDisruption()
	}
	return nil
}

func isEvictionDisruptionReason(reason string) bool {
	switch reason {
	case "Preempting", "NodeShutdown", "Killing", "TaintManagerEviction", "Evicted":
		return true
	default:
		return false
	}
}

func (o *disruptionObserver) gateway(ctx context.Context, id string) (map[string]any, error) {
	assignments, operations := []map[string]any{}, []map[string]any{}
	result := map[string]any{"gatewayId": id}
	root, e := o.d.store.Gateways.GetRoot(ctx, id)
	if e != nil {
		return nil, e
	}
	if root != nil {
		result["gatewayClass"], result["desiredStatus"], result["builderSlug"] = root.GatewayClass, root.DesiredStatus, root.BuilderSlug
	}
	rows, e := o.d.store.Gateways.ListAssignments(ctx, id, 0)
	if e != nil {
		return nil, e
	}
	for _, row := range rows {
		assignments = append(assignments, map[string]any{"uid": row.UID, "slug": row.Slug})
	}
	ops, e := o.d.store.Journal.ListOperationsByGateway(ctx, id, 0)
	if e != nil {
		return nil, e
	}
	for _, op := range ops {
		if op.Status == "pending" || op.Status == "running" {
			operations = append(operations, map[string]any{"id": op.ID, "kind": op.Kind, "status": op.Status, "origin": op.Origin})
		}
	}
	result["assignments"], result["operations"] = assignments, operations
	return result, nil
}
