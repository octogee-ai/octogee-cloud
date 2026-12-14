package kube

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PVCBlocker struct {
	Reason string `json:"reason"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

type IsolatedPodHomeStatus struct {
	PVCName     string       `json:"pvcName"`
	Exists      bool         `json:"exists"`
	Phase       string       `json:"phase,omitempty"`
	StorageSize string       `json:"storageSize,omitempty"`
	Blockers    []PVCBlocker `json:"blockers,omitempty"`
}

func DefaultIsolatedHomePVCName(gatewayID string) string {
	return fmt.Sprintf("octogee-gateway-%s-home", gatewayID)
}

func InspectIsolatedPodHome(ctx context.Context, client *Client, namespace, gatewayID, pvcName string) (*IsolatedPodHomeStatus, error) {
	if client == nil {
		return nil, errors.New("Kubernetes client is required")
	}
	if pvcName == "" {
		pvcName = DefaultIsolatedHomePVCName(gatewayID)
	}
	obj, ok, err := client.GetResource(ctx, "v1", "PersistentVolumeClaim", namespace, pvcName)
	if err != nil {
		return nil, err
	}
	status := &IsolatedPodHomeStatus{
		PVCName: pvcName,
		Exists:  ok,
	}
	if ok {
		st, _ := obj["status"].(map[string]any)
		status.Phase, _ = st["phase"].(string)
		spec, _ := obj["spec"].(map[string]any)
		res, _ := spec["resources"].(map[string]any)
		reqs, _ := res["requests"].(map[string]any)
		status.StorageSize, _ = reqs["storage"].(string)
		meta, _ := obj["metadata"].(map[string]any)
		if delTS, _ := meta["deletionTimestamp"].(string); delTS != "" {
			status.Blockers = append(status.Blockers, PVCBlocker{
				Reason: "pvc-terminating",
				Name:   pvcName,
				Detail: "PVC is currently terminating",
			})
		}
	}
	pods, err := client.ListResources(ctx, "v1", "Pod", namespace, "")
	if err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		if podReferencesPVC(pod, pvcName) {
			status.Blockers = append(status.Blockers, PVCBlocker{
				Reason: "pod-mounting-pvc",
				Name:   pod.Metadata.Name,
				Detail: fmt.Sprintf("Pod %s (%s) still mounts PVC %s", pod.Metadata.Name, pod.Metadata.Labels["octogee.io/gateway-id"], pvcName),
			})
		}
	}
	jobs, err := client.ListResources(ctx, "batch/v1", "Job", namespace, "")
	if err == nil {
		for _, job := range jobs.Items {
			tpl, _ := job.Spec["template"].(map[string]any)
			podSpec, _ := tpl["spec"].(map[string]any)
			if podSpecReferencesPVC(podSpec, pvcName) {
				status.Blockers = append(status.Blockers, PVCBlocker{
					Reason: "job-mounting-pvc",
					Name:   job.Metadata.Name,
					Detail: fmt.Sprintf("Job %s references PVC %s", job.Metadata.Name, pvcName),
				})
			}
		}
	}
	return status, nil
}

func podReferencesPVC(pod K8sObject, pvcName string) bool {
	return podSpecReferencesPVC(pod.Spec, pvcName)
}

func podSpecReferencesPVC(spec map[string]any, pvcName string) bool {
	if spec == nil {
		return false
	}
	vols, _ := spec["volumes"].([]any)
	for _, v := range vols {
		vm, _ := v.(map[string]any)
		pvc, _ := vm["persistentVolumeClaim"].(map[string]any)
		if claimName, _ := pvc["claimName"].(string); claimName == pvcName {
			return true
		}
	}
	return false
}

type IsolatedRuntimeStorageRequest struct {
	RuntimeKind      string
	GatewayClass     string
	StorageSize      string
	StorageClassName string
	PVCName          string
}

func AssertIsolatedRuntimeStorage(req IsolatedRuntimeStorageRequest) error {
	if req.RuntimeKind != "isolated" && req.GatewayClass != "isolated" {
		return nil
	}
	if strings.TrimSpace(req.StorageSize) == "" {
		return errors.New("isolated runtime storage requires a non-empty storage size")
	}
	if _, err := ParseK8sQuantityBytes(req.StorageSize); err != nil {
		return fmt.Errorf("invalid isolated storage size %q: %w", req.StorageSize, err)
	}
	return nil
}

func ParseK8sQuantityBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty quantity")
	}
	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"Ti", 1024 * 1024 * 1024 * 1024},
		{"Gi", 1024 * 1024 * 1024},
		{"Mi", 1024 * 1024},
		{"Ki", 1024},
		{"T", 1000 * 1000 * 1000 * 1000},
		{"G", 1000 * 1000 * 1000},
		{"M", 1000 * 1000},
		{"K", 1000},
	}
	for _, entry := range suffixes {
		if strings.HasSuffix(s, entry.suffix) {
			numStr := strings.TrimSuffix(s, entry.suffix)
			v, err := strconv.ParseInt(numStr, 10, 64)
			if err != nil || v <= 0 {
				return 0, fmt.Errorf("invalid quantity %q", raw)
			}
			return v * entry.mult, nil
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid quantity %q", raw)
	}
	return v, nil
}

const MaxRecentPodReplacements = 64

type PodReplacementTracker struct {
	WindowMs int64
}

func NewPodReplacementTracker(window time.Duration) *PodReplacementTracker {
	if window <= 0 {
		window = 7 * 24 * time.Hour
	}
	return &PodReplacementTracker{WindowMs: window.Milliseconds()}
}

func (t *PodReplacementTracker) Reconcile(
	previous []GatewayPodPlacement,
	history *GatewayPodReplacements,
	diag GatewayPodDiagnostics,
	now int64,
) ([]GatewayPodPlacement, *GatewayPodReplacements, []GatewayPodPlacement) {
	if diag.Error != "" || diag.Status == PodStatusUnknown || len(diag.Pods) != diag.TotalPods {
		return previous, history, nil
	}
	seen := make(map[string]bool, len(diag.Pods))
	owned := map[string]int{}
	placements := make([]GatewayPodPlacement, 0, len(diag.Pods))
	for _, p := range diag.Pods {
		if p.UID == nil || *p.UID == "" || seen[*p.UID] {
			return previous, history, nil
		}
		seen[*p.UID] = true
		if p.ReplicaSetUID != nil {
			owned[*p.ReplicaSetUID]++
		}
		placements = append(placements, GatewayPodPlacement{UID: *p.UID, Name: p.Name, ReplicaSetUID: p.ReplicaSetUID, NodeName: p.NodeName, ProviderID: p.ProviderID, InstanceID: p.InstanceID, NodePool: p.NodePool})
	}
	var losses []GatewayPodPlacement
	for _, p := range previous {
		if p.UID == "" || seen[p.UID] {
			continue
		}
		seen[p.UID] = true
		if diag.ReplicaSets == nil {
			placements = append(placements, p)
			continue
		}
		if p.ReplicaSetUID == nil {
			continue
		}
		for _, rs := range diag.ReplicaSets {
			if rs.UID != *p.ReplicaSetUID || rs.DesiredReplicas == 0 {
				continue
			}
			if owned[rs.UID] < rs.ObservedReplicas {
				placements = append(placements, p)
			} else {
				losses = append(losses, p)
			}
			break
		}
	}
	slices.SortFunc(placements, func(a, b GatewayPodPlacement) int { return strings.Compare(a.UID, b.UID) })
	if history == nil && len(losses) == 0 {
		return placements, nil, nil
	}
	next := GatewayPodReplacements{}
	// Fill the fixed window newest-first. Never copy the entire persisted
	// history or allocate a second entry for losses outside the window.
	recent := make([]int64, 0, MaxRecentPodReplacements)
	for range min(len(losses), MaxRecentPodReplacements) {
		recent = append(recent, now)
	}
	if history != nil {
		next = *history
		for i := len(history.RecentAt) - 1; i >= 0 && len(recent) < MaxRecentPodReplacements; i-- {
			if ts := history.RecentAt[i]; ts > now-t.WindowMs {
				recent = append(recent, ts)
			}
		}
	}
	slices.Reverse(recent)
	next.RecentAt = recent
	if len(losses) > 0 {
		lost := &losses[len(losses)-1]
		next.Total += len(losses)
		next.LastAt = &now
		next.LastVacatedPodUID = &lost.UID
		next.LastVacatedNodeName = lost.NodeName
		next.LastVacatedInstanceID = lost.InstanceID
		next.LastVacatedNodePool = lost.NodePool
	}
	return placements, &next, losses
}

func ResolveAPIServerEgressCIDRs(ctx context.Context, client *Client) ([]string, error) {
	if client == nil {
		return nil, errors.New("Kubernetes client is required")
	}
	cidrs := map[string]struct{}{}
	add := func(raw any) {
		ip, _ := raw.(string)
		if cidr, ok := hostIPToCIDR(ip); ok {
			cidrs[cidr] = struct{}{}
		}
	}
	ep, found, epErr := client.GetResource(ctx, "v1", "Endpoints", "default", "kubernetes")
	if found {
		subsets, _ := ep["subsets"].([]any)
		for _, row := range subsets {
			sub, _ := row.(map[string]any)
			addresses, _ := sub["addresses"].([]any)
			for _, addr := range addresses {
				obj, _ := addr.(map[string]any)
				add(obj["ip"])
			}
		}
	}
	if len(cidrs) == 0 {
		slicePath, pathErr := ResourcePath("discovery.k8s.io/v1", "EndpointSlice", "default", "")
		if pathErr == nil {
			var sliceList struct {
				Items []struct {
					Endpoints []struct {
						Addresses []string `json:"addresses"`
					} `json:"endpoints"`
				} `json:"items"`
			}
			if err := client.List(ctx, slicePath, map[string]string{"labelSelector": "kubernetes.io/service-name=kubernetes"}, &sliceList); err == nil {
				for _, slice := range sliceList.Items {
					for _, ep := range slice.Endpoints {
						for _, ipStr := range ep.Addresses {
							add(ipStr)
						}
					}
				}
			}
		}
	}
	svc, found, svcErr := client.GetResource(ctx, "v1", "Service", "default", "kubernetes")
	if found {
		spec, _ := svc["spec"].(map[string]any)
		add(spec["clusterIP"])
	}
	if len(cidrs) == 0 {
		return nil, errors.Join(epErr, svcErr)
	}
	out := make([]string, 0, len(cidrs))
	for c := range cidrs {
		out = append(out, c)
	}
	slices.Sort(out)
	return out, nil
}

func hostIPToCIDR(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	if addr.Is4() && addr.IsGlobalUnicast() {
		return addr.String() + "/32", true
	}
	return "", false
}

type CachedAPIServerEgressResolver struct {
	client *Client
	ttl    time.Duration
	now    func() time.Time

	mu        sync.Mutex
	cidrs     []string
	fetchedAt time.Time
}

func NewCachedAPIServerEgressResolver(client *Client, ttl time.Duration, now func() time.Time) *CachedAPIServerEgressResolver {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &CachedAPIServerEgressResolver{
		client: client,
		ttl:    ttl,
		now:    now,
	}
}

func (r *CachedAPIServerEgressResolver) Resolve(ctx context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cidrs) > 0 && r.now().Sub(r.fetchedAt) < r.ttl {
		out := slices.Clone(r.cidrs)
		return out, nil
	}
	cidrs, err := ResolveAPIServerEgressCIDRs(ctx, r.client)
	if err != nil {
		return nil, err
	}
	r.cidrs = slices.Clone(cidrs)
	r.fetchedAt = r.now()
	return cidrs, nil
}
