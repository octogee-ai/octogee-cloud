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
}

type gatewayPodInfo struct {
	Name     string
	UID      string
	PodIP    string
	NodeName string
	Phase    string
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
	return client.PatchJSONMerge(ctx, deploymentPath(namespace, gatewayID), patch, nil)
}

// isDeterministicKubeRejection reports whether err is a definitive Kubernetes
// API 4xx rejection proving the mutation was rejected before being applied or
// queued (400, 403, 422). Ambiguous or concurrent errors (timeouts, network
// drops, 404 from concurrent Deployment deletion, 409/429, 5xx) return false
// so callers preserve ready snapshots/checkpoints.
func isDeterministicKubeRejection(err error) bool {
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

func extractPodInfo(obj kube.K8sObject) gatewayPodInfo {
	phase, _ := obj.Status["phase"].(string)
	podIP, _ := obj.Status["podIP"].(string)
	nodeName, _ := obj.Spec["nodeName"].(string)
	return gatewayPodInfo{
		Name:     obj.Metadata.Name,
		UID:      obj.Metadata.UID,
		PodIP:    strings.TrimSpace(podIP),
		NodeName: strings.TrimSpace(nodeName),
		Phase:    strings.TrimSpace(phase),
	}
}

func isPodReady(obj kube.K8sObject) (gatewayPodInfo, bool) {
	if obj.Metadata.DeletionTimestamp != "" {
		return gatewayPodInfo{}, false
	}
	info := extractPodInfo(obj)
	if info.Phase != "Running" || info.PodIP == "" {
		return gatewayPodInfo{}, false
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
	return gatewayPodInfo{}, false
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

func resolveActiveGatewayPod(ctx context.Context, client KubeRESTClient, namespace, gatewayID, preferredPodName, expectedPodUID string) (gatewayPodInfo, error) {
	ns := defaultNamespace(namespace)
	preferredPodName = strings.TrimSpace(preferredPodName)
	expectedPodUID = strings.TrimSpace(expectedPodUID)

	var list kube.K8sList[kube.K8sObject]
	if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
		"labelSelector": gatewayPodLabelSelector(gatewayID),
	}, &list); err != nil {
		return gatewayPodInfo{}, fmt.Errorf("list pods for gateway %s: %w", gatewayID, err)
	}

	var preferredMatch *gatewayPodInfo
	var readyMatch *gatewayPodInfo
	var fallback *gatewayPodInfo
	var competingReady *gatewayPodInfo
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
			if readyMatch == nil {
				cp := info
				readyMatch = &cp
			}
		}
		if preferredPodName != "" && info.Name == preferredPodName {
			if item.Metadata.DeletionTimestamp != "" {
				return gatewayPodInfo{}, fmt.Errorf("target pod %s/%s is terminating", ns, preferredPodName)
			}
			if expectedPodUID != "" && info.UID != expectedPodUID {
				return gatewayPodInfo{}, fmt.Errorf("target pod %s/%s UID mismatch: got %q, expected %q", ns, preferredPodName, info.UID, expectedPodUID)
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
		return gatewayPodInfo{}, fmt.Errorf("gateway %s rollout in progress in namespace %s: competing ready pod %s (UID %q) conflicts with expected pod %q (UID %q)", gatewayID, ns, competingReady.Name, competingReady.UID, preferredPodName, expectedPodUID)
	}
	if preferredPodName != "" {
		if preferredMatch != nil {
			return *preferredMatch, nil
		}
		return gatewayPodInfo{}, fmt.Errorf("target pod %s/%s not found", ns, preferredPodName)
	}
	if readyMatch != nil {
		return *readyMatch, nil
	}
	if fallback != nil {
		return *fallback, nil
	}
	if expectedPodUID != "" {
		return gatewayPodInfo{}, fmt.Errorf("no active pod with UID %q found for gateway %s in namespace %s", expectedPodUID, gatewayID, ns)
	}
	return gatewayPodInfo{}, fmt.Errorf("no active pod found for gateway %s in namespace %s", gatewayID, ns)
}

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

func waitForReadyGatewayPod(ctx context.Context, client KubeRESTClient, namespace, gatewayID string, pollInterval time.Duration) (gatewayPodInfo, error) {
	ns := defaultNamespace(namespace)
	for {
		var list kube.K8sList[kube.K8sObject]
		if err := client.List(ctx, podsCollectionPath(ns), map[string]string{
			"labelSelector": gatewayPodLabelSelector(gatewayID),
		}, &list); err != nil {
			return gatewayPodInfo{}, fmt.Errorf("list pods while waiting for restored gateway %s: %w", gatewayID, err)
		}
		for _, item := range list.Items {
			if info, ready := isPodReady(item); ready {
				return info, nil
			}
		}
		if err := sleepContext(ctx, pollInterval); err != nil {
			return gatewayPodInfo{}, fmt.Errorf("timed out waiting for ready pod for gateway %s: %w", gatewayID, err)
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
