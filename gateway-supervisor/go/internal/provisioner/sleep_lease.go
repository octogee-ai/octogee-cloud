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
)

type sleepLeaseIntent struct {
	Through               suspendedService
	GatewayID             string
	PodUID                string
	Epoch                 int64
	SinceMs               int64
	LastSeenPostByChannel map[string]string `json:",omitempty"`
	// While services remain suspended, retain accepted wake prerequisites
	// independently from the original gateway.suspend.prepare identity.
	Wakes []PostWakeRequest `json:",omitempty"`
}

func (a *sleepAdmission) initLease(opts ServerOptions, lookup func(string) string) {
	if opts.Lifecycle == nil || !opts.Lifecycle.Isolated {
		return
	}
	a.runtime = opts.Runtime
	if a.runtime == nil {
		a.runtime = opts.Lifecycle.Runtime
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
		a.runtime.sleepReserved = a.markerErr != nil || a.pending != nil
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
	if err := json.Unmarshal(raw, &intent); err != nil || intent.Epoch <= 0 || intent.SinceMs <= 0 ||
		intent.GatewayID != a.gatewayID || intent.PodUID != a.podUID || len(intent.Wakes) > 2 {
		return errors.New("invalid suspension intent")
	}
	c := &sleepCheckpoint{
		epoch: intent.Epoch, leaseEpoch: intent.Epoch,
		recovered: true, stage: intent.Through,
		mattermost: MattermostResumeParams{
			SinceMs: intent.SinceMs, ImmediateReconnect: true,
			LastSeenPostByChannel: intent.LastSeenPostByChannel,
		},
	}
	switch intent.Through {
	case "", suspendedGateway: // Version one only recorded the native stage.
		c.stage = suspendedGateway
		c.unresolvedRequestID = PrepareSleepJobID(intent.Epoch, intent.GatewayID)
		c.database = true
	case suspendedDatabase:
		c.database = true
	case suspendedMattermost:
	default:
		return errors.New("unknown suspension stage")
	}
	var wakes []wakeCheckpoint
	epoch := intent.Epoch
	for _, req := range intent.Wakes {
		if req.GatewayID != a.gatewayID || req.Epoch < epoch || req.SleptAtMs <= 0 {
			return errors.New("invalid wake intent")
		}
		wakes = append(wakes, newWakeCheckpoint(req))
		epoch = req.Epoch
	}
	a.epoch, a.wakes, a.pending = epoch, wakes, c
	return nil
}

// Record the furthest service that may be suspended. Advance before each
// suspend RPC, and rewind after each successful resume.
func (a *sleepAdmission) recordLease(stage suspendedService) error {
	if a.markerPath == "" {
		return errors.New("suspension requires boot identity and state directory")
	}
	c := a.pending
	intent := sleepLeaseIntent{
		Through: stage, GatewayID: a.gatewayID, PodUID: a.podUID,
		Epoch: c.leaseEpoch, SinceMs: c.mattermost.SinceMs,
		LastSeenPostByChannel: c.mattermost.LastSeenPostByChannel,
	}
	for _, wake := range a.wakes {
		intent.Wakes = append(intent.Wakes, wake.request)
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFileStrictAtomically(a.markerPath, raw, 0o600); err != nil {
		return err
	}
	c.stage = stage
	return nil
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

func (a *sleepAdmission) clearMarker() error {
	if !a.cleanupPending {
		return nil
	}
	err := os.Remove(a.markerPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	a.cleanupPending = false
	return nil
}

// Cleanup errors are retryable independently of restoring the services.
func (a *sleepAdmission) finishRestore() error {
	a.cleanupPending = a.pending.stage != ""
	a.pending = nil
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = false
		a.runtime.sleepContended = false
		a.runtime.mu.Unlock()
	}
	return a.clearMarker()
}
