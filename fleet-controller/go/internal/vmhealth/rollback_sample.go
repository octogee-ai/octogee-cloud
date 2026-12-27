package vmhealth

import "github.com/octogee-ai/octogee-cloud/core/go/platformstate"

// UnavailableBootSample allows the prewarm timeout clock to keep running
// when a guest reports a new, well-formed negative readiness result.
func UnavailableBootSample(rt *platformstate.FleetRegistryRecord, now int64) bool {
	if rt == nil || rt.VMBootRecovery["ready"] != false {
		return false
	}
	at := integer(rt.VMBootRecovery, "observedAt")
	return at > 0 && at <= now && !recoveryBlocked(rt, at)
}
