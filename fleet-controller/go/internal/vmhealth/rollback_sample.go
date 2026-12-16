package vmhealth

import "github.com/octogee-ai/octogee-cloud/core/go/platformstate"

// RollbackSample checks the shape of the last unavailable sample only. The
// caller must independently verify a completed rollback, disk ownership and
// placement. This is never a readiness or writer checkpoint acknowledgement.
func RollbackSample(rt *platformstate.FleetRegistryRecord) bool {
	if rt == nil || rt.VMBootRecovery["ready"] != false {
		return false
	}
	at := integer(rt.VMBootRecovery, "observedAt")
	return at > 0 && at == integer(rt.VMImages, "observedAt") && UnavailableBootSample(rt, at)
}

// UnavailableBootSample allows the prewarm timeout clock to keep running
// when a guest reports a new, well-formed negative readiness result.
func UnavailableBootSample(rt *platformstate.FleetRegistryRecord, now int64) bool {
	if rt == nil || rt.VMBootRecovery["ready"] != false {
		return false
	}
	at := integer(rt.VMBootRecovery, "observedAt")
	return at > 0 && at <= now && !recoveryBlocked(rt, at)
}
