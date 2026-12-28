package vmhealth

import (
	"fmt"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// The agent retries about every 30 seconds. A slow guest reports no init
// failure at all, and a passing fault does not fail this often the same way.
const initFailureLimit = 5

// RepeatedInitFailure describes an init step that keeps failing with the same
// error on the current boot and bundle, or returns "".
func RepeatedInitFailure(rt *platformstate.FleetRegistryRecord, bundle map[string]any, now int64) string {
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VM["status"] != "RUNNING" {
		return ""
	}
	failure, _ := rt.VMImages["initFailure"].(map[string]any)
	text, _ := failure["error"].(string)
	id, _ := rt.VM["instanceId"].(string)
	version, _ := bundle["version"].(string)
	observed, started := integer(rt.VMImages, "observedAt"), integer(rt.VM, "startedAt")
	failures, rendered := integer(failure, "failures"), integer(bundle, "renderedAt")
	if text == "" || id == "" || rt.VMImages["instanceId"] != id || started <= 0 || observed < started || observed > now ||
		version == "" || failure["bundleVersion"] != version || rendered <= 0 || integer(failure, "renderedAt") != rendered || failures < initFailureLimit {
		return ""
	}
	return fmt.Sprintf("init failed %d times in a row: %s", failures, text)
}
