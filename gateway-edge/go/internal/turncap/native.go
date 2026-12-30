package turncap

import coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"

// FinishNativeRun can revoke an attested run even if the input post has since
// been deleted or the broker cannot be reached. An unseen run must be verified
// by the caller before recording a tombstone for out-of-order delivery.
func (r *Registry) FinishNativeRun(rec TurnRecord, verified bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slot := r.entries[turnKey(rec.AgentID, rec.TurnID)]; slot != nil {
		if e := slot.runs[rec.RunID]; e != nil {
			old := e.record
			if old.NativeSessionKey == "" || old.NativeSessionKey != rec.NativeSessionKey || old.ChannelID != rec.ChannelID ||
				old.NativeInputPostID != rec.NativeInputPostID || old.ActorMattermostUserID != rec.ActorMattermostUserID {
				return false, ErrTurnMismatch
			}
			return r.removeLocked(rec.AgentID, rec.TurnID, rec.RunID), nil
		}
	}
	if verified {
		r.removeLocked(rec.AgentID, rec.TurnID, rec.RunID)
	}
	return false, nil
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
	match.expiresAt = now.Add(r.ttl)
	r.seq++
	match.seq = r.seq
	r.mu.Unlock()
	return r.sign(rec)
}
