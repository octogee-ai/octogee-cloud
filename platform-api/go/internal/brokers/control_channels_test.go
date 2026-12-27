package brokers

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestLegacyChannelReadiness(t *testing.T) {
	const now = int64(1_000_000)
	assignment := strings.Repeat("a", 64)
	target := record{"ownerUid": "owner", "workspaceSlug": "alice"}
	for _, tc := range []struct {
		name   string
		mutate func(*platformstate.FleetRegistryRecord)
	}{
		{"no receipt", func(r *platformstate.FleetRegistryRecord) { delete(r.Heartbeat, "coachReadyForBoot") }},
		{"new guest waiting", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["coachReadyForBoot"] = float64(0) }},
		{"new guest ready", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["coachReadyForBoot"] = r.VM["startedAt"] }},
		{"mount marker", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["coachMount"] = assignment }},
		{"old writer", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["lastHeartbeatAt"] = now }},
		{"stale", func(r *platformstate.FleetRegistryRecord) {
			r.Heartbeat["lastHeartbeatAt"], r.Heartbeat["coachObservedAt"] = now-61000, now-61000
		}},
		{"previous boot", func(r *platformstate.FleetRegistryRecord) { r.VM["startedAt"] = now }},
		{"reassigned", func(r *platformstate.FleetRegistryRecord) { r.WakeAssignment = strings.Repeat("b", 64) }},
		{"different owner", func(r *platformstate.FleetRegistryRecord) { r.VMInstance["ownerUid"] = "other" }},
		{"different workspace", func(r *platformstate.FleetRegistryRecord) { r.VMInstance["builderSlug"] = "bob" }},
		{"other mount", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["mountedCustomers"] = []any{"bob"} }},
		{"multiple mounts", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["mountedCustomers"] = []any{"alice", "bob"} }},
		{"not ready", func(r *platformstate.FleetRegistryRecord) { r.Heartbeat["status"] = "starting" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &platformstate.FleetRegistryRecord{
				Lifecycle: "serving", WakeAssignment: assignment,
				VM:         record{"startedAt": now - 120000, "instanceId": "123", "status": "RUNNING"},
				VMInstance: record{"ownerUid": "owner", "builderSlug": "alice"},
				Heartbeat: record{
					"lastHeartbeatAt": now - 1000, "coachObservedAt": now - 1000,
					"coachReadyForBoot": nil, "coachMount": "", "coachAssignment": assignment,
					"status": "ready", "mountedCustomers": []any{"alice"},
				},
			}
			if !legacyCoachLogin(r, target, now) {
				t.Fatal("explicit legacy receipt rejected")
			}
			tc.mutate(r)
			if legacyCoachLogin(r, target, now) {
				t.Fatal("accepted without a current legacy receipt")
			}
		})
	}
}
