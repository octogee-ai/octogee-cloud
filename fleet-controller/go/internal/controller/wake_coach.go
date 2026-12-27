package controller

import (
	"maps"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

// Once per occupied VM boot, require a fresh login or a verified reply
// on the retained authenticated Coach socket. Time alone never opens the gate.
func wakeCoachSlug(rt platformstate.FleetRegistryRecord) string {
	if value(rt.Runtime) != "gce-vm" || !rt.HasWakeOwner() {
		return ""
	}
	slug := textField(rt.VMInstance, "builderSlug")
	boot := number(rt.VM["startedAt"])
	mounted, _ := rt.Heartbeat["mountedCustomers"].([]any)
	if boot > 0 && rt.VM["status"] == "RUNNING" && rt.Heartbeat["status"] == "ready" &&
		rt.WakeReceiptCurrent() && rt.WakeOwnerMatches() && number(rt.Heartbeat["coachReadyForBoot"]) == boot && len(mounted) == 1 && mounted[0] == slug {
		return ""
	}
	return slug
}

// Keep process health and the mounted roster intact. Only the external
// readiness views consume the boot receipt. RecordHeartbeat deep-merges
// JSON, so explicitly clear a previous gate on unassignment or rollback.
func recordWakeCoach(report map[string]any, rt platformstate.FleetRegistryRecord, rec heartbeat.GatewayHeartbeatRecord, now int64) {
	const field = "coachReadyForBoot"
	slug := textField(rt.VMInstance, "builderSlug")
	// A participating writer also marks empty and legacy observations.
	// A different owner arriving before the next tick must not inherit either.
	report[field] = nil
	report["coachAssignment"] = ""
	report["coachMount"] = ""
	if !rec.HasAssignment || !rt.HasWakeOwner() || slug == "" {
		return
	}
	report["coachAssignment"] = rt.WakeAssignment
	mounted := len(rec.MountedCustomers) == 1 && rec.MountedCustomers[0] == slug
	boot := number(rt.VM["startedAt"])
	if !mounted || rec.Status != "ready" || rt.VM["status"] != "RUNNING" || boot <= 0 {
		report[field] = float64(0)
		return
	}
	report["coachMount"] = rec.CoachMount
	if wakeCoachSlug(rt) == "" {
		// A fast unmount/remount can occur entirely between two polls.
		// Require the next poll to probe if this response changed mounts.
		report[field] = float64(0)
		if len(rec.CoachMount) == 64 && rec.CoachMount == rt.Heartbeat["coachMount"] {
			report[field] = rt.Heartbeat[field]
		}
		return
	}
	if rec.CoachConfirmedAt == nil && rec.CoachMount == "" {
		return // Legacy guest, scoped to this assignment and boot.
	}
	report[field] = float64(0)
	if rec.CoachConfirmedAt == nil || len(rec.CoachMount) != 64 {
		return
	}
	// As in Edge, a guest up to 15 seconds fast may report a buffered
	// pre-suspend challenge with a timestamp after the boot boundary.
	const skew = 15_000
	if at := *rec.CoachConfirmedAt; at > skew && at-skew > boot && at <= now+skew {
		report[field] = float64(boot)
	}
}

const skippedHeartbeatLogInterval = 5 * time.Minute

// skippedHeartbeats logs a gateway's first skipped heartbeat for each reason,
// then at most one entry per interval with the number skipped since.
type skippedHeartbeats struct {
	mu     sync.Mutex
	recent map[[2]string]skippedHeartbeat
}

type skippedHeartbeat struct {
	loggedAt time.Time
	count    int
}

func (s *skippedHeartbeats) log(logger *servicelogger.Logger, id, reason string, now time.Time) {
	if logger == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recent == nil {
		s.recent = map[[2]string]skippedHeartbeat{}
	}
	key := [2]string{id, reason}
	entry, seen := s.recent[key]
	entry.count++
	if !seen || now.Sub(entry.loggedAt) >= skippedHeartbeatLogInterval {
		logger.Warn("gateway heartbeat not recorded", servicelogger.Fields{"gatewayId": id, "reason": reason, "skipped": entry.count})
		entry = skippedHeartbeat{loggedAt: now}
	}
	s.recent[key] = entry
	// A gateway that still skips heartbeats logs again after one interval.
	maps.DeleteFunc(s.recent, func(_ [2]string, old skippedHeartbeat) bool {
		return now.Sub(old.loggedAt) >= 2*skippedHeartbeatLogInterval
	})
}
