package openshellproducer

import (
	"encoding/json"
	"errors"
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
// issues one stamp. After ErrFull, retry the same ordinal once capacity
// returns. Retrying never changes the activity, owner or clock reading.
// Callers must queue observations in capture order and reject a competing
// StageDispatch in its accept callback if a stop arrived during admission.
// The runtime does this under its clock lock. Out-of-order evidence needs
// independent reconciliation and must never be retimed for staging.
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
		if a.Sequence != 0 && seq != a.Sequence {
			used.Store(false)
			return Confirmation{}, errInvalid
		}
		a.Sequence = seq
		stamp, err := o.witnessAt(a, true, elapsed, offset)
		if err == ErrFull {
			used.Store(false)
		}
		return stamp, err
	}, nil
}

// Stage durably retains a WitnessForStage stamp before Confirm needs its independent
// placement lookup. The observation is never deliverable until Confirm
// promotes exactly that stamp and its verified binding in one atomic write.
func (o *Owner) Stage(a Confirmation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stage(false, a)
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
	if err := o.stage(true, a); err != nil {
		// No intent was written. A previously observed fence or exhausted
		// start budget refuses only this submission. Invalidate its stamp
		// just as for a refusal during the subsequent live check.
		if err == pool.ErrStale || err == ErrFull {
			return o.withdraw(before, err)
		}
		return nil, err
	}
	rejection = check()
	if rejection == nil {
		elapsed, offset, err := clockReader(linuxClock).sample()
		if err != nil || elapsed < a.MonotonicMS || !matchesClock(o.state.offset, offset) {
			// No handoff occurred. Remove the known-unused intent before
			// stopping the owner so recovery does not infer ambiguity.
			cause := ErrClockOffset
			if err != nil {
				cause = errors.Join(cause, err)
			}
			if rejection, failure := o.withdraw(before, cause); failure != nil {
				return rejection, failure
			}
			return nil, o.stop(cause)
		}
		a.MonotonicMS, a.UnixMS = elapsed, elapsed+o.state.offset
		rejection = accept(a)
	}
	if rejection != nil {
		return o.withdraw(before, rejection)
	}
	// Dispatch cannot begin until we return. Never put a synchronous
	// write between its clock sample and handoff. The next stage,
	// confirmation or clean close publishes the effective timestamp.
	// Until then recovery sees an unpromotable intent on disk.
	o.head.Pending[len(o.head.Pending)-1] = a
	o.head.intent = false
	o.dispatchDirty = true
	return nil, nil
}

// A rejected reservation always owns the ordinal immediately following
// the retained prefix. One durable generation suffices until a new fact
// replaces that ordinal, even if earlier pending records are confirmed.
func (o *Owner) withdraw(before ownerHead, reason error) (error, error) {
	before.Withdrawal++
	if before.Withdrawal == 0 {
		return reason, o.stop(errStorage)
	}
	if err := o.publish(before); err != nil {
		return reason, o.stop(err)
	}
	o.head = before
	delete(o.issued, before.Count+int64(len(before.Pending))+1)
	return reason, nil
}

// StageStops retains a completed session and its enclosing workload in a
// single checkpoint. Confirmation can only see the pair after both stops
// are durable. A retry may overlap pending or already committed evidence.
// If the session is absent or already closed, the pair is rejected.
// WitnessForStage can then reissue the genuine workload stop alone at
// the vacated ordinal, preserving its original observation time.
func (o *Owner) StageStops(session, workload Confirmation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	if session.Kind != usage.SessionStop || workload.Kind != usage.WorkloadStop ||
		workload.Sequence != session.Sequence+1 {
		return errInvalid
	}
	// Only two genuine, adjacent witnesses at the current tail can
	// authorize correction. Never release a slot for a modified copy.
	tail := o.head.Count + int64(len(o.head.Pending))
	issued := session.Sequence == tail+1 && o.issued[session.Sequence] == session
	retained := session.Sequence == tail && o.retainedStop(session)
	if (issued || retained) && o.issued[workload.Sequence] == workload {
		first, last := retained || o.matchesOpening(session), o.matchesOpening(workload)
		// A future ordinal may have been issued before a newer preceding
		// observation committed. Never tie a repair to a stale timestamp
		// or a different placement. Keep independently usable witnesses.
		prior := o.state.elapsed
		if n := len(o.head.Pending); n > 0 {
			prior = o.head.Pending[n-1].MonotonicMS
		}
		if session.PlacementID != workload.PlacementID ||
			session.MonotonicMS < prior || workload.MonotonicMS < session.MonotonicMS {
			if !first || session.MonotonicMS < prior {
				delete(o.issued, session.Sequence)
			}
			if !last || workload.MonotonicMS < prior ||
				first && sameWorkload(session, workload) && workload.MonotonicMS < session.MonotonicMS {
				delete(o.issued, workload.Sequence)
			}
			return errInvalid
		}
		if first != last {
			bad, peer := session, workload
			if first {
				bad, peer = workload, session
			}
			o.correction = o.stopRepair(bad, peer)
			delete(o.issued, bad.Sequence)
			if !first && o.correction == nil && sameWorkload(session, workload) {
				// No admissible session end can precede this workload
				// end. Require fresh observations in their real order.
				delete(o.issued, peer.Sequence)
			}
			return errInvalid
		}
		if !first { // Neither stop matches an open activity.
			delete(o.issued, session.Sequence)
			delete(o.issued, workload.Sequence)
			return errInvalid
		}
	}
	if !sameWorkload(session, workload) {
		return errInvalid
	}
	return o.stage(false, session, workload)
}

// At most one pair can occupy the next two ordinals. Retain the rejected
// observation clock only while its exact sibling is still accounted for.
type stopCorrection struct {
	rejected, peer Confirmation
	workloadOnly   bool
	knownAttempt   bool
}

// Only invoked for an exact pair with a single invalid stop. Project
// this job's active identities through the pending prefix before deciding
// whether the invalid stamp could ever be corrected.
func (o *Owner) stopRepair(bad, peer Confirmation) *stopCorrection {
	_, _, wantAttempt := activityKeys(bad)
	_, knownAttempt := o.state.attempts[wantAttempt]
	work, _, _ := activityKeys(peer)
	running := o.state.workloads[work]
	sessions := make(map[ownerKey]ownerKey)
	if bad.Kind == usage.SessionStop {
		for id, s := range o.state.sessions {
			if s.work == work {
				sessions[id] = s.attempt
			}
		}
	}
	for _, change := range o.head.Pending {
		_, id, attempt := activityKeys(change)
		if isOpening(change.Kind) && attempt == wantAttempt {
			knownAttempt = true
		}
		if !sameWorkload(change, peer) {
			continue
		}
		switch change.Kind {
		case usage.WorkloadStart:
			running = activeWork{attempt: attempt}
		case usage.WorkloadStop:
			running = activeWork{}
		case usage.SessionStart:
			running.sessions++
			sessions[id] = attempt
		case usage.SessionStop:
			running.sessions--
			delete(sessions, id)
		}
	}
	// A known attempt is never a spelling error. It must still be open
	// on this workload, even when the activity name has been reused.
	c := &stopCorrection{rejected: bad, peer: peer, knownAttempt: knownAttempt}
	if bad.Kind == usage.WorkloadStop {
		// A retained session stop is already projected. An issued one
		// must be the only session left for the workload to end next.
		if !o.retainedStop(peer) {
			running.sessions--
		}
		if running.sessions != 0 || running.attempt == (ownerKey{}) || running.attempt != wantAttempt &&
			(knownAttempt || bad.WorkloadID != peer.WorkloadID) {
			return nil
		}
		return c
	}
	if len(sessions) > 1 {
		// Even a replacement from another workload cannot make this
		// ordinal usable. At least two session stops must precede it.
		delete(o.issued, peer.Sequence)
		return nil
	}
	if len(sessions) == 0 {
		if bad.WorkloadID != peer.WorkloadID {
			return nil
		}
		// The session never opened or already closed. Retain only the
		// genuine workload clock at the now-vacant first ordinal.
		delete(o.issued, peer.Sequence)
		c.rejected = peer
		c.rejected.Sequence = bad.Sequence
		c.workloadOnly = true
		return c
	}
	wantID := identity(peer.PlacementID, bad.SessionID)
	for id, attempt := range sessions {
		if attempt == wantAttempt || !knownAttempt && bad.WorkloadID == peer.WorkloadID && id == wantID {
			return c
		}
	}
	return nil
}

func sameWorkload(a, b Confirmation) bool {
	return a.PlacementID == b.PlacementID && a.WorkloadID == b.WorkloadID
}

func (o *Owner) canCorrectStop(a Confirmation) bool {
	c := o.correction
	if c.rejected.Kind != a.Kind || !sameWorkload(a, c.peer) || !o.matchesOpening(a) {
		return false
	}
	if c.workloadOnly {
		return a.AttemptID == c.peer.AttemptID && stageEndpoint(a) == stageEndpoint(c.peer)
	}
	// A different attempt and a different activity cannot be attributed
	// to the captured stop, even within the same workload.
	if a.AttemptID != c.rejected.AttemptID &&
		(c.knownAttempt || a.SessionID != c.rejected.SessionID || a.WorkloadID != c.rejected.WorkloadID) {
		return false
	}
	return o.issued[c.peer.Sequence] == c.peer || o.retainedStop(c.peer)
}

func (o *Owner) retainedStop(peer Confirmation) bool {
	if o.head.Last.Change == peer {
		return true
	}
	i := peer.Sequence - o.head.Count - 1
	return i >= 0 && i < int64(len(o.head.Pending)) && o.head.Pending[i] == peer
}

// Check each stop independently, including a workload whose session is
// still active. Another real job's stop is never a correctable typo.
func (o *Owner) matchesOpening(a Confirmation) bool {
	for i := len(o.head.Pending) - 1; i >= 0; i-- {
		p := o.head.Pending[i]
		if p.PlacementID != a.PlacementID || p.SessionID != a.SessionID ||
			a.SessionID == "" && p.WorkloadID != a.WorkloadID {
			continue
		}
		return isOpening(p.Kind) && p.WorkloadID == a.WorkloadID &&
			p.AttemptID == a.AttemptID && stageEndpoint(p) == stageEndpoint(a)
	}
	if o.state.placements[identity(a.PlacementID)].endpoint != stageEndpoint(a) {
		return false
	}
	work, session, attempt := activityKeys(a)
	if a.Kind == usage.SessionStop {
		return o.state.sessions[session] == (activeSession{work, attempt})
	}
	return o.state.workloads[work].attempt == attempt
}

// A fence discovered while confirming an earlier stop can make a
// retained opening impossible to confirm. Do not dispatch work behind
// it. Earlier evidence, observed cleanup and recovery must still work.
func (o *Owner) fencedOpening() bool {
	for _, pending := range o.head.Pending {
		if isOpening(pending.Kind) && o.state.placements[identity(pending.PlacementID)].fenced {
			return true
		}
	}
	return false
}

func (o *Owner) stage(intent bool, changes ...Confirmation) error {
	if o.err != nil {
		return o.err
	}
	if o.history == nil || len(changes) == 0 {
		return errInvalid
	}
	next := o.head
	for _, a := range changes {
		// Recovery may replay the exact retained prefix. Neither the
		// unresolved reservation itself nor any later ordinal is evidence.
		if a.Sequence <= 0 || next.intent && a.Sequence >= next.Count+int64(len(next.Pending)) {
			return errInvalid
		}
		if a.Sequence <= next.Count {
			if err := o.replay(a); err != nil {
				return err
			}
			continue
		}
		index := a.Sequence - next.Count - 1
		if index < int64(len(next.Pending)) {
			if next.Pending[index] != a {
				return errInvalid
			}
			continue
		}
		if index != int64(len(next.Pending)) || o.issued[a.Sequence] != a {
			return errInvalid
		}
		if index >= maxPending {
			return ErrFull
		}
		if intent && o.fencedOpening() {
			return pool.ErrStale
		}
		if isOpening(a.Kind) && o.state.placements[identity(a.PlacementID)].fenced {
			if intent {
				return pool.ErrStale
			}
			delete(o.issued, a.Sequence)
			return errInvalid
		}
		next.Pending = append(next.Pending, a)
	}
	added := next.Pending[len(o.head.Pending):]
	if len(added) == 0 {
		// The accepted timestamp can still be in memory while the disk
		// holds only a provisional intent. Stage promises durability.
		if o.dispatchDirty {
			if err := o.publish(o.head); err != nil {
				return o.stop(err)
			}
		}
		return nil
	}
	next.Withdrawal = 0
	next.intent = intent
	next.Offset = o.state.offset
	if invalid, err := o.validatePending(next.Pending, added[len(added)-1].MonotonicMS); err != nil {
		// Only release the rejected transition. A valid sibling in an
		// atomic pair and temporarily blocked observations remain retryable.
		if invalid != 0 {
			delete(o.issued, invalid)
		}
		return err
	}
	if err := o.publish(next); err != nil {
		return o.stop(err)
	}
	o.head = next
	for _, a := range added {
		delete(o.issued, a.Sequence)
	}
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
// Return the rejected ordinal for permanent failures, zero for transient pressure.
func (o *Owner) validatePending(pending []Confirmation, elapsed int64) (int64, error) {
	if len(pending) > maxPending || o.head.Count+int64(len(pending)) > maxRecords {
		return 0, ErrFull
	}
	// Leave room for replacement of the most recent confirmed record and
	// its envelope even when the remaining observations are JSON escaped.
	body, err := json.Marshal(pending)
	if err != nil || len(body) > maxBody-2*maxRecordBytes {
		return 0, ErrFull
	}
	preview := activityState{
		attempts:   make(map[ownerKey]struct{}),
		workloads:  make(map[ownerKey]activeWork),
		sessions:   make(map[ownerKey]activeSession),
		placements: make(map[ownerKey]leaseState),
	}
	prior := o.state.elapsed
	starts := o.status().AvailableStarts
	for i, a := range pending {
		if !o.cfg.validConfirmation(a, o.head.Count+int64(i)+1) || !validStageIDs(a) || a.MonotonicMS < prior || a.UnixMS-a.MonotonicMS != o.state.offset {
			return a.Sequence, errInvalid
		}
		prior = a.MonotonicMS
		if isOpening(a.Kind) {
			starts--
			if starts < 0 {
				// Confirming a stop consumes its reserved slot. It cannot
				// restore this boot's start budget. Free the ordinal for cleanup.
				return a.Sequence, ErrFull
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
	// Only check the upper bound after establishing order. A stale
	// addition must not blame an earlier retained observation.
	if len(pending) > 0 && prior > elapsed {
		return pending[len(pending)-1].Sequence, errInvalid
	}
	for _, a := range pending {
		key := identity(a.PlacementID)
		endpoint := stageEndpoint(a)
		lease, known := preview.placements[key]
		if !known {
			lease, known = o.state.placements[key]
		}
		if known && lease.endpoint != endpoint {
			return a.Sequence, errInvalid
		}
		lease.endpoint = endpoint
		preview.placements[key] = lease
		if err := preview.transition(a); err != nil {
			return a.Sequence, err
		}
	}
	return 0, nil
}
