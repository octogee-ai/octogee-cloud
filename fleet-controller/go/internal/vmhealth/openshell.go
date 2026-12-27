package vmhealth

import "github.com/octogee-ai/octogee-cloud/core/go/platformstate"

// OpenShellObserved requires an acknowledgement for this boot and the
// precise bundle, including policy-only updates. Image observations refresh
// every 90 seconds on a serving VM.
func OpenShellObserved(rt *platformstate.FleetRegistryRecord, bundle map[string]any, now int64) (available, ready bool) {
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" {
		return false, false
	}
	id, _ := rt.VM["instanceId"].(string)
	version, _ := bundle["version"].(string)
	sample, _ := rt.VMImages["openShell"].(map[string]any)
	observed := integer(rt.VMImages, "observedAt")
	rendered := integer(bundle, "renderedAt")
	started := integer(rt.VM, "startedAt")
	if id == "" || rt.VMImages["instanceId"] != id || started <= 0 || observed < started || observed > now || now-observed > 180000 ||
		rendered <= 0 || observed < rendered || version == "" || sample["bundleVersion"] != version {
		return false, false
	}
	enabled := bundle["openshell"] != nil
	available = sample["available"] == true
	return available, sample["ready"] == true && sample["enabled"] == enabled && (!enabled || available)
}

// Legacy guests that have never been assigned OpenShell need no new signal.
func OpenShellConverged(rt *platformstate.FleetRegistryRecord, bundle map[string]any, now int64) bool {
	if bundle["openshell"] == nil && bundle["openShellWithdrawal"] != true {
		return true
	}
	_, ready := OpenShellObserved(rt, bundle, now)
	return ready
}
