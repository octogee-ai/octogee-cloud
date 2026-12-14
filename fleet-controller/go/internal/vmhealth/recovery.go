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
	return recoveryBlocked(r, 0)
}

func recoveryBlocked(r *platformstate.FleetRegistryRecord, heldAt int64) bool {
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
		strings.TrimSpace(version) == "" {
		return true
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
	if sample["ready"] != true {
		// A requested checkpoint freezes both writers, including the
		// gateway that would otherwise answer the boot readiness probe.
		if sample["ready"] != false || heldAt <= 0 || observed < heldAt || version != "unavailable" ||
			integer(r.VM, "startedAt") <= 0 || integer(r.VM, "startedAt") > heldAt || integer(sample, "retainedPoints") != 1 {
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

func integer(record map[string]any, key string) int64 {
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

// ParkCheckpointBlocked permits an unavailable probe only for a current
// checkpoint hold. This does not attest completion or authorize power changes.
func ParkCheckpointBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r == nil {
		return true
	}
	requested := integer(r.VMHome, "parkRequestedAt")
	if requested <= 0 || integer(r.VMHome, "checkpointRequestedAt") != requested {
		return BootRecoveryBlocked(r)
	}
	return recoveryBlocked(r, requested)
}

// SuspendedCheckpointBlocked is only used to wake an idle, suspended guest.
// Its writers remain frozen until the guest next polls the cleared request.
func SuspendedCheckpointBlocked(r *platformstate.FleetRegistryRecord) bool {
	if !BootRecoveryBlocked(r) {
		return false
	}
	if r == nil || r.VM["status"] != "SUSPENDED" || r.VM["stopReason"] != "idle" || integer(r.VMInstance, "replicas") != 0 ||
		r.VMHome["checkpointRequestedAt"] != nil || r.VMHome["parkRequestedAt"] != nil || r.VMHome["returnOperationId"] != nil {
		return true
	}
	at := integer(r.VMHome, "checkpointAcknowledgedAt")
	last, _ := r.VMHome["lastCheckpoint"].(map[string]any)
	return at <= 0 || last["instanceId"] != r.VM["instanceId"] || integer(last, "completedAt") < at || recoveryBlocked(r, at)
}
