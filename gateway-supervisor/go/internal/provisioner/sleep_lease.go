package provisioner

import (
	"encoding/json"
	"errors"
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
	Through   suspendedService
	GatewayID string
	PodUID    string
	Epoch     int64
	SinceMs   int64
}

func (a *sleepAdmission) initLease(opts ServerOptions, lookup func(string) string) {
	if opts.Lifecycle == nil || !opts.Lifecycle.Isolated {
		return
	}
	a.runtime = opts.Runtime
	if a.runtime == nil {
		a.runtime = opts.Lifecycle.Runtime
	}
	if opts.OpenClawDir == "" {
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
	a.markerPath = filepath.Join(opts.OpenClawDir, ".gateway-suspend-intent.json")
	raw, err := os.ReadFile(a.markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		a.markerErr = err
		return
	}
	var intent sleepLeaseIntent
	if err := json.Unmarshal(raw, &intent); err != nil || intent.Epoch <= 0 || intent.SinceMs <= 0 {
		a.markerErr = errors.New("invalid suspension intent")
		return
	}
	if intent.GatewayID != opts.GatewayID || intent.PodUID != a.podUID {
		return
	}
	a.epoch = intent.Epoch
	c := &sleepCheckpoint{
		epoch: intent.Epoch, recovered: true, marked: true,
		mattermost: MattermostResumeParams{SinceMs: intent.SinceMs, ImmediateReconnect: true},
	}
	switch intent.Through {
	case "", suspendedGateway: // Version one only recorded the native stage.
		c.unresolvedRequestID = PrepareSleepJobID(intent.Epoch, intent.GatewayID)
		c.database = true
	case suspendedDatabase:
		c.database = true
	case suspendedMattermost:
	default:
		a.markerErr = errors.New("unknown suspension stage")
		return
	}
	a.pending = c
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = true
		a.runtime.mu.Unlock()
	}
}

// Record the furthest service that may be suspended. Advance before each
// suspend RPC, and rewind after each successful resume.
func (a *sleepAdmission) recordLease(stage suspendedService) error {
	if a.markerPath == "" || a.pending == nil {
		return nil
	}
	raw, err := json.Marshal(sleepLeaseIntent{
		Through: stage, GatewayID: a.gatewayID, PodUID: a.podUID, Epoch: a.pending.epoch, SinceMs: a.pending.mattermost.SinceMs,
	})
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFileStrictAtomically(a.markerPath, raw, 0o600); err != nil {
		return err
	}
	a.pending.marked = true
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
	a.cleanupPending = a.pending.marked
	a.pending = nil
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = false
		a.runtime.sleepContended = false
		a.runtime.mu.Unlock()
	}
	return a.clearMarker()
}
