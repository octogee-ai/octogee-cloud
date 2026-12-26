package sleepdriver

import "context"

const NoopDriverName = "noop"

// NoopDriver is the default driver for dev/kind clusters where pod snapshots
// are unavailable. Freeze returns ErrSleepUnsupported so idle sleep loops fall
// back cleanly to existing lifecycle behavior, while DeleteSnapshot is a no-op.
type NoopDriver struct{}

func NewNoopDriver() *NoopDriver {
	return &NoopDriver{}
}

func (*NoopDriver) Name() string {
	return NoopDriverName
}

func (*NoopDriver) Freeze(context.Context, GatewaySleepTarget) (SnapshotRef, error) {
	return SnapshotRef{}, ErrSleepUnsupported
}

func (*NoopDriver) Restore(context.Context, GatewaySleepTarget, SnapshotRef) (WakeResult, error) {
	return WakeResult{}, ErrSleepUnsupported
}

func (*NoopDriver) DeleteSnapshot(context.Context, GatewaySleepTarget, SnapshotRef) error {
	return nil
}

// IsNoop reports whether d is nil or the noop sleep driver.
func IsNoop(d SandboxSleepDriver) bool {
	if d == nil {
		return true
	}
	name := d.Name()
	return name == "" || name == NoopDriverName
}
