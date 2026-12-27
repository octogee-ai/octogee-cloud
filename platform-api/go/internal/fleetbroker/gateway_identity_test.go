package fleetbroker

import (
	"context"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestGatewayIdentityAndBoot(t *testing.T) {
	s, b := snapshotFixture()
	deps := FleetDeps{Store: s}
	route := func(body string, status int) map[string]any {
		return asObject(postFleet(t, deps, b, "/builder-identity", body, status)["identity"])
	}
	if id := route("{}", 200); id["reason"] != "not-builder" {
		t.Fatal(id)
	}
	root := s.roots["gw1"]
	u := s.users["u1"]
	root.GatewayClass = "isolated"
	root.OwnerUID, root.BuilderSlug = &u.UID, u.Slug
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: "u1", Generation: 3, LeaseID: "lease"}
	if id := route("{}", 200); id["state"] != "claimed" || id["ownerUid"] != "u1" || id["builderSlug"] != "alice" || id["leaseId"] != "lease" {
		t.Fatal(id)
	}
	native := `{"nativeBoot":true}`
	route(native, 403)
	cluster := "cluster"
	s.fleet["gw1"].Runtime = &cluster
	if id := route(native, 200); id["bootMode"] != "normal" {
		t.Fatal(id)
	}
	delete(s.assignments, "gw1")
	u.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "src"}
	s.assignments["src"] = []platformstate.GatewayAssignment{{GatewayID: "src", UID: "u1", Slug: "alice", Epoch: 3, State: "serving"}}
	s.roots["src"] = &platformstate.GatewayRoot{GatewayID: "src", GatewayClass: "shared"}
	u.ActivationLease = platformstate.UserActivationLease{"leaseId": "lease", "targetGatewayId": "gw1", "generation": 3, "sourceGatewayId": "src", "sourceAssignmentEpoch": 3, "builderSlug": "alice", "status": "provisioning"}
	if id := route(native, 200); id["bootMode"] != "prelaunch" {
		t.Fatal(id)
	}
	u.ActivationLease["sourceAssignmentEpoch"] = 2
	route(native, 403)
	u.ActivationLease["status"] = "activating"
	u.ActivationLease["activationOperationId"] = "builder-activate-gw1-g3"
	if id := route(native, 200); id["activationMigrationId"] != "mig-builder-activate-gw1-g3" {
		t.Fatal(id)
	}
	root.DesiredStatus = "retired"
	if id := route("{}", 200); id["reason"] != "retired" {
		t.Fatal(id)
	}
	b.PodName = "octogee-gateway-unrelated-0"
	route("{}", 403)
}

type migrationStore struct {
	*provisioningStore
	audit map[string]any
	op    *platformstate.OperationRecord
}

func (s *migrationStore) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}
func (s *migrationStore) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}

func (s *migrationStore) GetAudit(context.Context, string) (map[string]any, error) {
	return s.audit, nil
}

func (s *migrationStore) GetOperation(context.Context, string) (*platformstate.OperationRecord, error) {
	return s.op, nil
}

func TestMigrationPermitAndCoach(t *testing.T) {
	m, b := snapshotFixture()
	m.slugs = map[string]*platformstate.PlatformUserRecord{"alice": m.users["u1"]}
	s := &migrationStore{provisioningStore: &provisioningStore{mockFleetStore: m}}
	deps := FleetDeps{Store: s}
	body := `{"gatewayId":"gw1","slug":"alice"}`
	if r := postFleet(t, deps, b, "/uid-for-slug", body, 200); len(r) != 1 || r["uid"] != "u1" {
		t.Fatal(r)
	}
	permit := "/migration/target-import-permit"
	postFleet(t, deps, b, permit, body, 204)
	s.audit = map[string]any{"mutation": map[string]any{"kind": "native-return-target-exclusion"}, "target": map[string]any{"uid": "u1", "targetGatewayId": "gw1"}}
	postFleet(t, deps, b, permit, body, 409)
	postFleet(t, deps, b, "/user-snapshot", `{"uid":"u1"}`, 403)
	s.audit = nil
	m.users["u1"].Fences.Migration = map[string]any{"operationId": "migration"}
	s.op = &platformstate.OperationRecord{Input: map[string]any{"toGatewayId": "gw1"}, SchedulerHandoff: map[string]any{"forwardRecovery": map[string]any{"offlineSourceRecovery": map[string]any{}}}}
	postFleet(t, deps, b, permit, body, 409)
	s.op = nil
	project, channel := "app1", "ch"
	m.projects["alice"][0].Agent = map[string]any{"status": "provisioning"}
	s.channels = []platformstate.WorkspaceChannel{{Scope: platformstate.WorkspaceChannelScope{ProjectSlug: &project}, MattermostChannelID: &channel}}
	coach := "/reconcile-project-coach-membership"
	postFleet(t, deps, b, coach, "{}", 400)
	postFleet(t, deps, b, coach, `{"uid":"u2"}`, 403)
	if out := postFleet(t, deps, b, coach, `{"uid":"u1"}`, 200); out["pendingProjectAgents"].([]any)[0] != "app1" {
		t.Fatal(out)
	}
}

type restoreCoachStore struct{ *anchorFixture }

func (*restoreCoachStore) ListWorkspaceProjects(context.Context, string) ([]platformstate.WorkspaceProject, error) {
	panic("restore request reached membership reconciliation before cutover")
}

func TestFreshRebuildCoachMembership(t *testing.T) {
	const path = "/reconcile-project-coach-membership"
	const body = `{"gatewayId":"gw2","uid":"u1"}`
	for _, kind := range []string{"shared", "isolated"} {
		t.Run(kind, func(t *testing.T) {
			f, b, d, _ := freshFixture(t, kind == "shared")
			d.Store = &restoreCoachStore{f}
			call := func(status int) { t.Helper(); postFleet(t, d, b, path, body, status) }
			call(204)
			postFleet(t, d, b, path, `{"uid":"wrong"}`, 403)
			pod := b.PodUID
			b.PodUID = ""
			call(403)
			b.PodUID = "wrong"
			call(403)
			b.PodUID = pod
			f.assignments["gw2"][0].Epoch++
			call(403)
			f.assignments["gw2"][0].Epoch--
			f.assignments["gw1"][0].State = "serving"
			call(403)
			f.assignments["gw1"][0].State = "quiescing"
			f.operation.RestoreAttempt["attemptId"] = "wrong"
			call(403)
			f.operation.RestoreAttempt["attemptId"] = "a"
			call(204)
			f.users["u1"].Fences.RestoreFence = nil
			call(403)
			if f.patches != 0 {
				t.Fatal("unexpected restore write")
			}
		})
	}
}
