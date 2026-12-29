package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

// The provisioner and OpenClaw have independent runners. Record the native
// request identity before sending it so a restarted provisioner can release a
// surviving lease. Fleet still owns wake windows and transition deadlines.
type suspendedService string

const (
	suspendedMattermost suspendedService = "mattermost"
	suspendedDatabase   suspendedService = "database"
	suspendedGateway    suspendedService = "gateway"
	pendingChannelScan  suspendedService = "scan"
	servicesRunning     suspendedService = "running"
)

type sleepLeaseIntent struct {
	Through               suspendedService
	GatewayID             string
	PodUID                string
	Epoch                 int64
	SinceMs               int64
	LastSeenPostByChannel map[string]string `json:",omitempty"`
	AcknowledgedLeaseID   string            `json:",omitempty"`
	ReleasingLeaseID      string            `json:",omitempty"`
	Force                 bool              `json:",omitempty"`
	// Keep the wake fence and at most two replay windows after services
	// resume. None of this work runs without a request from Fleet.
	Fence       int64
	RollingBack bool
	Wakes       []wakeCheckpoint `json:",omitempty"`
}

func markerPathFor(openClawDir, gatewayID, podUID string) string {
	key := sha256.Sum256([]byte(gatewayID + "\x00" + podUID))
	return filepath.Join(openClawDir, fmt.Sprintf(".gateway-suspend-intent-%x.json", key))
}

func (a *sleepAdmission) initLease(opts ServerOptions, lookup func(string) string) {
	if opts.Lifecycle == nil || !opts.Lifecycle.Isolated {
		return
	}
	// ensureSlug acquires the lifecycle tracker. Admission must share it.
	a.runtime = opts.Lifecycle.Runtime
	if a.runtime == nil {
		a.runtime = opts.Runtime
	}
	if strings.TrimSpace(opts.OpenClawDir) == "" || strings.TrimSpace(opts.GatewayID) == "" {
		return
	}
	// Prefer the Downward API pod UID when present so a restored snapshot's
	// restarted provisioner loads its transferred checkpoint even if POD_UID
	// still carries the original boot environment value.
	a.openClawDir = opts.OpenClawDir
	a.gatewayID = opts.GatewayID
	a.podUID = strings.TrimSpace(identity.CurrentPodUID(lookup))
	// A shared filesystem without a boot identity cannot prove ownership.
	if a.podUID == "" {
		return
	}
	// A replacement can share the same directory while the old owner
	// finishes waking. Never replace or remove another owner's intent.
	a.markerPath = markerPathFor(a.openClawDir, a.gatewayID, a.podUID)
	a.loadLease()
}

func (a *sleepAdmission) loadLease() {
	a.markerErr = a.readLease()
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = a.markerErr != nil || (a.pending != nil && a.pending.stage != pendingChannelScan)
		a.runtime.mu.Unlock()
	}
}

func (a *sleepAdmission) readLease() error {
	raw, err := os.ReadFile(a.markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var intent sleepLeaseIntent
	if err := json.Unmarshal(raw, &intent); err != nil || intent.Epoch <= 0 ||
		intent.GatewayID != a.gatewayID || intent.PodUID != a.podUID || len(intent.Wakes) > 2 {
		return errors.New("invalid suspension intent")
	}
	var c *sleepCheckpoint
	if intent.Through != servicesRunning {
		if intent.SinceMs <= 0 {
			return errors.New("missing suspension boundary")
		}
		c = &sleepCheckpoint{
			epoch: intent.Epoch, leaseEpoch: intent.Epoch,
			rollingBack: intent.RollingBack, stage: intent.Through,
			mattermost: MattermostResumeParams{
				SinceMs: intent.SinceMs, ImmediateReconnect: true,
				LastSeenPostByChannel: intent.LastSeenPostByChannel,
			},
		}
		switch intent.Through {
		case "", suspendedGateway:
			c.stage = suspendedGateway
			if intent.ReleasingLeaseID != "" {
				// A known lease can be released without a new prepare probe.
				c.id = intent.ReleasingLeaseID
			} else if intent.AcknowledgedLeaseID != "" && !intent.RollingBack {
				c.id, c.force = intent.AcknowledgedLeaseID, intent.Force
				response := preparedSleepResponse(intent.Epoch, intent.LastSeenPostByChannel)
				c.prepared = &response
			} else {
				c.unresolvedRequestID = PrepareSleepJobID(intent.Epoch, intent.GatewayID)
			}
			c.database = true
		case suspendedDatabase:
			c.database = true
		case suspendedMattermost, pendingChannelScan:
		default:
			return errors.New("unknown suspension stage")
		}
	}
	var last int64
	for i := range intent.Wakes {
		wake := &intent.Wakes[i]
		if wake.GatewayID != a.gatewayID || wake.Epoch <= last || wake.SleptAtMs <= 0 {
			return errors.New("invalid wake intent")
		}
		wake.Result.Epoch = wake.Epoch
		last = wake.Epoch
	}
	a.epoch, a.wakes, a.pending = max(intent.Epoch, intent.Fence, last), intent.Wakes, c
	return nil
}

// The active service and the wake history must change atomically. A running
// checkpoint fences a delayed prepare without reserving the provisioner.
func (a *sleepAdmission) saveCheckpoint() error {
	if a.markerPath == "" {
		// An unowned cold boot can still restore from Fleet.
		return nil
	}
	intent := sleepLeaseIntent{
		Through: servicesRunning, GatewayID: a.gatewayID, PodUID: a.podUID,
		Epoch: a.epoch, Fence: a.epoch, Wakes: a.wakes,
	}
	if c := a.pending; c != nil {
		intent.Through = c.stage
		intent.Epoch = c.leaseEpoch
		intent.RollingBack = c.rollingBack
		if c.prepared != nil && !c.rollingBack {
			intent.AcknowledgedLeaseID, intent.Force = c.id, c.force
		} else {
			intent.ReleasingLeaseID = c.id
		}
		intent.SinceMs = c.mattermost.SinceMs
		intent.LastSeenPostByChannel = c.mattermost.LastSeenPostByChannel
	}
	raw, err := json.Marshal(intent)
	if err == nil {
		err = atomicfile.WriteFileStrictAtomically(a.markerPath, raw, 0o600)
	}
	a.dirty = err != nil
	return err
}

// Advance before each suspend RPC and rewind after each successful resume.
func (a *sleepAdmission) recordLease(stage suspendedService) error {
	a.pending.stage = stage
	return a.saveCheckpoint()
}

func (a *sleepAdmission) reserveProvisioning() bool {
	if a.runtime == nil {
		return true
	}
	a.runtime.mu.Lock()
	defer a.runtime.mu.Unlock()
	if a.runtime.activeProvisioning > 0 {
		return false
	}
	a.runtime.sleepReserved = true
	a.runtime.sleepContended = false
	return true
}

func (a *sleepAdmission) releaseProvisioning() {
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = false
		a.runtime.sleepContended = false
		a.runtime.mu.Unlock()
	}
}

func (a *sleepAdmission) finishRestore() error {
	a.pending = nil
	a.releaseProvisioning()
	return a.saveCheckpoint()
}

// Transfer the durable checkpoint to the restored pod's identity before
// releasing a snapshot lease so a mid-wake restart recovers under the new UID.
func (a *sleepAdmission) transferOwner(podUID string) error {
	podUID = strings.TrimSpace(podUID)
	if podUID == "" || a.podUID == "" || podUID == a.podUID || a.openClawDir == "" {
		return nil
	}
	oldPodUID, oldPath := a.podUID, a.markerPath
	a.podUID = podUID
	a.markerPath = markerPathFor(a.openClawDir, a.gatewayID, podUID)
	if err := a.saveCheckpoint(); err != nil {
		a.podUID, a.markerPath = oldPodUID, oldPath
		return err
	}
	_ = os.Remove(oldPath)
	return nil
}

var errStaleSleepEpoch = errors.New("sleep epoch does not match")

// When a restored snapshot's provisioner restarts under the replacement pod's
// environment before PostWake runs, adopt the previous pod's suspended marker
// only after local OpenClaw confirms it still holds that exact native lease.
func (a *sleepAdmission) adoptRestoredLease(ctx context.Context, rpc GatewayRPCClient, wakeEpoch int64) error {
	if a.pending != nil || a.openClawDir == "" || a.gatewayID == "" || a.podUID == "" {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(a.openClawDir, ".gateway-suspend-intent-*.json"))
	if err != nil {
		return nil
	}
	for _, path := range files {
		if path == a.markerPath {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var intent sleepLeaseIntent
		if json.Unmarshal(raw, &intent) != nil || intent.Epoch <= 0 ||
			intent.GatewayID != a.gatewayID || intent.PodUID == "" || intent.PodUID == a.podUID {
			continue
		}
		if intent.Through != "" && intent.Through != suspendedGateway {
			continue
		}
		leaseID := intent.ReleasingLeaseID
		if leaseID == "" && !intent.RollingBack {
			leaseID = intent.AcknowledgedLeaseID
		}
		if leaseID == "" || intent.SinceMs <= 0 {
			continue
		}
		status, err := rpc.GatewaySuspendStatus(ctx, leaseID)
		if err != nil {
			if refusedSuspension(err) {
				continue
			}
			return err
		}
		if (status.Status != "ready" && status.Status != "draining") ||
			(status.SuspensionID != "" && status.SuspensionID != leaseID) {
			continue
		}
		if wakeEpoch < max(intent.Epoch, intent.Fence) {
			return errStaleSleepEpoch
		}
		if !a.reserveProvisioning() {
			return errors.New("active provisioning during wake")
		}
		a.pending = &sleepCheckpoint{
			epoch:       intent.Epoch,
			leaseEpoch:  intent.Epoch,
			id:          leaseID,
			database:    true,
			rollingBack: intent.RollingBack,
			stage:       suspendedGateway,
			mattermost: MattermostResumeParams{
				SinceMs:               intent.SinceMs,
				ImmediateReconnect:    true,
				LastSeenPostByChannel: intent.LastSeenPostByChannel,
			},
		}
		a.epoch = max(a.epoch, intent.Epoch, intent.Fence)
		if a.saveCheckpoint() == nil {
			_ = os.Remove(path)
		}
		return nil
	}
	return nil
}

// Reclaim obsolete markers written by retired pods once a newer owner has
// completed a later epoch. Running markers with all wakes ready are safe to
// remove directly; suspended gateway markers with a known lease require local
// OpenClaw to confirm the lease is absent. Markers at database, mattermost,
// scan, unresolved-lease, or unready-wake stages are preserved.
func (a *sleepAdmission) reclaimRetiredMarkers(ctx context.Context, rpc GatewayRPCClient) {
	if a.pending != nil || a.openClawDir == "" || a.gatewayID == "" || a.podUID == "" || a.epoch <= 0 {
		return
	}
	for i := range a.wakes {
		if !a.wakes[i].Result.Ready {
			return
		}
	}
	files, err := filepath.Glob(filepath.Join(a.openClawDir, ".gateway-suspend-intent-*.json"))
	if err != nil {
		return
	}
	for _, path := range files {
		if path == a.markerPath {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var intent sleepLeaseIntent
		if json.Unmarshal(raw, &intent) != nil || intent.Epoch <= 0 ||
			intent.GatewayID != a.gatewayID || intent.PodUID == "" || intent.PodUID == a.podUID {
			continue
		}
		retiredEpoch := max(intent.Epoch, intent.Fence)
		allReady := true
		for i := range intent.Wakes {
			if !intent.Wakes[i].Result.Ready {
				allReady = false
				break
			}
			retiredEpoch = max(retiredEpoch, intent.Wakes[i].Epoch)
		}
		if !allReady || retiredEpoch >= a.epoch {
			continue
		}
		if intent.Through == servicesRunning {
			_ = os.Remove(path)
			continue
		}
		if intent.Through == "" || intent.Through == suspendedGateway {
			leaseID := intent.ReleasingLeaseID
			if leaseID == "" && !intent.RollingBack {
				leaseID = intent.AcknowledgedLeaseID
			}
			if leaseID == "" || rpc == nil {
				continue
			}
			status, err := rpc.GatewaySuspendStatus(ctx, leaseID)
			if err != nil {
				if !refusedSuspension(err) {
					continue
				}
			} else if (status.Status == "ready" || status.Status == "draining") &&
				(status.SuspensionID == "" || status.SuspensionID == leaseID) {
				continue
			}
			_ = os.Remove(path)
		}
	}
}
