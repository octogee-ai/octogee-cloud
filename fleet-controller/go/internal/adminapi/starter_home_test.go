package adminapi

import (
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
	srv := NewServer(ServerDeps{Store: f.db, InternalServiceKey: "fixture", Now: time.Now})
	defer srv.Shutdown(ctx)
	req := httptest.NewRequest("POST", "/api/admin/users/u2/migrate", strings.NewReader(`{"to":"gw-ops"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Service-Key", "fixture")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "diskless home requires") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}
