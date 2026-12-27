package provisioner

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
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
	// The boot environment identifies a single pod lifetime. Downward API file
	// updates during snapshot restore do not change this environment.
	a.gatewayID = opts.GatewayID
	a.podUID = strings.TrimSpace(lookup("POD_UID"))
	// A shared filesystem without a boot identity cannot prove ownership.
	if a.podUID == "" {
		return
	}
	// A replacement can share the same directory while the old owner
	// finishes waking. Never replace or remove another owner's intent.
	key := sha256.Sum256([]byte(a.gatewayID + "\x00" + a.podUID))
	a.markerPath = filepath.Join(opts.OpenClawDir, fmt.Sprintf(".gateway-suspend-intent-%x.json", key))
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
