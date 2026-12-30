package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestGatewayTelemetry(t *testing.T) {
	id := "shared-green"
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running"}
	rt := platformstate.FleetRegistryRecord{GatewayID: id, Heartbeat: map[string]any{"lastHeartbeatAt": float64(1), "version": "1234-build", "mountedCustomers": []any{"alice"}, "status": "ready"}}
	for _, tc := range []struct {
		desired, want string
		at            int64
	}{{"running", "ready", 2}, {"running", "unreachable", 180002}, {"paused", "paused", 180002}, {"retired", "retired", 3}} {
		root.DesiredStatus = tc.desired
		status, tag, _, mounts := gatewayTelemetry(root, rt, tc.at)
		if status != tc.want || tag != "1234-build" || len(mounts) != 1 {
			t.Fatal(tc, status, tag, mounts)
		}
	}
}

func setCurrentVMSleep(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, intent placementRow) {
	root.OwnerUID, root.BuilderSlug = new("uid"), new("alex")
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: "uid", LeaseID: "lease", Generation: 1}
	rt.WakeAssignment, rt.IdleAssignmentCurrent = "fixture", true
	rt.VM["instanceId"] = "42"
	maps.Copy(intent, placementRow{"uid": "uid", "slug": "alex", "leaseId": "lease", "generation": 1, "instanceId": "42", "assignmentEpoch": 1, "assignedAt": 1})
	rt.VMHome["idleSleep"] = intent
}

func TestIdleSleepEnrollment(t *testing.T) {
	root := platformstate.GatewayRoot{GatewayID: "builder", GatewayClass: "isolated", DesiredStatus: "running"}
	rt := &platformstate.FleetRegistryRecord{Runtime: new("gce-vm"), VM: placementRow{}, VMHome: placementRow{"idleActivityAt": int64(9000)}}
	ss := gatewaySleepView(root, rt, nil)
	if ss == nil || ss.SleepState != "awake" || ss.LastActivityAt != 9000 || ss.SleepDriver != "gce-suspend" {
		t.Fatal("missing active driver before the first sleep", ss)
	}
	setCurrentVMSleep(&root, rt, placementRow{"epoch": int64(10000), "wakeRequestedAt": int64(99000)})
	if ss = gatewaySleepView(root, rt, nil); ss == nil || ss.SleepState != "waking" || ss.LastStateChangeAt != 99000 {
		t.Fatal("old sleep time used for waking transition", ss)
	}
	setCurrentVMSleep(&root, rt, placementRow{"epoch": int64(120000), "eventFromMs": int64(10000), "wakeRequestedAt": int64(99000)})
	if ss = gatewaySleepView(root, rt, nil); ss == nil || ss.LastStateChangeAt != 99000 || ss.SleepEpoch != 120000 {
		t.Fatal("controller clock displaced wake time", ss)
	}
	root.DesiredStatus = "paused"
	if gatewaySleepView(root, rt, nil) != nil {
		t.Fatal("operator pause projected as an idle sleep")
	}
}

func TestResumedBuilderReadiness(t *testing.T) {
	const now = int64(1797899508000)
	root := platformstate.GatewayRoot{GatewayID: "builder", GatewayClass: "isolated", DesiredStatus: "running"}
	for _, tc := range []struct {
		name, power, want           string
		start, heartbeat, coachBoot any
	}{
		{"idle suspended", "SUSPENDED", "sleeping", now - 300000, now - 77000, nil},
		{"still suspended", "SUSPENDED", "booting", now - 300000, now - 77000, nil},
		{"power not yet observed", "", "booting", now - 14000, now - 1000, nil},
		{"guest provisioning", "PROVISIONING", "booting", now - 14000, now - 1000, nil},
		{"guest staging", "STAGING", "booting", now - 14000, now - 1000, nil},
		{"guest repairing", "REPAIRING", "booting", now - 14000, now - 1000, nil},
		{"running at wake boundary", "RUNNING", "ready", now - 14000, now - 14000, nil},
		{"heartbeat predates resume", "RUNNING", "booting", now - 14000, now - 77000, nil},
		{"missing heartbeat time", "RUNNING", "booting", now - 14000, nil, nil},
		{"missing boot time", "RUNNING", "booting", nil, now - 1000, nil},
		{"first fresh heartbeat", "RUNNING", "ready", now - 14000, now - 1000, nil},
		{"Coach still connecting", "RUNNING", "booting", now - 14000, now - 1000, 0},
		{"Coach from previous boot", "RUNNING", "booting", now - 14000, now - 1000, now - 600000},
		{"Coach confirmed this boot", "RUNNING", "ready", now - 14000, now - 1000, now - 14000},
		{"heartbeat expired", "RUNNING", "unreachable", now - 400000, now - 300000, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := root
			rt := platformstate.FleetRegistryRecord{GatewayID: root.GatewayID, Runtime: new("gce-vm"),
				VM: placementRow{"startedAt": tc.start}, VMInstance: placementRow{"replicas": 1},
				Heartbeat: placementRow{"status": "ready", "startedAt": now - 600000, "lastHeartbeatAt": tc.heartbeat, "mountedCustomers": []any{"alex"}}}
			if tc.power != "" {
				rt.VM["status"] = tc.power
			}
			if tc.want == "sleeping" {
				rt.VMHome = placementRow{}
				setCurrentVMSleep(&root, &rt, placementRow{"epoch": now - 77000})
				fleet := fleetSnapshot{roots: []platformstate.GatewayRoot{root}, runtimes: map[string]*platformstate.FleetRegistryRecord{root.GatewayID: &rt}}
				wire, err := json.Marshal(fleet.gatewayViews())
				if err != nil || !strings.Contains(string(wire), `"state":"sleeping"`) || !strings.Contains(string(wire), `"driver":"gce-suspend"`) {
					t.Fatalf("fleet policy cannot distinguish sleeping from unavailable: %s %v", wire, err)
				}
			}
			if tc.coachBoot != nil {
				rt.WakeAssignment = "fixture"
				rt.Heartbeat["coachAssignment"] = "fixture"
				rt.Heartbeat["coachObservedAt"] = tc.heartbeat
				rt.Heartbeat["coachReadyForBoot"] = tc.coachBoot
			}
			summary := placementRow{}
			enrichGatewaySummary(summary, root, rt, nil, nil, now)
			snapshot := placementSnapshot{roots: []platformstate.GatewayRoot{root}, runtimes: []platformstate.FleetRegistryRecord{rt}, now: time.UnixMilli(now)}
			view, err := snapshot.view()
			if err != nil {
				t.Fatal(err)
			}
			placement := view["gateways"].([]placementRow)[0]
			if summary["status"] != tc.want || placement["status"] != tc.want {
				t.Fatalf("gateway status %v, placement %v, want %s", summary["status"], placement["status"], tc.want)
			}
		})
	}
}

func TestReadinessWhileParkIsUnsettled(t *testing.T) {
	const now = int64(1797899508000)
	root := platformstate.GatewayRoot{GatewayID: "builder", GatewayClass: "isolated", DesiredStatus: "running"}
	for _, tc := range []struct {
		name, want string
		home       placementRow
	}{
		// The guest can already be suspended while its last recorded state,
		// heartbeat and Coach receipt still describe the previous boot.
		{"resumed before the park settled", "booting", placementRow{"parkRequestedAt": now - 60000, "checkpointRequestedAt": now - 60000}},
		{"park cancelled before suspension", "ready", placementRow{}},
		{"checkpoint held for a move", "ready", placementRow{"parkRequestedAt": now - 60000, "checkpointRequestedAt": now - 60000, "returnOperationId": "move"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := platformstate.FleetRegistryRecord{GatewayID: root.GatewayID, Runtime: new("gce-vm"), WakeAssignment: "fixture", VMHome: tc.home,
				VM: placementRow{"status": "RUNNING", "startedAt": now - 600000}, VMInstance: placementRow{"replicas": 1},
				Heartbeat: placementRow{"status": "ready", "lastHeartbeatAt": now - 77000, "coachObservedAt": now - 77000, "coachAssignment": "fixture", "coachReadyForBoot": now - 600000}}
			summary := placementRow{}
			enrichGatewaySummary(summary, root, rt, nil, nil, now)
			snapshot := placementSnapshot{roots: []platformstate.GatewayRoot{root}, runtimes: []platformstate.FleetRegistryRecord{rt}, now: time.UnixMilli(now)}
			view, err := snapshot.view()
			if err != nil {
				t.Fatal(err)
			}
			placement := view["gateways"].([]placementRow)[0]
			if summary["status"] != tc.want || placement["status"] != tc.want {
				t.Fatalf("gateway status %v, placement %v, want %s", summary["status"], placement["status"], tc.want)
			}
		})
	}
}

type placementRow = map[string]any

type placementFixture struct {
	t      *testing.T
	db     *platformstate.Store
	now    int64
	sizing func(context.Context, string) (string, error)
}

func (f *placementFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *placementFixture) root(id string, overrides placementRow) {
	f.t.Helper()
	root := placementRow{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
	maps.Copy(root, overrides)
	f.check(f.db.Gateways.CreateRoot(f.t.Context(), root))
}

func (f *placementFixture) isolated(id, uid, slug string, overrides placementRow) {
	f.t.Helper()
	root := placementRow{"gatewayClass": "isolated", "imageProfile": "isolated", "profile": "isolated", "sizingTier": "s", "ownerUid": uid, "builderSlug": slug, "allocation": placementRow{"leaseId": "lease-" + slug, "generation": 1, "claimedByUid": uid}}
	maps.Copy(root, overrides)
	f.root(id, root)
}

func (f *placementFixture) runtime(id string, heartbeat placementRow, helm placementRow) {
	f.t.Helper()
	if helm == nil {
		helm = placementRow{}
	}
	f.check(f.db.FleetRegistry.Create(f.t.Context(), placementRow{"gatewayId": id, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": helm, "lastError": placementRow{}, "heartbeat": heartbeat}))
}

func (f *placementFixture) ready(mounted ...string) placementRow {
	if mounted == nil {
		mounted = []string{}
	}
	return placementRow{"status": "ready", "lastHeartbeatAt": f.now - 1000, "startedAt": 1, "version": "abc1234", "mountedCustomers": mounted}
}

func (f *placementFixture) user(uid, name, gatewayID string, patch placementRow) {
	f.t.Helper()
	ctx := f.t.Context()
	f.check(f.db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: name, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	f.check(f.db.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: uid, Name: name, Email: name + "@example.com", CreatedAt: 1000}))
	if gatewayID != "" {
		f.assignment(gatewayID, uid, name, "serving", 1)
		f.mirror(uid, gatewayID)
	}
	if patch != nil {
		f.check(f.db.Users.Patch(ctx, uid, patch, nil))
	}
}

func (f *placementFixture) mirror(uid, gatewayID string) {
	f.t.Helper()
	f.check(f.db.Users.Patch(f.t.Context(), uid, placementRow{"gateway": placementRow{"gatewayId": gatewayID, "gatewayAssignedAt": 1000}}, nil))
}

func (f *placementFixture) lease(uid string, lease placementRow) {
	f.t.Helper()
	f.check(f.db.Users.SetActivationLease(f.t.Context(), uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
}

func (f *placementFixture) assignment(gatewayID, uid, slug, state string, epoch int) {
	f.t.Helper()
	f.check(f.db.Gateways.CreateAssignment(f.t.Context(), platformstate.GatewayAssignment{GatewayID: gatewayID, UID: uid, Slug: slug, Source: "onboarding", State: state, Epoch: epoch, CreatedAt: 1, UpdatedAt: 1}))
}

func (f *placementFixture) operation(id string, op placementRow) {
	f.t.Helper()
	row := placementRow{"id": id, "createdBy": "fixture", "input": placementRow{}, "steps": []any{}}
	maps.Copy(row, op)
	f.check(f.db.Journal.CreateOperation(f.t.Context(), row))
}

func (f *placementFixture) release(id string, release int, imageTag string) {
	f.t.Helper()
	payload := placementRow{"imageRepository": "registry.example/gateway", "imageTag": imageTag}
	f.check(f.db.Gateways.CreateInitialRelease(f.t.Context(), platformstate.GatewayRelease{GatewayID: id, Release: release, CreatedAt: 1, CreatedBy: "fixture", PayloadHash: "hash-" + imageTag, Payload: payload}))
}

func (f *placementFixture) get() placementRow {
	f.t.Helper()
	server := NewServer(ServerDeps{Store: f.db, ReadSizingKey: f.sizing, Now: func() time.Time { return time.UnixMilli(f.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(f.t.Context())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/admin/placement", nil)
	req.Header.Set("Authorization", "Bearer operator")
	server.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		f.t.Fatal(w.Code, w.Body.String())
	}
	var body placementRow
	f.check(json.Unmarshal(w.Body.Bytes(), &body))
	return body
}

func placementItems(body placementRow, field string) []placementRow {
	raw, _ := body[field].([]any)
	out := make([]placementRow, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.(placementRow))
	}
	return out
}

func placementByID(items []placementRow, field, id string) placementRow {
	for _, item := range items {
		if item[field] == id {
			return item
		}
	}
	return nil
}

func placementWarnings(body placementRow, code string) []placementRow {
	var out []placementRow
	for _, warning := range placementItems(body, "warnings") {
		if warning["code"] == code {
			out = append(out, warning)
		}
	}
	return out
}

func expectPlacement(t *testing.T, got, want placementRow) {
	t.Helper()
	for key, value := range want {
		if !reflect.DeepEqual(got[key], value) {
			t.Fatalf("%s = %#v, want %#v in %v", key, got[key], value, got)
		}
	}
}

func TestPostgresPlacementView(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := platformstate.NewPool(t.Context(), settings, "admin-placement-view")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	run := func(name string, body func(*testing.T, *placementFixture)) {
		t.Run(name, func(t *testing.T) {
			body(t, newPlacementFixture(t, pool))
		})
	}

	run("derives the shared pool from shared-class roots, not the orchestrator config", func(t *testing.T, f *placementFixture) {
		f.root("shared-1", nil)
		f.root("shared-0", placementRow{"desiredStatus": "paused"})
		f.root("shared-a", placementRow{"desiredStatus": "draining"})
		f.isolated("walter", "uid-walter", "walter", nil)
		body := f.get()
		if want := (placementRow{"defaultGatewayId": "shared-1", "sharedGatewayIds": []any{"shared-1", "shared-0", "shared-a"}}); !reflect.DeepEqual(body["config"], want) {
			t.Fatal(body["config"])
		}
		if warnings := placementWarnings(body, "default-gateway-missing"); len(warnings) != 0 {
			t.Fatal(warnings)
		}
	})

	run("warns when no shared gateway anchors default placement", func(t *testing.T, f *placementFixture) {
		f.isolated("gw-user", "uid-owner", "owner", nil)
		body := f.get()
		if want := (placementRow{"defaultGatewayId": nil, "sharedGatewayIds": []any{}}); !reflect.DeepEqual(body["config"], want) {
			t.Fatal(body["config"])
		}
		if got := placementWarnings(body, "default-gateway-missing"); !reflect.DeepEqual(got, []placementRow{{"code": "default-gateway-missing", "severity": "error", "message": "No default gateway is configured"}}) {
			t.Fatal(got)
		}
		expectPlacement(t, placementByID(placementItems(body, "gateways"), "gatewayId", "gw-user"), placementRow{"assignableAsDefault": false, "defaultTarget": false})
	})

	run("names users by id and name", func(t *testing.T, f *placementFixture) {
		f.root("shared-a", nil)
		f.user("uid-ada", "ada", "shared-a", nil)
		body := f.get()
		user := placementItems(body, "users")[0]
		expectPlacement(t, user, placementRow{"id": "uid-ada", "name": "ada", "username": "ada", "email": "ada@example.com", "assignedGatewayId": "shared-a"})
		if _, ok := user["uid"]; ok {
			t.Fatal(user)
		}
		if _, ok := body["config"].(placementRow)["sharedGatewayAutoscaling"]; ok {
			t.Fatal(body["config"])
		}
		expectPlacement(t, placementItems(body, "gateways")[0], placementRow{"gatewayId": "shared-a", "gatewayClass": "shared"})
	})

	run("a held assignment preserves custody without selecting a gateway", func(t *testing.T, f *placementFixture) {
		f.root("shared-a", nil)
		f.user("uid-ada", "ada", "", placementRow{"openclaw": placementRow{"managedBy": "operator"}})
		f.assignment("shared-a", "uid-ada", "ada", "serving", 5)
		body := f.get()
		if gateways := placementItems(body, "gateways"); len(gateways) != 1 || gateways[0]["gatewayId"] != "shared-a" {
			t.Fatal(gateways)
		}
		expectPlacement(t, placementItems(body, "users")[0], placementRow{
			"assignedGatewayId": nil, "policyTargetGatewayId": "", "rosterRevisionId": "shared-a", "rosterEpoch": float64(5), "driftState": "healthy",
		})
	})

	run("reports each gateway's observed status", func(t *testing.T, f *placementFixture) {
		f.root("shared-ready", nil)
		f.runtime("shared-ready", f.ready(), nil)
		f.root("shared-stale", nil)
		f.runtime("shared-stale", placementRow{"status": "ready", "lastHeartbeatAt": f.now - 181_000}, nil)
		f.isolated("parked-s-1", "uid-parked", "parked", placementRow{"desiredStatus": "paused"})
		f.runtime("parked-s-1", placementRow{"status": "ready", "lastHeartbeatAt": f.now - 8*60_000}, nil)
		f.isolated("resumed-s-1", "uid-resumed", "resumed", nil)
		f.runtime("resumed-s-1", placementRow{"status": "ready", "lastHeartbeatAt": f.now - 60_000}, placementRow{"replicas": 0})
		f.isolated("fresh-s-1", "uid-fresh", "fresh", nil)
		f.runtime("fresh-s-1", placementRow{"status": "booting", "lastHeartbeatAt": f.now - 5_000}, placementRow{"replicas": 1})
		body := f.get()
		status := map[string]any{}
		for _, gateway := range placementItems(body, "gateways") {
			status[gateway["gatewayId"].(string)] = gateway["status"]
		}
		if want := (map[string]any{"shared-ready": "ready", "shared-stale": "unreachable", "parked-s-1": "paused", "resumed-s-1": "booting", "fresh-s-1": "booting"}); !reflect.DeepEqual(status, want) {
			t.Fatal(status)
		}
		gateways := placementItems(body, "gateways")
		expectPlacement(t, placementByID(gateways, "gatewayId", "shared-stale"), placementRow{"assignableAsDefault": false})
		expectPlacement(t, placementByID(gateways, "gatewayId", "shared-ready"), placementRow{"assignableAsDefault": true, "imageTag": "abc1234"})
	})

	run("reads telemetry from the gateway's runtime", func(t *testing.T, f *placementFixture) {
		f.root("shared-default", nil)
		f.runtime("shared-default", placementRow{"status": "ready", "mountedCustomers": []string{"alice"}, "version": "1234567", "lastHeartbeatAt": f.now, "openclawVersion": "OpenClaw 2026.7.1 (2ddb9a9)"}, placementRow{"imageRepository": "registry.example/gateway", "imageTag": "1234567"})
		f.user("uid-alice", "alice", "shared-default", nil)
		body := f.get()
		if warnings := placementWarnings(body, "default-gateway-missing"); len(warnings) != 0 {
			t.Fatal(warnings)
		}
		expectPlacement(t, placementItems(body, "users")[0], placementRow{"id": "uid-alice", "assignedGatewayId": "shared-default", "mountedGatewayId": "shared-default", "driftState": "healthy"})
		expectPlacement(t, placementItems(body, "gateways")[0], placementRow{"openclawVersion": "2026.7.1", "imageTag": "1234567", "assignedCount": float64(1), "mountedCount": float64(1), "driftCount": float64(0), "defaultTarget": true})
	})

	run("labels in-flight operations with the user slug and uid", func(t *testing.T, f *placementFixture) {
		f.root("shared-default", nil)
		f.user("uid-alice", "alice", "shared-default", nil)
		f.operation("operation-opaque-id", placementRow{"kind": "migrate-user", "status": "pending", "inputUid": "uid-alice", "createdAt": 1000, "input": placementRow{"toGatewayId": "shared-default"}})
		body := f.get()
		want := placementRow{"code": "migration-in-flight", "severity": "info", "uid": "uid-alice", "slug": "alice", "operationId": "operation-opaque-id", "message": "migrate-user alice (uid-alice) is pending"}
		if got := placementWarnings(body, "migration-in-flight"); !reflect.DeepEqual(got, []placementRow{want}) {
			t.Fatal(got)
		}
		user := placementItems(body, "users")[0]
		expectPlacement(t, user, placementRow{"driftState": "in-flight"})
		expectPlacement(t, user["latestOperation"].(placementRow), placementRow{"id": "operation-opaque-id", "kind": "migrate-user", "status": "pending", "inputUid": "uid-alice", "input": placementRow{"toGatewayId": "shared-default"}})
		gateway := placementItems(body, "gateways")[0]
		expectPlacement(t, gateway["lastOperation"].(placementRow), placementRow{"id": "operation-opaque-id"})
		if !reflect.DeepEqual(gateway["warnings"], []any{want}) {
			t.Fatal(gateway["warnings"])
		}
	})

	run("excludes non-interactive accounts and reports pending deletions", func(t *testing.T, f *placementFixture) {
		f.root("shared-default", nil)
		f.user("uid-active", "active-user", "shared-default", nil)
		f.user("uid-scheduled", "scheduled-user", "shared-default", placementRow{"accountLifecycle": placementRow{"status": "deletion_scheduled", "eraseAfter": 1_800_000_000_000}})
		f.user("uid-erasing", "erasing-user", "shared-default", placementRow{"accountLifecycle": placementRow{"status": "erasing"}})
		f.user("uid-suspended", "suspended-user", "shared-default", placementRow{"accountLifecycle": placementRow{"status": "suspended"}})
		f.operation("erase-operation", placementRow{"kind": "erase-user", "status": "pending", "inputUid": "uid-scheduled", "createdAt": 1000})
		body := f.get()
		if users := placementItems(body, "users"); len(users) != 1 || users[0]["id"] != "uid-active" {
			t.Fatal(users)
		}
		want := []placementRow{
			{"code": "account-deletion-pending", "severity": "info", "uid": "uid-erasing", "slug": "erasing-user", "message": "erasing-user (uid-erasing) was left erasing by a stopped cloud teardown; retry its deprovision-user operation"},
			{"code": "account-deletion-pending", "severity": "info", "uid": "uid-scheduled", "slug": "scheduled-user", "operationId": "erase-operation", "expiresAt": float64(1_800_000_000_000), "message": "scheduled-user (uid-scheduled) is scheduled for deletion"},
		}
		if got := placementWarnings(body, "account-deletion-pending"); !reflect.DeepEqual(got, want) {
			t.Fatal(got)
		}
	})

	run("surfaces the roster state and epoch from the assignment", func(t *testing.T, f *placementFixture) {
		f.root("shared-default", nil)
		f.user("uid-a", "alice", "", nil)
		f.assignment("shared-default", "uid-a", "alice", "quiescing", 5)
		f.mirror("uid-a", "shared-default")
		f.user("uid-b", "bob", "", nil)
		users := placementItems(f.get(), "users")
		expectPlacement(t, placementByID(users, "id", "uid-a"), placementRow{"rosterState": "quiescing", "rosterRevisionId": "shared-default", "rosterEpoch": float64(5)})
		expectPlacement(t, placementByID(users, "id", "uid-b"), placementRow{"assignedGatewayId": nil, "rosterState": nil, "rosterRevisionId": nil, "rosterEpoch": nil})
	})

	quiesced := func(f *placementFixture, status string) placementRow {
		f.root("shared-a", nil)
		f.runtime("shared-a", f.ready("kai"), nil)
		f.user("uid-kai", "kai", "", nil)
		f.assignment("shared-a", "uid-kai", "kai", "quiescing", 3)
		f.mirror("uid-kai", "shared-a")
		f.operation("op-move", placementRow{"kind": "migrate-user", "status": status, "createdAt": 1000, "input": placementRow{"uid": "uid-kai", "fromGatewayId": "shared-a", "toGatewayId": "kai-s-1"}})
		return f.get()
	}

	run("reports a user whose assignment still quiesces after their move ended as not serving", func(t *testing.T, f *placementFixture) {
		body := quiesced(f, "failed")
		user := placementItems(body, "users")[0]
		expectPlacement(t, user, placementRow{"driftState": "not-serving", "rosterState": "quiescing"})
		if want := []any{placementRow{"code": "not-serving", "severity": "error", "uid": "uid-kai", "slug": "kai", "gatewayId": "shared-a", "message": "kai is quiescing on shared-a with no move in flight, so its agent does not answer"}}; !reflect.DeepEqual(user["warnings"], want) {
			t.Fatal(user["warnings"])
		}
		expectPlacement(t, body["driftSummary"].(placementRow), placementRow{"healthy": float64(0), "not-serving": float64(1)})
	})

	run("reports a user who quiesces under a running move as in flight", func(t *testing.T, f *placementFixture) {
		expectPlacement(t, placementItems(quiesced(f, "running"), "users")[0], placementRow{"driftState": "in-flight", "rosterState": "quiescing"})
	})

	run("projects draining gateway counts from durable assignments", func(t *testing.T, f *placementFixture) {
		f.root("shared-a", nil)
		f.root("shared-c", placementRow{"desiredStatus": "draining"})
		f.runtime("shared-a", f.ready(), nil)
		f.runtime("shared-c", f.ready("alice"), nil)
		f.user("uid-alice", "alice", "", nil)
		f.assignment("shared-c", "uid-alice", "alice", "serving", 7)
		body := f.get()
		expectPlacement(t, placementByID(placementItems(body, "gateways"), "gatewayId", "shared-c"), placementRow{"assignedCount": float64(1), "mountedCount": float64(1)})
		expectPlacement(t, placementItems(body, "users")[0], placementRow{"assignedGatewayId": "shared-c", "mountedGatewayId": "shared-c", "rosterRevisionId": "shared-c", "rosterState": "serving", "rosterEpoch": float64(7)})
	})

	disposable := func(f *placementFixture) {
		f.root("shared-blue", nil)
		f.runtime("shared-blue", f.ready(), nil)
		f.isolated("walter-blue", "uid-fixture", "fixture", nil)
		f.runtime("walter-blue", f.ready("fixture"), nil)
		f.user("uid-fixture", "fixture", "walter-blue", nil)
		f.lease("uid-fixture", placementRow{"leaseId": "lease-fixture", "generation": 1, "status": "active", "targetGatewayId": "walter-blue", "builderSlug": "fixture", "requestedAt": 1000, "activeAt": 2000})
	}

	run("does not report pointer drift for an active disposable isolated runtime", func(t *testing.T, f *placementFixture) {
		disposable(f)
		body := f.get()
		user := placementItems(body, "users")[0]
		expectPlacement(t, user, placementRow{"id": "uid-fixture", "assignedGatewayId": "walter-blue", "mountedGatewayId": "walter-blue", "policyTargetGatewayId": "walter-blue", "driftState": "healthy", "warnings": []any{}})
		expectPlacement(t, body["driftSummary"].(placementRow), placementRow{"healthy": float64(1), "pointer-drift": float64(0)})
	})

	run("targets the shared default when the product grants no sizing", func(t *testing.T, f *placementFixture) {
		disposable(f)
		f.sizing = func(context.Context, string) (string, error) { return "", nil }
		expectPlacement(t, placementItems(f.get(), "users")[0], placementRow{"policyTargetGatewayId": "shared-blue", "driftState": "pointer-drift"})
	})

	run("treats an assignment on a non-primary shared pool member as authoritative", func(t *testing.T, f *placementFixture) {
		f.root("shared-blue", nil)
		f.root("shared-green", nil)
		f.runtime("shared-blue", f.ready(), nil)
		f.runtime("shared-green", f.ready("bob"), nil)
		f.user("uid-bob", "bob", "shared-green", nil)
		expectPlacement(t, placementItems(f.get(), "users")[0], placementRow{"policyTargetGatewayId": "shared-green", "assignedGatewayId": "shared-green", "mountedGatewayId": "shared-green", "driftState": "healthy"})
	})

	run("targets the shared default when a stale owner-runtime assignment has no live lease", func(t *testing.T, f *placementFixture) {
		f.root("shared-blue", nil)
		f.runtime("shared-blue", f.ready(), nil)
		f.isolated("stale-user", "uid-stale", "stale", nil)
		f.runtime("stale-user", f.ready("stale"), nil)
		f.user("uid-stale", "stale", "stale-user", nil)
		body := f.get()
		user := placementItems(body, "users")[0]
		expectPlacement(t, user, placementRow{"id": "uid-stale", "policyTargetGatewayId": "shared-blue", "assignedGatewayId": "stale-user", "driftState": "pointer-drift"})
		if want := []any{placementRow{"code": "pointer-drift", "severity": "warning", "uid": "uid-stale", "slug": "stale", "gatewayId": "stale-user", "message": "stale is assigned to stale-user but policy targets shared-blue"}}; !reflect.DeepEqual(user["warnings"], want) {
			t.Fatal(user["warnings"])
		}
		for _, id := range []string{"shared-blue", "stale-user"} {
			expectPlacement(t, placementByID(placementItems(body, "gateways"), "gatewayId", id), placementRow{"driftCount": float64(1)})
		}
	})

	run("targets the isolated gateway an operator moved the user to", func(t *testing.T, f *placementFixture) {
		f.root("shared-blue", nil)
		f.runtime("shared-blue", f.ready(), nil)
		f.isolated("rio-s-1", "uid-rio", "rio", nil)
		f.runtime("rio-s-1", f.ready("rio"), nil)
		f.user("uid-rio", "rio", "rio-s-1", placementRow{"openclaw": placementRow{"managedBy": "operator"}})
		expectPlacement(t, placementItems(f.get(), "users")[0], placementRow{"id": "uid-rio", "policyTargetGatewayId": "rio-s-1", "assignedGatewayId": "rio-s-1", "mountedGatewayId": "rio-s-1", "driftState": "healthy", "warnings": []any{}})
	})

	run("names each shared gateway that is not on the build the platform runs", func(t *testing.T, f *placementFixture) {
		f.root("shared-a", nil)
		f.root("shared-b", nil)
		f.release("shared-a", 1, "abc1234@sha256:aaaa")
		f.release("shared-b", 1, "def5678@sha256:dddd")
		f.check(f.db.ControllerState.PutPlatformRelease(f.t.Context(), platformstate.PlatformReleaseRecord{SchemaVersion: 1, PayloadHash: "hash-abc1234@sha256:aaaa", ImageTag: "abc1234@sha256:aaaa", WrittenAt: 1}))
		want := []placementRow{{"code": "shared-gateway-behind-platform-build", "severity": "warning", "gatewayId": "shared-b", "message": "shared-b runs build def5678; the platform runs abc1234"}}
		if got := placementWarnings(f.get(), "shared-gateway-behind-platform-build"); !reflect.DeepEqual(got, want) {
			t.Fatal(got)
		}
	})

	run("reports the build a shared gateway runs, not the one queued for it, and names a gateway that runs none yet", func(t *testing.T, f *placementFixture) {
		f.root("shared-rolling", placementRow{"latestRelease": 2, "desiredRelease": 2, "liveRelease": 1})
		f.root("shared-new", placementRow{"liveRelease": nil})
		f.release("shared-rolling", 1, "def5678@sha256:dddd")
		f.release("shared-rolling", 2, "abc1234@sha256:aaaa")
		f.release("shared-new", 1, "abc1234@sha256:aaaa")
		f.check(f.db.ControllerState.PutPlatformRelease(f.t.Context(), platformstate.PlatformReleaseRecord{SchemaVersion: 1, PayloadHash: "hash-abc1234@sha256:aaaa", ImageTag: "abc1234@sha256:aaaa", WrittenAt: 1}))
		want := []placementRow{
			{"code": "shared-gateway-behind-platform-build", "severity": "warning", "gatewayId": "shared-new", "message": "shared-new runs no build yet; the platform runs abc1234"},
			{"code": "shared-gateway-behind-platform-build", "severity": "warning", "gatewayId": "shared-rolling", "message": "shared-rolling runs build def5678; the platform runs abc1234"},
		}
		if got := placementWarnings(f.get(), "shared-gateway-behind-platform-build"); !reflect.DeepEqual(got, want) {
			t.Fatal(got)
		}
	})
}

func newPlacementFixture(t *testing.T, pool *pgxpool.Pool) *placementFixture {
	t.Helper()
	ctx := t.Context()
	schema := fmt.Sprintf("admin_placement_%d", time.Now().UnixNano())
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "admin-placement-fixture"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return &placementFixture{t: t, db: platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema}), now: 1_795_006_800_000}
}

func TestMixedHeartbeatWriters(t *testing.T) {
	rt := platformstate.FleetRegistryRecord{
		Runtime: new("gce-vm"), WakeAssignment: "boot-a",
		VM: placementRow{"status": "RUNNING", "startedAt": float64(3000)},
		Heartbeat: placementRow{"status": "ready", "coachAssignment": "boot-a", "coachReadyForBoot": float64(0),
			"coachObservedAt": float64(3100), "lastHeartbeatAt": float64(3100)},
	}
	if !waitingForVMHeartbeat(&rt) {
		t.Fatal("accepted unconfirmed Coach")
	}
	// A legacy writer updates only the ordinary heartbeat fields.
	rt.Heartbeat["lastHeartbeatAt"] = float64(3200)
	if !waitingForVMHeartbeat(&rt) {
		t.Fatal("ordinary heartbeat cleared pending Coach")
	}
	rt.Heartbeat["lastHeartbeatAt"] = float64(3300)
	rt.Heartbeat["coachObservedAt"] = float64(3300)
	rt.Heartbeat["coachReadyForBoot"] = float64(3000)
	if waitingForVMHeartbeat(&rt) {
		t.Fatal("fresh confirmation did not release gate")
	}
	rt.Heartbeat["coachReadyForBoot"] = float64(0)
	rt.Heartbeat["lastHeartbeatAt"] = float64(4500)
	rt.WakeAssignment = "boot-b"
	rt.VM["startedAt"] = float64(4000)
	if waitingForVMHeartbeat(&rt) {
		t.Fatal("legacy boot inherited a pending receipt from another boot")
	}
}
