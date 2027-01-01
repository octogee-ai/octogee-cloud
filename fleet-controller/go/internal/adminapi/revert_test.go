package adminapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresRevertToShared(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	type rec = map[string]any
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const at = int64(900000)
	handler := NewServer(ServerDeps{Store: db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil), Now: func() time.Time { return time.UnixMilli(at) }}).Handler()
	apply := func(want int) rec {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/admin/users/u1/revert-to-shared", strings.NewReader(`{"reason":"fixture recovery"}`))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("revert status %d want %d: %s", w.Code, want, w.Body.String())
		}
		var response rec
		check(json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	for _, id := range []string{"gw-owned", "gw-other", "shared-b"} {
		root := rec{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		if id != "shared-b" {
			owner, slug := "u1", "alice"
			if id == "gw-other" {
				owner, slug = "u2", "bob"
			}
			root["ownerUid"], root["builderSlug"], root["gatewayClass"], root["imageProfile"], root["sizingTier"] = owner, slug, "isolated", "isolated", "s"
		}
		check(db.Gateways.CreateRoot(ctx, root))
	}
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "gw-owned", UID: "u1", Slug: "alice", Source: "onboarding", Epoch: 7, State: "serving", CreatedAt: 2, UpdatedAt: 3}))
	check(db.Users.SetGatewayMirror(ctx, "u1", rec{"gatewayId": "gw-owned", "gatewayAssignedAt": 2, "gatewayProfile": "isolated"}, nil))
	check(db.Users.SetFence(ctx, "u1", "migration", rec{"operationId": "former"}, "absent"))
	lease := rec{"leaseId": "old", "generation": 3, "status": "active", "targetGatewayId": "gw-owned", "desiredPlacement": rec{"generation": 3, "desiredMode": "isolated", "sizingProfile": "small", "updatedAt": 8, "updatedBy": "operator"}}
	check(db.Users.SetActivationLease(ctx, "u1", lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	apply(503)
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": "shared-b", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{}, "heartbeat": rec{"lastHeartbeatAt": at, "status": "ready"}}))
	result := apply(200)
	if result["gatewayId"] != "shared-b" || result["epoch"] != float64(8) || len(result["clearedFences"].([]any)) != 1 || len(result["retiredGatewayIds"].([]any)) != 1 {
		t.Fatal(result)
	}
	user, err := db.Users.Get(ctx, "u1")
	check(err)
	l := user.ActivationLease
	if l["generation"] != float64(3) || l["leaseId"] != "old" || l["status"] != "failed" || l["sourceAssignmentEpoch"] != float64(8) || l["sourceGatewayId"] != "shared-b" || l["targetGatewayId"] != nil || l["desiredPlacement"].(rec)["desiredMode"] != "isolated" || l["lastFailure"].(rec)["generation"] != float64(3) || user.Gateway.GatewayID != "shared-b" || user.Gateway.GatewayProfile != "standard" || user.Fences.Migration != nil {
		t.Fatalf("lease, mirror or fence mismatch: %+v", l)
	}
	a, err := db.Gateways.ListAssignmentsForUID(ctx, "u1")
	check(err)
	if len(a) != 1 || a[0].Epoch != 8 || a[0].Source != "repair" || a[0].State != "serving" || a[0].GatewayID != "shared-b" {
		t.Fatal(a)
	}
	for id, want := range map[string]string{"gw-owned": "retired", "gw-other": "running"} {
		g, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if g.DesiredStatus != want {
			t.Errorf("%s: %s", id, g.DesiredStatus)
		}
	}
	// A repair without an existing lease starts at generation one, even
	// when the assignment's epoch is higher. Existing placement dates survive.
	check(db.Users.SetActivationLease(ctx, "u1", nil, platformstate.ActivationLeaseFence{}))
	apply(200)
	user, err = db.Users.Get(ctx, "u1")
	check(err)
	l = user.ActivationLease
	if l["generation"] != float64(1) || l["leaseId"] != "desired-placement" || l["sourceAssignmentEpoch"] != float64(9) || l["lastFailure"].(rec)["generation"] != nil {
		t.Fatal("absent-lease generation drift")
	}
	check(db.FleetRegistry.RecordHeartbeat(ctx, "shared-b", rec{"status": "booting"}))
	apply(503)
}
