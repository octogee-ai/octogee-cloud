package sleepdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	GKEPodSnapshotDriverName   = "gke-pod-snapshot"
	podSnapshotAPIGroupVersion = "podsnapshot.gke.io/v1"
)

// GKEPodSnapshotConfig configures GKEPodSnapshotDriver.
type GKEPodSnapshotConfig struct {
	Client             KubeRESTClient
	StorageConfigName  string
	StorageBucket      string
	SnapshotGCSDeleter func(ctx context.Context, bucket, prefix string) error
	EdgePort           int
	HealthPath         string
	HTTPClient         *http.Client
	PollInterval       time.Duration
	Now                func() time.Time
}

// GKEPodSnapshotDriver implements SandboxSleepDriver using GKE Pod Snapshots
// (podsnapshot.gke.io/v1: PodSnapshotManualTrigger + PodSnapshot) and
// Deployment replica scaling.
type GKEPodSnapshotDriver struct {
	client            KubeRESTClient
	storageConfigName string
	storageBucket     string
	gcsDeleter        func(ctx context.Context, bucket, prefix string) error
	edgePort          int
	healthPath        string
	httpClient        *http.Client
	pollInterval      time.Duration
	now               func() time.Time
	claimSeq          atomic.Uint64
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
	storageBucket := strings.TrimSpace(cfg.StorageBucket)
	gcsDeleter := cfg.SnapshotGCSDeleter
	if gcsDeleter == nil {
		gcsDeleter = newDefaultGCSObjectDeleter(cfg.HTTPClient)
	}
	return &GKEPodSnapshotDriver{
		client:            cfg.Client,
		storageConfigName: strings.TrimSpace(cfg.StorageConfigName),
		storageBucket:     storageBucket,
		gcsDeleter:        gcsDeleter,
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

const (
	annotationSourcePodUID = "octogee.ai/source-pod-uid"
	annotationScaleClaim   = "octogee.ai/scale-claim"
)

func triggerHasGatewayEpochLabels(trigger map[string]any, gatewayID string, sleepEpoch int64) bool {
	meta, _ := trigger["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	gwLabel, _ := labels["gateway-id"].(string)
	epochLabel, _ := labels["octogee.ai/sleep-epoch"].(string)
	return gwLabel == gatewayID && epochLabel == strconv.FormatInt(sleepEpoch, 10)
}

func triggerTargetPod(trigger map[string]any) string {
	spec, _ := trigger["spec"].(map[string]any)
	targetPod, _ := spec["targetPod"].(string)
	return strings.TrimSpace(targetPod)
}

func triggerSourcePodUID(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	sourceUID, _ := annotations[annotationSourcePodUID].(string)
	return strings.TrimSpace(sourceUID)
}

func triggerCreationTimestamp(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	ts, _ := meta["creationTimestamp"].(string)
	return strings.TrimSpace(ts)
}

func triggerDeletionTimestamp(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	ts, _ := meta["deletionTimestamp"].(string)
	return strings.TrimSpace(ts)
}

func triggerScaleClaim(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	claim, _ := annotations[annotationScaleClaim].(string)
	return strings.TrimSpace(claim)
}

func triggerResourceVersion(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	rv, _ := meta["resourceVersion"].(string)
	return strings.TrimSpace(rv)
}

func triggerUID(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	uid, _ := meta["uid"].(string)
	return strings.TrimSpace(uid)
}

func (d *GKEPodSnapshotDriver) persistLegacyTriggerSourcePodUID(ctx context.Context, ns, triggerName string, trigger map[string]any, pod GatewayPodInfo) error {
	podUID := strings.TrimSpace(pod.UID)
	if podUID == "" {
		return fmt.Errorf("cannot persist source pod UID on legacy trigger %s/%s: live pod %s has empty UID", ns, triggerName, pod.Name)
	}
	rv := triggerResourceVersion(trigger)
	if rv == "" {
		return fmt.Errorf("cannot persist source pod UID on legacy trigger %s/%s: missing trigger resourceVersion", ns, triggerName)
	}
	meta := map[string]any{
		"resourceVersion": rv,
		"annotations": map[string]any{
			annotationSourcePodUID: podUID,
		},
	}
	if uid := triggerUID(trigger); uid != "" {
		meta["uid"] = uid
	}
	if err := d.client.PatchJSONMerge(ctx, podSnapshotTriggerPath(ns, triggerName), map[string]any{"metadata": meta}, nil); err != nil {
		return fmt.Errorf("persist source pod UID on legacy trigger %s/%s: %w", ns, triggerName, err)
	}
	return nil
}

func (d *GKEPodSnapshotDriver) claimTriggerForScale(ctx context.Context, ns, gatewayID string, sleepEpoch int64, triggerName, expectedTriggerUID string, pod GatewayPodInfo) (string, string, bool, error) {
	var cur map[string]any
	found, err := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &cur)
	if err != nil {
		return "", "", false, fmt.Errorf("read PodSnapshotManualTrigger %s/%s before scale claim: %w", ns, triggerName, err)
	}
	if !found {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s disappeared before scale-to-0", ns, triggerName)
	}
	if delTS := triggerDeletionTimestamp(cur); delTS != "" {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s is terminating (deletionTimestamp=%s)", ns, triggerName, delTS)
	}
	if valErr := validateTriggerForLivePod(cur, gatewayID, sleepEpoch, pod); valErr != nil {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s does not match live pod %s (%s): %w", ns, triggerName, pod.Name, pod.UID, valErr)
	}
	uid := triggerUID(cur)
	if uid == "" {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s missing metadata.uid before scale claim", ns, triggerName)
	}
	if expectedTriggerUID != "" && uid != expectedTriggerUID {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s UID mismatch before scale claim: got %q, expected %q", ns, triggerName, uid, expectedTriggerUID)
	}
	rv := triggerResourceVersion(cur)
	if rv == "" {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s missing metadata.resourceVersion before scale claim", ns, triggerName)
	}
	replacedExistingClaim := triggerScaleClaim(cur) != ""
	annotations := map[string]any{
		annotationScaleClaim: fmt.Sprintf("%d-%d", d.now().UnixNano(), d.claimSeq.Add(1)),
	}
	if triggerSourcePodUID(cur) == "" {
		podUID := strings.TrimSpace(pod.UID)
		if podUID == "" {
			return "", "", false, fmt.Errorf("cannot persist source pod UID on legacy trigger %s/%s: live pod %s has empty UID", ns, triggerName, pod.Name)
		}
		annotations[annotationSourcePodUID] = podUID
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"uid":             uid,
			"resourceVersion": rv,
			"annotations":     annotations,
		},
	}
	var patched map[string]any
	if err := d.client.PatchJSONMerge(ctx, podSnapshotTriggerPath(ns, triggerName), patch, &patched); err != nil {
		return "", "", false, fmt.Errorf("claim PodSnapshotManualTrigger %s/%s before scale-to-0: %w", ns, triggerName, err)
	}
	claimedRV := triggerResourceVersion(patched)
	if claimedRV == "" {
		return "", "", false, fmt.Errorf("claim PodSnapshotManualTrigger %s/%s returned empty resourceVersion", ns, triggerName)
	}
	return uid, claimedRV, replacedExistingClaim, nil
}

func parseKubeTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func validateTriggerForLivePod(trigger map[string]any, gatewayID string, sleepEpoch int64, livePod GatewayPodInfo) error {
	if delTS := triggerDeletionTimestamp(trigger); delTS != "" {
		return fmt.Errorf("trigger is terminating (deletionTimestamp=%s)", delTS)
	}
	if !triggerHasGatewayEpochLabels(trigger, gatewayID, sleepEpoch) {
		return fmt.Errorf("trigger labels do not match gateway %q epoch %d", gatewayID, sleepEpoch)
	}
	targetPod := triggerTargetPod(trigger)
	if targetPod == "" || targetPod != strings.TrimSpace(livePod.Name) {
		return fmt.Errorf("trigger targetPod %q does not match live pod %q", targetPod, livePod.Name)
	}
	recordedUID := triggerSourcePodUID(trigger)
	liveUID := strings.TrimSpace(livePod.UID)
	if recordedUID != "" {
		if liveUID == "" || recordedUID != liveUID {
			return fmt.Errorf("trigger source pod UID %q does not match live pod UID %q", recordedUID, liveUID)
		}
		return nil
	}
	// Legacy trigger created before source-pod-uid annotation existed:
	// targetPod already matched livePod.Name; when timestamps are present,
	// verify the live pod existed at or before trigger creation.
	trigTSRaw := triggerCreationTimestamp(trigger)
	podTSRaw := strings.TrimSpace(livePod.CreationTimestamp)
	if trigTSRaw != "" && podTSRaw != "" {
		trigTS, okTrig := parseKubeTimestamp(trigTSRaw)
		podTS, okPod := parseKubeTimestamp(podTSRaw)
		if !okTrig || !okPod {
			return fmt.Errorf("legacy trigger has unparseable creation timestamps (pod=%q trigger=%q)", podTSRaw, trigTSRaw)
		}
		if !podTS.Before(trigTS) {
			return fmt.Errorf("live pod %s created at %s does not strictly precede legacy trigger created at %s", livePod.Name, podTSRaw, trigTSRaw)
		}
	}
	return nil
}

func validateTriggerForStoppedTarget(trigger map[string]any, gatewayID string, sleepEpoch int64, wantPodName, wantPodUID string) error {
	if delTS := triggerDeletionTimestamp(trigger); delTS != "" {
		return fmt.Errorf("trigger is terminating (deletionTimestamp=%s)", delTS)
	}
	if !triggerHasGatewayEpochLabels(trigger, gatewayID, sleepEpoch) {
		return fmt.Errorf("trigger labels do not match gateway %q epoch %d", gatewayID, sleepEpoch)
	}
	targetPod := triggerTargetPod(trigger)
	if wantPodName != "" && targetPod != wantPodName {
		return fmt.Errorf("trigger targetPod %q does not match expected pod %q", targetPod, wantPodName)
	}
	if wantPodUID != "" {
		recordedUID := triggerSourcePodUID(trigger)
		if recordedUID == "" {
			return fmt.Errorf("trigger missing source pod UID annotation required to verify expected pod UID %q", wantPodUID)
		}
		if recordedUID != wantPodUID {
			return fmt.Errorf("trigger source pod UID %q does not match expected pod UID %q", recordedUID, wantPodUID)
		}
	}
	return nil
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
	var sourcePod GatewayPodInfo
	var activeTriggerUID string
	alreadyStopped := false

	// Before requiring a live pod, check if a PodSnapshotManualTrigger for
	// (gatewayID, sleepEpoch) already completed with a Ready PodSnapshot so a
	// retry after an ambiguous scale-to-0 (where the source pod already
	// terminated) can recover cleanly. Always inspect Deployment + Pod state
	// first so a concurrent wake, replacement Deployment, or competing pod
	// never reuses a stale snapshot or gets scaled down unconditionally.
	if target.SleepEpoch > 0 {
		var existingTrigger map[string]any
		found, getErr := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &existingTrigger)
		if getErr == nil && found && triggerHasGatewayEpochLabels(existingTrigger, target.GatewayID, target.SleepEpoch) {
			if existingSnap, failErr := parseTriggerSnapshotStatus(existingTrigger); failErr == nil && existingSnap != "" {
				var snap map[string]any
				snapFound, snapErr := d.client.Get(ctx, podSnapshotPath(ns, existingSnap), &snap)
				if snapErr == nil && snapFound {
					if ready, readyErr := isPodSnapshotReady(snap); readyErr == nil && ready {
						workload, inspErr := InspectGatewayWorkload(ctx, d.client, ns, target.GatewayID, d.edgePort)
						if inspErr != nil {
							return SnapshotRef{}, fmt.Errorf("inspect workload before reusing snapshot trigger %s/%s: %w", ns, triggerName, inspErr)
						}
						if workload.IsFullyStopped() {
							if valErr := validateTriggerForStoppedTarget(existingTrigger, target.GatewayID, target.SleepEpoch, wantPodName, wantPodUID); valErr != nil {
								return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s does not match target pod identity: %w", ns, triggerName, valErr)
							}
							snapName = existingSnap
							snapNode, sizeBytes = extractPodSnapshotMeta(snap)
							nodeHint = snapNode
							alreadyStopped = true
						} else if workload.AmbiguousRollout {
							return SnapshotRef{}, fmt.Errorf("cannot reuse snapshot trigger %s/%s while gateway %s workload is ambiguous", ns, triggerName, target.GatewayID)
						} else if workload.ActivePods == 0 {
							return SnapshotRef{}, fmt.Errorf("cannot reuse snapshot trigger %s/%s without active source pod while deployment has %d desired replicas", ns, triggerName, workload.Replicas)
						} else {
							livePod, resolveErr := resolveActiveGatewayPod(ctx, d.client, ns, target.GatewayID, wantPodName, wantPodUID)
							if resolveErr != nil {
								return SnapshotRef{}, resolveErr
							}
							if valErr := validateTriggerForLivePod(existingTrigger, target.GatewayID, target.SleepEpoch, livePod); valErr != nil {
								return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s does not match live pod %s (%s): %w", ns, triggerName, livePod.Name, livePod.UID, valErr)
							}
							if triggerSourcePodUID(existingTrigger) == "" {
								if err := d.persistLegacyTriggerSourcePodUID(ctx, ns, triggerName, existingTrigger, livePod); err != nil {
									return SnapshotRef{}, err
								}
							}
							sourcePod = livePod
							activeTriggerUID = triggerUID(existingTrigger)
							snapName = existingSnap
							snapNode, sizeBytes = extractPodSnapshotMeta(snap)
							nodeHint = livePod.NodeName
							if snapNode != "" {
								nodeHint = snapNode
							}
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
		sourcePod = pod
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

		var createdTrigger map[string]any
		var initialTriggerUID, initialTriggerCreated string
		if err := d.client.Create(ctx, podSnapshotTriggerCollectionPath(ns), triggerObj, &createdTrigger); err != nil {
			if !isKubeAlreadyExists(err) {
				return SnapshotRef{}, fmt.Errorf("create PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
			}
			var existing map[string]any
			found, getErr := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &existing)
			if getErr != nil {
				return SnapshotRef{}, fmt.Errorf("read existing PodSnapshotManualTrigger %s/%s after conflict: %w", ns, triggerName, getErr)
			}
			if !found {
				return SnapshotRef{}, fmt.Errorf("existing PodSnapshotManualTrigger %s/%s disappeared after conflict", ns, triggerName)
			}
			if valErr := validateTriggerForLivePod(existing, target.GatewayID, target.SleepEpoch, pod); valErr != nil {
				return SnapshotRef{}, fmt.Errorf("existing PodSnapshotManualTrigger %s/%s does not match live pod %s (%s): %w", ns, triggerName, pod.Name, pod.UID, valErr)
			}
			if triggerSourcePodUID(existing) == "" {
				if err := d.persistLegacyTriggerSourcePodUID(ctx, ns, triggerName, existing, pod); err != nil {
					return SnapshotRef{}, err
				}
			}
			initialTriggerUID = triggerUID(existing)
			initialTriggerCreated = triggerCreationTimestamp(existing)
		} else {
			initialTriggerUID = triggerUID(createdTrigger)
			initialTriggerCreated = triggerCreationTimestamp(createdTrigger)
		}

		snapName, snapNode, sizeBytes, activeTriggerUID, err = d.waitForPodSnapshotReady(ctx, ns, target.GatewayID, target.SleepEpoch, pod, triggerName, initialTriggerUID, initialTriggerCreated)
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

	if alreadyStopped {
		return ref, nil
	}

	// Re-inspect the live workload right before scale-to-0 so a pod swap or
	// Deployment replacement during snapshot readiness never terminates a newer
	// pod with an older snapshot, and bind the scale-down PATCH to the observed
	// Deployment UID and resourceVersion.
	preScale, inspErr := InspectGatewayWorkload(ctx, d.client, ns, target.GatewayID, d.edgePort)
	if inspErr != nil {
		return SnapshotRef{}, fmt.Errorf("inspect workload before scaling deployment %s/%s to 0: %w", ns, gatewayDeploymentName(target.GatewayID), inspErr)
	}
	if preScale.DeploymentExists && preScale.Replicas == 0 && preScale.ActivePods == 0 {
		return ref, nil
	}
	if !preScale.DeploymentExists {
		return SnapshotRef{}, fmt.Errorf("deployment %s/%s not found before scale-to-0", ns, gatewayDeploymentName(target.GatewayID))
	}
	if preScale.AmbiguousRollout {
		return SnapshotRef{}, fmt.Errorf("cannot scale deployment %s/%s to 0 while workload rollout is ambiguous", ns, gatewayDeploymentName(target.GatewayID))
	}
	if preScale.ActivePods != 1 || preScale.ActivePod == nil {
		return SnapshotRef{}, fmt.Errorf("cannot scale deployment %s/%s to 0: expected sole active pod %s (%s), observed %d active pods", ns, gatewayDeploymentName(target.GatewayID), sourcePod.Name, sourcePod.UID, preScale.ActivePods)
	}
	if preScale.ActivePod.Name != sourcePod.Name || preScale.ActivePod.UID != sourcePod.UID {
		return SnapshotRef{}, fmt.Errorf("cannot scale deployment %s/%s to 0: live pod %s (%s) replaced captured pod %s (%s)", ns, gatewayDeploymentName(target.GatewayID), preScale.ActivePod.Name, preScale.ActivePod.UID, sourcePod.Name, sourcePod.UID)
	}
	if preScale.Replicas == 0 {
		// An overlapping Freeze already scaled the Deployment to 0 while the
		// captured pod is shutting down; wait for termination and return ref.
		if err := waitForZeroRunningPods(ctx, d.client, ns, target.GatewayID, d.pollInterval); err != nil {
			return SnapshotRef{}, err
		}
		return ref, nil
	}
	if preScale.ActivePod.Terminating {
		return SnapshotRef{}, fmt.Errorf("cannot scale deployment %s/%s to 0: captured pod %s (%s) is terminating", ns, gatewayDeploymentName(target.GatewayID), sourcePod.Name, sourcePod.UID)
	}
	if preScale.DeploymentUID == "" || preScale.DeploymentResourceVersion == "" {
		return SnapshotRef{}, fmt.Errorf("cannot scale deployment %s/%s to 0: missing Deployment UID or resourceVersion precondition", ns, gatewayDeploymentName(target.GatewayID))
	}

	// Claim the trigger before issuing the scale-down PATCH so any overlapping
	// attempt that later claims and scales down advances the trigger's
	// resourceVersion, causing a preconditioned Orphan DELETE below to fail with
	// 409 Conflict instead of deleting the shared trigger out from under it.
	claimedTriggerUID, claimedTriggerRV, replacedExistingClaim, claimErr := d.claimTriggerForScale(ctx, ns, target.GatewayID, target.SleepEpoch, triggerName, activeTriggerUID, sourcePod)
	if claimErr != nil {
		return SnapshotRef{}, claimErr
	}

	if err := scaleGatewayDeploymentWithPrecondition(ctx, d.client, ns, target.GatewayID, 0, preScale.DeploymentUID, preScale.DeploymentResourceVersion, map[string]any{
		GKEPodSnapshotAnnotation: nil,
	}); err != nil {
		// Never delete the Ready PodSnapshot (Restore only requires PodSnapshot,
		// so an overlapping attempt that already adopted snapName never loses data).
		// On a definite non-commit (400/403/422 or 409 Conflict):
		// - If 409 reflects an overlapping Freeze on the SAME Deployment UID that
		//   already scaled Deployment to 0 (with 0 pods or the captured pod
		//   shutting down), finish cleanly.
		// - If the same Deployment is still running (replicas > 0, even if an
		//   unrelated status/metadata update bumped resourceVersion) AND this
		//   attempt did NOT overwrite an earlier active scale-claim, delete ONLY
		//   the PodSnapshotManualTrigger with propagationPolicy=Orphan AND
		//   preconditions bound to (claimedTriggerUID, claimedTriggerRV) so if an
		//   overlapping attempt claimed the trigger and scaled down in between,
		//   the DELETE returns 409 Conflict and preserves the trigger.
		if kube.IsConflictError(err) || IsDeterministicKubeRejection(err) {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if cur, curErr := InspectGatewayWorkload(cleanCtx, d.client, ns, target.GatewayID, d.edgePort); curErr == nil && cur.DeploymentExists {
				if kube.IsConflictError(err) && cur.DeploymentUID == preScale.DeploymentUID && cur.Replicas == 0 && !cur.AmbiguousRollout {
					if cur.ActivePods == 0 {
						return ref, nil
					}
					if cur.ActivePods == 1 && cur.ActivePod != nil && cur.ActivePod.Name == sourcePod.Name && cur.ActivePod.UID == sourcePod.UID {
						if waitErr := waitForZeroRunningPods(ctx, d.client, ns, target.GatewayID, d.pollInterval); waitErr != nil {
							return SnapshotRef{}, waitErr
						}
						return ref, nil
					}
				}
				if !replacedExistingClaim && cur.Replicas > 0 && cur.DeploymentUID == preScale.DeploymentUID {
					deleteOpts := map[string]any{
						"apiVersion":        "v1",
						"kind":              "DeleteOptions",
						"propagationPolicy": "Orphan",
						"preconditions": map[string]any{
							"uid":             claimedTriggerUID,
							"resourceVersion": claimedTriggerRV,
						},
					}
					_, _ = d.client.DeleteWithOptions(cleanCtx, podSnapshotTriggerPath(ns, triggerName), map[string]string{
						"propagationPolicy": "Orphan",
					}, deleteOpts)
				}
			}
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

func (d *GKEPodSnapshotDriver) waitForPodSnapshotReady(ctx context.Context, namespace, gatewayID string, sleepEpoch int64, pod GatewayPodInfo, triggerName, initialTriggerUID, initialTriggerCreated string) (string, string, int64, string, error) {
	observedTriggerUID := strings.TrimSpace(initialTriggerUID)
	observedTriggerCreated := strings.TrimSpace(initialTriggerCreated)

	verifyTrigger := func(expectedSnap string) error {
		var trigger map[string]any
		found, err := d.client.Get(ctx, podSnapshotTriggerPath(namespace, triggerName), &trigger)
		if err != nil {
			return fmt.Errorf("re-validate PodSnapshotManualTrigger %s/%s: %w", namespace, triggerName, err)
		}
		if !found {
			return fmt.Errorf("PodSnapshotManualTrigger %s/%s disappeared before snapshot became ready", namespace, triggerName)
		}
		if valErr := validateTriggerForLivePod(trigger, gatewayID, sleepEpoch, pod); valErr != nil {
			return fmt.Errorf("PodSnapshotManualTrigger %s/%s does not match live pod %s (%s): %w", namespace, triggerName, pod.Name, pod.UID, valErr)
		}
		curUID := triggerUID(trigger)
		if observedTriggerUID == "" || curUID != observedTriggerUID {
			return fmt.Errorf("PodSnapshotManualTrigger %s/%s UID mismatch: got %q, expected %q", namespace, triggerName, curUID, observedTriggerUID)
		}
		if expectedSnap != "" {
			statusSnap, failErr := parseTriggerSnapshotStatus(trigger)
			if failErr != nil {
				return failErr
			}
			if statusSnap != "" && statusSnap != expectedSnap {
				return fmt.Errorf("PodSnapshotManualTrigger %s/%s snapshot changed from %q to %q", namespace, triggerName, expectedSnap, statusSnap)
			}
		}
		return nil
	}

	var snapName string
	for {
		if snapName == "" {
			var trigger map[string]any
			found, err := d.client.Get(ctx, podSnapshotTriggerPath(namespace, triggerName), &trigger)
			if err != nil {
				return "", "", 0, "", fmt.Errorf("poll PodSnapshotManualTrigger %s/%s: %w", namespace, triggerName, err)
			}
			if found {
				if valErr := validateTriggerForLivePod(trigger, gatewayID, sleepEpoch, pod); valErr != nil {
					return "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s does not match live pod %s (%s): %w", namespace, triggerName, pod.Name, pod.UID, valErr)
				}
				curUID := triggerUID(trigger)
				if curUID == "" {
					return "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s missing metadata.uid", namespace, triggerName)
				}
				if observedTriggerUID != "" && curUID != observedTriggerUID {
					return "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s UID changed from %q to %q", namespace, triggerName, observedTriggerUID, curUID)
				}
				if observedTriggerUID == "" {
					observedTriggerUID = curUID
				}
				if observedTriggerCreated == "" {
					observedTriggerCreated = triggerCreationTimestamp(trigger)
				}
				name, failErr := parseTriggerSnapshotStatus(trigger)
				if failErr != nil {
					return "", "", 0, "", failErr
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
				return "", "", 0, "", fmt.Errorf("poll PodSnapshot %s/%s: %w", namespace, snapName, err)
			}
			if found {
				ready, failErr := isPodSnapshotReady(snap)
				if failErr != nil {
					return "", "", 0, "", failErr
				}
				if ready {
					if err := verifyTrigger(snapName); err != nil {
						return "", "", 0, "", err
					}
					nodeHint, sizeBytes := extractPodSnapshotMeta(snap)
					return snapName, nodeHint, sizeBytes, observedTriggerUID, nil
				}
			}
		} else {
			name, nodeHint, sizeBytes, ready, failErr := d.findReadyPodSnapshotByList(ctx, namespace, gatewayID, pod.Name, triggerName, observedTriggerUID, observedTriggerCreated)
			if failErr != nil {
				return "", "", 0, "", failErr
			}
			if ready {
				if err := verifyTrigger(name); err != nil {
					return "", "", 0, "", err
				}
				return name, nodeHint, sizeBytes, observedTriggerUID, nil
			}
		}

		if err := sleepContext(ctx, d.pollInterval); err != nil {
			return "", "", 0, "", fmt.Errorf("timed out waiting for PodSnapshot ready (trigger=%s snapshot=%q): %w", triggerName, snapName, err)
		}
	}
}

func (d *GKEPodSnapshotDriver) findReadyPodSnapshotByList(ctx context.Context, namespace, gatewayID, podName, triggerName, trigUID, trigCreated string) (string, string, int64, bool, error) {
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
		if !podSnapshotMatchesTarget(item, podName, triggerName, trigUID, trigCreated) {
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

func podSnapshotMatchesTarget(obj map[string]any, podName, triggerName, trigUID, trigCreated string) bool {
	meta, _ := obj["metadata"].(map[string]any)
	if refs, ok := meta["ownerReferences"].([]any); ok {
		for _, r := range refs {
			refMap, _ := r.(map[string]any)
			if refName, _ := refMap["name"].(string); refName == triggerName {
				refUID, _ := refMap["uid"].(string)
				refUID = strings.TrimSpace(refUID)
				if trigUID != "" && refUID != "" {
					if refUID != trigUID {
						return false
					}
					if trigCreated != "" {
						if snapCreated, _ := meta["creationTimestamp"].(string); strings.TrimSpace(snapCreated) != "" {
							trigTS, okTrig := parseKubeTimestamp(trigCreated)
							snapTS, okSnap := parseKubeTimestamp(snapCreated)
							if okTrig && okSnap && snapTS.Before(trigTS) {
								return false
							}
						}
					}
					return true
				}
			}
		}
	}
	// Without a matching trigger ownerReference UID, require strictly later
	// creationTimestamp (when timestamps are available) so an older same-second
	// ownerless snapshot cannot match a recreated trigger solely by pod name.
	if trigCreated != "" {
		if snapCreated, _ := meta["creationTimestamp"].(string); strings.TrimSpace(snapCreated) != "" {
			trigTS, okTrig := parseKubeTimestamp(trigCreated)
			snapTS, okSnap := parseKubeTimestamp(snapCreated)
			if okTrig && okSnap && !snapTS.After(trigTS) {
				return false
			}
		}
	}
	name, _ := meta["name"].(string)
	if name == triggerName {
		return true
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

func deploymentTemplateAnnotation(obj kube.K8sObject, key string) (string, bool) {
	tmpl, ok := obj.Spec["template"].(map[string]any)
	if !ok {
		return "", false
	}
	meta, ok := tmpl["metadata"].(map[string]any)
	if !ok {
		return "", false
	}
	ann, ok := meta["annotations"].(map[string]any)
	if !ok {
		return "", false
	}
	raw, exists := ann[key]
	if !exists || raw == nil {
		return "", false
	}
	val, ok := raw.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(val), true
}

func (d *GKEPodSnapshotDriver) ClearRestoreAnnotation(ctx context.Context, target GatewaySleepTarget, expectedSnapshotID string) error {
	if strings.TrimSpace(target.GatewayID) == "" {
		return nil
	}
	ns := defaultNamespace(target.Namespace)

	var dep kube.K8sObject
	found, err := d.client.Get(ctx, deploymentPath(ns, target.GatewayID), &dep)
	if err != nil {
		return fmt.Errorf("read deployment %s/%s before clearing restore annotation: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}
	if !found {
		return nil
	}
	// Never mutate the pod template of a running Deployment: changing template
	// annotations while replicas > 0 triggers a second rollout that replaces
	// the freshly restored pod with a cold pod.
	if deploymentSpecReplicas(dep) != 0 {
		return nil
	}
	curAnn, hasAnn := deploymentTemplateAnnotation(dep, GKEPodSnapshotAnnotation)
	if !hasAnn || curAnn == "" {
		return nil
	}
	if expected := strings.TrimSpace(expectedSnapshotID); expected != "" && curAnn != expected {
		return nil
	}

	depUID := strings.TrimSpace(dep.Metadata.UID)
	depRV := strings.TrimSpace(dep.Metadata.ResourceVersion)

	workload, err := InspectGatewayWorkload(ctx, d.client, ns, target.GatewayID, d.edgePort)
	if err != nil {
		return fmt.Errorf("inspect workload %s/%s before clearing restore annotation: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}
	if !workload.DeploymentExists || !workload.IsFullyStopped() {
		return nil
	}
	if depUID != "" && workload.DeploymentUID != depUID {
		return nil
	}
	if depRV != "" && workload.DeploymentResourceVersion != depRV {
		return nil
	}

	patch := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]any{
						GKEPodSnapshotAnnotation: nil,
					},
				},
			},
		},
	}
	meta := map[string]any{}
	if depUID != "" {
		meta["uid"] = depUID
	}
	if depRV != "" {
		meta["resourceVersion"] = depRV
	}
	if len(meta) > 0 {
		patch["metadata"] = meta
	}
	if err := d.client.PatchJSONMerge(ctx, deploymentPath(ns, target.GatewayID), patch, nil); err != nil {
		if kube.IsNotFoundError(err) || kube.IsConflictError(err) {
			return nil
		}
		return fmt.Errorf("clear pod snapshot annotation on %s/%s: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}
	return nil
}

var (
	podSnapshotStatusURIFields = []string{
		"snapshotPath",
		"storageLocation",
		"gcsUri",
		"gcsPath",
		"location",
	}
	podSnapshotSpecURIFields = []string{
		"storageLocation",
		"snapshotPath",
		"gcsUri",
		"gcsPath",
		"location",
	}
)

func parseGSURI(raw string) (bucket, prefix string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	rest, hasPrefix := strings.CutPrefix(trimmed, "gs://")
	if !hasPrefix {
		return "", "", false
	}
	b, p, _ := strings.Cut(rest, "/")
	b = strings.TrimSpace(b)
	p = strings.Trim(strings.TrimSpace(p), "/")
	if b == "" || p == "" {
		return "", "", false
	}
	return b, p, true
}

func gcsPrefixMatchesSnapshotName(prefix, snapID string) bool {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" || strings.Contains(snapID, "/") || snapID == "." || snapID == ".." {
		return false
	}
	clean := strings.Trim(strings.TrimSpace(prefix), "/")
	if clean == "" {
		return false
	}
	matched := false
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if seg == snapID {
			matched = true
		}
	}
	return matched
}

func gcsObjectMatchesSnapshotPrefix(objectName, prefix string) bool {
	clean := strings.Trim(strings.TrimSpace(prefix), "/")
	if clean == "" {
		return false
	}
	return objectName == clean || strings.HasPrefix(objectName, clean+"/")
}

func extractPodSnapshotGCSLocation(snap map[string]any, defaultBucket, snapID string) (string, string, error) {
	snapID = strings.TrimSpace(snapID)
	if snap != nil {
		if status, ok := snap["status"].(map[string]any); ok {
			for _, field := range podSnapshotStatusURIFields {
				raw, ok := status[field].(string)
				if !ok {
					continue
				}
				trimmed := strings.TrimSpace(raw)
				if !strings.HasPrefix(trimmed, "gs://") {
					continue
				}
				b, p, valid := parseGSURI(trimmed)
				if !valid {
					return "", "", fmt.Errorf("PodSnapshot %q has invalid GCS URI in status.%s: %q", snapID, field, trimmed)
				}
				if !gcsPrefixMatchesSnapshotName(p, snapID) {
					return "", "", fmt.Errorf("PodSnapshot %q status.%s location gs://%s/%s does not match expected snapshot name", snapID, field, b, p)
				}
				return b, p, nil
			}
			b, _ := status["gcsBucket"].(string)
			p, _ := status["gcsPrefix"].(string)
			b = strings.TrimSpace(b)
			p = strings.Trim(strings.TrimSpace(p), "/")
			if b != "" && p != "" {
				if !gcsPrefixMatchesSnapshotName(p, snapID) {
					return "", "", fmt.Errorf("PodSnapshot %q status.gcsBucket/gcsPrefix location gs://%s/%s does not match expected snapshot name", snapID, b, p)
				}
				return b, p, nil
			}
		}
		if spec, ok := snap["spec"].(map[string]any); ok {
			for _, field := range podSnapshotSpecURIFields {
				raw, ok := spec[field].(string)
				if !ok {
					continue
				}
				trimmed := strings.TrimSpace(raw)
				if !strings.HasPrefix(trimmed, "gs://") {
					continue
				}
				b, p, valid := parseGSURI(trimmed)
				if !valid {
					return "", "", fmt.Errorf("PodSnapshot %q has invalid GCS URI in spec.%s: %q", snapID, field, trimmed)
				}
				if !gcsPrefixMatchesSnapshotName(p, snapID) {
					return "", "", fmt.Errorf("PodSnapshot %q spec.%s location gs://%s/%s does not match expected snapshot name", snapID, field, b, p)
				}
				return b, p, nil
			}
		}
	}
	defaultBucket = strings.TrimSpace(defaultBucket)
	if defaultBucket != "" && snapID != "" {
		if !gcsPrefixMatchesSnapshotName(snapID, snapID) {
			return "", "", fmt.Errorf("refusing GCS snapshot delete for invalid snapshot ID %q", snapID)
		}
		return defaultBucket, snapID, nil
	}
	return "", "", nil
}

func newDefaultGCSObjectDeleter(baseClient *http.Client) func(ctx context.Context, bucket, prefix string) error {
	client := baseClient
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	var tokens compute.TokenProvider = &compute.MetadataTokenProvider{Transport: client.Transport}
	if file := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); file != "" {
		if service, err := compute.LoadServiceAccountTokenProviderFromFile(file, nil); err == nil {
			service.Scopes = []string{"https://www.googleapis.com/auth/devstorage.read_write"}
			tokens = service
		}
	}
	return func(ctx context.Context, bucket, prefix string) error {
		bucket = strings.TrimSpace(bucket)
		prefix = strings.Trim(strings.TrimSpace(prefix), "/")
		if bucket == "" || prefix == "" {
			return nil
		}
		tok, err := tokens.AccessToken(ctx)
		if err != nil {
			return fmt.Errorf("gcs snapshot cleanup auth: %w", err)
		}
		base := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(bucket) + "/o"
		query := url.Values{"prefix": {prefix}, "versions": {"true"}, "fields": {"items(name,generation),nextPageToken"}}
		type gcsItem struct {
			Name       string `json:"name"`
			Generation string `json:"generation"`
		}
		var targets []gcsItem
		seenPages := map[string]bool{}
		for {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+query.Encode(), nil)
			if reqErr != nil {
				return reqErr
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, doErr := client.Do(req)
			if doErr != nil {
				return doErr
			}
			var page struct {
				Items         []gcsItem `json:"items"`
				NextPageToken string    `json:"nextPageToken"`
			}
			decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				return nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 || decodeErr != nil {
				return fmt.Errorf("list snapshot GCS objects %s/%s failed: status=%d err=%v", bucket, prefix, resp.StatusCode, decodeErr)
			}
			for _, item := range page.Items {
				if gcsObjectMatchesSnapshotPrefix(item.Name, prefix) && item.Generation != "" {
					targets = append(targets, item)
				}
			}
			if page.NextPageToken == "" {
				break
			}
			if seenPages[page.NextPageToken] {
				return errors.New("gcs snapshot pagination cycle")
			}
			seenPages[page.NextPageToken] = true
			query.Set("pageToken", page.NextPageToken)
		}
		for _, item := range targets {
			q := url.Values{"generation": {item.Generation}, "ifGenerationMatch": {item.Generation}}
			delReq, reqErr := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/"+url.PathEscape(item.Name)+"?"+q.Encode(), nil)
			if reqErr != nil {
				return reqErr
			}
			delReq.Header.Set("Authorization", "Bearer "+tok)
			delResp, delErr := client.Do(delReq)
			if delErr != nil {
				return delErr
			}
			_ = delResp.Body.Close()
			if delResp.StatusCode == http.StatusNotFound {
				continue
			}
			if delResp.StatusCode < 200 || delResp.StatusCode >= 300 {
				return fmt.Errorf("delete snapshot GCS object %s/%s failed: status=%d", bucket, item.Name, delResp.StatusCode)
			}
		}
		return nil
	}
}

func (d *GKEPodSnapshotDriver) DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error {
	ns := defaultNamespace(target.Namespace)

	if snapID := strings.TrimSpace(ref.ID); snapID != "" {
		if d.gcsDeleter != nil {
			var snap map[string]any
			found, err := d.client.Get(ctx, podSnapshotPath(ns, snapID), &snap)
			if err != nil {
				return fmt.Errorf("get PodSnapshot %s/%s before GCS delete: %w", ns, snapID, err)
			}
			var bucket, prefix string
			if found {
				bucket, prefix, err = extractPodSnapshotGCSLocation(snap, d.storageBucket, snapID)
				if err != nil {
					return fmt.Errorf("resolve backing GCS snapshot for %s/%s: %w", ns, snapID, err)
				}
			} else if d.storageBucket != "" {
				if !gcsPrefixMatchesSnapshotName(snapID, snapID) {
					return fmt.Errorf("refusing GCS snapshot delete for invalid snapshot ID %q", snapID)
				}
				bucket, prefix = d.storageBucket, snapID
			}
			if bucket != "" && prefix != "" {
				if err := d.gcsDeleter(ctx, bucket, prefix); err != nil {
					return fmt.Errorf("delete backing GCS snapshot %s/%s: %w", bucket, prefix, err)
				}
			}
		}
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
