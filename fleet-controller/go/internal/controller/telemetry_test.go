package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func testFleetTelemetry(t *testing.T, db *platformstate.Store) {
	t.Run("sweep", func(t *testing.T) { testFleetSweep(t, db) })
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
		check(runConvergenceHealthTick(ctx, db, m, nil))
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

type deploymentObservation struct {
	mockKubeTransport
	failed bool
}

func (s *deploymentObservation) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	items := "[]"
	if strings.Contains(req.Path, "/deployments") {
		if s.failed {
			return &kube.HTTPResponse{Status: 503, Body: []byte(`{"message":"unavailable"}`)}, nil
		}
		items = `[
  {"metadata":{"name":"octogee-gateway-shared-crash"},"spec":{"replicas":1},"status":{"availableReplicas":0}},
  {"metadata":{"name":"octogee-gateway-shared-ready"},"spec":{"replicas":1},"status":{"availableReplicas":2}}]`
	}
	return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"resourceVersion":"1"},"items":` + items + `}`)}, nil
}

func testFleetSweep(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"shared-crash", "shared-ready", "shared-new", "shared-paused"} {
		root := map[string]any{"gatewayId": id, "createdBy": "fixture", "updatedBy": "fixture", "createdAt": 100, "updatedAt": 100, "configSchemaVersion": 1, "gatewayClass": "shared", "desiredStatus": "running", "latestRelease": 1, "desiredRelease": 1, "imageProfile": "standard", "agentStoreShardId": "agent_store_03"}
		if id == "shared-paused" {
			root["desiredStatus"] = "paused"
		}
		rt := initialRegistry(id, 100)
		rt["runtime"] = "cluster"
		if id == "shared-crash" {
			root["liveRelease"] = 1
			rt["lifecycle"] = "serving"
		}
		check(db.Gateways.CreateRoot(ctx, root))
		defer func() { check(db.Gateways.DeleteRoot(ctx, id, nil)) }()
		check(db.FleetRegistry.Create(ctx, rt))
		defer func() { check(db.FleetRegistry.Delete(ctx, id)) }()
	}
	tr := &deploymentObservation{}
	cache := kube.NewFleetInformerCache(kube.NewClient("fixture", tr), time.Now)
	d := &deploymentReconciler{cache: cache, store: db, runner: &helm.LoggingRunner{}, namespace: "fixture", now: time.Now}
	m := adminapi.NewMetricsRegistry()
	var stdout, stderr bytes.Buffer
	logger := servicelogger.New("glm-controller", servicelogger.WithWriters(&stdout, &stderr), servicelogger.WithLevel(servicelogger.LevelInfo))
	// Deliberately omit all release payloads. The sweep must finish despite
	// per-gateway errors, and must publish actual replica counts.
	check(d.tick(ctx, pendingReleases{}, m, logger))
	check(runConvergenceHealthTick(ctx, db, m, cache))
	m.RecordReconcile(true, 2345)
	out := m.Render()
	for _, want := range []string{
		`glm_gateway_reconcile_failed{gateway_id="shared-crash"} 1`,
		`glm_gateway_desired_running_unavailable{gateway_id="shared-crash"} 1`,
		`glm_gateway_desired_running_unavailable{gateway_id="shared-ready"} 0`,
		`glm_gateway_available_replicas{gateway_id="shared-ready"} 2`,
		`glm_gateway_desired_running_unavailable{gateway_id="shared-new"} 1`,
		`glm_gateway_initial_provisioning{gateway_id="shared-new"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(out, `glm_gateway_initial_provisioning{gateway_id="shared-crash"}`) || strings.Contains(out, `glm_gateway_desired_running_unavailable{gateway_id="shared-paused"}`) {
		t.Error("wrong lifecycle applied to health series")
	}
	if !strings.Contains(stderr.String(), `"gatewayId":"shared-crash"`) {
		t.Error("gateway error missing structured identity")
	}
	tr.failed = true
	err := d.tick(ctx, pendingReleases{}, m, logger)
	if err == nil {
		t.Fatal("informer outage reported as successful sweep")
	}
	m.RecordReconcile(false, 3333)
	if !strings.Contains(m.Render(), "glm_reconcile_last_success_timestamp_seconds 2.345") {
		t.Error("outage advanced sweep clock")
	}
	m.SetProvisioningMetricsSource(func() string { return "fixture_provisioning 1\n" })
	(&Runtime{metrics: m}).stopLeaderLoops()
	out = m.Render()
	if strings.Contains(out, `gateway_id=`) || !strings.Contains(out, "glm_reconcile_last_success_timestamp_seconds 0.000") || !strings.Contains(out, `glm_reconcile_total{result="fail"} 1`) || !strings.Contains(out, "fixture_provisioning 1") {
		t.Error("leader loss retained stale samples or dropped process counters")
	}
}

func TestControllerLog(t *testing.T) {
	var stdout, stderr bytes.Buffer
	emit := controllerLog(servicelogger.New("glm-controller", servicelogger.WithWriters(&stdout, &stderr), servicelogger.WithLevel(servicelogger.LevelInfo)))
	for _, tc := range []struct{ line, level string }{
		{"[glm-controller] boot sha=fixture", "INFO"},
		{"[leader-election] acquired lease", "INFO"},
		{"[glm-controller] skipping DB-backed leader background loops without PostgreSQL pool", "WARN"},
		{"[retire-gateway] pod-observation failed", "ERROR"},
		{`{"schema":"octogee.operation-stall.v1","recordType":"operation_stall","message":"Fleet operation stalled","gatewayId":"fixture"}`, "ERROR"},
	} {
		stdout.Reset()
		stderr.Reset()
		emit(tc.line)
		data := stdout.Bytes()
		other := stderr.Bytes()
		if tc.level != "INFO" {
			data, other = other, data
		}
		var row map[string]any
		if len(other) > 0 || json.Unmarshal(data, &row) != nil || row["service"] != "glm-controller" || row["severity"] != tc.level {
			t.Fatalf("bad logging route %q: %s", tc.line, data)
		}
		if tc.line[0] == '{' && (row["schema"] != "octogee.operation-stall.v1" || row["gatewayId"] != "fixture" || row["message"] != "Fleet operation stalled") {
			t.Fatalf("lost structured event fields: %s", data)
		}
	}
}
