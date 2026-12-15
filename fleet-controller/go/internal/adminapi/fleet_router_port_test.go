package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type fleetRouterPort struct{ *placementFixture }

func newFleetRouterPort(t *testing.T) *fleetRouterPort {
	t.Helper()
	return &fleetRouterPort{&placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}}
}

func (p *fleetRouterPort) call(method, path, body string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (p *fleetRouterPort) snapshot(uid string) string {
	p.t.Helper()
	u, err := p.db.Users.Get(p.t.Context(), uid)
	p.check(err)
	u.Revision, u.UpdatedAt = "", 0
	raw, err := json.Marshal(u)
	p.check(err)
	return string(raw)
}

func (p *fleetRouterPort) assignmentState(gatewayID, uid string) string {
	p.t.Helper()
	a, err := p.db.Gateways.GetAssignment(p.t.Context(), gatewayID, uid)
	p.check(err)
	if a == nil {
		return ""
	}
	return a.State
}

func (p *fleetRouterPort) desiredStatus(gatewayID string) string {
	p.t.Helper()
	root, err := p.db.Gateways.GetRoot(p.t.Context(), gatewayID)
	p.check(err)
	return root.DesiredStatus
}

func (p *fleetRouterPort) fence(uid, name string, value map[string]any) {
	p.t.Helper()
	p.check(p.db.Users.SetFence(p.t.Context(), uid, name, value, "absent"))
}

func TestPostgresUserDeletionRefusesWhileAFenceOrForwardMigrationHoldsTheUser(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fleetRouterPort)
	}{
		{"restore fence", func(p *fleetRouterPort) { p.fence("u2", "restoreFence", placementRow{"phase": "dispatched"}) }},
		{"source transfer fence", func(p *fleetRouterPort) {
			p.fence("u2", "sourceTransferFence", placementRow{"phase": "dispatched"})
		}},
		{"pending move past its source flush", func(p *fleetRouterPort) {
			input := placementRow{"uid": "u2", "fromGatewayId": "shared-1", "toGatewayId": "shared-2"}
			p.operation("move-1", placementRow{"kind": "migrate-user", "status": "pending", "inputUid": "u2", "createdAt": 1, "input": input,
				"schedulerHandoff": placementRow{"uid": "u2", "fromGatewayId": "shared-1", "toGatewayId": "shared-2", "slug": "bob", "migrationId": "mig-move-1:scheduler:1:claim:100",
					"forwardRecovery": placementRow{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": 3}}})
		}},
		{"pending move with a quiesced source", func(p *fleetRouterPort) {
			input := placementRow{"uid": "u2", "fromGatewayId": "shared-1", "toGatewayId": "shared-2"}
			p.operation("move-1", placementRow{"kind": "migrate-user", "status": "pending", "inputUid": "u2", "createdAt": 1, "input": input,
				"userMigrationV2": placementRow{"operationId": "move-1", "uid": "u2", "sourceGatewayId": "shared-1", "targetGatewayId": "shared-2", "phase": "sourceQuiesced"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFleetRouterPort(t)
			p.root("shared-1", nil)
			p.root("shared-2", nil)
			p.user("u2", "bob", "shared-1", nil)
			tc.setup(p)
			before := p.snapshot("u2")
			if status, body := p.call("POST", "/users/u2/delete", `{}`); status != 409 {
				t.Fatalf("%d %v", status, body)
			}
			if p.snapshot("u2") != before {
				t.Fatalf("refused deletion changed the user: %s", p.snapshot("u2"))
			}
			if p.assignmentState("shared-1", "u2") != "serving" {
				t.Fatal("refused deletion changed the assignment")
			}
			for _, kind := range []string{"suspend-user", "erase-user"} {
				ops, err := p.db.Journal.ListOperationsForUID(t.Context(), "u2", kind, nil)
				p.check(err)
				if len(ops) != 0 {
					t.Fatalf("refused deletion queued %s", kind)
				}
			}
		})
	}
}

func TestPostgresOperatorParkLeavesAnotherGatewaysLeaseAlone(t *testing.T) {
	for _, status := range []string{"requested", "provisioning", "parked"} {
		t.Run(status, func(t *testing.T) {
			p := newFleetRouterPort(t)
			p.root("shared-1", nil)
			p.isolated("builder-bob", "u2", "bob", nil)
			p.user("u2", "bob", "shared-1", nil)
			lease := placementRow{"leaseId": "lease-" + status, "status": status, "generation": 24, "targetGatewayId": "builder-bob"}
			p.lease("u2", lease)
			if status, body := p.call("PATCH", "/users/u2/placement", `{"managedBy":"operator","gatewayId":null}`); status != 200 {
				t.Fatalf("%d %v", status, body)
			}
			u, err := p.db.Users.Get(t.Context(), "u2")
			p.check(err)
			if fmt.Sprint(map[string]any(u.ActivationLease)) != fmt.Sprint(lease) {
				t.Fatalf("park changed the lease: %v", u.ActivationLease)
			}
			if got := p.desiredStatus("builder-bob"); got != "running" {
				t.Fatalf("park changed another gateway: %s", got)
			}
		})
	}
}

func (p *fleetRouterPort) operationIDs(query string) []string {
	p.t.Helper()
	status, body := p.call("GET", "/operations?"+query, "")
	if status != 200 {
		p.t.Fatalf("%s: %d %v", query, status, body)
	}
	ids := []string{}
	for _, op := range body["operations"].([]any) {
		ids = append(ids, asString(op.(map[string]any)["id"]))
	}
	return ids
}

func (p *fleetRouterPort) pointedAssignment(uid, slug, state, operationID string) {
	p.t.Helper()
	p.user(uid, slug, "", nil)
	p.check(p.db.Gateways.CreateAssignment(p.t.Context(), platformstate.GatewayAssignment{GatewayID: "shared-blue", UID: uid, Slug: slug, Source: "migrate-user", State: state, Epoch: 1, CreatedAt: 1, UpdatedAt: 1, UpdatedByOperationID: &operationID}))
}

func TestPostgresUnresolvedOperationsKeepEveryFailureTheRosterStillPointsAt(t *testing.T) {
	seed := func(p *fleetRouterPort) {
		p.root("shared-blue", nil)
		for id, op := range map[string]placementRow{
			"old-running":    {"kind": "migrate-user", "status": "running", "createdAt": 1_000, "input": placementRow{"uid": "u1"}},
			"newer-pending":  {"kind": "rollout", "status": "pending", "createdAt": 3_000, "input": placementRow{"gatewayId": "shared-blue"}},
			"done":           {"kind": "migrate-user", "status": "succeeded", "createdAt": 2_000, "input": placementRow{"uid": "u2"}},
			"failed":         {"kind": "migrate-user", "status": "failed", "createdAt": 4_000, "input": placementRow{"uid": "u3"}},
			"rolled-back":    {"kind": "migrate-user", "status": "rolled-back", "createdAt": 5_000, "input": placementRow{"uid": "u4"}},
			"restart-failed": {"kind": "restart-gateway", "status": "failed", "createdAt": 6_000, "input": placementRow{"gatewayId": "shared-blue"}},
		} {
			p.operation(id, op)
		}
	}
	t.Run("only in-flight operations, newest first, when no roster entry points at a failure", func(t *testing.T) {
		p := newFleetRouterPort(t)
		seed(p)
		if got := p.operationIDs("status=unresolved&limit=100"); !reflect.DeepEqual(got, []string{"newer-pending", "old-running"}) {
			t.Fatal(got)
		}
		if got := p.operationIDs("status=unresolved&limit=1"); !reflect.DeepEqual(got, []string{"newer-pending"}) {
			t.Fatal(got)
		}
		if got := p.operationIDs("status=failed&limit=100"); !reflect.DeepEqual(got, []string{"restart-failed", "failed"}) {
			t.Fatal(got)
		}
		if got := p.operationIDs("status=failed&limit=1"); !reflect.DeepEqual(got, []string{"restart-failed"}) {
			t.Fatal(got)
		}
		if status, _ := p.call("GET", "/operations?status=bogus", ""); status != 400 {
			t.Fatal(status)
		}
	})
	t.Run("a rolled-back or failed move the roster points at", func(t *testing.T) {
		p := newFleetRouterPort(t)
		seed(p)
		p.pointedAssignment("u4", "dora", "serving", "rolled-back")
		p.pointedAssignment("u3", "carol", "quiescing", "failed")
		p.pointedAssignment("u2", "bob-two", "serving", "done")
		p.pointedAssignment("u1x", "alice-two", "migrating", "old-running")
		p.pointedAssignment("u5", "erin", "serving", "restart-failed")
		p.pointedAssignment("u6", "fay", "serving", "surge-shared-blue-pod")
		if got := p.operationIDs("status=unresolved&limit=100"); !reflect.DeepEqual(got, []string{"rolled-back", "failed", "newer-pending", "old-running"}) {
			t.Fatal(got)
		}
	})
	t.Run("every pointed failure even when in-flight operations fill the limit", func(t *testing.T) {
		p := newFleetRouterPort(t)
		p.root("shared-blue", nil)
		p.operation("old-failed", placementRow{"kind": "migrate-user", "status": "failed", "createdAt": 10, "input": placementRow{"uid": "u1x"}})
		for i := range 101 {
			p.operation(fmt.Sprintf("pending-%d", i), placementRow{"kind": "rollout", "status": "pending", "createdAt": 1_000 + i, "input": placementRow{"gatewayId": "shared-blue"}})
		}
		p.pointedAssignment("u1x", "alice-two", "serving", "old-failed")
		got := p.operationIDs("status=unresolved&limit=100")
		if len(got) != 101 || got[100] != "old-failed" {
			t.Fatal(len(got), got[len(got)-1])
		}
	})
}
