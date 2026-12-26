package controller

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

// Once per occupied VM boot, wait for the workspace Coach to authenticate.
// A retained process can survive suspension with a stale connection timestamp.
func wakeCoachSlug(rt platformstate.FleetRegistryRecord) string {
	if value(rt.Runtime) != "gce-vm" {
		return ""
	}
	slug := textField(rt.VMInstance, "builderSlug")
	boot := number(rt.VM["startedAt"])
	mounted, _ := rt.Heartbeat["mountedCustomers"].([]any)
	if boot > 0 && rt.VM["status"] == "RUNNING" && rt.Heartbeat["status"] == "ready" &&
		number(rt.Heartbeat["coachReadyForBoot"]) == boot && len(mounted) == 1 && mounted[0] == slug {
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
	if !rec.HasAssignment || slug == "" {
		if rt.Heartbeat[field] != nil {
			report[field] = nil
		}
		return
	}
	mounted := len(rec.MountedCustomers) == 1 && rec.MountedCustomers[0] == slug
	if wakeCoachSlug(rt) == "" {
		if !mounted || rec.Status != "ready" {
			report[field] = float64(0)
		}
		return
	}
	if rec.CoachConnectedAt == nil {
		if rt.Heartbeat[field] != nil {
			report[field] = nil
		}
		return
	}
	boot := number(rt.VM["startedAt"])
	at := *rec.CoachConnectedAt
	report[field] = float64(0)
	if rec.Status == "ready" && mounted && rt.VM["status"] == "RUNNING" && boot > 0 &&
		at >= boot && at <= now+15000 {
		report[field] = float64(boot)
	}
}
