package adminapi

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestDisposableCapacityEmpty(t *testing.T) {
	views, c := disposableFleetView(nil, nil, nil, 1000)
	zeros := map[string]int{"requested": 0, "provisioning": 0, "activating": 0, "active": 0, "returning": 0, "retiring": 0, "failed": 0, "parked": 0}
	if views == nil || len(views) != 0 || !reflect.DeepEqual(c, map[string]any{
		"byLifecycle": zeros, "byTier": map[string]int{}, "stagedInstances": 0, "disposableInstances": 0,
		"operatorParkedUsers": 0, "parkedUsers": 0, "oldestActivationAgeMs": nil, "failedUsers": 0, "staleActivations": 0,
	}) {
		t.Fatal(views, c)
	}
}

func capacityUser(status, target string) platformstate.PlatformUserRecord {
	slug := "alice"
	return platformstate.PlatformUserRecord{UID: "u", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "pool"},
		ActivationLease: platformstate.UserActivationLease{"status": status, "leaseId": "l", "generation": float64(3), "targetGatewayId": target, "requestedAt": int64(1000), "sourceGatewayId": "pool", "sizingTier": "s", "cause": "wake", "activationOperationId": "a", "returnOperationId": "r"}}
}

func TestDisposableCapacity(t *testing.T) {
	const now = int64(701000)
	gateways := []map[string]any{
		{"gatewayId": "pool", "gatewayClass": "shared", "sharedPoolMember": true},
		{"gatewayId": "outside", "gatewayClass": "shared", "sharedPoolMember": false},
		{"gatewayId": "held", "gatewayClass": "isolated", "desiredStatus": "paused", "disposableRuntime": map[string]any{"ownerUid": "u", "generation": 3}, "sizing": map[string]any{"tier": "s"}},
		{"gatewayId": "target", "gatewayClass": "isolated", "desiredStatus": "running", "disposableRuntime": map[string]any{"ownerUid": "u", "generation": 3}, "sizing": map[string]any{"tier": "s"}, "podDiagnostics": kube.GatewayPodDiagnostics{Status: "ready", TotalPods: 2}},
	}
	users := []platformstate.PlatformUserRecord{capacityUser("requested", ""), capacityUser("provisioning", "target"), capacityUser("activating", "target"), capacityUser("active", "target"), capacityUser("returning", "target"), capacityUser("parked", "held"), capacityUser("parked", "held"), capacityUser("returning", "held"), capacityUser("active", "held")}
	users[0].ActivationLease["requestedAt"] = nil
	users[1].ActivationLease["provisionedAt"] = 2000
	users[2].ActivationLease["requestedAt"] = now - 600000
	users[3].ActivationLease["activeAt"] = 2000
	users[3].ActivationLease["builderSlug"] = "preferred"
	users[4].ActivationLease["activeAt"] = 2000
	users[6].Gateway.GatewayID = "outside"
	users[7].OpenClaw.ManagedBy = "operator"
	users[8].ActivationLease["generation"] = 1.5
	ops := []platformstate.OperationRecord{{ID: "r", Status: "running", Steps: []any{map[string]any{"name": "flush", "status": "done", "extra": 1}, nil, map[string]any{"status": false}}}}
	views, c := disposableFleetView(gateways, users, ops, now)
	if len(views) != 5 || c["disposableInstances"] != 2 || !reflect.DeepEqual(c["byTier"], map[string]int{"s": 2}) || c["parkedUsers"] != 1 || c["operatorParkedUsers"] != 1 || c["staleActivations"] != 1 || c["oldestActivationAgeMs"] != int64(700000) {
		t.Fatal(views, c)
	}
	if views[0]["requestedAt"] != nil || views[0]["wakeDurationMs"] != nil || views[0]["targetPodCount"] != nil || views[0]["userSlug"] != "alice" {
		t.Fatal(views[0])
	}
	v := views[1]
	if v["targetPodStatus"] != "ready" || v["targetPodCount"] != 2 || v["terminationAvailable"] != true || v["statusAgeMs"] != int64(699000) || v["statusAt"] != "1970-01-01T00:00:02.000Z" {
		t.Fatal(v)
	}
	if views[2]["stale"] != false || views[3]["userSlug"] != "preferred" || views[3]["phase"] != "runtime" || views[3]["wakeDurationMs"] != int64(1000) {
		t.Fatal(views[2:4])
	}
	r := views[4]
	steps, _ := json.Marshal(r["operationSteps"])
	empty, _ := json.Marshal(r["cleanupOperationSteps"])
	if r["phase"] != "return" || r["operationId"] != "r" || r["operationStatus"] != "running" || string(steps) != `[{"name":"flush","status":"done"}]` || string(empty) != "[]" {
		t.Fatal(r)
	}
}

func TestDisposableRetirement(t *testing.T) {
	activation, cleanup := "activation failed", "cleanup failed"
	for _, tc := range []struct{ lease, status, claim, lifecycle, phase string }{
		{"failed", "running", "explicit", "failed", "activation"},
		{"failed", "succeeded", "explicit", "", ""},
		{"returning", "failed", "", "failed", "retirement"},
		{"parked", "running", "", "retiring", "retirement"},
		{"parked", "succeeded", "", "", ""},
	} {
		t.Run(tc.lease+"-"+tc.status, func(t *testing.T) {
			id := "placement-retire-u-target-g3"
			target := map[string]any{"gatewayId": "target", "desiredStatus": "retired", "disposableRuntime": map[string]any{"ownerUid": "u", "generation": 3}, "podDiagnostics": map[string]any{"status": "unknown", "totalPods": 0}}
			if tc.claim != "" {
				id = tc.claim
				target["retirementClaim"] = map[string]any{"operationId": id}
			}
			gateways := []map[string]any{target}
			users := []platformstate.PlatformUserRecord{capacityUser(tc.lease, "target")}
			users[0].ActivationLease["lastError"] = map[string]any{"message": "lease failed"}
			ids := disposableOperationIDs(gateways, users)
			if !slices.Equal(ids, []string{"a", id, "r"}) {
				t.Fatal(ids)
			}
			ops := []platformstate.OperationRecord{{ID: "a", Status: "failed", Error: &activation}, {ID: id, Status: tc.status, Error: &cleanup}}
			views, c := disposableFleetView(gateways, users, ops, 900000)
			visible := disposableVisibleRetired(gateways, views, ops)
			if visible["target"] != (tc.lifecycle != "") {
				t.Fatal(visible)
			}
			if tc.lifecycle == "" {
				if len(views) != 0 {
					t.Fatal(views)
				}
				return
			}
			v := views[0]
			if v["lifecycle"] != tc.lifecycle || v["phase"] != tc.phase || v["cleanupOperationId"] != id || v["cleanupOperationStatus"] != tc.status || v["terminationAvailable"] != false || v["targetPodCount"] != 0 {
				t.Fatal(v)
			}
			if tc.lifecycle == "failed" && c["failedUsers"] != 1 {
				t.Fatal(c)
			}
			if tc.phase == "activation" && (v["error"] != activation || v["cleanupError"] != cleanup || v["operationId"] != "a") {
				t.Fatal(v)
			}
			if tc.phase == "retirement" && (v["error"] != cleanup || v["operationId"] != id) {
				t.Fatal(v)
			}
		})
	}
}
