package adminapi

import "github.com/octogee-ai/octogee-cloud/core/go/platformstate"

// ExpiredRebuildGuest reports that a registration only records the candidate
// of an unused background rebuild whose retirement has finished. Current
// retirements delete the registration instead.
func ExpiredRebuildGuest(rt *platformstate.FleetRegistryRecord, uid string) bool {
	if rt == nil || rt.RetiredAt == nil || rt.Lifecycle != "failed" || ptrStringValue(rt.Runtime) != "gce-vm" ||
		rt.VM["status"] != "TERMINATED" || rt.VMInstance != nil || rt.VMStopOnPark != nil || rt.VMHome["durableRebuildRetiredHome"] != nil {
		return false
	}
	candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
	instance := asString(rt.VM["instanceId"])
	return positiveIdentity.MatchString(instance) && candidate["instanceId"] == instance && candidate["uid"] == uid && candidate["phase"] == "preparing"
}

// expiredRebuildLeftover ties such a registration to the retirement of its own
// gateway. The registration stays as evidence for the agent store handoff.
func expiredRebuildLeftover(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) bool {
	claim := root.RetirementClaim
	return root.DesiredStatus == "retired" && root.RuntimeRestartFence == nil && ExpiredRebuildGuest(rt, ptrStringValue(root.OwnerUID)) &&
		claim["operationId"] == "expired-rebuild-preparation-"+root.GatewayID && rollbackNumber(claim["claimedAt"]) > 0 && *rt.RetiredAt >= rollbackNumber(claim["claimedAt"])
}
