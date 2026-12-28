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
	"sync"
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

const maxDeleteTrackEntries = 4096

type trackedSnapshotDelete struct {
	snapshotUID string
	triggerUID  string
}

type snapDeleteLock struct {
	mu   sync.Mutex
	refs int
}

var errSnapshotSuperseded = errors.New("pod snapshot superseded by replacement")

// GKEPodSnapshotDriver implements SandboxSleepDriver using GKE Pod Snapshots
// (podsnapshot.gke.io/v1: PodSnapshotManualTrigger + PodSnapshot) and
// Deployment replica scaling.
type GKEPodSnapshotDriver struct {
	client            KubeRESTClient
	storageConfigName string
	storageBucket     string
	customGCSDeleter  func(ctx context.Context, bucket, prefix string) error
	defaultGCSDeleter *defaultGCSObjectDeleter
	edgePort          int
	healthPath        string
	httpClient        *http.Client
	pollInterval      time.Duration
	now               func() time.Time
	claimSeq          atomic.Uint64

	deleteTrackMu    sync.Mutex
	deleteTracks     map[string]trackedSnapshotDelete
	deleteTrackOrder []string

	snapLockMu sync.Mutex
	snapLocks  map[string]*snapDeleteLock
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
	var defaultDeleter *defaultGCSObjectDeleter
	if cfg.SnapshotGCSDeleter == nil {
		defaultDeleter = newDefaultGCSObjectDeleter(cfg.HTTPClient)
	}
	return &GKEPodSnapshotDriver{
		client:            cfg.Client,
		storageConfigName: strings.TrimSpace(cfg.StorageConfigName),
		storageBucket:     storageBucket,
		customGCSDeleter:  cfg.SnapshotGCSDeleter,
		defaultGCSDeleter: defaultDeleter,
		edgePort:          edgePort,
		healthPath:        healthPath,
		httpClient:        cfg.HTTPClient,
		pollInterval:      pollInterval,
		now:               nowFn,
		deleteTracks:      make(map[string]trackedSnapshotDelete),
		snapLocks:         make(map[string]*snapDeleteLock),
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

func podSnapshotStorageConfigPath(namespace, name string) string {
	return "/apis/" + podSnapshotAPIGroupVersion + "/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/podsnapshotstorageconfigs/" + url.PathEscape(name)
}

func objectMetaUID(obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	uid, _ := meta["uid"].(string)
	return strings.TrimSpace(uid)
}

func deleteOptionsWithUID(uid string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "DeleteOptions",
		"preconditions": map[string]any{
			"uid": uid,
		},
	}
}

func deleteTrackKey(namespace, gatewayID string, sleepEpoch int64, snapID string) string {
	return defaultNamespace(namespace) + "/" + strings.TrimSpace(gatewayID) + "/" + strconv.FormatInt(sleepEpoch, 10) + "/" + strings.TrimSpace(snapID)
}

func (d *GKEPodSnapshotDriver) lockSnapshotDelete(key string) func() {
	if key == "" {
		return func() {}
	}
	d.snapLockMu.Lock()
	if d.snapLocks == nil {
		d.snapLocks = make(map[string]*snapDeleteLock)
	}
	lk, ok := d.snapLocks[key]
	if !ok {
		lk = &snapDeleteLock{}
		d.snapLocks[key] = lk
	}
	lk.refs++
	d.snapLockMu.Unlock()

	lk.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			lk.mu.Unlock()
			d.snapLockMu.Lock()
			lk.refs--
			if lk.refs == 0 && d.snapLocks[key] == lk {
				delete(d.snapLocks, key)
			}
			d.snapLockMu.Unlock()
		})
	}
}

func (d *GKEPodSnapshotDriver) getTrackedDelete(key string) trackedSnapshotDelete {
	d.deleteTrackMu.Lock()
	defer d.deleteTrackMu.Unlock()
	if d.deleteTracks == nil {
		return trackedSnapshotDelete{}
	}
	return d.deleteTracks[key]
}

func (d *GKEPodSnapshotDriver) rememberDeleteIdentity(key, snapshotUID, triggerUID string) {
	snapshotUID = strings.TrimSpace(snapshotUID)
	triggerUID = strings.TrimSpace(triggerUID)
	if key == "" || (snapshotUID == "" && triggerUID == "") {
		return
	}
	d.deleteTrackMu.Lock()
	defer d.deleteTrackMu.Unlock()
	if d.deleteTracks == nil {
		d.deleteTracks = make(map[string]trackedSnapshotDelete)
	}
	cur, exists := d.deleteTracks[key]
	if !exists {
		for len(d.deleteTracks) >= maxDeleteTrackEntries && len(d.deleteTrackOrder) > 0 {
			oldest := d.deleteTrackOrder[0]
			d.deleteTrackOrder = d.deleteTrackOrder[1:]
			delete(d.deleteTracks, oldest)
		}
		d.deleteTrackOrder = append(d.deleteTrackOrder, key)
	}
	if snapshotUID != "" {
		if cur.snapshotUID != "" && cur.snapshotUID != snapshotUID {
			// New snapshot UID supersedes any cached trigger UID from an earlier snapshot.
			cur.snapshotUID = snapshotUID
			cur.triggerUID = triggerUID
		} else {
			cur.snapshotUID = snapshotUID
			if triggerUID != "" {
				cur.triggerUID = triggerUID
			}
		}
	} else if triggerUID != "" && cur.triggerUID == "" {
		cur.triggerUID = triggerUID
	}
	d.deleteTracks[key] = cur
}

func (d *GKEPodSnapshotDriver) forgetDeleteIdentity(key string) {
	if key == "" {
		return
	}
	d.deleteTrackMu.Lock()
	defer d.deleteTrackMu.Unlock()
	if _, exists := d.deleteTracks[key]; !exists {
		return
	}
	delete(d.deleteTracks, key)
	for i, k := range d.deleteTrackOrder {
		if k == key {
			d.deleteTrackOrder = append(d.deleteTrackOrder[:i], d.deleteTrackOrder[i+1:]...)
			break
		}
	}
}

const (
	annotationSourcePodUID        = "octogee.ai/source-pod-uid"
	annotationScaleClaim          = "octogee.ai/scale-claim"
	annotationDeletingSnapshotUID = "octogee.ai/deleting-snapshot-uid"
)

func triggerDeletingSnapshotUID(trigger map[string]any) string {
	meta, _ := trigger["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	val, _ := annotations[annotationDeletingSnapshotUID].(string)
	return strings.TrimSpace(val)
}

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
	if delSnap := triggerDeletingSnapshotUID(cur); delSnap != "" {
		return "", "", false, fmt.Errorf("PodSnapshotManualTrigger %s/%s is marked for snapshot deletion (%s=%s)", ns, triggerName, annotationDeletingSnapshotUID, delSnap)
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
	if delSnap := triggerDeletingSnapshotUID(trigger); delSnap != "" {
		return fmt.Errorf("trigger is marked for snapshot deletion (%s=%s)", annotationDeletingSnapshotUID, delSnap)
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
	if delSnap := triggerDeletingSnapshotUID(trigger); delSnap != "" {
		return fmt.Errorf("trigger is marked for snapshot deletion (%s=%s)", annotationDeletingSnapshotUID, delSnap)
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
	var snapName, snapUID, snapNode string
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
			if delTS := triggerDeletionTimestamp(existingTrigger); delTS != "" {
				return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s is terminating (deletionTimestamp=%s)", ns, triggerName, delTS)
			}
			cleanupMarkedSnapshot := func(markedSnapName, delUID string) error {
				if err := d.DeleteSnapshot(ctx, target, SnapshotRef{
					Driver: GKEPodSnapshotDriverName,
					ID:     markedSnapName,
					UID:    delUID,
				}); err != nil {
					return fmt.Errorf("finish deleting marked snapshot trigger %s/%s before freeze: %w", ns, triggerName, err)
				}
				// Re-check that the marked trigger (and snapshot, if named) are
				// no longer marked for deletion before falling through into
				// Create/AlreadyExists.
				var afterDel map[string]any
				stillFound, recheckErr := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &afterDel)
				if recheckErr != nil {
					return fmt.Errorf("re-check marked snapshot trigger %s/%s after delete: %w", ns, triggerName, recheckErr)
				}
				if stillFound {
					if remainingDelUID := triggerDeletingSnapshotUID(afterDel); remainingDelUID != "" {
						return fmt.Errorf("existing snapshot trigger %s/%s remains marked for deletion (%s=%s) after cleanup; refusing to reuse", ns, triggerName, annotationDeletingSnapshotUID, remainingDelUID)
					}
					if remainingDelTS := triggerDeletionTimestamp(afterDel); remainingDelTS != "" {
						return fmt.Errorf("existing snapshot trigger %s/%s is terminating (deletionTimestamp=%s) after cleanup", ns, triggerName, remainingDelTS)
					}
				}
				if markedSnapName != "" {
					var afterSnap map[string]any
					snapStillFound, snapRecheckErr := d.client.Get(ctx, podSnapshotPath(ns, markedSnapName), &afterSnap)
					if snapRecheckErr != nil {
						return fmt.Errorf("re-check marked PodSnapshot %s/%s after delete: %w", ns, markedSnapName, snapRecheckErr)
					}
					if snapStillFound {
						if remainingSnapDelUID := triggerDeletingSnapshotUID(afterSnap); remainingSnapDelUID != "" {
							return fmt.Errorf("existing PodSnapshot %s/%s remains marked for deletion (%s=%s) after cleanup; refusing to reuse", ns, markedSnapName, annotationDeletingSnapshotUID, remainingSnapDelUID)
						}
						if remainingSnapDelTS := triggerDeletionTimestamp(afterSnap); remainingSnapDelTS != "" {
							return fmt.Errorf("existing PodSnapshot %s/%s is terminating (deletionTimestamp=%s) after cleanup", ns, markedSnapName, remainingSnapDelTS)
						}
					}
				}
				return nil
			}
			if delSnapUID := triggerDeletingSnapshotUID(existingTrigger); delSnapUID != "" {
				// A previous DeleteSnapshot already started deleting this trigger/snapshot
				// (possibly removing its GCS objects before CR deletion completed). Never
				// reuse it; finish deleting the marked snapshot/trigger so Freeze creates a
				// fresh snapshot below.
				existingSnap, _ := parseTriggerSnapshotStatus(existingTrigger)
				if err := cleanupMarkedSnapshot(existingSnap, delSnapUID); err != nil {
					return SnapshotRef{}, err
				}
			} else if existingSnap, failErr := parseTriggerSnapshotStatus(existingTrigger); failErr == nil && existingSnap != "" {
				var snap map[string]any
				snapFound, snapErr := d.client.Get(ctx, podSnapshotPath(ns, existingSnap), &snap)
				if snapErr == nil && snapFound {
					if snapDelTS := triggerDeletionTimestamp(snap); snapDelTS != "" {
						return SnapshotRef{}, fmt.Errorf("existing PodSnapshot %s/%s is terminating (deletionTimestamp=%s)", ns, existingSnap, snapDelTS)
					}
					if snapDelUID := triggerDeletingSnapshotUID(snap); snapDelUID != "" {
						// DeleteSnapshot stamped the PodSnapshot before being interrupted
						// prior to stamping its trigger; finish the interrupted deletion
						// and re-check so Freeze can create a fresh snapshot cleanly.
						if err := cleanupMarkedSnapshot(existingSnap, snapDelUID); err != nil {
							return SnapshotRef{}, err
						}
					} else if ready, readyErr := isPodSnapshotReady(snap); readyErr == nil && ready {
						workload, inspErr := InspectGatewayWorkload(ctx, d.client, ns, target.GatewayID, d.edgePort)
						if inspErr != nil {
							return SnapshotRef{}, fmt.Errorf("inspect workload before reusing snapshot trigger %s/%s: %w", ns, triggerName, inspErr)
						}
						if workload.IsFullyStopped() {
							if valErr := validateTriggerForStoppedTarget(existingTrigger, target.GatewayID, target.SleepEpoch, wantPodName, wantPodUID); valErr != nil {
								return SnapshotRef{}, fmt.Errorf("existing snapshot trigger %s/%s does not match target pod identity: %w", ns, triggerName, valErr)
							}
							snapName = existingSnap
							snapUID = objectMetaUID(snap)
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
							snapUID = objectMetaUID(snap)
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

		snapName, snapUID, snapNode, sizeBytes, activeTriggerUID, err = d.waitForPodSnapshotReady(ctx, ns, target.GatewayID, target.SleepEpoch, pod, triggerName, initialTriggerUID, initialTriggerCreated)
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
		UID:         snapUID,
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

func (d *GKEPodSnapshotDriver) waitForPodSnapshotReady(ctx context.Context, namespace, gatewayID string, sleepEpoch int64, pod GatewayPodInfo, triggerName, initialTriggerUID, initialTriggerCreated string) (string, string, string, int64, string, error) {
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
				return "", "", "", 0, "", fmt.Errorf("poll PodSnapshotManualTrigger %s/%s: %w", namespace, triggerName, err)
			}
			if found {
				if valErr := validateTriggerForLivePod(trigger, gatewayID, sleepEpoch, pod); valErr != nil {
					return "", "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s does not match live pod %s (%s): %w", namespace, triggerName, pod.Name, pod.UID, valErr)
				}
				curUID := triggerUID(trigger)
				if curUID == "" {
					return "", "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s missing metadata.uid", namespace, triggerName)
				}
				if observedTriggerUID != "" && curUID != observedTriggerUID {
					return "", "", "", 0, "", fmt.Errorf("PodSnapshotManualTrigger %s/%s UID changed from %q to %q", namespace, triggerName, observedTriggerUID, curUID)
				}
				if observedTriggerUID == "" {
					observedTriggerUID = curUID
				}
				if observedTriggerCreated == "" {
					observedTriggerCreated = triggerCreationTimestamp(trigger)
				}
				name, failErr := parseTriggerSnapshotStatus(trigger)
				if failErr != nil {
					return "", "", "", 0, "", failErr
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
				return "", "", "", 0, "", fmt.Errorf("poll PodSnapshot %s/%s: %w", namespace, snapName, err)
			}
			if found {
				ready, failErr := isPodSnapshotReady(snap)
				if failErr != nil {
					return "", "", "", 0, "", failErr
				}
				if ready {
					if err := verifyTrigger(snapName); err != nil {
						return "", "", "", 0, "", err
					}
					nodeHint, sizeBytes := extractPodSnapshotMeta(snap)
					return snapName, objectMetaUID(snap), nodeHint, sizeBytes, observedTriggerUID, nil
				}
			}
		} else {
			name, snapUID, nodeHint, sizeBytes, ready, failErr := d.findReadyPodSnapshotByList(ctx, namespace, gatewayID, pod.Name, triggerName, observedTriggerUID, observedTriggerCreated)
			if failErr != nil {
				return "", "", "", 0, "", failErr
			}
			if ready {
				if err := verifyTrigger(name); err != nil {
					return "", "", "", 0, "", err
				}
				return name, snapUID, nodeHint, sizeBytes, observedTriggerUID, nil
			}
		}

		if err := sleepContext(ctx, d.pollInterval); err != nil {
			return "", "", "", 0, "", fmt.Errorf("timed out waiting for PodSnapshot ready (trigger=%s snapshot=%q): %w", triggerName, snapName, err)
		}
	}
}

func (d *GKEPodSnapshotDriver) findReadyPodSnapshotByList(ctx context.Context, namespace, gatewayID, podName, triggerName, trigUID, trigCreated string) (string, string, string, int64, bool, error) {
	var list struct {
		Items []map[string]any `json:"items"`
	}
	err := d.client.List(ctx, podSnapshotCollectionPath(namespace), map[string]string{
		"labelSelector": "gateway-id=" + gatewayID,
	}, &list)
	if err != nil {
		if kube.IsNotFoundError(err) {
			return "", "", "", 0, false, nil
		}
		return "", "", "", 0, false, fmt.Errorf("list PodSnapshots for gateway %s: %w", gatewayID, err)
	}
	for _, item := range list.Items {
		if !podSnapshotMatchesTarget(item, podName, triggerName, trigUID, trigCreated) {
			continue
		}
		ready, failErr := isPodSnapshotReady(item)
		if failErr != nil {
			return "", "", "", 0, false, failErr
		}
		if ready {
			meta, _ := item["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			if name != "" {
				nodeHint, sizeBytes := extractPodSnapshotMeta(item)
				return name, objectMetaUID(item), nodeHint, sizeBytes, true, nil
			}
		}
	}
	return "", "", "", 0, false, nil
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
	if delTS := triggerDeletionTimestamp(snap); delTS != "" {
		return false, fmt.Errorf("PodSnapshot is terminating (deletionTimestamp=%s)", delTS)
	}
	if delSnap := triggerDeletingSnapshotUID(snap); delSnap != "" {
		return false, fmt.Errorf("PodSnapshot is marked for deletion (%s=%s)", annotationDeletingSnapshotUID, delSnap)
	}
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

const maxClearRestoreAnnotationAttempts = 4

func (d *GKEPodSnapshotDriver) StopWorkloadForRestoreAnnotation(ctx context.Context, target GatewaySleepTarget, expectedSnapshotID string) (bool, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return false, nil
	}
	expected := strings.TrimSpace(expectedSnapshotID)
	if expected == "" {
		return false, nil
	}
	ns := defaultNamespace(target.Namespace)
	for attempt := 0; attempt < maxClearRestoreAnnotationAttempts; attempt++ {
		var dep kube.K8sObject
		found, err := d.client.Get(ctx, deploymentPath(ns, target.GatewayID), &dep)
		if err != nil {
			return false, fmt.Errorf("read deployment %s/%s before stopping for stale restore annotation: %w", ns, gatewayDeploymentName(target.GatewayID), err)
		}
		if !found {
			return false, nil
		}
		curAnn, hasAnn := deploymentTemplateAnnotation(dep, GKEPodSnapshotAnnotation)
		if !hasAnn || curAnn != expected {
			return false, nil
		}
		depUID := strings.TrimSpace(dep.Metadata.UID)
		depRV := strings.TrimSpace(dep.Metadata.ResourceVersion)
		if depUID == "" || depRV == "" {
			return false, fmt.Errorf("deployment %s/%s missing metadata.uid or metadata.resourceVersion precondition before conditional stop", ns, gatewayDeploymentName(target.GatewayID))
		}
		if deploymentSpecReplicas(dep) != 0 {
			if err := scaleGatewayDeploymentWithPrecondition(ctx, d.client, ns, target.GatewayID, 0, depUID, depRV, nil); err != nil {
				if kube.IsNotFoundError(err) {
					return false, nil
				}
				if kube.IsConflictError(err) {
					continue
				}
				return false, fmt.Errorf("scale deployment %s/%s to 0: %w", ns, gatewayDeploymentName(target.GatewayID), err)
			}
		}
		if err := waitForZeroRunningPods(ctx, d.client, ns, target.GatewayID, d.pollInterval); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("scale deployment %s/%s to 0 after %d conflicts", ns, gatewayDeploymentName(target.GatewayID), maxClearRestoreAnnotationAttempts)
}

func (d *GKEPodSnapshotDriver) ClearRestoreAnnotation(ctx context.Context, target GatewaySleepTarget, expectedSnapshotID string) (bool, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return true, nil
	}
	ns := defaultNamespace(target.Namespace)
	expected := strings.TrimSpace(expectedSnapshotID)

	var lastConflictErr error
	for attempt := 0; attempt < maxClearRestoreAnnotationAttempts; attempt++ {
		var dep kube.K8sObject
		found, err := d.client.Get(ctx, deploymentPath(ns, target.GatewayID), &dep)
		if err != nil {
			return false, fmt.Errorf("read deployment %s/%s before clearing restore annotation: %w", ns, gatewayDeploymentName(target.GatewayID), err)
		}
		if !found {
			return true, nil
		}
		curAnn, hasAnn := deploymentTemplateAnnotation(dep, GKEPodSnapshotAnnotation)
		if !hasAnn || curAnn == "" {
			return true, nil
		}
		if expected != "" && curAnn != expected {
			return true, nil
		}
		// Never mutate the pod template of a running Deployment: changing template
		// annotations while replicas > 0 triggers a second rollout that replaces
		// the freshly restored pod with a cold pod. Report cleared=false so callers
		// retain pending cleanup until the Deployment scales back to zero.
		if deploymentSpecReplicas(dep) != 0 {
			return false, nil
		}

		depUID := strings.TrimSpace(dep.Metadata.UID)
		depRV := strings.TrimSpace(dep.Metadata.ResourceVersion)

		workload, err := InspectGatewayWorkload(ctx, d.client, ns, target.GatewayID, d.edgePort)
		if err != nil {
			return false, fmt.Errorf("inspect workload %s/%s before clearing restore annotation: %w", ns, gatewayDeploymentName(target.GatewayID), err)
		}
		if !workload.DeploymentExists {
			return true, nil
		}
		if !workload.IsFullyStopped() {
			return false, nil
		}
		if (depUID != "" && workload.DeploymentUID != depUID) || (depRV != "" && workload.DeploymentResourceVersion != depRV) {
			lastConflictErr = fmt.Errorf("deployment %s/%s changed concurrently during restore annotation clear", ns, gatewayDeploymentName(target.GatewayID))
			continue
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
			if kube.IsNotFoundError(err) {
				return true, nil
			}
			if kube.IsConflictError(err) {
				lastConflictErr = err
				continue
			}
			return false, fmt.Errorf("clear pod snapshot annotation on %s/%s: %w", ns, gatewayDeploymentName(target.GatewayID), err)
		}
		return true, nil
	}
	return false, fmt.Errorf("clear pod snapshot annotation on %s/%s after %d attempts: %w", ns, gatewayDeploymentName(target.GatewayID), maxClearRestoreAnnotationAttempts, lastConflictErr)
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

func normalizeGCSPrefix(raw string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", false
	}
	if strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\r\n") {
		return "", false
	}
	p := strings.TrimSuffix(raw, "/")
	if p == "" || strings.HasSuffix(p, "/") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return p, true
}

func parseGSURI(raw string) (bucket, prefix string, ok bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", "", false
	}
	rest, hasPrefix := strings.CutPrefix(raw, "gs://")
	if !hasPrefix {
		return "", "", false
	}
	b, p, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || b == "" || strings.ContainsAny(b, " \t\r\n") {
		return "", "", false
	}
	clean, valid := normalizeGCSPrefix(p)
	if !valid {
		return "", "", false
	}
	return b, clean, true
}

func gcsPrefixMatchesSnapshotName(prefix, snapID string) bool {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" || strings.Contains(snapID, "/") || snapID == "." || snapID == ".." {
		return false
	}
	clean, ok := normalizeGCSPrefix(prefix)
	if !ok {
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
	clean, ok := normalizeGCSPrefix(prefix)
	if !ok {
		return false
	}
	return objectName == clean || strings.HasPrefix(objectName, clean+"/")
}

func extractStorageConfigGCS(storageCfg map[string]any) (bucket, path string) {
	spec, _ := storageCfg["spec"].(map[string]any)
	ssc, _ := spec["snapshotStorageConfig"].(map[string]any)
	gcs, _ := ssc["gcs"].(map[string]any)
	if gcs == nil {
		gcs, _ = spec["gcs"].(map[string]any)
	}
	if gcs == nil {
		return "", ""
	}
	bucket, _ = gcs["bucket"].(string)
	path, _ = gcs["path"].(string)
	return strings.TrimSpace(bucket), path
}

func (d *GKEPodSnapshotDriver) resolvePodSnapshotGCSLocation(ctx context.Context, ns string, snap map[string]any, snapID string) (string, string, error) {
	snapID = strings.TrimSpace(snapID)
	defaultBucket := strings.TrimSpace(d.storageBucket)
	var relPath, relField string

	if snap != nil {
		if status, ok := snap["status"].(map[string]any); ok {
			for _, field := range podSnapshotStatusURIFields {
				raw, ok := status[field].(string)
				if !ok || raw == "" {
					continue
				}
				if strings.HasPrefix(strings.TrimSpace(raw), "gs://") {
					b, p, valid := parseGSURI(raw)
					if !valid {
						return "", "", fmt.Errorf("PodSnapshot %q has invalid GCS URI in status.%s: %q", snapID, field, raw)
					}
					if !gcsPrefixMatchesSnapshotName(p, snapID) {
						return "", "", fmt.Errorf("PodSnapshot %q status.%s location gs://%s/%s does not match expected snapshot name", snapID, field, b, p)
					}
					return b, p, nil
				}
				if relPath == "" {
					relPath = raw
					relField = "status." + field
				}
			}
			rawBucket, _ := status["gcsBucket"].(string)
			rawPrefix, _ := status["gcsPrefix"].(string)
			b := strings.TrimSpace(rawBucket)
			if b != "" || rawPrefix != "" {
				if b != "" && strings.ContainsAny(b, "/ \t\r\n") {
					return "", "", fmt.Errorf("PodSnapshot %q has invalid status.gcsBucket: %q", snapID, b)
				}
				if rawPrefix == "" {
					return "", "", fmt.Errorf("PodSnapshot %q sets status.gcsBucket %q without status.gcsPrefix", snapID, b)
				}
				p, valid := normalizeGCSPrefix(rawPrefix)
				if !valid {
					return "", "", fmt.Errorf("PodSnapshot %q has invalid status.gcsPrefix: %q", snapID, rawPrefix)
				}
				if !gcsPrefixMatchesSnapshotName(p, snapID) {
					return "", "", fmt.Errorf("PodSnapshot %q status.gcsPrefix %q does not match expected snapshot name", snapID, p)
				}
				if b == "" {
					if defaultBucket == "" {
						return "", "", fmt.Errorf("PodSnapshot %q sets status.gcsPrefix %q without status.gcsBucket and no default storage bucket is configured", snapID, p)
					}
					b = defaultBucket
				}
				return b, p, nil
			}
		}
		if spec, ok := snap["spec"].(map[string]any); ok {
			for _, field := range podSnapshotSpecURIFields {
				raw, ok := spec[field].(string)
				if !ok || raw == "" {
					continue
				}
				if strings.HasPrefix(strings.TrimSpace(raw), "gs://") {
					b, p, valid := parseGSURI(raw)
					if !valid {
						return "", "", fmt.Errorf("PodSnapshot %q has invalid GCS URI in spec.%s: %q", snapID, field, raw)
					}
					if !gcsPrefixMatchesSnapshotName(p, snapID) {
						return "", "", fmt.Errorf("PodSnapshot %q spec.%s location gs://%s/%s does not match expected snapshot name", snapID, field, b, p)
					}
					return b, p, nil
				}
				if relPath == "" {
					relPath = raw
					relField = "spec." + field
				}
			}
		}
	}

	// Never guess a root-level <snapID>/ prefix in defaultBucket. Only resolve
	// an implicit or relative location when a PodSnapshotStorageConfig supplies
	// an explicit, verified bucket and non-empty path prefix.
	storageConfigName := ""
	if snap != nil {
		if spec, ok := snap["spec"].(map[string]any); ok {
			if name, _ := spec["storageConfigName"].(string); strings.TrimSpace(name) != "" {
				storageConfigName = strings.TrimSpace(name)
			}
		}
	}
	if storageConfigName == "" {
		storageConfigName = strings.TrimSpace(d.storageConfigName)
	}
	if storageConfigName == "" {
		if relPath == "" && defaultBucket == "" {
			return "", "", nil
		}
		return "", "", fmt.Errorf("PodSnapshot %s/%s has no verified GCS storage location", ns, snapID)
	}

	var storageCfg map[string]any
	found, err := d.client.Get(ctx, podSnapshotStorageConfigPath(ns, storageConfigName), &storageCfg)
	if err != nil {
		return "", "", fmt.Errorf("read PodSnapshotStorageConfig %s/%s for PodSnapshot %s: %w", ns, storageConfigName, snapID, err)
	}
	if !found {
		return "", "", fmt.Errorf("PodSnapshot %s/%s has no verified GCS storage location (PodSnapshotStorageConfig %s/%s not found)", ns, snapID, ns, storageConfigName)
	}
	cfgBucket, rawCfgPath := extractStorageConfigGCS(storageCfg)
	if cfgBucket == "" || strings.ContainsAny(cfgBucket, "/ \t\r\n") {
		return "", "", fmt.Errorf("PodSnapshotStorageConfig %s/%s has invalid or missing gcs.bucket %q", ns, storageConfigName, cfgBucket)
	}
	cfgPath, validCfgPath := normalizeGCSPrefix(rawCfgPath)
	if !validCfgPath {
		return "", "", fmt.Errorf("PodSnapshotStorageConfig %s/%s has no verified explicit gcs.path prefix (%q); refusing to guess bucket-root prefix for %s", ns, storageConfigName, rawCfgPath, snapID)
	}
	if relPath != "" {
		cleanRel, validRel := normalizeGCSPrefix(relPath)
		if !validRel {
			return "", "", fmt.Errorf("PodSnapshot %q has invalid relative path in %s: %q", snapID, relField, relPath)
		}
		if cleanRel == cfgPath {
			return "", "", fmt.Errorf("PodSnapshot %q %s relative path %q equals shared storage config path %q", snapID, relField, cleanRel, cfgPath)
		}
		var fullPath, descendant string
		if suffix, hasCfgPrefix := strings.CutPrefix(cleanRel, cfgPath+"/"); hasCfgPrefix {
			fullPath = cleanRel
			descendant = suffix
		} else {
			fullPath = cfgPath + "/" + cleanRel
			descendant = cleanRel
		}
		if !gcsPrefixMatchesSnapshotName(descendant, snapID) {
			return "", "", fmt.Errorf("PodSnapshot %q %s relative path %q does not contain expected snapshot name strictly below storage path %q", snapID, relField, cleanRel, cfgPath)
		}
		return cfgBucket, fullPath, nil
	}
	if !gcsPrefixMatchesSnapshotName(snapID, snapID) {
		return "", "", fmt.Errorf("refusing GCS snapshot delete for invalid snapshot ID %q", snapID)
	}
	return cfgBucket, cfgPath + "/" + snapID, nil
}

type defaultGCSObjectDeleter struct {
	client       *http.Client
	tokens       compute.TokenProvider
	tokenLoadErr error
}

func newDefaultGCSObjectDeleter(baseClient *http.Client) *defaultGCSObjectDeleter {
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
	var tokenLoadErr error
	if file := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); file != "" {
		service, err := compute.LoadServiceAccountTokenProviderFromFile(file, client.Transport)
		if err != nil {
			tokenLoadErr = fmt.Errorf("load GOOGLE_APPLICATION_CREDENTIALS: %w", err)
		} else {
			service.Scopes = []string{"https://www.googleapis.com/auth/devstorage.read_write"}
			tokens = service
		}
	}
	return &defaultGCSObjectDeleter{
		client:       client,
		tokens:       tokens,
		tokenLoadErr: tokenLoadErr,
	}
}

func (g *defaultGCSObjectDeleter) deleteVerified(ctx context.Context, bucket, prefix string, verifyStillTarget func(ctx context.Context) (bool, error)) error {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" || prefix == "" {
		return nil
	}
	cleanPrefix, ok := normalizeGCSPrefix(prefix)
	if !ok {
		return fmt.Errorf("invalid GCS snapshot prefix %q", prefix)
	}
	if g.tokenLoadErr != nil {
		return fmt.Errorf("gcs snapshot cleanup auth: %w", g.tokenLoadErr)
	}
	tok, err := g.tokens.AccessToken(ctx)
	if err != nil {
		return fmt.Errorf("gcs snapshot cleanup auth: %w", err)
	}
	base := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(bucket) + "/o"
	query := url.Values{"prefix": {cleanPrefix}, "versions": {"true"}, "fields": {"items(name,generation),nextPageToken"}}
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
		resp, doErr := g.client.Do(req)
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
			return fmt.Errorf("list snapshot GCS objects %s/%s failed: status=%d err=%v", bucket, cleanPrefix, resp.StatusCode, decodeErr)
		}
		for _, item := range page.Items {
			if gcsObjectMatchesSnapshotPrefix(item.Name, cleanPrefix) && item.Generation != "" {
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
	if len(targets) == 0 {
		return nil
	}
	// Re-verify the PodSnapshot CR UID AFTER listing candidate generations and
	// BEFORE issuing any GCS DELETE so a same-name replacement PodSnapshot that
	// appeared between initial read and GCS listing never has its objects deleted.
	if verifyStillTarget != nil {
		stillTarget, vErr := verifyStillTarget(ctx)
		if vErr != nil {
			return vErr
		}
		if !stillTarget {
			return errSnapshotSuperseded
		}
	}
	for _, item := range targets {
		// Pass generation=<gen> without ifGenerationMatch: in GCS,
		// ifGenerationMatch compares against the currently live generation
		// (or 0 for archived-only objects) and returns 412 Precondition Failed
		// when deleting noncurrent/archived generations.
		q := url.Values{"generation": {item.Generation}}
		delReq, reqErr := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/"+url.PathEscape(item.Name)+"?"+q.Encode(), nil)
		if reqErr != nil {
			return reqErr
		}
		delReq.Header.Set("Authorization", "Bearer "+tok)
		delResp, delErr := g.client.Do(delReq)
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

func extractOwnerTriggerRef(snap map[string]any) (name, uid string) {
	meta, _ := snap["metadata"].(map[string]any)
	refs, _ := meta["ownerReferences"].([]any)
	for _, r := range refs {
		refMap, _ := r.(map[string]any)
		kind, _ := refMap["kind"].(string)
		if kind == "PodSnapshotManualTrigger" {
			refName, _ := refMap["name"].(string)
			refUID, _ := refMap["uid"].(string)
			refName = strings.TrimSpace(refName)
			refUID = strings.TrimSpace(refUID)
			if refName != "" || refUID != "" {
				return refName, refUID
			}
		}
	}
	return "", ""
}

func (d *GKEPodSnapshotDriver) stampPodSnapshotDeletingUID(ctx context.Context, ns, snapID, snapUID string, initialSnap map[string]any) (superseded bool, err error) {
	snapID = strings.TrimSpace(snapID)
	snapUID = strings.TrimSpace(snapUID)
	if snapID == "" || snapUID == "" {
		return false, nil
	}
	cur := initialSnap
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 || cur == nil {
			var fresh map[string]any
			found, getErr := d.client.Get(ctx, podSnapshotPath(ns, snapID), &fresh)
			if getErr != nil {
				return false, fmt.Errorf("read PodSnapshot %s/%s before stamping delete: %w", ns, snapID, getErr)
			}
			if !found {
				return false, nil
			}
			cur = fresh
		}
		curUID := objectMetaUID(cur)
		if curUID != snapUID {
			return true, nil
		}
		if triggerDeletingSnapshotUID(cur) == snapUID {
			return false, nil
		}
		rv := triggerResourceVersion(cur)
		if rv == "" {
			return false, nil
		}
		patch := map[string]any{
			"metadata": map[string]any{
				"uid":             curUID,
				"resourceVersion": rv,
				"annotations": map[string]any{
					annotationDeletingSnapshotUID: snapUID,
				},
			},
		}
		if patchErr := d.client.PatchJSONMerge(ctx, podSnapshotPath(ns, snapID), patch, nil); patchErr != nil {
			if kube.IsNotFoundError(patchErr) {
				return false, nil
			}
			if kube.IsConflictError(patchErr) {
				continue
			}
			return false, fmt.Errorf("stamp deleting snapshot UID on PodSnapshot %s/%s: %w", ns, snapID, patchErr)
		}
		return false, nil
	}
	return false, fmt.Errorf("stamp deleting snapshot UID on PodSnapshot %s/%s: repeated conflicts", ns, snapID)
}

func (d *GKEPodSnapshotDriver) clearTriggerDeletingSnapshotUID(ctx context.Context, ns, triggerName, expectedTrigUID, stampedSnapUID string) error {
	triggerName = strings.TrimSpace(triggerName)
	expectedTrigUID = strings.TrimSpace(expectedTrigUID)
	stampedSnapUID = strings.TrimSpace(stampedSnapUID)
	if triggerName == "" || stampedSnapUID == "" {
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		var trigger map[string]any
		found, err := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &trigger)
		if err != nil {
			return fmt.Errorf("read PodSnapshotManualTrigger %s/%s before clearing stale delete stamp: %w", ns, triggerName, err)
		}
		if !found {
			return nil
		}
		trigUID := objectMetaUID(trigger)
		if expectedTrigUID != "" && trigUID != expectedTrigUID {
			return nil
		}
		if triggerDeletingSnapshotUID(trigger) != stampedSnapUID {
			return nil
		}
		rv := triggerResourceVersion(trigger)
		if trigUID == "" || rv == "" {
			return nil
		}
		patch := map[string]any{
			"metadata": map[string]any{
				"uid":             trigUID,
				"resourceVersion": rv,
				"annotations": map[string]any{
					annotationDeletingSnapshotUID: nil,
				},
			},
		}
		if err := d.client.PatchJSONMerge(ctx, podSnapshotTriggerPath(ns, triggerName), patch, nil); err != nil {
			if kube.IsNotFoundError(err) {
				return nil
			}
			if kube.IsConflictError(err) {
				continue
			}
			return fmt.Errorf("clear stale deleting snapshot UID on PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
		}
		return nil
	}
	return fmt.Errorf("clear stale deleting snapshot UID on PodSnapshotManualTrigger %s/%s: repeated conflicts", ns, triggerName)
}

func (d *GKEPodSnapshotDriver) stampTriggerDeletingSnapshotUID(ctx context.Context, ns, triggerName, expectedTrigUID, snapID, snapUID string) (resolvedTrigUID string, adopted bool, superseded bool, err error) {
	triggerName = strings.TrimSpace(triggerName)
	snapID = strings.TrimSpace(snapID)
	snapUID = strings.TrimSpace(snapUID)
	origExpectedTrigUID := strings.TrimSpace(expectedTrigUID)
	if triggerName == "" || snapUID == "" {
		return origExpectedTrigUID, false, false, nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		var trigger map[string]any
		found, err := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &trigger)
		if err != nil {
			return origExpectedTrigUID, false, false, fmt.Errorf("read PodSnapshotManualTrigger %s/%s before stamping delete: %w", ns, triggerName, err)
		}
		if !found {
			return origExpectedTrigUID, false, false, nil
		}
		trigUID := objectMetaUID(trigger)
		candidateTrigUID := origExpectedTrigUID
		candidateAdopted := false
		if candidateTrigUID != "" {
			if trigUID != candidateTrigUID {
				return origExpectedTrigUID, false, false, nil
			}
		} else {
			// Without an ownerReference or cached trigger UID, confirm the live
			// trigger actually belongs to our observed snapshot and re-verify
			// that the PodSnapshot UID has not already been replaced before
			// adopting or stamping the trigger.
			stamped := triggerDeletingSnapshotUID(trigger)
			createdSnapName, _ := parseTriggerSnapshotStatus(trigger)
			matchesObserved := (stamped != "" && stamped == snapUID) ||
				(stamped == "" && snapID != "" && createdSnapName == snapID)
			if !matchesObserved {
				return "", false, false, nil
			}
			if snapID != "" {
				var freshSnap map[string]any
				snapFound, snapErr := d.client.Get(ctx, podSnapshotPath(ns, snapID), &freshSnap)
				if snapErr != nil {
					return "", false, false, fmt.Errorf("re-verify PodSnapshot %s/%s before stamping trigger: %w", ns, snapID, snapErr)
				}
				if snapFound && objectMetaUID(freshSnap) != snapUID {
					return "", false, true, nil
				}
			}
			if trigUID != "" {
				candidateTrigUID = trigUID
				candidateAdopted = true
			}
		}
		if triggerDeletingSnapshotUID(trigger) == snapUID {
			return candidateTrigUID, candidateAdopted, false, nil
		}
		rv := triggerResourceVersion(trigger)
		if trigUID == "" || rv == "" {
			return candidateTrigUID, candidateAdopted, false, nil
		}
		patch := map[string]any{
			"metadata": map[string]any{
				"uid":             trigUID,
				"resourceVersion": rv,
				"annotations": map[string]any{
					annotationDeletingSnapshotUID: snapUID,
				},
			},
		}
		if err := d.client.PatchJSONMerge(ctx, podSnapshotTriggerPath(ns, triggerName), patch, nil); err != nil {
			if kube.IsNotFoundError(err) {
				return candidateTrigUID, candidateAdopted, false, nil
			}
			if kube.IsConflictError(err) {
				continue
			}
			return origExpectedTrigUID, false, false, fmt.Errorf("stamp deleting snapshot UID on PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
		}
		return candidateTrigUID, candidateAdopted, false, nil
	}
	return origExpectedTrigUID, false, false, fmt.Errorf("stamp deleting snapshot UID on PodSnapshotManualTrigger %s/%s: repeated conflicts", ns, triggerName)
}

func (d *GKEPodSnapshotDriver) deleteCRWithOptionalUID(ctx context.Context, path, uid string) (superseded bool, err error) {
	uid = strings.TrimSpace(uid)
	if uid != "" {
		_, err := d.client.DeleteWithOptions(ctx, path, nil, deleteOptionsWithUID(uid))
		if kube.IsNotFoundError(err) {
			return false, nil
		}
		if kube.IsConflictError(err) {
			return true, nil
		}
		return false, err
	}
	_, err = d.client.Delete(ctx, path, nil)
	if kube.IsNotFoundError(err) {
		return false, nil
	}
	return false, err
}

func (d *GKEPodSnapshotDriver) DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error {
	ns := defaultNamespace(target.Namespace)
	snapID := strings.TrimSpace(ref.ID)
	trackKey := deleteTrackKey(ns, target.GatewayID, target.SleepEpoch, snapID)
	unlock := d.lockSnapshotDelete(trackKey)
	defer unlock()

	tracked := d.getTrackedDelete(trackKey)
	refUID := strings.TrimSpace(ref.UID)
	expectedSnapUID := refUID
	expectedTrigUID := ""
	if refUID != "" {
		if tracked.snapshotUID == refUID {
			expectedTrigUID = tracked.triggerUID
		}
	} else {
		expectedSnapUID = tracked.snapshotUID
		expectedTrigUID = tracked.triggerUID
	}

	snapFound := false
	snapSuperseded := false
	trigNameToClean := ""
	if target.GatewayID != "" && target.SleepEpoch > 0 {
		trigNameToClean = manualTriggerName(target.GatewayID, target.SleepEpoch)
	}

	if snapID != "" {
		var snap map[string]any
		found, err := d.client.Get(ctx, podSnapshotPath(ns, snapID), &snap)
		if err != nil {
			return fmt.Errorf("get PodSnapshot %s/%s before delete: %w", ns, snapID, err)
		}
		snapFound = found
		if found {
			observedUID := objectMetaUID(snap)
			if expectedSnapUID != "" && observedUID != expectedSnapUID {
				// The original PodSnapshot has already been deleted and replaced
				// by a new PodSnapshot CR under the same name. Preserve the
				// replacement CR and its backing GCS objects.
				snapSuperseded = true
			} else {
				if expectedSnapUID == "" && observedUID != "" {
					expectedSnapUID = observedUID
				}
				ownerTrigName, ownerTrigUID := extractOwnerTriggerRef(snap)
				if ownerTrigUID != "" {
					expectedTrigUID = ownerTrigUID
				}
				if observedUID != "" || expectedTrigUID != "" {
					d.rememberDeleteIdentity(trackKey, observedUID, expectedTrigUID)
				}
				if observedUID != "" {
					snapStampSuperseded, snapStampErr := d.stampPodSnapshotDeletingUID(ctx, ns, snapID, observedUID, snap)
					if snapStampErr != nil {
						return snapStampErr
					}
					if snapStampSuperseded {
						snapSuperseded = true
					}
				}
				if trigNameToClean == "" && ownerTrigName != "" {
					trigNameToClean = ownerTrigName
				}
				if !snapSuperseded && observedUID != "" && trigNameToClean != "" {
					stampedTrigUID, _, trigSuperseded, stampErr := d.stampTriggerDeletingSnapshotUID(ctx, ns, trigNameToClean, expectedTrigUID, snapID, observedUID)
					if stampErr != nil {
						return stampErr
					}
					if trigSuperseded {
						snapSuperseded = true
					} else if stampedTrigUID != "" {
						expectedTrigUID = stampedTrigUID
						d.rememberDeleteIdentity(trackKey, observedUID, expectedTrigUID)
					}
				}

				verifyStillTarget := func(vctx context.Context) (bool, error) {
					if observedUID == "" {
						return true, nil
					}
					var fresh map[string]any
					freshFound, freshErr := d.client.Get(vctx, podSnapshotPath(ns, snapID), &fresh)
					if freshErr != nil {
						return false, fmt.Errorf("re-verify PodSnapshot %s/%s before GCS delete: %w", ns, snapID, freshErr)
					}
					if !freshFound {
						// Original PodSnapshot disappeared (404 NotFound) without any
						// replacement CR under the same name; proceed with deleting
						// the already-captured manifest for observedUID so U1's GCS
						// objects are not leaked.
						return true, nil
					}
					if objectMetaUID(fresh) != observedUID {
						return false, nil
					}
					return true, nil
				}

				if !snapSuperseded && (d.customGCSDeleter != nil || d.defaultGCSDeleter != nil) {
					bucket, prefix, err := d.resolvePodSnapshotGCSLocation(ctx, ns, snap, snapID)
					if err != nil {
						return fmt.Errorf("resolve backing GCS snapshot for %s/%s: %w", ns, snapID, err)
					}
					if bucket != "" && prefix != "" {
						if d.customGCSDeleter != nil {
							stillTarget, vErr := verifyStillTarget(ctx)
							if vErr != nil {
								return vErr
							}
							if !stillTarget {
								snapSuperseded = true
							} else if err := d.customGCSDeleter(ctx, bucket, prefix); err != nil {
								return fmt.Errorf("delete backing GCS snapshot %s/%s: %w", bucket, prefix, err)
							}
						} else if err := d.defaultGCSDeleter.deleteVerified(ctx, bucket, prefix, verifyStillTarget); err != nil {
							if errors.Is(err, errSnapshotSuperseded) {
								snapSuperseded = true
							} else {
								return fmt.Errorf("delete backing GCS snapshot %s/%s: %w", bucket, prefix, err)
							}
						}
					}
				}
				if !snapSuperseded {
					crSuperseded, err := d.deleteCRWithOptionalUID(ctx, podSnapshotPath(ns, snapID), observedUID)
					if err != nil {
						return fmt.Errorf("delete PodSnapshot %s/%s: %w", ns, snapID, err)
					}
					if crSuperseded {
						snapSuperseded = true
					}
				}
			}
		}
	}

	if snapSuperseded {
		staleSnapUID := expectedSnapUID
		d.deleteTrackMu.Lock()
		if cur, ok := d.deleteTracks[trackKey]; ok && (staleSnapUID == "" || cur.snapshotUID == staleSnapUID) {
			cur.triggerUID = ""
			d.deleteTracks[trackKey] = cur
		}
		d.deleteTrackMu.Unlock()
		if staleSnapUID != "" {
			if trigNameToClean != "" {
				if clearErr := d.clearTriggerDeletingSnapshotUID(ctx, ns, trigNameToClean, "", staleSnapUID); clearErr != nil {
					return clearErr
				}
			} else if target.GatewayID != "" {
				var list struct {
					Items []map[string]any `json:"items"`
				}
				if listErr := d.client.List(ctx, podSnapshotTriggerCollectionPath(ns), map[string]string{
					"labelSelector": "gateway-id=" + target.GatewayID,
				}, &list); listErr != nil && !kube.IsNotFoundError(listErr) {
					return fmt.Errorf("list PodSnapshotManualTriggers for %s to clear stale delete stamp: %w", target.GatewayID, listErr)
				}
				for _, item := range list.Items {
					if triggerDeletingSnapshotUID(item) != staleSnapUID {
						continue
					}
					meta, _ := item["metadata"].(map[string]any)
					name, _ := meta["name"].(string)
					if name == "" {
						continue
					}
					if clearErr := d.clearTriggerDeletingSnapshotUID(ctx, ns, name, objectMetaUID(item), staleSnapUID); clearErr != nil {
						return clearErr
					}
				}
			}
		}
		return nil
	}

	canDeleteTrigger := func(trigger map[string]any) bool {
		if snapSuperseded {
			return false
		}
		trigUID := objectMetaUID(trigger)
		if expectedTrigUID != "" {
			return trigUID == expectedTrigUID
		}
		stampedSnapUID := triggerDeletingSnapshotUID(trigger)
		createdSnapName, _ := parseTriggerSnapshotStatus(trigger)
		if stampedSnapUID != "" {
			if expectedSnapUID != "" {
				return stampedSnapUID == expectedSnapUID
			}
			return snapID != "" && createdSnapName == snapID
		}
		if snapID != "" && !snapFound {
			return createdSnapName != "" && createdSnapName == snapID
		}
		if snapID != "" && createdSnapName != "" && createdSnapName != snapID {
			return false
		}
		return true
	}

	if target.GatewayID != "" && target.SleepEpoch > 0 {
		if snapSuperseded {
			return nil
		}
		triggerName := manualTriggerName(target.GatewayID, target.SleepEpoch)
		var trigger map[string]any
		found, err := d.client.Get(ctx, podSnapshotTriggerPath(ns, triggerName), &trigger)
		if err != nil {
			return fmt.Errorf("get PodSnapshotManualTrigger %s/%s before delete: %w", ns, triggerName, err)
		}
		if !found {
			d.forgetDeleteIdentity(trackKey)
			return nil
		}
		if !canDeleteTrigger(trigger) {
			return nil
		}
		trigUID := objectMetaUID(trigger)
		if trigUID != "" {
			d.rememberDeleteIdentity(trackKey, "", trigUID)
		}
		if _, err := d.deleteCRWithOptionalUID(ctx, podSnapshotTriggerPath(ns, triggerName), trigUID); err != nil {
			return fmt.Errorf("delete PodSnapshotManualTrigger %s/%s: %w", ns, triggerName, err)
		}
		d.forgetDeleteIdentity(trackKey)
		return nil
	}

	// Best-effort cleanup of any associated PodSnapshotManualTrigger CR when
	// SleepEpoch wasn't supplied by the caller.
	if target.GatewayID != "" && snapID != "" {
		if snapSuperseded {
			return nil
		}
		var list struct {
			Items []map[string]any `json:"items"`
		}
		err := d.client.List(ctx, podSnapshotTriggerCollectionPath(ns), map[string]string{
			"labelSelector": "gateway-id=" + target.GatewayID,
		}, &list)
		if err != nil {
			if kube.IsNotFoundError(err) {
				d.forgetDeleteIdentity(trackKey)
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
			stampedUID := triggerDeletingSnapshotUID(item)
			matchedByStamp := expectedSnapUID != "" && stampedUID != "" && stampedUID == expectedSnapUID
			if createdName != snapID && name != snapID && !matchedByStamp {
				continue
			}
			if !canDeleteTrigger(item) {
				continue
			}
			trigUID := objectMetaUID(item)
			if trigUID != "" {
				d.rememberDeleteIdentity(trackKey, "", trigUID)
			}
			if _, delErr := d.deleteCRWithOptionalUID(ctx, podSnapshotTriggerPath(ns, name), trigUID); delErr != nil {
				return fmt.Errorf("delete PodSnapshotManualTrigger %s/%s: %w", ns, name, delErr)
			}
		}
	}
	if !snapSuperseded {
		d.forgetDeleteIdentity(trackKey)
	}
	return nil
}
