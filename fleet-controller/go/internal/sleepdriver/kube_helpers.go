package sleepdriver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	DefaultEdgePort             = 3001
	DefaultEdgeHealthPath       = "/health"
	DefaultPollInterval         = 250 * time.Millisecond
	DefaultGatewayContainerName = "gateway"

	GKEPodSnapshotAnnotation = "podsnapshot.gke.io/ps-name"
	K8sCheckpointAnnotation  = "octogee.ai/k8s-checkpoint-ref"
)

// KubeRESTClient is the minimal Kubernetes REST client surface needed by
// Kubernetes-backed sleep drivers. *kube.Client satisfies this interface.
type KubeRESTClient interface {
	Get(ctx context.Context, path string, out any) (bool, error)
	List(ctx context.Context, path string, query map[string]string, out any) error
	Create(ctx context.Context, path string, body any, out any) error
	PatchJSONMerge(ctx context.Context, path string, patch any, out any) error
	Delete(ctx context.Context, path string, query map[string]string) (bool, error)
	DeleteWithOptions(ctx context.Context, path string, query map[string]string, body any) (bool, error)
}

// GatewayPodInfo describes an observed gateway Pod in Kubernetes.
type GatewayPodInfo struct {
	Name              string
	UID               string
	PodIP             string
	NodeName          string
	Phase             string
	Origin            string
	ResourceVersion   string
	CreationTimestamp string
	Terminating       bool
}

// GatewayWorkloadStatus summarizes the live Kubernetes Deployment and Pod state
// for a gateway so recovery logic can verify whether a pod is running or stopped
// before mutating control-plane sleep state.
type GatewayWorkloadStatus struct {
	DeploymentExists          bool
	DeploymentTerminating     bool
	DeploymentUID             string
	DeploymentResourceVersion string
	Replicas                  int
	ActivePods                int
	ActivePod                 *GatewayPodInfo
	ReadyPod                  *GatewayPodInfo
	AmbiguousRollout          bool
	// A sole reserved slot may be discarded by its fenced wake owner, but
	// must never pass ordinary workload ownership or readiness checks.
	InterruptedWarmClaim *kube.ObjectMeta
}

// IsFullyStopped reports whether no Deployment replicas are desired and no
// Running/Pending gateway pods remain.
func (s GatewayWorkloadStatus) IsFullyStopped() bool {
	return (!s.DeploymentExists || s.Replicas == 0) && s.ActivePods == 0
}

func defaultNamespace(ns string) string {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return "default"
	}
	return ns
}

func gatewayDeploymentName(gatewayID string) string {
	return "octogee-gateway-" + gatewayID
}

func deploymentPath(namespace, gatewayID string) string {
	return "/apis/apps/v1/namespaces/" + url.PathEscape(defaultNamespace(namespace)) +
		"/deployments/" + url.PathEscape(gatewayDeploymentName(gatewayID))
}

func replicaSetPath(namespace, name string) string {
	return "/apis/apps/v1/namespaces/" + url.PathEscape(defaultNamespace(namespace)) +
		"/replicasets/" + url.PathEscape(name)
}

func podsCollectionPath(namespace string) string {
	return "/api/v1/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/pods"
}

func gatewayPodLabelSelector(gatewayID string) string {
	return "app=octogee-gateway,gateway-id=" + gatewayID
}

func shouldUseSnapshot(target GatewaySleepTarget, ref SnapshotRef) bool {
	return strings.TrimSpace(ref.ID) != "" &&
		target.WakeMode == "snapshot" &&
		ref.PayloadHash == target.PayloadHash &&
		ref.Release == target.Release
}

func resolveCacheTier(target GatewaySleepTarget, ref SnapshotRef, useSnapshot bool, restoredNodeName string) string {
	if useSnapshot {
		if ref.NodeHint != "" && restoredNodeName != "" && restoredNodeName != ref.NodeHint {
			return "gcs_stream"
		}
		return "warm"
	}
	if target.WakeMode == "cold_upgrade" {
		return "cold_upgrade"
	}
	if strings.TrimSpace(ref.ID) != "" && (ref.PayloadHash != target.PayloadHash || ref.Release != target.Release) {
		return "cold_upgrade"
	}
	return "cold_boot"
}

func scaleGatewayDeployment(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, replicas int, templateAnnotations map[string]any) error {
	return scaleGatewayDeploymentWithPrecondition(ctx, client, namespace, gatewayID, replicas, "", "", templateAnnotations)
}

func scaleGatewayDeploymentWithPrecondition(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, replicas int, expectedUID, expectedResourceVersion string, templateAnnotations map[string]any) error {
	spec := map[string]any{
		"replicas": replicas,
	}
	if len(templateAnnotations) > 0 {
		spec["template"] = map[string]any{
			"metadata": map[string]any{
				"annotations": templateAnnotations,
			},
		}
	}
	patch := map[string]any{"spec": spec}
	meta := map[string]any{}
	if strings.TrimSpace(expectedUID) != "" {
		meta["uid"] = strings.TrimSpace(expectedUID)
	}
	if strings.TrimSpace(expectedResourceVersion) != "" {
		meta["resourceVersion"] = strings.TrimSpace(expectedResourceVersion)
	}
	if len(meta) > 0 {
		patch["metadata"] = meta
	}
	return client.PatchJSONMerge(ctx, deploymentPath(namespace, gatewayID), patch, nil)
}

// IsDeterministicKubeRejection reports whether err is a definitive Kubernetes
// API 4xx rejection proving the mutation was rejected before being applied or
// queued (400, 403, 422). Ambiguous or concurrent errors (timeouts, network
// drops, 404 from concurrent Deployment deletion, 409/429, 5xx) return false
// so callers preserve ready snapshots/checkpoints or keep rows out of sleeping.
func IsDeterministicKubeRejection(err error) bool {
	var apiErr *kube.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func deploymentSpecReplicas(obj kube.K8sObject) int {
	raw, exists := obj.Spec["replicas"]
	if !exists || raw == nil {
		return 1
	}
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 1
	}
}

// InspectGatewayWorkload reads the gateway Deployment and its Pods to determine
// whether replicas are scaled up and whether a Ready pod is currently serving.
// It always re-reads the Deployment after listing pods and verifies that
// existence, replicas, UID, and resourceVersion remained unchanged across the
// pod list (repeating up to 3 attempts on mismatch) so Deployment A's identity
// is never paired with Deployment B's pods and scale-up/scale-down races are
// caught reliably.
func InspectGatewayWorkload(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, edgePort int) (GatewayWorkloadStatus, error) {
	if client == nil {
		return GatewayWorkloadStatus{}, errors.New("InspectGatewayWorkload requires a Kubernetes client")
	}
	ns := defaultNamespace(namespace)
	const maxInspectAttempts = 3

	for attempt := 0; attempt < maxInspectAttempts; attempt++ {
		var status GatewayWorkloadStatus

		var dep kube.K8sObject
		found, err := client.Get(ctx, deploymentPath(ns, gatewayID), &dep)
		if err != nil {
			return GatewayWorkloadStatus{}, fmt.Errorf("get deployment %s/%s: %w", ns, gatewayDeploymentName(gatewayID), err)
		}
		if found {
			status.DeploymentExists = true
			status.DeploymentTerminating = dep.Metadata.DeletionTimestamp != ""
			status.DeploymentUID = strings.TrimSpace(dep.Metadata.UID)
			status.DeploymentResourceVersion = strings.TrimSpace(dep.Metadata.ResourceVersion)
			status.Replicas = deploymentSpecReplicas(dep)
		}

		var list kube.K8sList[kube.K8sObject]
		if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
			"labelSelector": gatewayPodLabelSelector(gatewayID),
		}, &list); err != nil {
			return GatewayWorkloadStatus{}, fmt.Errorf("list pods for gateway %s: %w", gatewayID, err)
		}
		var readyPod *GatewayPodInfo
		var readyPodObj kube.K8sObject
		var activePod *GatewayPodInfo
		var activePodObjs []kube.K8sObject
		for _, item := range list.Items {
			if isPodRunningOrPending(item) {
				status.ActivePods++
				activePodObjs = append(activePodObjs, item)
				if status.ActivePods == 1 {
					info := extractPodInfo(item)
					if info.PodIP != "" {
						info.Origin = edgeOriginForPodIP(info.PodIP, edgePort)
					}
					activePod = &info
				} else {
					activePod = nil
				}
			}
			if info, ready := isPodReady(item); ready {
				if readyPod == nil {
					info.Origin = edgeOriginForPodIP(info.PodIP, edgePort)
					cp := info
					readyPod = &cp
					readyPodObj = item
				} else if readyPod.Name != info.Name || readyPod.UID != info.UID {
					status.AmbiguousRollout = true
				}
			}
		}
		if !status.DeploymentExists && len(activePodObjs) == 1 {
			pod := activePodObjs[0]
			labels := pod.Metadata.Labels
			if isBareWarmSlot(pod, gatewayID) && labels[WarmPoolStateLabelKey] == "claiming" &&
				labels["octogee.ai/claiming-instance"] == gatewayID && labels["gateway-instance"] == "" &&
				pod.Metadata.ResourceVersion != "" && pod.Metadata.DeletionTimestamp == "" {
				status.InterruptedWarmClaim = &pod.Metadata
			}
		}
		if !status.AmbiguousRollout && readyPod != nil {
			owned, ownErr := verifyPodOwnedByDeployment(ctx, client, ns, gatewayID, readyPodObj, status)
			if ownErr != nil {
				return GatewayWorkloadStatus{}, ownErr
			}
			if !owned {
				status.AmbiguousRollout = true
			} else {
				status.ReadyPod = readyPod
			}
		}
		if !status.AmbiguousRollout && len(activePodObjs) > 0 {
			for _, obj := range activePodObjs {
				if readyPod != nil && obj.Metadata.Name == readyPod.Name && obj.Metadata.UID == readyPod.UID {
					continue
				}
				owned, ownErr := verifyPodOwnedByDeployment(ctx, client, ns, gatewayID, obj, status)
				if ownErr != nil {
					return GatewayWorkloadStatus{}, ownErr
				}
				if !owned {
					status.AmbiguousRollout = true
					status.ReadyPod = nil
					status.ActivePod = nil
					break
				}
			}
			if !status.AmbiguousRollout && status.ActivePods == 1 {
				status.ActivePod = activePod
			}
		}

		// Re-read the Deployment and confirm neither existence, replicas, UID,
		// nor resourceVersion changed across the pod LIST so Deployment A's
		// identity is never paired with Deployment B's pods and transient
		// scale-up/scale-down races are detected.
		var depRecheck kube.K8sObject
		found2, err2 := client.Get(ctx, deploymentPath(ns, gatewayID), &depRecheck)
		if err2 != nil {
			return GatewayWorkloadStatus{}, fmt.Errorf("recheck deployment %s/%s: %w", ns, gatewayDeploymentName(gatewayID), err2)
		}
		var uid2, rv2 string
		replicas2 := 0
		if found2 {
			uid2 = strings.TrimSpace(depRecheck.Metadata.UID)
			rv2 = strings.TrimSpace(depRecheck.Metadata.ResourceVersion)
			replicas2 = deploymentSpecReplicas(depRecheck)
		}
		if found2 == status.DeploymentExists &&
			replicas2 == status.Replicas &&
			uid2 == status.DeploymentUID &&
			rv2 == status.DeploymentResourceVersion {
			return status, nil
		}
	}
	return GatewayWorkloadStatus{}, fmt.Errorf("deployment %s/%s changed during workload inspection", ns, gatewayDeploymentName(gatewayID))
}

// ScaleGatewayToZero reads the gateway Deployment's current UID and
// resourceVersion, patches it to 0 replicas bound to that identity/version
// (tolerating an already-deleted 404 Deployment), and waits until zero
// Running/Pending pods remain.
func ScaleGatewayToZero(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration) error {
	if client == nil {
		return errors.New("ScaleGatewayToZero requires a Kubernetes client")
	}
	ns := defaultNamespace(namespace)
	var dep kube.K8sObject
	found, err := client.Get(ctx, deploymentPath(ns, gatewayID), &dep)
	if err != nil {
		return fmt.Errorf("get deployment %s/%s before scale-to-0: %w", ns, gatewayDeploymentName(gatewayID), err)
	}
	if !found {
		return waitForZeroRunningPods(ctx, client, ns, gatewayID, pollInterval)
	}
	return ScaleGatewayToZeroBound(ctx, client, ns, gatewayID, pollInterval, dep.Metadata.UID, dep.Metadata.ResourceVersion)
}

// ScaleGatewayToZeroBound patches the gateway Deployment to 0 replicas bound
// to the expectedUID and expectedResourceVersion observed before authorizing
// cleanup (causing Kubernetes to reject with 409 Conflict if the Deployment was
// replaced or modified in flight) and waits until zero Running/Pending pods
// remain.
func ScaleGatewayToZeroBound(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration, expectedUID, expectedResourceVersion string) error {
	if client == nil {
		return errors.New("ScaleGatewayToZeroBound requires a Kubernetes client")
	}
	uid := strings.TrimSpace(expectedUID)
	rv := strings.TrimSpace(expectedResourceVersion)
	if uid == "" || rv == "" {
		return fmt.Errorf("scale deployment %s/%s to 0 requires non-empty Deployment UID and resourceVersion", defaultNamespace(namespace), gatewayDeploymentName(gatewayID))
	}
	ns := defaultNamespace(namespace)
	if err := scaleGatewayDeploymentWithPrecondition(ctx, client, ns, gatewayID, 0, uid, rv, nil); err != nil && !kube.IsNotFoundError(err) {
		return fmt.Errorf("scale deployment %s/%s to 0: %w", ns, gatewayDeploymentName(gatewayID), err)
	}
	return waitForZeroRunningPods(ctx, client, ns, gatewayID, pollInterval)
}

// WaitForGatewayZeroPods polls until zero Running or Pending pods remain for
// gatewayID without issuing a Deployment PATCH (used when the Deployment was
// already absent before cleanup was authorized so a newly created replacement
// Deployment cannot be scaled down).
func WaitForGatewayZeroPods(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration) error {
	if client == nil {
		return errors.New("WaitForGatewayZeroPods requires a Kubernetes client")
	}
	return waitForZeroRunningPods(ctx, client, defaultNamespace(namespace), gatewayID, pollInterval)
}

func isBareWarmSlot(pod kube.K8sObject, gatewayID string) bool {
	gwID := strings.TrimSpace(gatewayID)
	return gwID != "" &&
		len(pod.Metadata.OwnerReferences) == 0 &&
		pod.Metadata.Labels["octogee.ai/warm-pool"] == "s" &&
		strings.TrimSpace(pod.Metadata.Labels[WarmSlotLabelKey]) != "" &&
		pod.Metadata.Name == WarmSlotPodPrefix+pod.Metadata.Labels[WarmSlotLabelKey] &&
		pod.Metadata.UID != "" &&
		pod.Metadata.Labels["app"] == "octogee-gateway" &&
		pod.Metadata.Labels["gateway-id"] == gwID
}

func isClaimedBareWarmPod(pod kube.K8sObject, gatewayID string) bool {
	return isBareWarmSlot(pod, gatewayID) && pod.Metadata.Labels[WarmPoolStateLabelKey] == "claimed" && pod.Metadata.Labels["gateway-instance"] == gatewayID
}

func verifyPodOwnedByDeployment(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pod kube.K8sObject, status GatewayWorkloadStatus) (bool, error) {
	if isClaimedBareWarmPod(pod, gatewayID) {
		return true, nil
	}
	if !status.DeploymentExists || status.DeploymentUID == "" {
		return false, nil
	}
	expectedDepName := gatewayDeploymentName(gatewayID)
	var rsRef *kube.OwnerReference
	for i := range pod.Metadata.OwnerReferences {
		ref := &pod.Metadata.OwnerReferences[i]
		if ref.Controller != nil && *ref.Controller {
			if ref.Kind != "ReplicaSet" {
				return false, nil
			}
			rsRef = ref
			break
		}
	}
	if rsRef == nil {
		return false, nil
	}
	rsName := strings.TrimSpace(rsRef.Name)
	if rsName == "" {
		return false, nil
	}
	var rs kube.K8sObject
	found, err := client.Get(ctx, replicaSetPath(namespace, rsName), &rs)
	if err != nil {
		return false, fmt.Errorf("get replicaset %s/%s: %w", namespace, rsName, err)
	}
	if !found {
		return false, nil
	}
	if rsRef.UID == "" || rs.Metadata.UID == "" || rs.Metadata.UID != rsRef.UID {
		return false, nil
	}
	for _, ref := range rs.Metadata.OwnerReferences {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		if ref.Kind != "Deployment" {
			return false, nil
		}
		if ref.Name != "" && ref.Name != expectedDepName {
			return false, nil
		}
		if ref.UID == "" || ref.UID != status.DeploymentUID {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

func extractPodInfo(obj kube.K8sObject) GatewayPodInfo {
	phase, _ := obj.Status["phase"].(string)
	podIP, _ := obj.Status["podIP"].(string)
	nodeName, _ := obj.Spec["nodeName"].(string)
	return GatewayPodInfo{
		Name:              obj.Metadata.Name,
		UID:               obj.Metadata.UID,
		PodIP:             strings.TrimSpace(podIP),
		NodeName:          strings.TrimSpace(nodeName),
		Phase:             strings.TrimSpace(phase),
		ResourceVersion:   obj.Metadata.ResourceVersion,
		CreationTimestamp: strings.TrimSpace(obj.Metadata.CreationTimestamp),
		Terminating:       strings.TrimSpace(obj.Metadata.DeletionTimestamp) != "",
	}
}

func isPodReady(obj kube.K8sObject) (GatewayPodInfo, bool) {
	if obj.Metadata.DeletionTimestamp != "" {
		return GatewayPodInfo{}, false
	}
	info := extractPodInfo(obj)
	if info.Phase != "Running" || info.PodIP == "" {
		return GatewayPodInfo{}, false
	}
	conds, _ := obj.Status["conditions"].([]any)
	for _, raw := range conds {
		cond, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		condStatus, _ := cond["status"].(string)
		if condType == "Ready" && condStatus == "True" {
			return info, true
		}
	}
	return GatewayPodInfo{}, false
}

func isPodRunningOrPending(obj kube.K8sObject) bool {
	phase, _ := obj.Status["phase"].(string)
	switch phase {
	case "Succeeded", "Failed":
		return false
	default:
		return true
	}
}

func resolveActiveGatewayPod(ctx context.Context, client KubeRESTClient, namespace, gatewayID, preferredPodName, expectedPodUID string) (GatewayPodInfo, error) {
	ns := defaultNamespace(namespace)
	preferredPodName = strings.TrimSpace(preferredPodName)
	expectedPodUID = strings.TrimSpace(expectedPodUID)

	var list kube.K8sList[kube.K8sObject]
	if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
		"labelSelector": gatewayPodLabelSelector(gatewayID),
	}, &list); err != nil {
		return GatewayPodInfo{}, fmt.Errorf("list pods for gateway %s: %w", gatewayID, err)
	}

	var preferredMatch *GatewayPodInfo
	var readyMatch *GatewayPodInfo
	var fallback *GatewayPodInfo
	var competingReady *GatewayPodInfo
	for _, item := range list.Items {
		info := extractPodInfo(item)
		if _, ready := isPodReady(item); ready {
			uidDiffers := expectedPodUID != "" && info.UID != expectedPodUID
			nameDiffers := preferredPodName != "" && info.Name != preferredPodName
			if uidDiffers || nameDiffers {
				if competingReady == nil {
					cp := info
					competingReady = &cp
				}
				continue
			}
			if readyMatch != nil && (readyMatch.Name != info.Name || readyMatch.UID != info.UID) {
				if competingReady == nil {
					cp := info
					competingReady = &cp
				}
				continue
			}
			if readyMatch == nil {
				cp := info
				readyMatch = &cp
			}
		}
		if preferredPodName != "" && info.Name == preferredPodName {
			if item.Metadata.DeletionTimestamp != "" {
				return GatewayPodInfo{}, fmt.Errorf("target pod %s/%s is terminating", ns, preferredPodName)
			}
			if expectedPodUID != "" && info.UID != expectedPodUID {
				return GatewayPodInfo{}, fmt.Errorf("target pod %s/%s UID mismatch: got %q, expected %q", ns, preferredPodName, info.UID, expectedPodUID)
			}
			cp := info
			preferredMatch = &cp
			continue
		}
		if preferredPodName == "" && item.Metadata.DeletionTimestamp == "" && isPodRunningOrPending(item) && fallback == nil {
			if expectedPodUID == "" || info.UID == expectedPodUID {
				cp := info
				fallback = &cp
			}
		}
	}
	if competingReady != nil {
		return GatewayPodInfo{}, fmt.Errorf("gateway %s rollout in progress in namespace %s: competing ready pod %s (UID %q) conflicts with expected pod %q (UID %q)", gatewayID, ns, competingReady.Name, competingReady.UID, preferredPodName, expectedPodUID)
	}
	if preferredPodName != "" {
		if preferredMatch != nil {
			return *preferredMatch, nil
		}
		return GatewayPodInfo{}, fmt.Errorf("%w: target pod %s/%s not found", errNoActiveGatewayPod, ns, preferredPodName)
	}
	if readyMatch != nil {
		return *readyMatch, nil
	}
	if fallback != nil {
		return *fallback, nil
	}
	if expectedPodUID != "" {
		return GatewayPodInfo{}, fmt.Errorf("%w: no active pod with UID %q found for gateway %s in namespace %s", errNoActiveGatewayPod, expectedPodUID, gatewayID, ns)
	}
	return GatewayPodInfo{}, fmt.Errorf("%w: no active pod found for gateway %s in namespace %s", errNoActiveGatewayPod, gatewayID, ns)
}

var errNoActiveGatewayPod = errors.New("no active gateway pod")

func waitForZeroRunningPods(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration) error {
	ns := defaultNamespace(namespace)
	for {
		var list kube.K8sList[kube.K8sObject]
		if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
			"labelSelector": gatewayPodLabelSelector(gatewayID),
		}, &list); err != nil {
			return fmt.Errorf("list pods while confirming scale-to-zero for %s: %w", gatewayID, err)
		}
		active := 0
		for _, item := range list.Items {
			if isPodRunningOrPending(item) {
				active++
			}
		}
		if active == 0 {
			return nil
		}
		if err := sleepContext(ctx, pollInterval); err != nil {
			return fmt.Errorf("timed out waiting for 0 running pods for gateway %s (%d still active): %w", gatewayID, active, err)
		}
	}
}

func waitForReadyGatewayPod(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration) (GatewayPodInfo, error) {
	ns := defaultNamespace(namespace)
	for {
		var list kube.K8sList[kube.K8sObject]
		if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
			"labelSelector": gatewayPodLabelSelector(gatewayID),
		}, &list); err != nil {
			return GatewayPodInfo{}, fmt.Errorf("list pods while waiting for restored gateway %s: %w", gatewayID, err)
		}
		for _, item := range list.Items {
			if info, ready := isPodReady(item); ready {
				return info, nil
			}
		}
		if err := sleepContext(ctx, pollInterval); err != nil {
			return GatewayPodInfo{}, fmt.Errorf("timed out waiting for ready pod for gateway %s: %w", gatewayID, err)
		}
	}
}

func edgeOriginForPodIP(podIP string, edgePort int) string {
	if edgePort <= 0 {
		edgePort = DefaultEdgePort
	}
	return "http://" + net.JoinHostPort(podIP, strconv.Itoa(edgePort))
}

func waitForEdgeHealth(ctx context.Context, httpClient *http.Client, origin, healthPath string, pollInterval time.Duration) error {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 3 * time.Second}
	}
	if healthPath == "" {
		healthPath = DefaultEdgeHealthPath
	}
	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}
	healthURL := strings.TrimRight(origin, "/") + healthPath
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return fmt.Errorf("build edge health request %s: %w", healthURL, err)
		}
		resp, doErr := httpClient.Do(req)
		if doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, healthURL)
		} else {
			lastErr = doErr
		}
		if err := sleepContext(ctx, pollInterval); err != nil {
			if lastErr != nil {
				return fmt.Errorf("edge readiness check failed for %s (%v): %w", healthURL, lastErr, err)
			}
			return fmt.Errorf("edge readiness check timed out for %s: %w", healthURL, err)
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = DefaultPollInterval
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var nonDNSLabelChars = regexp.MustCompile(`[^a-z0-9-]+`)

func manualTriggerName(gatewayID string, sleepEpoch int64) string {
	clean := strings.ToLower(strings.TrimSpace(gatewayID))
	clean = nonDNSLabelChars.ReplaceAllString(clean, "-")
	clean = strings.Trim(clean, "-")
	if clean == "" {
		clean = "gw"
	}
	suffix := fmt.Sprintf("-e%d", sleepEpoch)
	name := "snap-" + clean + suffix
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(gatewayID + suffix))
	hashSuffix := "-" + hex.EncodeToString(sum[:4]) + suffix
	maxClean := 63 - len("snap-") - len(hashSuffix)
	if maxClean < 1 {
		return "snap-" + hex.EncodeToString(sum[:8])
	}
	prefix := strings.TrimRight(clean[:maxClean], "-")
	if prefix == "" {
		prefix = "gw"
	}
	return "snap-" + prefix + hashSuffix
}

func isKubeAlreadyExists(err error) bool {
	if kube.IsAlreadyExistsError(err) {
		return true
	}
	var apiErr *kube.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict
	}
	return false
}
