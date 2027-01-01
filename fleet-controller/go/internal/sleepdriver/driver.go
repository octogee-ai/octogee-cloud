package sleepdriver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

var ErrSleepUnsupported = errors.New("sandbox sleep driver does not support freeze")

type GatewaySleepTarget struct {
	Preparation                   platformstate.DeploymentPreparation // First Deployment-backed warm sleep only.
	GatewayID                     string
	Namespace                     string
	PodName                       string
	PodUID                        string
	Release                       int64
	PayloadHash                   string
	SleepEpoch                    int64
	WakeMode                      string // "snapshot" | "cold_upgrade" | "cold_boot"
	PreviousOrigin                string
	LastSeenPosts                 map[string]string
	RevisionID                    string
	OwnerUID                      string
	BuilderSlug                   string
	GatewayImage                  string
	EdgeImage                     string
	MMInteractionsCallbackBaseURL string
}

// ResumeOrigin only republishes an endpoint verified against a pinned Deployment.
func (t GatewaySleepTarget) ResumeOrigin() string {
	if t.Preparation.DeploymentUID != "" {
		return t.PreviousOrigin
	}
	return ""
}

type SnapshotRef struct {
	Driver      string // "gke-pod-snapshot" | "k8s-checkpoint" | "kata-clh" | "noop"
	ID          string // PodSnapshot name, OCI checkpoint ref, or GCS/NVMe URI
	UID         string // Optional Kubernetes PodSnapshot metadata.uid for safe deletion retries
	PayloadHash string
	Release     int64
	NodeHint    string
	CreatedAt   int64
	SizeBytes   int64
}

type WakeResult struct {
	Origin        string // e.g. "http://10.4.2.19:3001"
	PodName       string
	PodUID        string
	WakeLatencyMs int64
	CacheTier     string // "warm" | "gcs_stream" | "cold_upgrade" | "cold_boot"
}

type SandboxSleepDriver interface {
	Name() string
	// Freeze snapshots an active Builder workload and releases compute (e.g. postCheckpoint: stop / scale to 0).
	Freeze(ctx context.Context, target GatewaySleepTarget) (SnapshotRef, error)
	// Restore resumes a Builder from ref (or performs a cold_upgrade / cold_boot when ref.ID == "") and waits for :3001 readiness.
	Restore(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) (WakeResult, error)
	// DeleteSnapshot removes persisted snapshot artifacts. Must be idempotent when already deleted.
	DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error
}

// RestoreAnnotationCleaner is optionally implemented by sleep drivers that set
// a Deployment pod-template restore annotation. Implementations MUST only clear
// the annotation while the Deployment is scaled to zero (spec.replicas == 0 and
// zero active pods), and when expectedSnapshotID is non-empty, only when the
// current annotation matches expectedSnapshotID so delayed calls cannot trigger
// a rollout on a running pod or erase a newer wake cycle's annotation.
//
// ClearRestoreAnnotation returns cleared=true when the expected stale annotation
// is confirmed absent (removed, already absent, overwritten by a different
// snapshot ID, or Deployment absent), and cleared=false, err=nil when clearing
// was deferred because the Deployment still has active replicas or pods.
type RestoreAnnotationCleaner interface {
	ClearRestoreAnnotation(ctx context.Context, target GatewaySleepTarget, expectedSnapshotID string) (cleared bool, err error)
}

// RestoreAnnotationStopper is optionally implemented by sleep drivers that can
// scale an aborted wake's Deployment back down to zero replicas ONLY when the
// Deployment pod template still carries expectedSnapshotID (guarded by
// Deployment UID and resourceVersion preconditions), so a delayed or stale
// abort cannot scale down a workload owned by a newer wake.
//
// StopWorkloadForRestoreAnnotation returns stopped=true when the expected stale
// restore annotation was observed and the Deployment was scaled to zero with
// zero active pods, and stopped=false, err=nil when the Deployment is absent or
// its restore annotation is already cleared or belongs to a different snapshot.
type RestoreAnnotationStopper interface {
	StopWorkloadForRestoreAnnotation(ctx context.Context, target GatewaySleepTarget, expectedSnapshotID string) (stopped bool, err error)
}

// PrepareSleepRequest matches POST /internal/lifecycle/prepare-sleep in docs/sleep-wake-contract.md §3.1.
type PrepareSleepRequest struct {
	Epoch       int64  `json:"epoch"`
	GatewayID   string `json:"gatewayId"`
	IdleSinceMs int64  `json:"idleSinceMs"`
	Force       bool   `json:"force"`
}

// PrepareSleepResponse matches the 200 OK payload of POST /internal/lifecycle/prepare-sleep.
type PrepareSleepResponse struct {
	Ready                 bool              `json:"ready"`
	Epoch                 int64             `json:"epoch"`
	LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
	NextScheduledWakeAt   *int64            `json:"nextScheduledWakeAt"`
	WALCheckpointed       bool              `json:"walCheckpointed"`
	DatabaseSuspended     bool              `json:"databaseSuspended"`
	MattermostSuspended   bool              `json:"mattermostSuspended"`
}

// PrepareSleepBusyError represents a 409 Conflict busy response from prepare-sleep.
type PrepareSleepBusyError struct {
	Reason string   `json:"reason"`
	Active []string `json:"active"`
	Detail string   `json:"detail"`
}

func (e *PrepareSleepBusyError) Error() string {
	if e == nil {
		return "prepare-sleep busy"
	}
	parts := []string{"prepare-sleep busy"}
	if e.Reason != "" {
		parts = append(parts, "reason="+e.Reason)
	}
	if len(e.Active) > 0 {
		parts = append(parts, "active="+strings.Join(e.Active, ","))
	}
	if e.Detail != "" {
		parts = append(parts, e.Detail)
	}
	return fmt.Sprintf("%s", strings.Join(parts, ": "))
}

// PostWakeRequest matches POST /internal/lifecycle/post-wake in docs/sleep-wake-contract.md §3.2.
type PostWakeRequest struct {
	Epoch                 int64             `json:"epoch"`
	GatewayID             string            `json:"gatewayId"`
	WakeMode              string            `json:"wakeMode"`
	SleptAtMs             int64             `json:"sleptAtMs"`
	WokeAtMs              int64             `json:"wokeAtMs"`
	LastSeenPostByChannel map[string]string `json:"lastSeenPostByChannel"`
}

// PostWakeResponse matches the 200 OK payload of POST /internal/lifecycle/post-wake.
type PostWakeResponse struct {
	Ready                    bool   `json:"ready"`
	Epoch                    int64  `json:"epoch"`
	PodUID                   string `json:"podUid"`
	TokensRefreshed          bool   `json:"tokensRefreshed"`
	DatabaseResumed          bool   `json:"databaseResumed"`
	MattermostResumed        bool   `json:"mattermostResumed"`
	ReplayedPosts            int    `json:"replayedPosts"`
	CronReconciled           bool   `json:"cronReconciled"`
	DashboardBridgeRefreshed bool   `json:"dashboardBridgeRefreshed"`
}

// SupervisorLifecycleClient invokes gateway-supervisor lifecycle hooks during sleep and wake.
type SupervisorLifecycleClient interface {
	PrepareSleep(ctx context.Context, target GatewaySleepTarget, req PrepareSleepRequest) (PrepareSleepResponse, error)
	PostWake(ctx context.Context, origin string, target GatewaySleepTarget, req PostWakeRequest) (PostWakeResponse, error)
}

// EnvConfig captures sleep driver configuration parsed from environment variables
// (SLEEP_DRIVER, SLEEP_IDLE_MS, SLEEP_SNAPSHOT_STORAGE_CONFIG,
// POD_SNAPSHOT_GCS_BUCKET, WARM_POOL_HOME_GCS_BUCKET, SLEEP_CHECKPOINT_ENDPOINT).
type EnvConfig struct {
	DriverName                string
	IdleMs                    int64
	SnapshotStorageConfig     string
	SnapshotGCSBucket         string
	WarmPoolHomeGCSBucket     string
	CheckpointEndpoint        string
	FleetControllerPrivateKey string
}

// ConfigFromLookup parses sleep driver settings from an env lookup function
// (such as os.Getenv). Unset SLEEP_DRIVER defaults to noop.
func ConfigFromLookup(lookup func(string) string) EnvConfig {
	if lookup == nil {
		return EnvConfig{}
	}
	var idleMs int64
	if raw := strings.TrimSpace(lookup("SLEEP_IDLE_MS")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			idleMs = n
		}
	}
	return EnvConfig{
		DriverName:                strings.TrimSpace(lookup("SLEEP_DRIVER")),
		IdleMs:                    idleMs,
		SnapshotStorageConfig:     strings.TrimSpace(lookup("SLEEP_SNAPSHOT_STORAGE_CONFIG")),
		SnapshotGCSBucket:         strings.TrimSpace(lookup("POD_SNAPSHOT_GCS_BUCKET")),
		WarmPoolHomeGCSBucket:     strings.TrimSpace(lookup("WARM_POOL_HOME_GCS_BUCKET")),
		CheckpointEndpoint:        strings.TrimSpace(lookup("SLEEP_CHECKPOINT_ENDPOINT")),
		FleetControllerPrivateKey: strings.TrimSpace(lookup("FLEET_CONTROLLER_PRIVATE_KEY")),
	}
}

// Merge overlays non-empty values from override on top of base.
func (base EnvConfig) Merge(override EnvConfig) EnvConfig {
	out := base
	if v := strings.TrimSpace(override.DriverName); v != "" {
		out.DriverName = v
	}
	if override.IdleMs > 0 {
		out.IdleMs = override.IdleMs
	}
	if v := strings.TrimSpace(override.SnapshotStorageConfig); v != "" {
		out.SnapshotStorageConfig = v
	}
	if v := strings.TrimSpace(override.SnapshotGCSBucket); v != "" {
		out.SnapshotGCSBucket = v
	}
	if v := strings.TrimSpace(override.WarmPoolHomeGCSBucket); v != "" {
		out.WarmPoolHomeGCSBucket = v
	}
	if v := strings.TrimSpace(override.CheckpointEndpoint); v != "" {
		out.CheckpointEndpoint = v
	}
	if v := strings.TrimSpace(override.FleetControllerPrivateKey); v != "" {
		out.FleetControllerPrivateKey = v
	}
	return out
}

// NewFromConfig constructs the configured SandboxSleepDriver, defaulting
// strictly to NoopDriver when DriverName is empty or "noop".
func NewFromConfig(cfg EnvConfig, client KubeRESTClient, transport kube.HTTPTransport) (SandboxSleepDriver, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.DriverName)) {
	case "", NoopDriverName:
		return NewNoopDriver(), nil
	case GKEPodSnapshotDriverName:
		return NewGKEPodSnapshotDriver(GKEPodSnapshotConfig{
			Client:            client,
			StorageConfigName: cfg.SnapshotStorageConfig,
			StorageBucket:     cfg.SnapshotGCSBucket,
		})
	case K8sCheckpointDriverName:
		return NewK8sCheckpointDriver(K8sCheckpointConfig{
			Client:             client,
			Transport:          transport,
			CheckpointEndpoint: cfg.CheckpointEndpoint,
		})
	case WarmPoolGCSDriverName:
		bucket := strings.TrimSpace(cfg.WarmPoolHomeGCSBucket)
		if bucket == "" {
			bucket = strings.TrimSpace(cfg.SnapshotGCSBucket)
		}
		return NewWarmPoolGCSDriver(WarmPoolGCSConfig{
			Client:                    client,
			Bucket:                    bucket,
			FleetControllerPrivateKey: cfg.FleetControllerPrivateKey,
		})
	default:
		return nil, fmt.Errorf("unsupported SLEEP_DRIVER %q (expected %q, %q, %q, or %q)", cfg.DriverName, NoopDriverName, GKEPodSnapshotDriverName, K8sCheckpointDriverName, WarmPoolGCSDriverName)
	}
}

// ReplayClock keeps both ends of the replay window on the same clock,
// independent of controller wall time and transition lease calculations.
type ReplayClock interface {
	DatabaseTime(context.Context) (int64, error)
}

func PostWake(ctx context.Context, clock ReplayClock, supervisor SupervisorLifecycleClient, origin string, target GatewaySleepTarget, req PostWakeRequest) (PostWakeResponse, error) {
	at, err := clock.DatabaseTime(ctx)
	if err != nil {
		return PostWakeResponse{}, fmt.Errorf("sample replay clock: %w", err)
	}
	req.WokeAtMs = max(req.SleptAtMs, at)
	return supervisor.PostWake(ctx, origin, target, req)
}

// PreparationLease is read again after a failed freeze. A former owner
// must not resume the pod even when its subsequent abort would be fenced.
type PreparationLease struct {
	Root                *platformstate.GatewayRoot
	State               *platformstate.GatewaySleepState
	Owner, GatewayOwner string
	ReplayThroughMs     int64
}

func (l PreparationLease) remaining(target GatewaySleepTarget, now int64) time.Duration {
	r, s := l.Root, l.State
	if r == nil || r.GatewayID != target.GatewayID || r.GatewayClass != "isolated" || r.DesiredStatus != "running" ||
		r.RetirementClaim != nil || r.RuntimeRestartFence != nil || r.OwnerUID == nil || *r.OwnerUID != l.GatewayOwner ||
		r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease || int64(r.DesiredRelease) != target.Release ||
		s == nil || s.GatewayID != target.GatewayID || s.SleepState != platformstate.SleepStateSleepingPrep ||
		s.SleepEpoch != target.SleepEpoch || s.TransitionOwner == nil || *s.TransitionOwner != l.Owner ||
		s.TransitionDeadlineAt == nil || *s.TransitionDeadlineAt <= now {
		return 0
	}
	uid, _ := r.EphemeralWriter["podUid"].(string)
	if target.Preparation.DeploymentUID != "" {
		if r.EphemeralWriter != nil || target.PodUID == "" || target.OwnerUID != l.GatewayOwner {
			return 0
		}
	} else if uid != target.PodUID {
		return 0
	}
	return time.Duration(*s.TransitionDeadlineAt-now) * time.Millisecond
}

// ResumeAfterFailedSleep compensates even if a prepare acknowledgement was
// lost. If the pod is unreachable or paused, leave the durable transition
// fenced for the expired-transition reaper instead of advertising readiness.
func ResumeAfterFailedSleep(ctx context.Context, driver SandboxSleepDriver, supervisor SupervisorLifecycleClient, target GatewaySleepTarget, lease PreparationLease, now int64, posts map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := lease.remaining(target, now)
	if remaining <= 0 {
		return errors.New("sleep preparation no longer owned or gateway no longer running")
	}
	if supervisor == nil {
		if target.Preparation.DeploymentUID != "" {
			return errors.New("deployment sleep supervisor unavailable")
		}
		return nil
	}
	recovery, cancel := context.WithTimeout(ctx, min(remaining, 30*time.Second))
	defer cancel()
	d, ok := driver.(*WarmPoolGCSDriver)
	if target.Preparation.DeploymentUID != "" {
		if !ok {
			return errors.New("deployment sleep driver unavailable")
		}
		if err := d.VerifySleepDeployment(recovery, target); err != nil {
			return err
		}
	}
	result, err := supervisor.PostWake(recovery, target.PreviousOrigin, target, PostWakeRequest{
		Epoch: target.SleepEpoch, GatewayID: target.GatewayID, WakeMode: target.WakeMode,
		SleptAtMs: lease.State.ReplayFrom(), WokeAtMs: max(lease.State.ReplayFrom(), lease.ReplayThroughMs), LastSeenPostByChannel: posts,
	})
	if err != nil {
		return err
	}
	if !result.Ready || result.Epoch != target.SleepEpoch || (target.Preparation.DeploymentUID != "" && result.PodUID != target.PodUID) {
		return errors.New("supervisor did not confirm recovery of this sleep attempt")
	}
	if target.Preparation.DeploymentUID != "" {
		if err := d.VerifySleepDeployment(recovery, target); err != nil {
			return err
		}
	}
	return recovery.Err()
}
