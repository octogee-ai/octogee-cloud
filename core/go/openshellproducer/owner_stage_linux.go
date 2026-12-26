package openshellproducer

import (
	"encoding/json"
	"slices"
	"strconv"
	"sync/atomic"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// After a confirmed workload start, each of 32 worker slots can have at
// most the session pair and the workload stop waiting on controller IO.
const maxPending = 96

func validStageIDs(a Confirmation) bool {
	if int64(a.Epoch) <= 0 {
		return false
	}
	for _, id := range []string{a.Realm, a.WorkspaceID, a.PlacementID, a.WorkloadID, a.AttemptID} {
		if !bootIDPattern.MatchString(id) {
			return false
		}
	}
	if a.Kind == usage.SessionStart || a.Kind == usage.SessionStop {
		return bootIDPattern.MatchString(a.SessionID)
	}
	return a.SessionID == ""
}

func stageEndpoint(a Confirmation) ownerKey {
	return identity(a.Realm, a.WorkspaceID, strconv.FormatUint(a.Epoch, 10))
}

// CaptureForStage takes the actual observation time before waiting for the
// ordered writer. Only the ordinal is assigned later. The returned closure
// is single-use and cannot change the activity, owner or clock reading.
func (o *Owner) CaptureForStage(a Confirmation) (func(int64) (Confirmation, error), error) {
	if a.Sequence != 0 || !activity(a.Kind) {
		return nil, errInvalid
	}
	elapsed, offset, err := clockReader(linuxClock).sample()
	if err != nil {
		return nil, err
	}
	var used atomic.Bool
	return func(seq int64) (Confirmation, error) {
		if used.Swap(true) {
			return Confirmation{}, errInvalid
		}
		a.Sequence = seq
		return o.witnessAt(a, true, elapsed, offset)
	}, nil
}

// Stage durably retains a WitnessForStage stamp before Confirm needs its independent
// placement lookup. The observation is never deliverable until Confirm
// promotes exactly that stamp and its verified binding in one atomic write.
func (o *Owner) Stage(a Confirmation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stage(a, false)
}

// StageDispatch reserves a new workload or session on disk before the
// final lease check. Only a known refusal before dispatch can discard this
// provisional tail. On a crash it remains pending for independent review.
// Workload and session time both begin after admission. The writer
// must accept the effective start time in sequence order.
// Neither callback may call back into the owner.
func (o *Owner) StageDispatch(a Confirmation, check func() error, accept func(Confirmation) error) (rejection, failure error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if check == nil || accept == nil || !isOpening(a.Kind) || a.Sequence != o.head.Count+int64(len(o.head.Pending))+1 {
		return nil, errInvalid
	}
	before := o.head
	if err := o.stage(a, true); err != nil {
		// No intent was written. A previously observed fence or exhausted
		// start budget refuses only this submission. Invalidate its stamp
		// just as for a refusal during the subsequent live check.
		if err == pool.ErrStale || err == ErrFull {
			delete(o.issued, a.Sequence)
			if len(before.Pending) == 0 {
				o.dispatchEpoch++
			}
			return err, nil
		}
		return nil, err
	}
	// A lookup can only be in flight for the first uncommitted ordinal.
	// Do not invalidate it when reserving or withdrawing a later tail.
	if len(before.Pending) == 0 {
		o.dispatchEpoch++
	}
	rejection = check()
	if rejection == nil {
		elapsed, offset, err := clockReader(linuxClock).sample()
		if err != nil || elapsed < a.MonotonicMS || !matchesClock(o.state.offset, offset) {
			return nil, o.stop(ErrClockOffset)
		}
		a.MonotonicMS, a.UnixMS = elapsed, elapsed+o.state.offset
		rejection = accept(a)
	}
	if rejection != nil {
		if restore := o.publish(before); restore != nil {
			return nil, o.stop(restore)
		}
		o.head = before
	} else {
		// Dispatch cannot begin until we return. Never put a synchronous
		// write between its clock sample and handoff. The next stage,
		// confirmation or clean close publishes the effective timestamp.
		// Until then recovery sees an unpromotable intent on disk.
		o.head.Pending[len(o.head.Pending)-1] = a
		o.head.intent = false
		o.dispatchDirty = true
	}
	return rejection, nil
}

func (o *Owner) stage(a Confirmation, intent bool) error {
	if o.err != nil {
		return o.err
	}
	if o.head.intent || o.history == nil || a.Sequence <= 0 {
		return errInvalid
	}
	if a.Sequence <= o.head.Count {
		return o.replay(a)
	}
	index := a.Sequence - o.head.Count - 1
	if index < int64(len(o.head.Pending)) {
		if o.head.Pending[index] != a {
			return errInvalid
		}
		// The accepted timestamp can still be in memory while the disk
		// holds only a provisional intent. Stage promises durability.
		if o.dispatchDirty {
			if err := o.publish(o.head); err != nil {
				return o.stop(err)
			}
		}
		return nil
	}
	if index != int64(len(o.head.Pending)) {
		return errInvalid
	}
	if index >= maxPending {
		return ErrFull
	}
	// A fence discovered while committing an earlier stop must block
	// new starts, but preserve already-staged evidence for inspection.
	// Confirmation always checks the authoritative placement again.
	if o.issued[a.Sequence] != a {
		return errInvalid
	}
	if isOpening(a.Kind) && o.state.placements[identity(a.PlacementID)].fenced {
		if intent {
			return pool.ErrStale
		}
		return errInvalid
	}
	next := o.head
	next.intent = intent
	next.Offset = o.state.offset
	next.Pending = append(next.Pending, a)
	if err := o.validatePending(next.Pending, a.MonotonicMS); err != nil {
		return err
	}
	if err := o.publish(next); err != nil {
		return o.stop(err)
	}
	o.head = next
	delete(o.issued, a.Sequence)
	return nil
}

// Staged returns a private copy for reconciliation. Reopening a log does
// not publish, discard, attribute or infer completion of these observations.
func (o *Owner) Staged() ([]Confirmation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return nil, o.err
	}
	return slices.Clone(o.head.Pending), nil
}

// Project only the affected keys. Never copy the boot's full attempt
// history or modify any committed state during a speculative check.
func (o *Owner) validatePending(pending []Confirmation, elapsed int64) error {
	if len(pending) > maxPending || o.head.Count+int64(len(pending)) > maxRecords {
		return ErrFull
	}
	// Leave room for replacement of the most recent confirmed record and
	// its envelope even when the remaining observations are JSON escaped.
	body, err := json.Marshal(pending)
	if err != nil || len(body) > maxBody-2*maxRecordBytes {
		return ErrFull
	}
	preview := activityState{
		attempts:   make(map[ownerKey]struct{}),
		workloads:  make(map[ownerKey]activeWork),
		sessions:   make(map[ownerKey]ownerKey),
		placements: make(map[ownerKey]leaseState),
	}
	prior := o.state.elapsed
	starts := o.status().AvailableStarts
	for i, a := range pending {
		if !o.cfg.validConfirmation(a, o.head.Count+int64(i)+1) || !validStageIDs(a) || a.MonotonicMS < prior || a.MonotonicMS > elapsed || a.UnixMS-a.MonotonicMS != o.state.offset {
			return errInvalid
		}
		prior = a.MonotonicMS
		if isOpening(a.Kind) {
			starts--
			if starts < 0 {
				return ErrFull
			}
		}
		work, session, attempt := activityKeys(a)
		if w, ok := o.state.workloads[work]; ok {
			preview.workloads[work] = w
		}
		if s, ok := o.state.sessions[session]; ok {
			preview.sessions[session] = s
		}
		if _, ok := o.state.attempts[attempt]; ok {
			preview.attempts[attempt] = struct{}{}
		}
	}
	for _, a := range pending {
		key := identity(a.PlacementID)
		endpoint := stageEndpoint(a)
		lease, known := preview.placements[key]
		if !known {
			lease, known = o.state.placements[key]
		}
		if known && lease.endpoint != endpoint {
			return errInvalid
		}
		lease.endpoint = endpoint
		preview.placements[key] = lease
		if err := preview.transition(a); err != nil {
			return err
		}
	}
	return nil
}
