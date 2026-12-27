package provisioner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

// The provisioner and OpenClaw have independent runners. Record the native
// request identity before sending it so a restarted provisioner can release a
// surviving lease. Fleet still owns wake windows and transition deadlines.
type sleepLeaseIntent struct {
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
	a.podUID = lookup("POD_UID")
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
	a.pending = &sleepCheckpoint{
		epoch: intent.Epoch, database: true, recovered: true, marked: true,
		unresolvedRequestID: PrepareSleepJobID(intent.Epoch, intent.GatewayID),
		mattermost:          MattermostResumeParams{SinceMs: intent.SinceMs, ImmediateReconnect: true},
	}
	if a.runtime != nil {
		a.runtime.mu.Lock()
		a.runtime.sleepReserved = true
		a.runtime.mu.Unlock()
	}
}

func (a *sleepAdmission) recordLease(req PrepareSleepRequest) error {
	if a.markerPath == "" {
		return nil
	}
	raw, err := json.Marshal(sleepLeaseIntent{GatewayID: req.GatewayID, PodUID: a.podUID, Epoch: req.Epoch, SinceMs: a.pending.mattermost.SinceMs})
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFileStrictAtomically(a.markerPath, raw, 0o600); err != nil {
		return err
	}
	a.pending.marked = true
	return nil
}
