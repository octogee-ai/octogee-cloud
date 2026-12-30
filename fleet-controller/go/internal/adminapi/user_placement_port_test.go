package adminapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type userPlacementPort struct {
	*placementFixture
	builds func(context.Context, string, int) ([]GatewayBuildSummary, error)
}

func newUserPlacementPort(t *testing.T) *userPlacementPort {
	t.Helper()
	return &userPlacementPort{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}}
}

func (p *userPlacementPort) call(method, path, body string, headers ...string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) }, ListGatewayBuilds: p.builds,
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (p *userPlacementPort) placeable(id string) {
	p.t.Helper()
	p.root(id, nil)
	p.check(p.db.FleetRegistry.Create(p.t.Context(), placementRow{"gatewayId": id, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
		"heartbeat":  p.ready(),
		"kubernetes": placementRow{"status": "ready", "observedAt": p.now - 1000, "totalPods": 1, "readyPods": 1}}))
}

func (p *userPlacementPort) operations(uid, kind string) []platformstate.OperationRecord {
	p.t.Helper()
	ops, err := p.db.Journal.ListOperationsForUID(p.t.Context(), uid, kind, nil)
	p.check(err)
	return ops
}

func TestPostgresRetiredDefaultPlacementEndpointsAreGone(t *testing.T) {
	p := newUserPlacementPort(t)
	for _, tc := range []struct{ method, path, body string }{
		{"PATCH", "/placement", `{"defaultGatewayId":"shared-new"}`},
		{"PUT", "/placement/overrides/u1", `{"gatewayId":"shared-new"}`},
		{"DELETE", "/placement/overrides/u1", ""},
	} {
		if status, _ := p.call(tc.method, tc.path, tc.body); status != 404 && status != 405 {
			t.Fatalf("%s %s: %d", tc.method, tc.path, status)
		}
	}
	cfg, err := p.db.Config.GetOrchestrator(t.Context())
	p.check(err)
	if cfg != nil {
		t.Fatalf("retired endpoint wrote placement configuration: %+v", cfg)
	}
}

func TestPostgresOperatorMigrationQueuesOneMoveToAReadyGateway(t *testing.T) {
	p := newUserPlacementPort(t)
	p.placeable("shared-from")
	p.placeable("shared-to")
	p.root("shared-booting", nil)
	booting := p.ready()
	booting["status"] = "booting"
	p.runtime("shared-booting", booting, nil)
	p.user("uid-dana", "dana", "shared-from", placementRow{"openclaw": placementRow{"status": "complete"}})
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"non-string target", `{"to":42}`, 400},
		{"no target", `{}`, 400},
		{"retained-pod transfer", `{"to":"shared-to","sourceTransfer":"retained-pod"}`, 400},
		{"unregistered target", `{"to":"shared-bogus"}`, 404},
		{"target not ready", `{"to":"shared-booting"}`, 409},
		{"target is the current gateway", `{"to":"shared-from"}`, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, body := p.call("POST", "/users/uid-dana/migrate", tc.body); status != tc.want {
				t.Fatalf("%d %v", status, body)
			}
			if ops := p.operations("uid-dana", "migrate-user"); len(ops) != 0 {
				t.Fatalf("refused migration queued %v", ops)
			}
		})
	}
	status, body := p.call("POST", "/users/uid-dana/migrate", `{"to":"shared-to"}`)
	opID := asString(body["operationId"])
	if status != 202 || opID == "" {
		t.Fatalf("migrate: %d %v", status, body)
	}
	op, err := p.db.Journal.GetOperation(t.Context(), opID)
	p.check(err)
	want := map[string]any{"uid": "uid-dana", "userSlug": "dana", "fromGatewayId": "shared-from", "toGatewayId": "shared-to"}
	if op == nil || op.Kind != "migrate-user" || op.Status != "pending" || ptrStringValue(op.CreatedBy) != "operator" || !reflect.DeepEqual(op.Input, want) {
		t.Fatalf("operation %+v", op)
	}
	for _, stage := range []string{"pending", "quiescing", "fenced"} {
		switch stage {
		case "quiescing":
			p.check(p.db.Journal.PatchOperation(t.Context(), opID, placementRow{"status": "running", "startedAt": p.now}, nil))
			p.check(p.db.Gateways.PatchAssignment(t.Context(), "shared-from", "uid-dana", placementRow{"state": "quiescing", "updatedByOperationId": opID}, nil))
		case "fenced":
			p.check(p.db.Users.SetFence(t.Context(), "uid-dana", "migration", placementRow{"operationId": opID, "state": "moving"}, "absent"))
		}
		status, body = p.call("POST", "/users/uid-dana/migrate", `{"to":"shared-to"}`)
		if status != 409 || body["operationId"] != opID {
			t.Errorf("second migration while %s: %d %v", stage, status, body)
		}
	}
	if ops := p.operations("uid-dana", "migrate-user"); len(ops) != 1 {
		t.Fatalf("second migration queued %d moves", len(ops))
	}

	// Earlier operations only stored the owner in input.uid.
	p.user("uid-legacy", "legacy", "shared-from", placementRow{"openclaw": placementRow{"status": "complete"}})
	p.operation("legacy-move", placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 1, "input": placementRow{"uid": "uid-legacy", "fromGatewayId": "shared-from", "toGatewayId": "shared-to"}})
	if status, body := p.call("POST", "/users/uid-legacy/migrate", `{"to":"shared-to"}`); status != 409 || body["operationId"] != "legacy-move" {
		t.Fatalf("second legacy migration: %d %v", status, body)
	}
}

func TestPostgresUnassignClearsOnlyASettledAssignment(t *testing.T) {
	p := newUserPlacementPort(t)
	ctx := t.Context()
	p.root("shared-home", nil)
	p.user("uid-erin", "erin", "shared-home", nil)
	p.user("uid-fern", "fern", "shared-home", nil)
	p.user("uid-gail", "gail", "", nil)
	p.operation("op-mig-fern", placementRow{"kind": "migrate-user", "status": "running", "createdAt": 1, "inputUid": "uid-fern", "input": placementRow{"uid": "uid-fern", "toGatewayId": "shared-next"}})
	fenced := []string{"uid-fern"}
	for _, status := range []string{"failed", "succeeded"} {
		uid := "uid-" + status
		p.user(uid, status, "shared-home", nil)
		p.operation("op-"+status, placementRow{"kind": "migrate-user", "status": status, "createdAt": 1, "inputUid": uid, "input": placementRow{"uid": uid}})
		p.check(p.db.Users.SetFence(ctx, uid, "restoreFence", placementRow{"operationId": "op-" + status, "phase": "dispatched"}, "absent"))
		fenced = append(fenced, uid)
	}
	for _, tc := range []struct {
		uid        string
		want       int
		op, reason any
	}{
		{"uid-ghost", 404, nil, nil},
		{"uid-gail", 409, nil, "assignment-changed"},
		{"uid-fern", 409, "op-mig-fern", "migration-in-flight"},
		{"uid-failed", 409, nil, "restore-in-progress"},
		{"uid-succeeded", 409, nil, "restore-in-progress"},
	} {
		t.Run(tc.uid, func(t *testing.T) {
			status, body := p.call("POST", "/users/"+tc.uid+"/unassign", `{}`)
			if status != tc.want || body["operationId"] != tc.op || body["reasonCode"] != tc.reason {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
	for _, uid := range fenced {
		user, err := p.db.Users.Get(ctx, uid)
		p.check(err)
		kept, err := p.db.Gateways.GetAssignment(ctx, "shared-home", uid)
		p.check(err)
		if user.Gateway == nil || user.Gateway.GatewayID != "shared-home" || kept == nil {
			t.Errorf("refused unassign changed the placement of %s", uid)
		}
	}
	status, body := p.call("POST", "/users/uid-erin/unassign", `{}`)
	if status != 200 || body["uid"] != "uid-erin" || body["unassignedFrom"] != "shared-home" {
		t.Fatalf("unassign: %d %v", status, body)
	}
	erin, err := p.db.Users.Get(ctx, "uid-erin")
	p.check(err)
	gone, err := p.db.Gateways.GetAssignment(ctx, "shared-home", "uid-erin")
	p.check(err)
	if erin.Gateway != nil || gone != nil || erin.Slug == nil || *erin.Slug != "erin" {
		t.Fatalf("unassign left mirror %+v assignment %+v", erin.Gateway, gone)
	}
}

func TestPostgresHoldReleaseChecksTheExpectedSharedGateway(t *testing.T) {
	held := func(t *testing.T) *userPlacementPort {
		p := newUserPlacementPort(t)
		p.root("shared-home", nil)
		p.root("shared-next", nil)
		p.user("uid-ivy", "ivy", "shared-home", placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}})
		return p
	}
	managedBy := func(p *userPlacementPort) string {
		u, err := p.db.Users.Get(p.t.Context(), "uid-ivy")
		p.check(err)
		return u.OpenClaw.ManagedBy
	}
	t.Run("releases a user serving there with nothing in flight", func(t *testing.T) {
		p := held(t)
		if status, body := p.call("PATCH", "/users/uid-ivy/placement", `{"managedBy":"cowboy","expectedGatewayId":"shared-home"}`); status != 200 || managedBy(p) != "cowboy" {
			t.Fatalf("%d %v", status, body)
		}
	})
	for _, tc := range []struct {
		name, expected string
		setup          func(*userPlacementPort)
	}{
		{"the user is on another gateway", "shared-next", func(*userPlacementPort) {}},
		{"the assignment is not serving", "shared-home", func(p *userPlacementPort) {
			p.check(p.db.Gateways.PatchAssignment(p.t.Context(), "shared-home", "uid-ivy", placementRow{"state": "quiescing"}, nil))
		}},
		{"an operation is in flight", "shared-home", func(p *userPlacementPort) {
			p.operation("op-ivy", placementRow{"kind": "retire-gateway", "status": "pending", "inputUid": "uid-ivy", "createdAt": 1, "input": placementRow{"uid": "uid-ivy"}})
		}},
	} {
		t.Run("keeps the hold when "+tc.name, func(t *testing.T) {
			p := held(t)
			tc.setup(p)
			status, body := p.call("PATCH", "/users/uid-ivy/placement", `{"managedBy":"cowboy","expectedGatewayId":"`+tc.expected+`"}`)
			if status != 409 || body["code"] != "precondition-failed" || managedBy(p) != "operator" {
				t.Fatalf("%d %v %s", status, body, managedBy(p))
			}
		})
	}
	t.Run("refuses an expected gateway on a park", func(t *testing.T) {
		p := held(t)
		if status, body := p.call("PATCH", "/users/uid-ivy/placement", `{"managedBy":"operator","gatewayId":null,"expectedGatewayId":"shared-home"}`); status != 400 || managedBy(p) != "operator" {
			t.Fatalf("%d %v", status, body)
		}
		u, err := p.db.Users.Get(p.t.Context(), "uid-ivy")
		p.check(err)
		if u.Gateway == nil {
			t.Fatal("refused park cleared the mirror")
		}
	})
}

func TestPostgresIdempotencyKeyAppliesAMutationOnce(t *testing.T) {
	p := newUserPlacementPort(t)
	p.root("shared-a", nil)
	if status, body := p.call("PATCH", "/gateways/shared-a", `{"desiredStatus":"draining"}`, "Idempotency-Key", "patch-1"); status != 202 {
		t.Fatalf("patch: %d %v", status, body)
	}
	if status, body := p.call("PATCH", "/gateways/shared-a", `{"desiredStatus":"draining"}`, "Idempotency-Key", "patch-1"); status != 409 || body["status"] != "completed" || asString(body["auditId"]) == "" {
		t.Fatalf("replay: %d %v", status, body)
	}
	if status, body := p.call("PATCH", "/gateways/shared-a", `{"desiredStatus":"paused"}`, "Idempotency-Key", "patch-1"); status != 409 || !strings.Contains(asString(body["error"])+asString(body["message"]), "conflicts with its deterministic idempotency key") {
		t.Fatalf("reused key: %d %v", status, body)
	}
	root, err := p.db.Gateways.GetRoot(t.Context(), "shared-a")
	p.check(err)
	if root.DesiredStatus != "draining" {
		t.Fatalf("reused key applied: %s", root.DesiredStatus)
	}
}

func TestPostgresOperatorAssignmentTakesOnlySharedGatewaysAndNeverOverwritesAMove(t *testing.T) {
	p := newUserPlacementPort(t)
	ctx := t.Context()
	p.root("shared-home", nil)
	p.isolated("gw-owned", "uid-owner", "owner", nil)
	p.user("uid-hal", "hal", "", nil)
	if status, body := p.call("POST", "/users/uid-hal/assign", `{"gatewayId":"gw-owned"}`); status != 400 || body["reason"] != "gateway-not-shared" {
		t.Fatalf("isolated target: %d %v", status, body)
	}
	for _, tc := range []struct {
		name, body string
		want       int
	}{{"no gateway", `{}`, 400}, {"missing gateway", `{"gatewayId":"shared-missing"}`, 404}} {
		if status, body := p.call("POST", "/users/uid-hal/assign", tc.body); status != tc.want {
			t.Fatalf("%s: %d %v", tc.name, status, body)
		}
	}
	if status, body := p.call("POST", "/users/uid-missing/assign", `{"gatewayId":"shared-home"}`); status != 404 || body["error"] != "user not found" {
		t.Fatalf("missing user: %d %v", status, body)
	}
	if rows, err := p.db.Gateways.ListAssignmentsForUID(ctx, "uid-hal"); err != nil || len(rows) != 0 {
		t.Fatalf("refused assignment wrote %v %v", rows, err)
	}

	p.user("uid-jo", "jo", "shared-home", nil)
	p.check(p.db.Gateways.PatchAssignment(ctx, "shared-home", "uid-jo", placementRow{"state": "quiescing", "epoch": 7, "updatedByOperationId": "roll-shared-home-r2"}, nil))
	before, err := p.db.Gateways.GetAssignment(ctx, "shared-home", "uid-jo")
	p.check(err)
	if status, body := p.call("POST", "/users/uid-jo/assign", `{"gatewayId":"shared-home"}`); status != 409 || body["reason"] != "migration-in-progress" {
		t.Fatalf("in-flight assignment: %d %v", status, body)
	}
	after, err := p.db.Gateways.GetAssignment(ctx, "shared-home", "uid-jo")
	p.check(err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("repair overwrote an in-flight assignment: %+v", after)
	}
}

func TestBuildListAdmitsOnlyGatewayPodImagesAndBoundsTheLimit(t *testing.T) {
	var asked []string
	var limits []int
	server := NewServer(ServerDeps{Now: time.Now,
		ListGatewayBuilds: func(_ context.Context, service string, limit int) ([]GatewayBuildSummary, error) {
			asked, limits = append(asked, service), append(limits, limit)
			return nil, nil
		},
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	get := func(query string) int {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/admin/builds"+query, nil)
		req.Header.Set("Authorization", "Bearer operator")
		server.Handler().ServeHTTP(w, req)
		return w.Code
	}
	for _, service := range []string{"octogee-platform-api", "chat-proxy", "../octogee-gateway"} {
		if status := get("?service=" + service); status != 400 {
			t.Fatalf("%s: %d", service, status)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("refused services reached the registry: %v", asked)
	}
	for _, query := range []string{"?service=gateway-edge&limit=999", "?limit=5", "?service=octogee-gateway-builder&limit=0"} {
		if status := get(query); status != 200 {
			t.Fatalf("%s: %d", query, status)
		}
	}
	if !reflect.DeepEqual(asked, []string{"gateway-edge", "octogee-gateway", "octogee-gateway-builder"}) || !reflect.DeepEqual(limits, []int{100, 5, 1}) {
		t.Fatalf("services %v limits %v", asked, limits)
	}
}

func TestPostgresOperatorParkWaitsForAMoveInFlight(t *testing.T) {
	move := func(id, status, from, to string) func(*userPlacementPort) {
		return func(p *userPlacementPort) {
			p.operation(id, placementRow{"kind": "migrate-user", "status": status, "inputUid": "uid-kai", "createdAt": 1, "input": placementRow{"uid": "uid-kai", "userSlug": "kai", "fromGatewayId": from, "toGatewayId": to}})
		}
	}
	lease := func(status string) func(*userPlacementPort) {
		return func(p *userPlacementPort) {
			p.lease("uid-kai", placementRow{"leaseId": "lease-kai", "generation": 1, "status": status, "targetGatewayId": "isolated-kai", "sourceGatewayId": "shared-home"})
		}
	}
	restoring := func(p *userPlacementPort) {
		p.check(p.db.Users.SetFence(p.t.Context(), "uid-kai", "restoreFence", placementRow{"operationId": "op-move", "phase": "dispatched"}, "absent"))
	}
	const moving, restore = "migration-in-flight", "restore-in-progress"
	for _, tc := range []struct {
		name, gateway string
		setup         []func(*userPlacementPort)
		refusal       string
	}{
		{"a pending move", "shared-home", []func(*userPlacementPort){move("op-move", "pending", "shared-home", "shared-next")}, moving},
		{"a running move", "shared-home", []func(*userPlacementPort){move("op-move", "running", "shared-home", "shared-next")}, moving},
		{"an isolated activation", "shared-home", []func(*userPlacementPort){lease("activating"), move("builder-activate-isolated-kai-g1", "running", "shared-home", "isolated-kai")}, moving},
		{"an isolated return", "isolated-kai", []func(*userPlacementPort){lease("returning"), move("builder-return-isolated-kai-g1", "pending", "isolated-kai", "shared-home")}, moving},
		{"no move on a shared gateway", "shared-home", nil, ""},
		{"retain the selection for dedicated parking", "isolated-kai", []func(*userPlacementPort){lease("active")}, "isolated-placement"},
		{"a finished move", "shared-home", []func(*userPlacementPort){move("op-move", "succeeded", "shared-next", "shared-home")}, ""},
		{"a failed move", "shared-home", []func(*userPlacementPort){move("op-move", "failed", "shared-home", "shared-next")}, ""},
		{"a failed move whose restore is unsettled", "shared-home", []func(*userPlacementPort){move("op-move", "failed", "shared-home", "shared-next"), restoring}, restore},
		{"a finished move whose restore is unsettled", "shared-home", []func(*userPlacementPort){move("op-move", "succeeded", "shared-next", "shared-home"), restoring}, restore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newUserPlacementPort(t)
			ctx := t.Context()
			p.root("shared-home", nil)
			p.root("shared-next", nil)
			p.isolated("isolated-kai", "uid-kai", "kai", nil)
			p.user("uid-kai", "kai", tc.gateway, placementRow{"openclaw": placementRow{"status": "complete"}})
			for _, setup := range tc.setup {
				setup(p)
			}
			before, err := p.db.Users.Get(ctx, "uid-kai")
			p.check(err)
			status, body := p.call("PATCH", "/users/uid-kai/placement", `{"managedBy":"operator","gatewayId":null}`)
			after, err := p.db.Users.Get(ctx, "uid-kai")
			p.check(err)
			kept, err := p.db.Gateways.GetAssignment(ctx, tc.gateway, "uid-kai")
			p.check(err)
			if tc.refusal != "" {
				if status != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != tc.refusal {
					t.Fatalf("%d %v", status, body)
				}
				if after.Revision != before.Revision || kept == nil || kept.State != "serving" || !reflect.DeepEqual(after.ActivationLease, before.ActivationLease) {
					t.Fatalf("refused park wrote: %+v %+v %v", after.OpenClaw, kept, after.ActivationLease)
				}
				return
			}
			if status != 200 || body["parked"] != true || after.OpenClaw.ManagedBy != "operator" || after.Gateway != nil || kept == nil || !reflect.DeepEqual(after.ActivationLease, before.ActivationLease) {
				t.Fatalf("park: %d %v, user %+v %+v, assignment %+v", status, body, after.OpenClaw, after.Gateway, kept)
			}
		})
	}
}

func TestPostgresFirstPlacementRefusesASignupOrGatewayThatIsNotFree(t *testing.T) {
	const uid, target = "uid-new", "shared-target"
	path := "/users/" + uid + "/first-placement"
	place := func(p *userPlacementPort, limit string) (int, map[string]any) {
		return p.call("POST", path, `{"gatewayId":"`+target+`","slug":"newcomer","expectedTargetUsersAtMost":`+limit+`}`)
	}
	seat := func(p *userPlacementPort, gateway string, names ...string) {
		for _, name := range names {
			p.user("uid-"+name, name, gateway, nil)
		}
	}
	lease := func(status string) placementRow {
		return placementRow{"leaseId": "lease-1", "generation": 1, "status": status, "cause": "run-start", "builderSlug": "newcomer", "entitlementTier": "default", "sizingTier": "s", "requestedAt": 1}
	}
	for _, tc := range []struct {
		name, limit, reason string
		change              func(*userPlacementPort)
	}{
		{"held by an operator", "0", "initial-placement-blocked", func(p *userPlacementPort) {
			p.check(p.db.Users.Patch(t.Context(), uid, placementRow{"openclaw": placementRow{"managedBy": "operator"}}, nil))
		}},
		{"active lease", "0", "initial-placement-blocked", func(p *userPlacementPort) { p.lease(uid, lease("active")) }},
		{"migration fence", "0", "initial-placement-blocked", func(p *userPlacementPort) {
			p.check(p.db.Users.SetFence(t.Context(), uid, "migration", placementRow{"operationId": "move-1"}, "absent"))
		}},
		{"operation in flight", "0", "initial-placement-blocked", func(p *userPlacementPort) {
			p.operation("move-1", placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 1, "inputUid": uid, "input": placementRow{"uid": uid}})
		}},
		{"own isolated gateway", "0", "initial-placement-blocked", func(p *userPlacementPort) { p.isolated("builder-new", uid, "newcomer", nil) }},
		{"assigned to another gateway", "0", "assigned-elsewhere", func(p *userPlacementPort) { p.assignment("shared-other", uid, "newcomer", "serving", 0) }},
		{"load grew after selection", "0", "gateway-load-changed", func(p *userPlacementPort) { seat(p, target, "bob") }},
		{"user moving in", "0", "gateway-load-changed", func(p *userPlacementPort) {
			seat(p, "shared-other", "bob")
			p.operation("move-in", placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 1, "inputUid": "uid-bob", "input": placementRow{"uid": "uid-bob", "toGatewayId": target}})
		}},
		{"full whatever load the caller allows", "100", "gateway-at-capacity", func(p *userPlacementPort) {
			p.check(p.db.Config.PatchOrchestrator(t.Context(), placementRow{"sharedGatewayAutoscaling": placementRow{"enabled": true, "buildersPerGateway": 2}}, ""))
			seat(p, target, "bob", "cora")
		}},
		{"target being drained", "0", "gateway-not-ready", func(p *userPlacementPort) {
			p.check(p.db.Gateways.PatchRoot(t.Context(), target, placementRow{"desiredStatus": "draining"}, nil))
		}},
		{"old Kubernetes reading", "0", "gateway-not-ready", func(p *userPlacementPort) {
			p.check(p.db.FleetRegistry.Patch(t.Context(), target, placementRow{"kubernetes": placementRow{"status": "ready", "observedAt": p.now - 200_000, "totalPods": 1, "readyPods": 1}}, nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newUserPlacementPort(t)
			p.placeable(target)
			p.root("shared-other", nil)
			p.user(uid, "newcomer", "", nil)
			tc.change(p)
			before, err := p.db.Users.Get(t.Context(), uid)
			p.check(err)
			status, body := place(p, tc.limit)
			if status != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != tc.reason {
				t.Errorf("%d %v", status, body)
			}
			after, err := p.db.Users.Get(t.Context(), uid)
			p.check(err)
			seat, err := p.db.Gateways.GetAssignment(t.Context(), target, uid)
			p.check(err)
			if seat != nil || !reflect.DeepEqual(before, after) {
				t.Errorf("a refused signup was placed: %+v", seat)
			}
		})
	}
	t.Run("free signup", func(t *testing.T) {
		p := newUserPlacementPort(t)
		p.placeable(target)
		p.user(uid, "newcomer", "", nil)
		p.lease(uid, lease("parked"))
		if status, body := place(p, "0"); status != 202 || body["outcome"] != "assigned" {
			t.Errorf("%d %v", status, body)
		}
	})
}
