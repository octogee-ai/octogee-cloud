package adminapi

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresStarterAllocationMode(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	f.root("shared-one", nil)
	payload := placementRow{"profileImages": placementRow{"isolated": placementRow{"tag": "fixture"}}}
	f.check(f.db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-one", Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	profile := placementRow{"sizingTier": "s", "isolation": "isolated", "computer": placementRow{"runtime": "cluster", "homeStorage": "emptyDir", "homeSizeGiB": 4}}
	f.check(f.db.Config.PatchOrchestrator(ctx, placementRow{"sizingProfiles": placementRow{"starter": profile}}, ""))
	deps := &ServerDeps{Store: f.db}
	for _, operator := range []bool{true, false} {
		uid, slug, lease := "u-auto", "auto", "lease"
		if operator {
			uid, slug, lease = "u-ops", "ops", "operator-fixture"
		}
		f.user(uid, slug, "shared-one", placementRow{"openclaw": placementRow{"status": "complete"}})
		plan, err := deps.planIsolated(ctx, f.db, uid, "starter", nil, operator)
		f.check(err)
		id, err := isolatedID(slug, "s", lease, 1)
		f.check(err)
		if operator {
			result, err := plan.commit(ctx, f.db, "admin", lease, f.now)
			f.check(err)
			if result["gatewayId"] != id {
				t.Fatal("wrong operator target")
			}
		} else {
			f.check(plan.create(ctx, f.db, id, "placement", lease, 1, f.now))
		}
		root, err := f.db.Gateways.GetRoot(ctx, id)
		f.check(err)
		if root == nil || root.Allocation == nil || root.Allocation.LeaseID != lease || operator && root.Allocation.EphemeralHomeGiB != nil || !operator && ptrIntValue(root.Allocation.EphemeralHomeGiB) != 4 {
			t.Fatal("Starter home storage changed", operator)
		}
	}
}

func TestPostgresStarterAdmissionNeedsWriter(t *testing.T) {
	ctx := t.Context()
	p := newLeaseCommandPort(t, true, nil)
	p.check(p.db.Users.Patch(ctx, "u2", placementRow{"openclaw": placementRow{"status": "complete"}}, nil))
	p.check(p.db.Gateways.PatchRoot(ctx, leaseTarget, placementRow{"allocation": placementRow{"generation": 1, "claimedByUid": "u2", "leaseId": "lease-one", "ephemeralHomeGiB": 4}}, nil))
	p.runtime(leaseTarget, p.ready(), nil)
	m := PlacementMove{ID: "builder-activate-" + leaseTarget + "-g1", UID: "u2", Slug: "bob", From: "shared-blue", To: leaseTarget, Source: leaseSource}
	if _, err := m.apply(ctx, p.db, p.now, false); err == nil {
		t.Fatal("queued before writer claim")
	}
	op, err := p.db.Journal.GetOperation(ctx, m.ID)
	p.check(err)
	if op != nil {
		t.Fatal("operation created despite missing writer")
	}
	p.check(p.db.Gateways.PatchRoot(ctx, leaseTarget, placementRow{"ephemeralWriter": placementRow{"podName": "octogee-gateway-builder-alice-ghij", "podUid": "pod-1"}}, nil))
	_, err = m.apply(ctx, p.db, p.now, true)
	p.check(err)
}

func TestPostgresStarterRefusesManualMoveIntoDisklessHome(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	f.root("shared-one", nil)
	f.user("u2", "bob", "shared-one", placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}})
	f.isolated("gw-ops", "u2", "bob", placementRow{"allocation": placementRow{"leaseId": "operator-fixture", "generation": 1, "claimedByUid": "u2", "ephemeralHomeGiB": 4}})
	f.runtime("gw-ops", f.ready(), nil)
	srv := NewServer(ServerDeps{Store: f.db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil), Now: time.Now})
	defer srv.Shutdown(ctx)
	req := httptest.NewRequest("POST", "/api/admin/users/u2/migrate", strings.NewReader(`{"to":"gw-ops"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "diskless home requires") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestPostgresPlacementStaysInsideTheUsersStoreCell(t *testing.T) {
	p := newUserPlacementPort(t)
	inCell := func(cell string) placementRow { return placementRow{"agentStoreShardId": cell} }
	p.root("shared-from", inCell("agent_store_01"))
	p.root("shared-far", inCell("agent_store_02"))
	p.runtime("shared-from", p.ready(), nil)
	p.runtime("shared-far", p.ready(), nil)
	payload := placementRow{"profileImages": placementRow{"isolated": placementRow{"tag": "fixture"}}}
	p.check(p.db.Gateways.CreateInitialRelease(t.Context(), platformstate.GatewayRelease{GatewayID: "shared-from", Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	profile := placementRow{"sizingTier": "s", "isolation": "isolated", "computer": placementRow{"runtime": "cluster", "homeStorage": "emptyDir", "homeSizeGiB": 4}}
	p.check(p.db.Config.PatchOrchestrator(t.Context(), placementRow{"sizingProfiles": placementRow{"starter": profile}}, ""))
	p.user("near", "near", "shared-from", placementRow{"agentStoreShardId": "agent_store_01", "openclaw": placementRow{"status": "complete"}})
	p.user("far", "far", "shared-from", placementRow{"agentStoreShardId": "agent_store_02", "openclaw": placementRow{"status": "complete"}})

	status, body := p.call("POST", "/users/near/migrate", `{"to":"shared-far"}`)
	if status != 409 || !strings.Contains(asString(body["error"]), "store cell changed") || len(p.operations("near", "migrate-user")) != 0 {
		t.Fatalf("move to another cell: %d %v", status, body)
	}
	status, body = p.call("POST", "/users/far/assign", `{"gatewayId":"shared-from"}`)
	if status != 409 || body["reason"] != "agent-store-cell-mismatch" {
		t.Fatalf("assignment outside the user's cell: %d %v", status, body)
	}
	deps := &ServerDeps{Store: p.db}
	plan, err := deps.planIsolated(t.Context(), p.db, "near", "starter", nil, false)
	if err != nil || ptrStringValue(plan.shard) != "agent_store_01" {
		t.Fatalf("isolated gateway planned in %q: %v", ptrStringValue(plan.shard), err)
	}
	_, err = deps.planIsolated(t.Context(), p.db, "far", "starter", nil, false)
	var refused *HTTPRefusalError
	if !errors.As(err, &refused) || refused.Status != 409 || refused.Body["code"] != "cross-cell-agent-store-mismatch" {
		t.Fatalf("isolated gateway outside the user's cell: %v", err)
	}
}
