package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type allocationPort struct{ *placementFixture }

func newAllocationPort(t *testing.T) allocationPort {
	t.Helper()
	p := allocationPort{&placementFixture{t: t, db: postgresAdminFixture(t), now: 50_000, sizing: func(context.Context, string) (string, error) { return "starter", nil }}}
	for _, id := range []string{"shared-one", "shared-two"} {
		p.root(id, nil)
		payload := placementRow{"profileImages": placementRow{"isolated": placementRow{"tag": "fixture"}}}
		p.check(p.db.Gateways.CreateInitialRelease(t.Context(), platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	}
	p.profile("s")
	p.user("u2", "bob", "", placementRow{"openclaw": placementRow{"status": "complete"}})
	p.assignment("shared-one", "u2", "bob", "serving", 4)
	p.mirror("u2", "shared-one")
	p.lease("u2", placementRow{"leaseId": "lease-one", "generation": 2, "status": "requested", "cause": "run-start", "builderSlug": "bob", "sourceGatewayId": "shared-one", "sourceAssignmentEpoch": 4, "entitlementTier": "starter", "sizingTier": "s", "requestedAt": 10_000})
	return p
}

func (p allocationPort) profile(tier string) {
	p.t.Helper()
	p.check(p.db.Config.PatchOrchestrator(p.t.Context(), placementRow{"sizingProfiles": placementRow{"starter": placementRow{"sizingTier": tier, "isolation": "isolated", "computer": placementRow{"runtime": "cluster", "homeStorage": "emptyDir", "homeSizeGiB": 4}}}}, ""))
}

func (p allocationPort) patchLease(change placementRow) {
	p.t.Helper()
	next := maps.Clone(p.stored())
	maps.Copy(next, change)
	p.check(p.db.Users.SetActivationLease(p.t.Context(), "u2", platformstate.UserActivationLease(next), platformstate.ActivationLeaseFence{Statuses: []string{"requested"}}))
}

func (p allocationPort) stored() placementRow {
	p.t.Helper()
	u, err := p.db.Users.Get(p.t.Context(), "u2")
	p.check(err)
	return placementRow(u.ActivationLease)
}

func (p allocationPort) isolatedGateways() []platformstate.GatewayRoot {
	p.t.Helper()
	roots, err := p.db.Gateways.ListRoots(p.t.Context(), platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: "u2"})
	p.check(err)
	return roots
}

func (p allocationPort) allocate(query string, change placementRow) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, InternalServiceKey: "fixture", ReadSizingKey: p.sizing, Now: func() time.Time { return time.UnixMilli(p.now) }})
	defer server.Shutdown(context.Background())
	body := placementRow{"leaseId": "lease-one", "generation": 2, "sourceGatewayId": "shared-one", "sourceAssignmentEpoch": 4, "sizingKey": "starter", "sizingTier": "s"}
	maps.Copy(body, change)
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/admin/users/u2/isolated-gateway/allocate"+query, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Service-Key", "fixture")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func moveTo(gateway string, epoch int) func(allocationPort) {
	return func(p allocationPort) {
		ctx := p.t.Context()
		p.check(p.db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.move"}, func(tx *platformstate.Store) error {
			return errors.Join(tx.Gateways.DeleteAssignment(ctx, "shared-one", "u2", nil),
				tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gateway, UID: "u2", Slug: "bob", Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 1, UpdatedAt: 1}),
				tx.Users.Patch(ctx, "u2", placementRow{"gateway": placementRow{"gatewayId": gateway, "gatewayAssignedAt": 1000}}, nil))
		}))
	}
}

func TestPostgresAllocationFollowsTheUsersCurrentPlacement(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(allocationPort)
		source string
		epoch  int64
		tier   string
	}{
		"moved to another shared gateway":      {moveTo("shared-two", 5), "shared-two", 5, "s"},
		"moved without a new assignment epoch": {moveTo("shared-two", 4), "shared-two", 4, "s"},
		"assigned again to the same gateway": {func(p allocationPort) {
			p.check(p.db.Gateways.PatchAssignment(p.t.Context(), "shared-one", "u2", placementRow{"epoch": 6}, nil))
		}, "shared-one", 6, "s"},
		"plan changed size": {func(p allocationPort) { p.profile("m") }, "shared-one", 4, "m"},
		"lease from before sizing": {func(p allocationPort) {
			p.patchLease(placementRow{"entitlementTier": nil, "sizingTier": nil, "sizingKey": "starter"})
		}, "shared-one", 4, "s"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newAllocationPort(t)
			tc.change(p)
			before := p.stored()
			if status, body := p.allocate("?dryRun=true", nil); status != 200 || p.stored()["sourceAssignmentEpoch"] != before["sourceAssignmentEpoch"] || p.stored()["sizingTier"] != before["sizingTier"] {
				t.Fatalf("dry run: %d %v", status, body)
			}
			status, body := p.allocate("", nil)
			after := p.stored()
			epoch, _ := parseJSONNumberInt64(after["sourceAssignmentEpoch"])
			if status != 200 || body["outcome"] != "refreshed" || body["gatewayId"] != nil || len(p.isolatedGateways()) != 0 {
				t.Fatalf("%d %v", status, body)
			}
			if after["leaseId"] != "lease-one" || after["status"] != "requested" || after["sourceGatewayId"] != tc.source || epoch != tc.epoch || after["sizingTier"] != tc.tier || after["entitlementTier"] != "starter" {
				t.Fatalf("lease %v", after)
			}
			status, body = p.allocate("", placementRow{"sourceGatewayId": tc.source, "sourceAssignmentEpoch": tc.epoch, "sizingTier": tc.tier})
			if gateways := p.isolatedGateways(); status != 200 || body["outcome"] != "allocated" || len(gateways) != 1 || gateways[0].GatewayID != body["gatewayId"] {
				t.Fatalf("allocation after the refresh: %d %v", status, body)
			}
		})
	}
}

func TestPostgresAllocationHappensOnceForTheRequestedLease(t *testing.T) {
	t.Run("refresh of a current lease changes nothing", func(t *testing.T) {
		p := newAllocationPort(t)
		if status, body := p.allocate("", placementRow{"refreshOnly": true}); status != 200 || body["outcome"] != "already-current" || p.stored()["status"] != "requested" || len(p.isolatedGateways()) != 0 {
			t.Fatalf("%d %v", status, body)
		}
	})
	t.Run("from a draining source, once", func(t *testing.T) {
		p := newAllocationPort(t)
		p.check(p.db.Gateways.PatchRoot(t.Context(), "shared-one", placementRow{"desiredStatus": "draining"}, nil))
		status, first := p.allocate("", nil)
		if status != 200 || first["outcome"] != "allocated" || p.stored()["status"] != "provisioning" || p.stored()["targetGatewayId"] != first["gatewayId"] {
			t.Fatalf("%d %v, lease %v", status, first, p.stored())
		}
		if status, again := p.allocate("", nil); status != 200 || again["gatewayId"] != first["gatewayId"] || len(p.isolatedGateways()) != 1 {
			t.Fatalf("repeat: %d %v", status, again)
		}
		if status, body := p.allocate("", placementRow{"refreshOnly": true}); status != 409 || p.stored()["status"] != "provisioning" {
			t.Fatalf("refresh after the lease advanced: %d %v", status, body)
		}
	})
	root := func(fields placementRow) func(allocationPort) {
		return func(p allocationPort) { p.check(p.db.Gateways.PatchRoot(p.t.Context(), "shared-one", fields, nil)) }
	}
	for name, tc := range map[string]struct {
		reason  string
		request placementRow
		change  func(allocationPort)
	}{
		"an older generation":  {reason: "isolated gateway demand changed", request: placementRow{"generation": 1}},
		"another lease":        {reason: "isolated gateway demand changed", request: placementRow{"leaseId": "lease-zero"}},
		"a paused source":      {reason: "shared source is not settled", change: root(placementRow{"desiredStatus": "paused"})},
		"a source mid-release": {reason: "shared source is not settled", change: root(placementRow{"liveRelease": platformstate.Clear})},
		"a restarting source":  {reason: "shared source is not settled", change: root(placementRow{"runtimeRestartFence": placementRow{"attemptId": "restart-1"}})},
		"a source losing the user": {reason: "shared source is not settled", change: func(p allocationPort) {
			p.check(p.db.Gateways.PatchAssignment(p.t.Context(), "shared-one", "u2", placementRow{"state": "quiescing"}, nil))
		}},
		"a plan without an isolated gateway": {reason: "current user tier does not authorize an isolated allocation", change: func(p allocationPort) {
			p.check(p.db.Config.PatchOrchestrator(p.t.Context(), placementRow{"sizingProfiles": placementRow{"starter": placementRow{"isolation": "shared", "sizingTier": "s"}}}, ""))
		}},
		"a suspended account": {reason: "isolated gateway demand changed", change: func(p allocationPort) {
			p.check(p.db.Users.Patch(p.t.Context(), "u2", placementRow{"accountLifecycle": placementRow{"status": "suspended", "updatedAt": 1}}, nil))
		}},
	} {
		t.Run("not for "+name, func(t *testing.T) {
			p := newAllocationPort(t)
			if tc.change != nil {
				tc.change(p)
			}
			if status, body := p.allocate("", tc.request); status != 409 || body["error"] != tc.reason || p.stored()["status"] != "requested" || len(p.isolatedGateways()) != 0 {
				t.Fatalf("%d %v, lease %v", status, body, p.stored())
			}
		})
	}
}
