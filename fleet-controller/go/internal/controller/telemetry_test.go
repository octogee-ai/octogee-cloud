package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func testFleetTelemetry(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	m := adminapi.NewMetricsRegistry()
	id := "disk-metrics"
	row := initialRegistry(id, 1)
	row["runtime"] = "gce-vm"
	row["vm"] = map[string]any{"instanceId": "1", "status": "RUNNING"}
	disk := map[string]any{"instanceId": "1", "sizeBytes": 100, "freeBytes": 0, "observedAt": 1123}
	row["vmDisk"] = disk
	check(db.FleetRegistry.Create(ctx, row))
	tick := func() string {
		t.Helper()
		check(runConvergenceHealthTick(ctx, db, m, time.Now))
		return m.Render()
	}
	must := func(out, want string) {
		t.Helper()
		if !strings.Contains(out, want) {
			t.Fatalf("missing series %q", want)
		}
	}
	out := tick()
	must(out, `glm_gateway_vm_disk_size_bytes{gateway_id="disk-metrics"} 100`)
	must(out, `glm_gateway_vm_disk_free_bytes{gateway_id="disk-metrics"} 0`)
	must(out, `glm_gateway_vm_disk_observed_timestamp_seconds{gateway_id="disk-metrics"} 1.123`)
	for _, patch := range []map[string]any{
		{"vm": map[string]any{"instanceId": "2", "status": "RUNNING"}},
		{"vm": map[string]any{"instanceId": "1", "status": "STOPPED"}},
		{"vm": row["vm"], "vmDisk": map[string]any{"instanceId": "1", "sizeBytes": 100, "observedAt": 1123}},
		{"vmDisk": map[string]any{"instanceId": "1", "sizeBytes": 100, "freeBytes": 100.5, "observedAt": 1123}},
		{"vmDisk": map[string]any{"instanceId": "1", "sizeBytes": 100, "freeBytes": 101, "observedAt": 1123}},
	} {
		check(db.FleetRegistry.Patch(ctx, id, patch, nil))
		if strings.Contains(tick(), `glm_gateway_vm_disk_free_bytes{gateway_id="disk-metrics"}`) {
			t.Fatalf("invalid sample retained for %v", patch)
		}
	}
	check(db.FleetRegistry.Delete(ctx, id))
	deps := &adminapi.ServerDeps{Store: db, Metrics: m}
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "client"}, ""))
	check(deps.ReconcilePlacement(ctx))
	check(deps.ReconcilePlacement(ctx))
	must(m.Render(), `glm_placement_automation_owner{owner="client",phase="handoff-pending"} 1`)
	must(m.Render(), "glm_placement_automation_handoff_pending_observations 2")
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "client", "placementAutomationYieldedAt": 1123}, ""))
	check(deps.ReconcilePlacement(ctx))
	must(m.Render(), "glm_placement_automation_handoff_pending_observations 0")
	must(m.Render(), "glm_placement_automation_yielded_timestamp_seconds 1.123")
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
	check(deps.ReconcilePlacement(ctx))
	must(m.Render(), `glm_placement_automation_owner{owner="fleet-controller",phase="fleet-controller"} 1`)
}
