package sleepdriver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	GKEPodSnapshotDriverName   = "gke-pod-snapshot"
	podSnapshotAPIGroupVersion = "podsnapshot.gke.io/v1"
)

// GKEPodSnapshotConfig configures GKEPodSnapshotDriver.
type GKEPodSnapshotConfig struct {
	Client            KubeRESTClient
	StorageConfigName string
	EdgePort          int
	HealthPath        string
	HTTPClient        *http.Client
	PollInterval      time.Duration
	Now               func() time.Time
}

// GKEPodSnapshotDriver implements SandboxSleepDriver using GKE Pod Snapshots
// (podsnapshot.gke.io/v1: PodSnapshotManualTrigger + PodSnapshot) and
// Deployment replica scaling.
type GKEPodSnapshotDriver struct {
	client            KubeRESTClient
	storageConfigName string
	edgePort          int
	healthPath        string
	httpClient        *http.Client
	pollInterval      time.Duration
	now               func() time.Time
}

func NewGKEPodSnapshotDriver(cfg GKEPodSnapshotConfig) (*GKEPodSnapshotDriver, error) {
	if cfg.Client == nil {
		return nil, errors.New("gke-pod-snapshot driver requires a Kubernetes client")
	}
	edgePort := cfg.EdgePort
	if edgePort <= 0 {
		edgePort = DefaultEdgePort
	}
	healthPath := cfg.HealthPath
	if healthPath == "" {
		healthPath = DefaultEdgeHealthPath
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GKEPodSnapshotDriver{
		client:            cfg.Client,
		storageConfigName: strings.TrimSpace(cfg.StorageConfigName),
		edgePort:          edgePort,
		healthPath:        healthPath,
		httpClient:        cfg.HTTPClient,
		pollInterval:      pollInterval,
		now:               nowFn,
	}, nil
}

func (*GKEPodSnapshotDriver) Name() string {
	return GKEPodSnapshotDriverName
}

func (d *GKEPodSnapshotDriver) StorageConfigName() string {
	return d.storageConfigName
}

func podSnapshotTriggerCollectionPath(namespace string) string {
	return "/apis/" + podSnapshotAPIGroupVersion + "/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/podsnapshotmanualtriggers"
}

func podSnapshotTriggerPath(namespace, name string) string {
	return podSnapshotTriggerCollectionPath(namespace) + "/" + url.PathEscape(name)
}

func podSnapshotCollectionPath(namespace string) string {
	return "/apis/" + podSnapshotAPIGroupVersion + "/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/podsnapshots"
}

func podSnapshotPath(namespace, name string) string {
	return podSnapshotCollectionPath(namespace) + "/" + url.PathEscape(name)
}

const annotationSourcePodUID = "octogee.ai/source-pod-uid"

func triggerHasGatewayEpochLabels(trigger map[string]any, gatewayID string, sleepEpoch int64) bool {
	meta, _ := trigger["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	gwLabel, _ := labels["gateway-id"].(string)
	epochLabel, _ := labels["octogee.ai/sleep-epoch"].(string)
	return gwLabel == gatewayID && epochLabel == strconv.FormatInt(sleepEpoch, 10)
}

func triggerMatchesGatewayEpoch(trigger map[string]any, gatewayID string, sleepEpoch int64, expectedPodName, expectedPodUID string) bool {
	if !triggerHasGatewayEpochLabels(trigger, gatewayID, sleepEpoch) {
		return false
	}
	meta, _ := trigger["metadata"].(map[string]any)
	if expectedPodName != "" {
		spec, _ := trigger["spec"].(map[string]any)
		targetPod, _ := spec["targetPod"].(string)
		if targetPod != expectedPodName {
			return false
		}
	}
	if expectedPodUID != "" {
		annotations, _ := meta["annotations"].(map[string]any)
		sourceUID, _ := annotations[annotationSourcePodUID].(string)
		if strings.TrimSpace(sourceUID) != expectedPodUID {
			return false
		}
	}
	return true
}

func (d *GKEPodSnapshotDriver) Freeze(ctx context.Context, target GatewaySleepTarget) (SnapshotRef, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return SnapshotRef{}, errors.New("gke-pod-snapshot Freeze requires target.GatewayID")
	}
	ns := defaultNamespace(target.Namespace)
	triggerName := manualTriggerName(target.GatewayID, target.SleepEpoch)
	wantPodName := strings.TrimSpace(target.PodName)
	wantPodUID := strings.TrimSpace(target.PodUID)

	var podName, nodeHint string
	var snapName, snapNode string
	var sizeBytes int64
	createdTrigger := false

	// Before requiring a live pod, check if a PodSnapshotManualTrigger for
	// (gatewayID, sleepEpoch) already completed with a Ready PodSnapshot so a
	// retry after an ambiguous scale-to-0 (where the source pod already
	// terminated) can recover cleanly. Always verify pod state first so a
	// competing replacement pod or UID mismatch never reuses a stale snapshot.
	if target.SleepEpoch > 0 {
		var existingTrigger map[string]any
		found, getErr := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &existingTrigger)
		if getErr == nil && found && triggerHasGatewayEpochLabels(existingTrigger, target.GatewayID, target.SleepEpoch) {
			if existingSnap, failErr := parseTriggerSnapshotStatus(existingTrigger); failErr == nil && existingSnap != "" {
				var snap map[string]any
				snapFound, snapErr := d.client.Get(ctx, podSnapshotPath(ns, existingSnap), &snap)
				if snapErr == nil && snapFound {
					if ready, readyErr := isPodSnapshotReady(snap); readyErr == nil && ready {
						var podList kube.K8sList[kube.K8sObject]
						if listErr := d.client.List(ctx, podsCollectionPath(ns), map[string]string{
							"labelSelector": gatewayPodLabelSelector(target.GatewayID),
						}, &podList); listErr != nil {
							return SnapshotRef{}, fmt.Errorf("list pods before reusing snapshot trigger %s/%s: %w", ns, triggerName, listErr)
						}
						activePods := 0
						for _, item := range podList.Items {
							if isPodRunningOrPending(item) {
								activePods++
							}
						}
						if activePods == 0 {
							if !triggerMatchesGatewayEpoch(existingTrigger, target.GatewayID, target.SleepEpoch, wantPodName, wantPodUID) {
								return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s does not match target pod identity", ns, triggerName)
							}
							snapName = existingSnap
							snapNode, sizeBytes = extractPodSnapshotMeta(snap)
							nodeHint = snapNode
						} else {
							livePod, resolveErr := resolveActiveGatewayPod(ctx, d.client, ns, target.GatewayID, wantPodName, wantPodUID)
							if resolveErr != nil {
								return SnapshotRef{}, resolveErr
							}
							checkUID := wantPodUID
							if checkUID == "" {
								// Require live pod UID match when trigger recorded one.
								meta, _ := existingTrigger["metadata"].(map[string]any)
								ann, _ := meta["annotations"].(map[string]any)
								if recUID, _ := ann[annotationSourcePodUID].(string); strings.TrimSpace(recUID) != "" {
									checkUID = livePod.UID
								}
							}
							if !triggerMatchesGatewayEpoch(existingTrigger, target.GatewayID, target.SleepEpoch, livePod.Name, checkUID) {
								return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s does not match live pod %s (%s)", ns, triggerName, livePod.Name, livePod.UID)
							}
							snapName = existingSnap
							snapNode, sizeBytes = extractPodSnapshotMeta(snap)
							nodeHint = snapNode
						}
					}
				}
			}
		}
	}

	if snapName == "" {
		pod, err := resolveActiveGatewayPod(ctx, d.client, ns, target.GatewayID, wantPodName, wantPodUID)
		if err != nil {
			return SnapshotRef{}, err
		}
		podName = pod.Name
		nodeHint = pod.NodeName

		triggerMeta := map[string]any{
			"name":      triggerName,
			"namespace": ns,
			"labels": map[string]string{
				"gateway-id":             target.GatewayID,
				"octogee.ai/sleep-epoch": strconv.FormatInt(target.SleepEpoch, 10),
			},
		}
		annotations := map[string]string{}
		if d.storageConfigName != "" {
			annotations["octogee.ai/snapshot-storage-config"] = d.storageConfigName
		}
		if strings.TrimSpace(pod.UID) != "" {
			annotations[annotationSourcePodUID] = strings.TrimSpace(pod.UID)
		}
		if len(annotations) > 0 {
			triggerMeta["annotations"] = annotations
		}
		triggerObj := map[string]any{
			"apiVersion": podSnapshotAPIGroupVersion,
			"kind":       "PodSnapshotManualTrigger",
			"metadata":   triggerMeta,
			"spec": map[string]any{
				"targetPod": podName,
			},
		}

		if err := d.client.Create(ctx, podSnapshotTriggerCollectionPath(ns), triggerObj, nil); err != nil {
			if !isKubeAlreadyExists(err) {
				return SnapshotRef{}, fmt.Errorf("create PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
			}
		} else {
			createdTrigger = true
		}

		snapName, snapNode, sizeBytes, err = d.waitForPodSnapshotReady(ctx, ns, target.GatewayID, podName, triggerName)
		if err != nil {
			return SnapshotRef{}, err
		}
		if snapNode != "" {
			nodeHint = snapNode
		}
	}

	ref := SnapshotRef{
		Driver:      GKEPodSnapshotDriverName,
		ID:          snapName,
		PayloadHash: target.PayloadHash,
		Release:     target.Release,
		NodeHint:    nodeHint,
		CreatedAt:   d.now().UnixMilli(),
		SizeBytes:   sizeBytes,
	}

	cleanupOrphan := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.DeleteSnapshot(cleanCtx, target, ref)
	}

	if err := scaleGatewayDeployment(ctx, d.client, ns, target.GatewayID, 0, nil); err != nil {
		// Only delete a snapshot newly created by THIS Freeze attempt on a
		// deterministic API-server rejection (400/403/422). Never delete a
		// recovered/pre-existing snapshot whose source pod may already be gone.
		if createdTrigger && IsDeterministicKubeRejection(err) {
			cleanupOrphan()
		}
		return SnapshotRef{}, fmt.Errorf("scale deployment %s/%s to 0: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}
	// Once Deployment scale-to-zero has committed, preserve the ready snapshot
	// even if waiting for pod termination times out so recovery retains it.
	if err := waitForZeroRunningPods(ctx, d.client, ns, target.GatewayID, d.pollInterval); err != nil {
		return SnapshotRef{}, err
	}

	return ref, nil
}

func (d *GKEPodSnapshotDriver) waitForPodSnapshotReady(ctx context.Context, namespace, gatewayID, podName, triggerName string) (string, string, int64, error) {
	var snapName string
	for {
		if snapName == "" {
			var trigger map[string]any
			found, err := d.client.Get(ctx, podSnapshotTriggerPath(namespace, triggerName), &trigger)
			if err != nil {
				return "", "", 0, fmt.Errorf("poll PodSnapshotManualTrigger %s/%s: %w", namespace, triggerName, err)
			}
			if found {
				name, failErr := parseTriggerSnapshotStatus(trigger)
				if failErr != nil {
					return "", "", 0, failErr
				}
				if name != "" {
					snapName = name
				}
			}
		}

		if snapName != "" {
			var snap map[string]any
			found, err := d.client.Get(ctx, podSnapshotPath(namespace, snapName), &snap)
			if err != nil {
				return "", "", 0, fmt.Errorf("poll PodSnapshot %s/%s: %w", namespace, snapName, err)
			}
			if found {
				ready, failErr := isPodSnapshotReady(snap)
				if failErr != nil {
					return "", "", 0, failErr
				}
				if ready {
					nodeHint, sizeBytes := extractPodSnapshotMeta(snap)
					return snapName, nodeHint, sizeBytes, nil
				}
			}
		} else {
			name, nodeHint, sizeBytes, ready, failErr := d.findReadyPodSnapshotByList(ctx, namespace, gatewayID, podName, triggerName)
			if failErr != nil {
				return "", "", 0, failErr
			}
			if ready {
				return name, nodeHint, sizeBytes, nil
			}
		}

		if err := sleepContext(ctx, d.pollInterval); err != nil {
			return "", "", 0, fmt.Errorf("timed out waiting for PodSnapshot ready (trigger=%s snapshot=%q): %w", triggerName, snapName, err)
		}
	}
}

func (d *GKEPodSnapshotDriver) findReadyPodSnapshotByList(ctx context.Context, namespace, gatewayID, podName, triggerName string) (string, string, int64, bool, error) {
	var list struct {
		Items []map[string]any `json:"items"`
	}
	err := d.client.List(ctx, podSnapshotCollectionPath(namespace), map[string]string{
		"labelSelector": "gateway-id=" + gatewayID,
	}, &list)
	if err != nil {
		if kube.IsNotFoundError(err) {
			return "", "", 0, false, nil
		}
		return "", "", 0, false, fmt.Errorf("list PodSnapshots for gateway %s: %w", gatewayID, err)
	}
	for _, item := range list.Items {
		if !podSnapshotMatchesTarget(item, podName, triggerName) {
			continue
		}
		ready, failErr := isPodSnapshotReady(item)
		if failErr != nil {
			return "", "", 0, false, failErr
		}
		if ready {
			meta, _ := item["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			if name != "" {
				nodeHint, sizeBytes := extractPodSnapshotMeta(item)
				return name, nodeHint, sizeBytes, true, nil
			}
		}
	}
	return "", "", 0, false, nil
}

func podSnapshotMatchesTarget(obj map[string]any, podName, triggerName string) bool {
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == triggerName {
		return true
	}
	if refs, ok := meta["ownerReferences"].([]any); ok {
		for _, r := range refs {
			refMap, _ := r.(map[string]any)
			if refName, _ := refMap["name"].(string); refName == triggerName {
				return true
			}
		}
	}
	if spec, ok := obj["spec"].(map[string]any); ok {
		if sp, _ := spec["podName"].(string); sp != "" && sp == podName {
			return true
		}
		if tp, _ := spec["targetPod"].(string); tp != "" && tp == podName {
			return true
		}
	}
	if status, ok := obj["status"].(map[string]any); ok {
		if sp, _ := status["podName"].(string); sp != "" && sp == podName {
			return true
		}
	}
	return false
}

func parseTriggerSnapshotStatus(trigger map[string]any) (string, error) {
	status, _ := trigger["status"].(map[string]any)
	if status == nil {
		return "", nil
	}
	if conds, ok := status["conditions"].([]any); ok {
		for _, raw := range conds {
			cond, _ := raw.(map[string]any)
			condType, _ := cond["type"].(string)
			condStatus, _ := cond["status"].(string)
			reason, _ := cond["reason"].(string)
			msg, _ := cond["message"].(string)
			if condType == "Failed" && condStatus == "True" {
				return "", fmt.Errorf("PodSnapshotManualTrigger failed (%s): %s", reason, msg)
			}
			if condType == "Triggered" && condStatus == "False" && strings.EqualFold(reason, "Failed") {
				return "", fmt.Errorf("PodSnapshotManualTrigger failed: %s", msg)
			}
		}
	}
	if phase, _ := status["phase"].(string); strings.EqualFold(phase, "Failed") {
		msg, _ := status["message"].(string)
		return "", fmt.Errorf("PodSnapshotManualTrigger failed: %s", msg)
	}
	if created, ok := status["snapshotCreated"].(map[string]any); ok {
		if name, _ := created["name"].(string); strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name), nil
		}
	}
	for _, key := range []string{"podSnapshotName", "snapshotName"} {
		if name, _ := status[key].(string); strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name), nil
		}
	}
	return "", nil
}

func isPodSnapshotReady(snap map[string]any) (bool, error) {
	status, _ := snap["status"].(map[string]any)
	if status == nil {
		return false, nil
	}
	if ready, ok := status["ready"].(bool); ok && ready {
		return true, nil
	}
	if conds, ok := status["conditions"].([]any); ok {
		for _, raw := range conds {
			cond, _ := raw.(map[string]any)
			condType, _ := cond["type"].(string)
			condStatus, _ := cond["status"].(string)
			reason, _ := cond["reason"].(string)
			msg, _ := cond["message"].(string)
			if condType == "Ready" && condStatus == "True" {
				return true, nil
			}
			if condType == "Failed" && condStatus == "True" {
				return false, fmt.Errorf("PodSnapshot failed (%s): %s", reason, msg)
			}
		}
	}
	if phase, _ := status["phase"].(string); strings.EqualFold(phase, "Failed") {
		msg, _ := status["message"].(string)
		return false, fmt.Errorf("PodSnapshot failed: %s", msg)
	}
	return false, nil
}

func extractPodSnapshotMeta(snap map[string]any) (string, int64) {
	var nodeHint string
	var sizeBytes int64
	if status, ok := snap["status"].(map[string]any); ok {
		if n, _ := status["nodeName"].(string); strings.TrimSpace(n) != "" {
			nodeHint = strings.TrimSpace(n)
		}
		for _, key := range []string{"sizeBytes", "snapshotSizeBytes"} {
			switch v := status[key].(type) {
			case float64:
				if v > 0 {
					sizeBytes = int64(v)
				}
			case int64:
				if v > 0 {
					sizeBytes = v
				}
			}
			if sizeBytes > 0 {
				break
			}
		}
	}
	if nodeHint == "" {
		if spec, ok := snap["spec"].(map[string]any); ok {
			if n, _ := spec["nodeName"].(string); strings.TrimSpace(n) != "" {
				nodeHint = strings.TrimSpace(n)
			}
		}
	}
	return nodeHint, sizeBytes
}

func (d *GKEPodSnapshotDriver) Restore(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) (WakeResult, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return WakeResult{}, errors.New("gke-pod-snapshot Restore requires target.GatewayID")
	}
	start := d.now()
	ns := defaultNamespace(target.Namespace)

	useSnapshot := shouldUseSnapshot(target, ref)
	var annotations map[string]any
	if useSnapshot {
		annotations = map[string]any{
			GKEPodSnapshotAnnotation: strings.TrimSpace(ref.ID),
		}
	} else {
		annotations = map[string]any{
			GKEPodSnapshotAnnotation: nil,
		}
	}

	if err := scaleGatewayDeployment(ctx, d.client, ns, target.GatewayID, 1, annotations); err != nil {
		return WakeResult{}, fmt.Errorf("restore deployment %s/%s: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}

	pod, err := waitForReadyGatewayPod(ctx, d.client, ns, target.GatewayID, d.pollInterval)
	if err != nil {
		return WakeResult{}, err
	}

	origin := edgeOriginForPodIP(pod.PodIP, d.edgePort)
	if err := waitForEdgeHealth(ctx, d.httpClient, origin, d.healthPath, d.pollInterval); err != nil {
		return WakeResult{}, err
	}

	latencyMs := max(int64(0), d.now().Sub(start).Milliseconds())
	return WakeResult{
		Origin:        origin,
		PodName:       pod.Name,
		PodUID:        pod.UID,
		WakeLatencyMs: latencyMs,
		CacheTier:     resolveCacheTier(target, ref, useSnapshot, pod.NodeName),
	}, nil
}

func (d *GKEPodSnapshotDriver) DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error {
	ns := defaultNamespace(target.Namespace)

	if snapID := strings.TrimSpace(ref.ID); snapID != "" {
		if _, err := d.client.Delete(ctx, podSnapshotPath(ns, snapID), nil); err != nil {
			return fmt.Errorf("delete PodSnapshot %s/%s: %w", ns, snapID, err)
		}
	}

	if target.GatewayID != "" && target.SleepEpoch > 0 {
		triggerName := manualTriggerName(target.GatewayID, target.SleepEpoch)
		if _, err := d.client.Delete(ctx, podSnapshotTriggerPath(ns, triggerName), nil); err != nil {
			return fmt.Errorf("delete PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
		}
		return nil
	}

	// Best-effort cleanup of any associated PodSnapshotManualTrigger CR when
	// SleepEpoch wasn't supplied by the caller.
	if target.GatewayID != "" && strings.TrimSpace(ref.ID) != "" {
		var list struct {
			Items []map[string]any `json:"items"`
		}
		err := d.client.List(ctx, podSnapshotTriggerCollectionPath(ns), map[string]string{
			"labelSelector": "gateway-id=" + target.GatewayID,
		}, &list)
		if err != nil {
			if kube.IsNotFoundError(err) {
				return nil
			}
			return fmt.Errorf("list PodSnapshotManualTriggers for %s: %w", target.GatewayID, err)
		}
		for _, item := range list.Items {
			meta, _ := item["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			if name == "" {
				continue
			}
			createdName, _ := parseTriggerSnapshotStatus(item)
			if createdName == strings.TrimSpace(ref.ID) || name == strings.TrimSpace(ref.ID) {
				if _, delErr := d.client.Delete(ctx, podSnapshotTriggerPath(ns, name), nil); delErr != nil {
					return fmt.Errorf("delete PodSnapshotManualTrigger %s/%s: %w", ns, name, delErr)
				}
			}
		}
	}
	return nil
}
