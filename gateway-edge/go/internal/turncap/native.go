package turncap

import (
	"strings"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

// Only a locally observed claim can authorize a retry after a lost commit
// response. A durable duplicate alone never suffices, including after restart.
type pendingNativeStart struct {
	proof    string
	deadline time.Time
}

func nativeKey(rec TurnRecord) string {
	return "\x00native:" + finalizedKey(rec.AgentID, rec.TurnID, rec.RunID)
}

func (r *Registry) BeginNativeStart(rec TurnRecord, proof string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for k, v := range r.pendingNative {
		if !v.deadline.After(now) {
			delete(r.pendingNative, k)
		}
	}
	key := nativeKey(rec)
	if _, done := r.finalized[key]; done || len(r.pendingNative) >= r.maxEntries {
		return false
	}
	if r.pendingNative == nil {
		r.pendingNative = make(map[string]pendingNativeStart)
	}
	r.pendingNative[key] = pendingNativeStart{proof, now.Add(min(30*time.Second, r.ttl))}
	return true
}

func (r *Registry) ConsumeNativeStart(rec TurnRecord, proof string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := nativeKey(rec)
	v, ok := r.pendingNative[key]
	if !ok || proof != v.proof || !v.deadline.After(r.now()) {
		return false
	}
	delete(r.pendingNative, key)
	return true
}

// RecordTurn has already pinned the workspace, agent, channel, turn, run,
// sender and owner flag. Only a resolved native collaborator can replace
// a transient conventional fallback, and both keep the stricter taint.
func matchesFailedLookup(fallback, native TurnRecord) bool {
	return !native.IsOwner && !strings.HasPrefix(native.ActorUID, "mm:") &&
		native.NativeSessionKey != "" && native.NativeInputPostID != "" &&
		fallback.NativeSessionKey == "" && fallback.TaintClass == coreturncap.TaintUntrustedExternal &&
		fallback.ActorUID == "mm:"+native.ActorMattermostUserID &&
		fallback.FailedLookupSessionKey == native.NativeSessionKey && fallback.FailedLookupInputPostID == native.NativeInputPostID
}

func sameNativeRun(a, b TurnRecord) bool {
	return a.NativeSessionKey != "" && a.NativeSessionKey == b.NativeSessionKey && a.ChannelID == b.ChannelID &&
		a.NativeInputPostID == b.NativeInputPostID && a.ActorMattermostUserID == b.ActorMattermostUserID
}

// HasActiveNativeRun acknowledges a lost start response without extending
// the grant, changing its taint or recreating an expired registration.
func (r *Registry) HasActiveNativeRun(rec TurnRecord) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.entries[turnKey(rec.AgentID, rec.TurnID)]
	if slot == nil {
		return false
	}
	entry := slot.runs[rec.RunID]
	if entry == nil || rec.NativeSessionKey == "" || !entry.nativeExpiresAt.After(r.now()) {
		return false
	}
	// A sibling may already have escalated the slot. Compare the retry's
	// local copy at that higher taint, never changing the live grant.
	taint, err := coreturncap.EscalateTaint(rec.TaintClass, entry.record.TaintClass)
	rec.TaintClass = taint
	return err == nil && entry.record == rec
}

// TouchNativeRun never creates a grant, renews a sibling lookup, or extends
// a conventional activity grant on the same run.
func (r *Registry) TouchNativeRun(rec TurnRecord) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	slot := r.entries[turnKey(rec.AgentID, rec.TurnID)]
	if slot == nil {
		return false
	}
	e := slot.runs[rec.RunID]
	if e == nil || !sameNativeRun(e.record, rec) {
		return false
	}
	e.nativeExpiresAt = now.Add(r.ttl)
	r.seq++
	e.seq = r.seq
	return true
}

// FinishNativeRun can revoke an attested run even if the input post has since
// been deleted or the broker cannot be reached. An unseen run must be verified
// by the caller before recording a tombstone for out-of-order delivery.
func (r *Registry) FinishNativeRun(rec TurnRecord, verified bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(r.now())
	key := turnKey(rec.AgentID, rec.TurnID)
	if slot := r.entries[key]; slot != nil {
		if e := slot.runs[rec.RunID]; e != nil && e.record.NativeSessionKey != "" {
			if !sameNativeRun(e.record, rec) {
				return false, ErrTurnMismatch
			}
			e.record.NativeSessionKey, e.record.NativeInputPostID = "", ""
			e.nativeExpiresAt = time.Time{}
			if e.nativeOnly {
				delete(slot.runs, rec.RunID)
				if len(slot.runs) == 0 {
					delete(r.entries, key)
				}
			}
			verified = true
		}
	}
	if verified {
		delete(r.pendingNative, nativeKey(rec))
		r.markFinalizedLocked(nativeKey(rec))
	}
	return verified, nil
}

// The trusted plugin knows the native run and sender, but channel-scoped
// sessions do not carry a root post. Resolve it only from a unique matching
// attestation. Never use the last active turn or traverse a subagent alias.
func (r *Registry) mintNative(agent, channel, run, session, sender string) (string, coreturncap.Claims, error) {
	if !r.HasSigner() || r.gatewayID == "" {
		return "", coreturncap.Claims{}, ErrSignerConfigured
	}
	if agent == "" || channel == "" || run == "" || session == "" || sender == "" {
		return "", coreturncap.Claims{}, ErrTurnMismatch
	}
	now := r.now().UTC()
	r.mu.Lock()
	r.pruneLocked(now)
	var match *turnEntry
	for _, slot := range r.entries {
		e := slot.runs[run]
		if e == nil || e.record.AgentID != agent || e.record.NativeSessionKey == "" {
			continue
		}
		if match != nil || e.record.NativeSessionKey != session || e.record.ChannelID != channel || e.record.ActorMattermostUserID != sender {
			r.mu.Unlock()
			return "", coreturncap.Claims{}, ErrTurnMismatch
		}
		match = e
	}
	if match == nil {
		r.mu.Unlock()
		return "", coreturncap.Claims{}, ErrTurnNotFound
	}
	rec := match.record
	r.mu.Unlock()
	return r.sign(rec)
}
