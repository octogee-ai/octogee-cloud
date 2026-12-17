package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestPostgresGatewayListContract(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	type row = map[string]any
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(ServerDeps{Store: db, Now: func() time.Time { return time.UnixMilli(1000000) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
		ReadGatewayPodDiagnosticsBatch: func(_ context.Context, ids []string) (map[string]kube.GatewayPodDiagnostics, error) {
			if len(ids) > 0 && !slices.Contains(ids, "gw-retiring") {
				t.Fatal("missing retiring gateway diagnostics")
			}
			return map[string]kube.GatewayPodDiagnostics{"gw-retiring": {Status: "ready", TotalPods: 1}}, nil
		},
	})
	defer server.Shutdown(ctx)
	list := func(query string) row {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/admin/gateways"+query, nil)
		req.Header.Set("Authorization", "Bearer operator")
		server.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var response row
		check(json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	empty := list("")
	if empty["gateways"] == nil || empty["isolatedRuntimes"] == nil || len(empty["disposableCapacity"].(row)["byLifecycle"].(row)) != 8 || empty["stats"].(row)["fleetCost"].(row)["byTier"] == nil {
		t.Fatal(empty)
	}
	for _, id := range []string{"shared-pool", "gw-retiring", "gw-done"} {
		root := row{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "draining", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		if id != "shared-pool" {
			status := "running"
			if id == "gw-done" {
				status = "succeeded"
			}
			root["desiredStatus"], root["gatewayClass"], root["imageProfile"], root["sizingTier"] = "retired", "isolated", "isolated", "s"
			root["ownerUid"], root["builderSlug"] = "u1", "alice"
			root["allocation"] = row{"claimedByUid": "u1", "generation": 1, "leaseId": id}
			root["retirementClaim"] = row{"operationId": "cleanup-" + id}
			check(db.Journal.CreateOperation(ctx, row{"id": "cleanup-" + id, "kind": "retire-gateway", "status": status, "createdAt": 1, "createdBy": "fixture", "input": row{}, "steps": []any{row{"name": "cleanup", "status": status}}}))
		}
		check(db.Gateways.CreateRoot(ctx, root))
	}
	opID := "initial-assignment"
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-pool", UID: "u1", Slug: "alice", Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &opID}))
	check(db.Users.Patch(ctx, "u1", row{"gateway": row{"gatewayId": "shared-pool", "gatewayAssignedAt": 1000}}, nil))
	check(db.Users.SetActivationLease(ctx, "u1", row{"leaseId": "gw-retiring", "generation": 1, "targetGatewayId": "gw-retiring", "status": "parked", "builderSlug": "alice", "requestedAt": 1000}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	for _, query := range []string{"", "?all=true"} {
		resp := list(query)
		views := resp["isolatedRuntimes"].([]any)
		if len(views) != 1 {
			t.Fatal(views)
		}
		v := views[0].(row)
		if v["lifecycle"] != "retiring" || v["cleanupOperationId"] != "cleanup-gw-retiring" || v["cleanupOperationStatus"] != "running" || len(v["operationSteps"].([]any)) != 1 || v["targetPodStatus"] != "ready" || v["targetPodCount"] != float64(1) {
			t.Fatal(v)
		}
		capacity := resp["disposableCapacity"].(row)
		n := 1
		if query != "" {
			n = 2
		}
		if capacity["parkedUsers"] != float64(1) || capacity["disposableInstances"] != float64(n) || capacity["byLifecycle"].(row)["retiring"] != float64(1) || capacity["byTier"].(row)["s"] != float64(n) {
			t.Fatal(capacity)
		}
		if resp["stats"].(row)["gateways"].(row)["total"] != float64(1) {
			t.Fatal(resp["stats"])
		}
		gateways := resp["gateways"].([]any)
		if len(gateways) != n+1 {
			t.Fatal(gateways)
		}
		for _, raw := range gateways {
			g := raw.(row)
			if g["gatewayId"] == "gw-done" && query == "" || g["sizing"].(row)["monthlyCostUsd"] == nil || g["reservation"] == nil || g["storage"] == nil || g["mountedUsers"] == nil || g["retirementClaim"] != nil || g["sharedPoolMember"] != nil {
				t.Fatal(g)
			}
		}
	}
}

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

func TestExpiredRetiredDisposableGatewayIsHiddenOnceRuntimeIsGone(t *testing.T) {
	retiredClean := map[string]any{
		"gatewayId":         "kelton-s-cabba475",
		"desiredStatus":     "retired",
		"hasFleetRegistry":  false,
		"assignedCount":     0,
		"disposableRuntime": map[string]any{"ownerUid": "u", "generation": 3},
		"podDiagnostics":    map[string]any{"status": "missing", "totalPods": 0},
	}
	users := []platformstate.PlatformUserRecord{capacityUser("parked", "kelton-s-cabba475")}
	views, c := disposableFleetView([]map[string]any{retiredClean}, users, nil, 900000)
	if len(views) != 0 {
		t.Fatalf("expected retired gateway with expired op and deleted FleetRegistry to be hidden, got %v", views)
	}
	if c["byLifecycle"].(map[string]int)["retiring"] != 0 {
		t.Fatalf("expected 0 retiring, got %v", c["byLifecycle"])
	}
	visible := disposableVisibleRetired([]map[string]any{retiredClean}, views, nil)
	if visible["kelton-s-cabba475"] {
		t.Fatalf("expected cleanly retired gateway to be excluded from visible retired list")
	}

	stillHasRuntime := map[string]any{
		"gatewayId":         "kelton-s-cabba475",
		"desiredStatus":     "retired",
		"hasFleetRegistry":  true,
		"assignedCount":     0,
		"disposableRuntime": map[string]any{"ownerUid": "u", "generation": 3},
		"podDiagnostics":    map[string]any{"status": "missing", "totalPods": 0},
	}
	views2, _ := disposableFleetView([]map[string]any{stillHasRuntime}, users, nil, 900000)
	if len(views2) != 1 || views2[0]["lifecycle"] != "retiring" {
		t.Fatalf("expected retired gateway with live FleetRegistry to remain visible as retiring, got %v", views2)
	}
	visible2 := disposableVisibleRetired([]map[string]any{stillHasRuntime}, views2, nil)
	if !visible2["kelton-s-cabba475"] {
		t.Fatalf("expected retired gateway with live FleetRegistry to stay visible")
	}
}
