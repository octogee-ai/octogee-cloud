package adminapi

import (
	"math"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestGatewaySummaryProjection(t *testing.T) {
	const now = int64(1770000000000)
	const hour = 3600000
	owner := "owner"
	root := platformstate.GatewayRoot{GatewayID: "builder", GatewayClass: "isolated", DesiredStatus: "running", OwnerUID: &owner,
		Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", SchemaVersion: 1, LeaseID: "lease", Generation: 2, ClaimedByUID: owner, EphemeralHomeGiB: new(4)}}
	rt := platformstate.FleetRegistryRecord{
		Heartbeat:       map[string]any{"startedAt": now - hour, "lastHeartbeatAt": now - 1000, "status": "booting", "mountedCustomers": []any{"alex"}, "openclawProcess": map[string]any{"state": "held", "migrationId": "mig-1"}, "openclawVersion": "OpenClaw 2026.7.1 (2ddb9a9)"},
		LastError:       map[string]any{"message": "error", "slug": "alex", "at": now - hour, "extra": "ignored"},
		PodReplacements: map[string]any{"total": 8, "recentAt": []any{now - 7*24*hour, now - 24*hour, now - hour, now - 2*hour, now - 3*hour, now + 1}, "lastAt": now - hour, "lastVacatedNodeName": "node", "lastVacatedPodUid": "pod", "lastVacatedInstanceId": nil, "lastVacatedNodePool": nil}}
	progress := []map[string]any{{"at": now - 1, "status": "failed"}, {"at": now - 10, "status": "done"}}
	assignments := []platformstate.GatewayAssignment{
		{GatewayID: "builder", Slug: "alex", State: "serving", HandoffProgress: progress},
		{GatewayID: "builder", Slug: "ben", State: "serving", HandoffProgress: []map[string]any{{"at": now, "status": "done"}}},
		{GatewayID: "another", Slug: "eve", State: "quiescing", HandoffProgress: progress}}
	entry := map[string]any{"liveRelease": 3}
	enrichGatewaySummary(entry, root, rt, nil, assignments, now)
	for k, want := range map[string]any{"liveRelease": 3, "gateway": "builder", "status": "booting", "statusReason": "OpenClaw is held for move mig-1", "ownerId": owner,
		"startedAt": "2026-02-02T01:40:00.000Z", "uptimeMs": int64(hour), "heartbeatAgeMs": int64(1000),
		"openclawVersion": "2026.7.1", "mountedCount": 1, "assignedCount": 2,
		"disposableRuntime": map[string]any{"ownerUid": owner, "generation": 2, "leaseId": "lease"},
		"lastError":         map[string]any{"message": "error", "slug": "alex", "at": "2026-02-02T01:40:00.000Z"},
		"handoffProgress":   map[string][]map[string]any{"alex": progress},
		"podReplacements":   map[string]any{"count24h": 3, "count7d": 4, "total": int64(8), "warn": true, "lastAgeMs": int64(hour), "lastVacatedNodeName": "node", "lastVacatedInstanceId": nil, "lastVacatedNodePool": nil},
	} {
		if !reflect.DeepEqual(entry[k], want) {
			t.Errorf("%s got %#v want %#v", k, entry[k], want)
		}
	}
	sizing := entry["sizing"].(map[string]any)
	if sizing["tier"] != "s" || sizing["ephemeralHomeGiB"] != 4 || sizing["resolvedFrom"] != "class-default" {
		t.Fatalf("sizing %v", sizing)
	}
	rt.PodReplacements = map[string]any{"recentAt": "bad"}
	root.Allocation.ClaimedByUID = "other"
	rt.Heartbeat["openclawVersion"] = "unknown"
	rt.Helm = map[string]any{"imageTag": "0bf497e-oc2026.7.2-beta.7"}
	enrichGatewaySummary(entry, root, rt, nil, nil, now+180001)
	if entry["status"] != "unreachable" || entry["statusReason"] != nil || entry["disposableRuntime"] != nil || entry["podReplacements"] != nil || entry["openclawVersion"] != "2026.7.2-beta.7" {
		t.Errorf("invalid telemetry leaked: %v", entry)
	}
	root.DesiredStatus = "draining"
	rt.Helm["replicas"] = 0
	enrichGatewaySummary(entry, root, rt, nil, nil, now+180001)
	if entry["status"] != "draining" {
		t.Fatalf("stale heartbeat beat zero replicas: %v", entry)
	}
}

func TestGatewaySummaryBeforeTheFirstHeartbeat(t *testing.T) {
	entry := map[string]any{}
	root := platformstate.GatewayRoot{GatewayID: "shared-new", GatewayClass: "shared", DesiredStatus: "running", CreatedBy: "operator"}
	rt := platformstate.FleetRegistryRecord{Helm: map[string]any{"imageTag": "0bf497e-oc2026.7.2", "replicas": 1}}
	enrichGatewaySummary(entry, root, rt, nil, nil, 1770000000000)
	for key, want := range map[string]any{"status": "booting", "imageTag": "0bf497e-oc2026.7.2", "version": "0bf497e-oc2026.7.2", "openclawVersion": "2026.7.2",
		"lastHeartbeatAt": nil, "heartbeatAgeMs": nil, "startedAt": nil, "uptimeMs": nil, "lastError": nil, "mountedCount": 0} {
		if got, set := entry[key]; !set || !reflect.DeepEqual(got, want) {
			t.Errorf("%s got %#v want %#v", key, got, want)
		}
	}
}

// Totals round after adding unrounded storage.
func TestGatewaySummaryPricing(t *testing.T) {
	for _, tc := range []struct {
		name, model, machine, zone, status, basis, mode, bootType string
		boot                                                      float64
		retained                                                  bool
		compute, storage, total                                   int
	}{
		{"standard legacy omitted bootDiskType", "STANDARD", "e2-standard-2", "", "running", "vm", "on-demand", "", 80, false, 49, 19, 68},
		{"standard pd-balanced", "STANDARD", "e2-standard-2", "", "running", "vm", "on-demand", "pd-balanced", 80, false, 49, 13, 62},
		{"running on demand", "SPOT", "e2-standard-2", "us-central1-b", "running", "vm", "on-demand", "", 80, false, 49, 19, 68},
		{"spot", "SPOT", "e2-standard-2", "", "running", "vm", "spot", "", 80, false, 29, 19, 48},
		{"retained", "STANDARD", "e2-standard-2", "", "running", "vm", "on-demand", "", 80, true, 49, 31, 80},
		{"paused", "STANDARD", "e2-standard-2", "", "paused", "vm", "on-demand", "", 80, false, 0, 19, 19},
		{"unsupported", "SPOT", "n2-standard-2", "", "running", "size", "spot", "", 80, false, 29, 0, 29},
		{"region", "STANDARD", "e2-standard-2", "europe-west1-b", "running", "size", "on-demand", "", 80, false, 97, 0, 97},
		{"invalid", "STANDARD", "e2-standard-2", "", "running", "size", "on-demand", "", math.NaN(), false, 97, 0, 97},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := platformstate.GatewayRoot{GatewayID: "builder", GatewayClass: "isolated", OwnerUID: new("owner"), SizingTier: new("m"), DesiredStatus: tc.status}
			spec := map[string]any{"zones": []any{"us-central1-b"}, "machineType": tc.machine, "diskSizeGb": tc.boot, "homeDiskSizeGb": 50, "provisioningModel": tc.model}
			if tc.bootType != "" {
				spec["bootDiskType"] = tc.bootType
			}
			rt := platformstate.FleetRegistryRecord{Runtime: new("gce-vm"), VMSpec: spec}
			if tc.zone != "" {
				rt.VM = map[string]any{"zone": tc.zone, "provisioningModel": "STANDARD"}
			}
			user := platformstate.PlatformUserRecord{UID: "not-owner"}
			if tc.retained {
				user.UID = "owner"
			}
			user.Home.HomeDisk = map[string]any{"diskType": "pd-ssd", "sizeGb": 100}
			entry := map[string]any{"podDiagnostics": kube.GatewayPodDiagnostics{SpotPods: 1}}
			enrichGatewaySummary(entry, root, rt, []platformstate.PlatformUserRecord{user}, nil, 0)
			cost := entry["sizing"].(map[string]any)["monthlyCostUsd"].(map[string]any)
			if cost["total"] != tc.total || cost["storage"] != tc.storage || cost["compute"] != tc.compute || cost["basis"] != tc.basis || cost["pricingMode"] != tc.mode || entry["reservation"].(map[string]any)["source"] != "vm" || entry["storage"].(map[string]any)["mode"] != "gce-vm-disk" {
				t.Fatalf("%v", entry)
			}
		})
	}
}

func TestGatewaySummaryFleetStats(t *testing.T) {
	var gateways []map[string]any
	for _, tc := range []struct {
		desired, class        string
		spot, onDemand, total int
	}{
		{"running", "shared", 0, 0, 97}, {"running", "shared", 1, 0, 29}, {"running", "isolated", 1, 1, 51}, {"paused", "isolated", 0, 0, 0}, {"retired", "shared", 0, 0, 97},
	} {
		entry := map[string]any{"podDiagnostics": kube.GatewayPodDiagnostics{SpotPods: tc.spot, OnDemandPods: tc.onDemand}}
		enrichGatewaySummary(entry, platformstate.GatewayRoot{GatewayID: "g", GatewayClass: tc.class, DesiredStatus: tc.desired}, platformstate.FleetRegistryRecord{Heartbeat: map[string]any{"status": "ready", "mountedCustomers": []any{"mounted"}}}, nil, nil, 0)
		if entry["sizing"].(map[string]any)["monthlyCostUsd"].(map[string]any)["total"] != tc.total {
			t.Fatalf("cost %v", entry)
		}
		gateways = append(gateways, entry)
	}
	stats := rollupFleetStats(gateways)
	cost := stats["fleetCost"].(map[string]any)
	if stats["usersMounted"] != 4 || cost["monthlyUsd"] != 177 || cost["onDemandMonthlyUsd"] != 245 || cost["savingsUsd"] != 68 || !reflect.DeepEqual(stats["gateways"], map[string]any{"total": 4, "ready": 3, "paused": 1, "unreachable": 0}) || !reflect.DeepEqual(cost["byTier"].(map[string]any)["m"], map[string]any{"count": 2, "subtotalUsd": 126, "onDemandSubtotalUsd": 194, "spotCount": 1, "onDemandCount": 1}) {
		t.Fatalf("stats %v", stats)
	}
}
