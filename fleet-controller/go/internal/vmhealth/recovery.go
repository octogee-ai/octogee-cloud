package vmhealth

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"

	"regexp"
	"strings"
)

var bootPointID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[a-f0-9]{32}$`)

// BootRecoveryBlocked distinguishes the broker's ordinary vm-runtime sample
// from an unknown or unsafe recovery state. Suspension can retain a sample
// indefinitely. It must still belong to this instance and boot, and it never
// substitutes for fresh proof when authorizing a repair or a replacement.
func BootRecoveryBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r == nil {
		return true
	}
	sample := r.VMBootRecovery
	if sample == nil {
		return false
	}
	instance, _ := r.VM["instanceId"].(string)
	version, _ := sample["bundleVersion"].(string)
	if r.Runtime == nil || *r.Runtime != "gce-vm" || instance == "" || len(sample) != 7 || sample["instanceId"] != instance ||
		sample["ready"] != true || strings.TrimSpace(version) == "" {
		return true
	}
	integer := func(record map[string]any, key string) int64 {
		const maxSafe = 1<<53 - 1
		var n int64
		switch v := record[key].(type) {
		case int:
			n = int64(v)
		case int64:
			n = v
		case float64:
			if !(v >= 0 && v <= maxSafe) || float64(int64(v)) != v {
				return -1
			}
			n = int64(v)
		default:
			return -1
		}
		if n < 0 || n > maxSafe {
			return -1
		}
		return n
	}
	observed := integer(sample, "observedAt")
	if observed <= 0 || integer(sample, "freeBytes") < 2<<30 {
		return true
	}
	if r.VM["startedAt"] != nil {
		start := integer(r.VM, "startedAt")
		if start < 0 || observed < start {
			return true
		}
	}
	point, exists := sample["currentPointId"]
	if !exists {
		return true
	}
	switch integer(sample, "retainedPoints") {
	case 0:
		return point != nil
	case 1:
		id, _ := point.(string)
		return !bootPointID.MatchString(id)
	default:
		return true
	}
}
