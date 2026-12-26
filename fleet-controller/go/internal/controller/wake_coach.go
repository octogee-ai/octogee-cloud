package controller

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

// Once per occupied VM boot, wait for the workspace Coach to authenticate.
// A retained process can survive suspension with a stale connection timestamp.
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
	if wakeCoachSlug(rt) == "" {
		report[field] = rt.Heartbeat[field]
		return
	}
	if rec.CoachConnectedAt == nil {
		return // Legacy guest, scoped to this assignment and boot.
	}
	report[field] = float64(0)
	if at := *rec.CoachConnectedAt; at >= boot && at <= now+15000 {
		report[field] = float64(boot)
	}
}
