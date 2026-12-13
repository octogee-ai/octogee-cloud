package loops

import (
	"sync"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	StrandedSourceRestoreAttempts = 12
	StrandedSourceFirstBackoffMs  = int64(60_000)
	StrandedSourceMaxBackoffMs    = int64(30 * 60_000)
)

var transientRefusalReasons = map[string]bool{
	"fleet-state-changed":   true,
	"migration-in-flight":   true,
	"account-not-active":    true,
	"source-gateway-paused": true,
}

func RefusalCanPassLater(reason string) bool {
	return transientRefusalReasons[reason]
}

func StrandedSourceBackoffMs(failures int) int64 {
	if failures <= 1 {
		return StrandedSourceFirstBackoffMs
	}
	ms := StrandedSourceFirstBackoffMs
	for i := 1; i < failures; i++ {
		if ms >= StrandedSourceMaxBackoffMs {
			return StrandedSourceMaxBackoffMs
		}
		ms *= 2
	}
	if ms > StrandedSourceMaxBackoffMs {
		return StrandedSourceMaxBackoffMs
	}
	return ms
}

type strandedProgress struct {
	Failures        int
	NextAttemptAt   int64
	WaitChecks      int
	SettledRevision string
}

type StrandedSourceTracker struct {
	mu       sync.Mutex
	progress map[string]strandedProgress
}

func NewStrandedSourceTracker() *StrandedSourceTracker {
	return &StrandedSourceTracker{
		progress: map[string]strandedProgress{},
	}
}

func (t *StrandedSourceTracker) Due(op platformstate.OperationRecord, nowMs int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, exists := t.progress[op.ID]
	if !exists {
		return true
	}
	if p.SettledRevision != "" {
		return p.SettledRevision != op.Revision
	}
	return p.Failures < StrandedSourceRestoreAttempts && nowMs >= p.NextAttemptAt
}

func (t *StrandedSourceTracker) Settle(op platformstate.OperationRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.progress[op.ID] = strandedProgress{
		SettledRevision: op.Revision,
	}
}

func (t *StrandedSourceTracker) RecordTransientRefusal(op platformstate.OperationRecord, reason string, nowMs int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !RefusalCanPassLater(reason) {
		t.progress[op.ID] = strandedProgress{SettledRevision: op.Revision}
		return false
	}
	cur := t.progress[op.ID]
	waitChecks := cur.WaitChecks + 1
	t.progress[op.ID] = strandedProgress{
		Failures:      cur.Failures,
		NextAttemptAt: nowMs + StrandedSourceBackoffMs(waitChecks),
		WaitChecks:    waitChecks,
	}
	return true
}

func (t *StrandedSourceTracker) RecordFailure(op platformstate.OperationRecord, nowMs int64) (failures int, nextAttemptAt int64, exhausted bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.progress[op.ID]
	failures = cur.Failures + 1
	nextAttemptAt = nowMs + StrandedSourceBackoffMs(failures)
	t.progress[op.ID] = strandedProgress{
		Failures:      failures,
		NextAttemptAt: nextAttemptAt,
	}
	return failures, nextAttemptAt, failures >= StrandedSourceRestoreAttempts
}
