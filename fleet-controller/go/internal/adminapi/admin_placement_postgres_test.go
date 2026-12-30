package adminapi

import (
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	parkPlacement    = `{"managedBy":"operator","gatewayId":null}`
	releasePlacement = `{"managedBy":"cowboy"}`
)

func TestPostgresAdminPlacementRefusals(t *testing.T) {
	p := newUserPlacementPort(t)
	ctx := t.Context()
	const home = "shared-home"
	p.root(home, nil)
	p.root("shared-next", nil)
	p.isolated("isolated-ivy", "uid-ivy", "ivy", nil)
	for _, action := range []struct{ name, method, route, body string }{
		{"unassign", "POST", "/unassign", "{}"},
		{"park", "PATCH", "/placement", parkPlacement},
		{"release", "PATCH", "/placement", releasePlacement},
		{"expected", "PATCH", "/placement", `{"managedBy":"cowboy","expectedGatewayId":"shared-home"}`},
	} {
		cases := []string{"staged", "quiescing", "surge", "slug", "suspended", "pending", "legacy"}
		if action.name == "unassign" {
			cases = append(cases, "complete", "provisioned", "stores", "isolated")
		}
		for _, fault := range cases {
			t.Run(action.name+"/"+fault, func(t *testing.T) {
				slug, gateway, manager := action.name+"-"+fault, home, "cowboy"
				if action.name == "release" || action.name == "expected" {
					manager = "operator"
				}
				if fault == "isolated" {
					slug, gateway = "ivy", "isolated-ivy"
				}
				uid := "uid-" + slug
				p.user(uid, slug, gateway, placementRow{"openclaw": placementRow{"managedBy": manager}})
				switch fault {
				case "staged":
					p.assignment("shared-next", uid, slug, "migrating", 2)
				case "quiescing":
					p.check(p.db.Gateways.PatchAssignment(ctx, home, uid, placementRow{"state": "quiescing"}, nil))
				case "surge":
					p.check(p.db.Gateways.PatchAssignment(ctx, home, uid, placementRow{"sharedSurgeForwardRecovery": placementRow{"operationId": "roll-1"}}, nil))
				case "slug":
					p.check(p.db.Gateways.PatchAssignment(ctx, home, uid, placementRow{"slug": "wrong-" + slug}, nil))
				case "suspended":
					p.check(p.db.Users.Patch(ctx, uid, placementRow{"accountLifecycle": placementRow{"status": "suspended"}}, nil))
				case "pending":
					p.operation("op-"+slug, placementRow{"kind": "retire-gateway", "status": "pending", "inputUid": uid, "createdAt": 1, "input": placementRow{"uid": uid}})
				case "legacy":
					p.operation("op-"+slug, placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 1, "input": placementRow{"uid": uid, "fromGatewayId": home, "toGatewayId": "shared-next"}})
					op, err := p.db.Journal.GetOperation(ctx, "op-"+slug)
					p.check(err)
					if op.InputUID != nil || op.Input["uid"] != uid {
						t.Fatal("expected a legacy operation with only input.uid")
					}
				case "complete":
					p.check(p.db.Users.Patch(ctx, uid, placementRow{"openclaw": placementRow{"status": "complete"}}, nil))
				case "provisioned":
					p.check(p.db.Users.Patch(ctx, uid, placementRow{"provisioning": placementRow{"status": "complete"}}, nil))
				case "stores":
					p.check(p.db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: new(home), AssignmentEpoch: new(1), StoreID: "12345678-1234-1234-1234-123456789012", Schema: "agent_fixture", RecordedAt: 1000}))
				}
				before, err := p.db.Users.Get(ctx, uid)
				p.check(err)
				rows, err := p.db.Gateways.ListAssignmentsForUID(ctx, uid)
				p.check(err)
				path := "/users/" + uid + action.route
				preview, plan := p.call(action.method, path+"?dryRun=true", action.body)
				status, body := p.call(action.method, path, action.body)
				after, err := p.db.Users.Get(ctx, uid)
				p.check(err)
				remaining, err := p.db.Gateways.ListAssignmentsForUID(ctx, uid)
				p.check(err)
				if status != 409 || preview != status || plan["reasonCode"] != body["reasonCode"] || before.Revision != after.Revision || !reflect.DeepEqual(rows, remaining) {
					t.Fatalf("expected conflict without a write, preview %d %v got %d %v, selection %v, assignments %v", preview, plan, status, body, after.Gateway, remaining)
				}
			})
		}
	}
}

func TestPostgresAdminPlacementParkRelease(t *testing.T) {
	p := newUserPlacementPort(t)
	ctx := t.Context()
	const uid, home, path = "uid-kim", "shared-home", "/users/uid-kim/placement"
	p.root(home, nil)
	p.user(uid, "kim", home, placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "cowboy"}, "gateway": placementRow{"gatewayProfile": "standard", "controlUiEnabled": true}})
	p.lease(uid, placementRow{"status": "parked", "leaseId": "lease-kim", "generation": 1})
	before, err := p.db.Users.Get(ctx, uid)
	p.check(err)
	seat, err := p.db.Gateways.GetAssignment(ctx, home, uid)
	p.check(err)
	if status, _ := p.call("PATCH", path, parkPlacement, "Authorization", ""); status != 401 {
		t.Fatalf("unauthenticated park returned %d", status)
	}
	status, body := p.call("PATCH", path+"?dryRun=true", parkPlacement)
	preview, err := p.db.Users.Get(ctx, uid)
	p.check(err)
	if status != 200 || body["dryRun"] != true || preview.Revision != before.Revision {
		t.Fatalf("park preview %d %v changed user revision from %s to %s", status, body, before.Revision, preview.Revision)
	}
	if status, body := p.call("PATCH", path, parkPlacement); status != 200 {
		t.Fatalf("park %d %v", status, body)
	}
	held, err := p.db.Users.Get(ctx, uid)
	p.check(err)
	if held.Gateway != nil || held.OpenClaw.ManagedBy != "operator" || len(p.operations(uid, "")) != 0 {
		t.Fatalf("park did not transfer control to operator: %+v", held)
	}
	if status, body := p.call("PATCH", path, `{"managedBy":"cowboy","expectedGatewayId":"shared-home"}`); status != 409 {
		t.Fatalf("stale release skipped a park: %d %v", status, body)
	}
	if status, body := p.call("PATCH", path, releasePlacement); status != 200 {
		t.Fatalf("release %d %v", status, body)
	}
	after, err := p.db.Users.Get(ctx, uid)
	p.check(err)
	rows, err := p.db.Gateways.ListAssignmentsForUID(ctx, uid)
	p.check(err)
	if after.OpenClaw.ManagedBy != "cowboy" || !reflect.DeepEqual(after.Gateway, before.Gateway) || !reflect.DeepEqual(after.ActivationLease, before.ActivationLease) || len(rows) != 1 || !reflect.DeepEqual(rows[0], *seat) {
		t.Fatalf("release failed to restore the held placement: %+v %+v %+v", after.Gateway, after.ActivationLease, rows)
	}
}

func TestPostgresAdminPlacementMissingSelection(t *testing.T) {
	p := newUserPlacementPort(t)
	p.root("shared-home", nil)
	p.root("shared-old", placementRow{"desiredStatus": "retired"})
	p.isolated("isolated-hold", "uid-hold", "hold", nil)
	p.isolated("isolated-owned", "uid-owned", "owned", nil)
	for _, tc := range []struct {
		name, manager, gateway, runtime string
		want                            int
	}{
		{"signup", "operator", "", "", 200},
		{"lost", "operator", "", "complete", 409},
		{"unheld", "cowboy", "shared-home", "complete", 409},
		{"retired", "operator", "shared-old", "complete", 409},
		{"other", "operator", "isolated-owned", "complete", 409},
		{"hold", "operator", "isolated-hold", "complete", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := "uid-" + tc.name
			p.user(uid, tc.name, "", placementRow{"openclaw": placementRow{"managedBy": tc.manager, "status": tc.runtime}})
			if tc.gateway != "" {
				p.assignment(tc.gateway, uid, tc.name, "serving", 4)
			}
			status, body := p.call("PATCH", "/users/"+uid+"/placement", releasePlacement)
			u, err := p.db.Users.Get(t.Context(), uid)
			p.check(err)
			wantManager, wantGateway := tc.manager, ""
			if tc.want == 200 {
				wantManager, wantGateway = "cowboy", tc.gateway
			}
			selected := ""
			if u.Gateway != nil {
				selected = u.Gateway.GatewayID
			}
			if status != tc.want || u.OpenClaw.ManagedBy != wantManager || selected != wantGateway {
				t.Fatalf("release %d %v, manager %s selection %v", status, body, u.OpenClaw.ManagedBy, u.Gateway)
			}
		})
	}
}

func TestPostgresAdminPlacementRollback(t *testing.T) {
	p := newUserPlacementPort(t)
	ctx := t.Context()
	const uid, home, path = "uid-jay", "shared-home", "/users/uid-jay/unassign"
	p.root(home, nil)
	p.user(uid, "jay", home, nil)
	table := p.db.Schema() + ".users"
	_, err := p.db.Pool().Exec(ctx, "ALTER TABLE "+table+" ADD CONSTRAINT keep_selection CHECK (gateway_id IS NOT NULL) NOT VALID")
	p.check(err)
	status, body := p.call("POST", path, "{}", "Idempotency-Key", "fault")
	u, err := p.db.Users.Get(ctx, uid)
	p.check(err)
	seat, err := p.db.Gateways.GetAssignment(ctx, home, uid)
	p.check(err)
	audit, err := p.db.Journal.GetAuditByIdempotencyKey(ctx, "fault:unassign user from gateway")
	p.check(err)
	if status != 500 || u.Gateway == nil || u.Gateway.GatewayID != home || seat == nil || audit["status"] != "failed" || audit["actor"] != "operator" {
		t.Fatalf("failed unassign %d %v, selection %v, assignment %v, audit %v", status, body, u.Gateway, seat, audit)
	}
	_, err = p.db.Pool().Exec(ctx, "ALTER TABLE "+table+" DROP CONSTRAINT keep_selection")
	p.check(err)
	if status, body = p.call("POST", path, "{}"); status != 200 || body["unassignedFrom"] != home {
		t.Fatalf("retry %d %v", status, body)
	}
}
