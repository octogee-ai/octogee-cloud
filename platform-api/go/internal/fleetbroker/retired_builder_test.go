package fleetbroker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type retirementStore struct {
	*mockFleetStore
	ops []platformstate.OperationRecord
}

func (s *retirementStore) Transaction(_ context.Context, _ string, f func(FleetBrokerStore) error) error {
	return f(s)
}
func (s *retirementStore) ReadTransaction(_ context.Context, _ string, f func(FleetBrokerStore) error) error {
	return f(s)
}
func (s *retirementStore) ListOperationsForUID(_ context.Context, uid, kind string, statuses []string) (rows []platformstate.OperationRecord, _ error) {
	for _, op := range s.ops {
		if str(op.InputUID) == uid && op.Kind == kind && (len(statuses) == 0 || slices.Contains(statuses, op.Status)) {
			rows = append(rows, op)
		}
	}
	return rows, nil
}

func retainedFixture(legacy bool) (*retirementStore, middleware.BoundTenant) {
	m, b := snapshotFixture()
	s := &retirementStore{mockFleetStore: m}
	b.OwnerUID, b.PodName, b.PodUID = "u1", "octogee-gateway-gw1-vm-123", "123"
	u, root, rt := m.users["u1"], m.roots["gw1"], m.fleet["gw1"]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug = "isolated", &u.UID, u.Slug
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: u.UID, Generation: 3, LeaseID: "lease"}
	rt.Runtime = new("gce-vm")
	rt.VM = map[string]any{"instanceId": "123", "instanceName": "vm", "zone": "z"}
	rt.VMInstance = map[string]any{"ownerUid": u.UID, "builderSlug": *u.Slug}
	u.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-c"}
	delete(m.assignments, "gw1")
	m.assignments["shared-c"] = []platformstate.GatewayAssignment{{GatewayID: "shared-c", UID: u.UID, Slug: *u.Slug, Epoch: 9, State: "serving", Source: "migrate-user", CreatedAt: 41}}
	m.roots["shared-c"] = &platformstate.GatewayRoot{GatewayID: "shared-c", GatewayClass: "shared"}
	u.ActivationLease = platformstate.UserActivationLease{"leaseId": "lease", "targetGatewayId": "gw1", "generation": 3, "sourceGatewayId": "shared-c", "sourceAssignmentEpoch": 9, "builderSlug": "alice", "status": "activating", "activationOperationId": "builder-activate-gw1-g3"}
	move := func(id, from, to string, start, epoch int64) platformstate.OperationRecord {
		input := map[string]any{"uid": u.UID, "userSlug": *u.Slug, "fromGatewayId": from, "toGatewayId": to, "source": builderLeaseSource}
		handoff := map[string]any{"uid": u.UID, "slug": *u.Slug, "migrationId": fmt.Sprintf("mig-%s:scheduler:1:claim:%d", id, start), "fromGatewayId": from, "toGatewayId": to, "forwardRecovery": map[string]any{"phase": "source-flushed", "sourceEpoch": epoch}}
		return platformstate.OperationRecord{ID: id, Kind: "migrate-user", InputUID: &u.UID, GatewayID: &to, Status: "succeeded", Input: input, StartedAt: &start, CutoverCommittedAt: new(start + 1), CompletedAt: new(start + 2), SchedulerHandoff: handoff, SchedulerHandoffReleased: new(!legacy), Output: map[string]any{}}
	}
	a := move("builder-activate-gw1-g2", "shared-x", "gw1", 10, 5)
	delete(a.SchedulerHandoff, "forwardRecovery")
	a.SchedulerHandoff["builderAcknowledgment"] = map[string]any{"migrationId": "mig-" + a.ID, "uid": u.UID, "slug": *u.Slug, "targetPodUid": b.PodName, "sourceGatewayId": "shared-x", "gatewayId": "gw1", "sourceEpoch": 5, "claimStartedAt": 10, "transferAttemptId": "attempt", "systemConfigCommit": strings.Repeat("a", 40)}
	r := move("builder-return-gw1-g2", "gw1", "shared-a", 20, 6)
	r.Output["nativeSourcePark"] = map[string]any{"parked": "suspended"}
	if legacy {
		u.Home.HomeDisk = map[string]any{"id": "789", "source": "disk"}
		u.Fences.PendingNativeSchedulerRetirement = map[string]any{"uid": u.UID, "slug": *u.Slug, "sourceGatewayId": "gw1", "sharedGatewayId": "shared-a", "returnOperationId": r.ID, "migrationId": r.SchedulerHandoff["migrationId"], "cutoverCommittedAt": 21, "completedAt": 21, "instanceId": "123", "zone": "z", "instanceName": "vm", "homeDiskId": "789", "homeDiskSource": "disk"}
	} else {
		a.Output["sharedMoveVersion"], a.Output["targetPodUid"] = "1", b.PodName
		r.Output["sharedMoveVersion"], r.Output["sourcePodUid"] = "1", b.PodName
	}
	rebuild := move("rebuild", "shared-a", "shared-b", 30, 7)
	rebuild.Input["durableRebuild"], rebuild.Input["plannedSharedRestore"], rebuild.Input["expectedSourceEpoch"] = true, map[string]any{"targetPodUid": "target"}, 7
	delete(rebuild.SchedulerHandoff, "forwardRecovery")
	next := move("builder-activate-gw1-g3", "shared-c", "gw1", 50, 9)
	next.Status, next.StartedAt, next.CompletedAt, next.CutoverCommittedAt, next.SchedulerHandoff = "pending", nil, nil, nil, nil
	s.ops = []platformstate.OperationRecord{a, r, rebuild, move("move", "shared-b", "shared-c", 40, 8), next}
	return s, b
}

func TestCompletedBuilderTarget(t *testing.T) {
	const prior = "mig-builder-activate-gw1-g2"
	const returned = "mig-builder-return-gw1-g2"
	check := func(t *testing.T, s *retirementStore, b middleware.BoundTenant, terminal string, want bool) {
		t.Helper()
		body := fmt.Sprintf(`{"nativeBoot":true,"completedTargetMigrationId":%q}`, terminal)
		id := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
		if id["bootMode"] != "prelaunch" || want && id["retiredTargetMigrationId"] != terminal || !want && id["retiredTargetMigrationId"] != nil {
			t.Fatalf("unexpected identity %v", id)
		}
	}
	for _, legacy := range []bool{false, true} {
		s, b := retainedFixture(legacy)
		check(t, s, b, prior, true)
		check(t, s, b, returned, true)
		check(t, s, b, "mig-builder-activate-gw1-g3", false)
		check(t, s, b, "mig-builder-activate-gw1-g1", false)
		check(t, s, b, "mig-builder-return-gw1-g1", false)
		check(t, s, b, "mig-builder-return-gw1-g3", false)
		check(t, s, b, "mig-builder-return-other-g2", false)
		s.users["u1"].ActivationLease = nil
		s.ops[4] = platformstate.OperationRecord{ID: "prewarm", InputUID: &b.OwnerUID, GatewayID: &b.GatewayID, Kind: "prewarm-gateway", Status: "running", Input: map[string]any{"uid": b.OwnerUID, "generation": 3}, Output: map[string]any{"prewarmState": "booting", "release": 1, "sourceGatewayId": "shared-c", "sourceAssignmentEpoch": 9, "previousInstanceId": "123"}}
		check(t, s, b, prior, true)
		check(t, s, b, returned, true)
		s.ops[4].Output["previousInstanceId"] = "other"
		check(t, s, b, prior, false)
		check(t, s, b, returned, false)
	}
	for name, change := range map[string]func(*retirementStore){
		"return id in activation ack": func(s *retirementStore) {
			asObject(s.ops[0].SchedulerHandoff["builderAcknowledgment"])["migrationId"] = returned
		},
		"different return operation": func(s *retirementStore) { s.ops[1].ID = "builder-return-gw1-g1" },
		"mismatched home":            func(s *retirementStore) { s.users["u1"].Home.HomeDisk["id"] = "999" },
		"activation owner": func(s *retirementStore) {
			asObject(s.ops[0].SchedulerHandoff["builderAcknowledgment"])["uid"] = "other"
		},
		"activation pod": func(s *retirementStore) {
			asObject(s.ops[0].SchedulerHandoff["builderAcknowledgment"])["targetPodUid"] = "other"
		},
		"uncommitted return": func(s *retirementStore) { s.ops[1].CutoverCommittedAt = nil },
		"superseded return":  func(s *retirementStore) { s.ops[1].SupersededBy = map[string]any{"id": "other"} },
		"missing park":       func(s *retirementStore) { s.ops[1].Output = nil },
		"wrong return fence": func(s *retirementStore) {
			s.users["u1"].Fences.PendingNativeSchedulerRetirement["returnOperationId"] = "other"
		},
		"ambiguous release":   func(s *retirementStore) { s.ops[1].SchedulerHandoffReleased = new(true) },
		"wrong restore epoch": func(s *retirementStore) { s.ops[2].Input["expectedSourceEpoch"] = 8 },
		"shared gap":          func(s *retirementStore) { s.ops = s.ops[:3] },
		"shared fork":         func(s *retirementStore) { s.ops = append(s.ops, s.ops[3]) },
		"active move":         func(s *retirementStore) { s.ops[4].Status = "running" },
		"stale serving epoch": func(s *retirementStore) {
			s.users["u1"].ActivationLease["sourceAssignmentEpoch"] = 10
			s.assignments["shared-c"][0].Epoch = 10
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, b := retainedFixture(true)
			change(s)
			check(t, s, b, prior, false)
			check(t, s, b, returned, false)
		})
	}
	s, b := retainedFixture(false)
	s.ops[1].Output["sourcePodUid"] = "another"
	check(t, s, b, prior, false)
	check(t, s, b, returned, false)
}

func TestCompletedBuilderTargetAfterPlannedSharedRestore(t *testing.T) {
	const prior = "mig-builder-activate-gw1-g2"
	const returned = "mig-builder-return-gw1-g2"
	check := func(t *testing.T, s *retirementStore, b middleware.BoundTenant, terminal string, want bool) {
		t.Helper()
		body := fmt.Sprintf(`{"nativeBoot":true,"completedTargetMigrationId":%q}`, terminal)
		id := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
		if id["bootMode"] != "prelaunch" || want && id["retiredTargetMigrationId"] != terminal || !want && id["retiredTargetMigrationId"] != nil {
			t.Fatalf("unexpected identity %v", id)
		}
	}
	fixture := func(legacy bool) (*retirementStore, middleware.BoundTenant) {
		s, b := retainedFixture(legacy)
		u := s.users["u1"]
		rebuild := s.ops[2]
		rebuild.CutoverCommittedAt = new(int64(35))
		rebuild.CompletedAt = new(int64(36))
		rebuild.RestoreAttempt = map[string]any{
			"operationId":        rebuild.ID,
			"uid":                u.UID,
			"slug":               *u.Slug,
			"gatewayId":          "shared-b",
			"fromGatewayId":      "shared-a",
			"assignmentEpoch":    8,
			"phase":              "acknowledged",
			"dispatchedAt":       31,
			"acknowledgedAt":     35,
			"freshRuntimeStores": true,
		}
		next := s.ops[4]
		next.Input["fromGatewayId"] = "shared-b"
		s.ops = []platformstate.OperationRecord{s.ops[0], s.ops[1], rebuild, next}
		u.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-b"}
		delete(s.assignments, "shared-c")
		s.assignments["shared-b"] = []platformstate.GatewayAssignment{{GatewayID: "shared-b", UID: u.UID, Slug: *u.Slug, Epoch: 8, State: "serving", Source: "migrate-user", CreatedAt: 31, UpdatedAt: 35}}
		s.roots["shared-b"] = &platformstate.GatewayRoot{GatewayID: "shared-b", GatewayClass: "shared"}
		u.ActivationLease["sourceGatewayId"] = "shared-b"
		u.ActivationLease["sourceAssignmentEpoch"] = 8
		return s, b
	}
	for _, legacy := range []bool{false, true} {
		s, b := fixture(legacy)
		check(t, s, b, prior, true)
		check(t, s, b, returned, true)
	}
	for name, change := range map[string]func(*retirementStore){
		"missing restoreAttempt":    func(s *retirementStore) { s.ops[2].RestoreAttempt = nil },
		"unacknowledged restore":    func(s *retirementStore) { s.ops[2].RestoreAttempt["phase"] = "dispatched" },
		"mismatched dispatchedAt":   func(s *retirementStore) { s.ops[2].RestoreAttempt["dispatchedAt"] = 32 },
		"mismatched acknowledgedAt": func(s *retirementStore) { s.ops[2].RestoreAttempt["acknowledgedAt"] = 34 },
		"dispatched after cutover": func(s *retirementStore) {
			s.ops[2].RestoreAttempt["dispatchedAt"] = 36
			s.assignments["shared-b"][0].CreatedAt = 36
		},
		"mismatched restore operation": func(s *retirementStore) { s.ops[2].RestoreAttempt["operationId"] = "other" },
		"mismatched restore gateway":   func(s *retirementStore) { s.ops[2].RestoreAttempt["gatewayId"] = "shared-c" },
		"mismatched restore epoch":     func(s *retirementStore) { s.ops[2].RestoreAttempt["assignmentEpoch"] = 9 },
		"mismatched restore uid":       func(s *retirementStore) { s.ops[2].RestoreAttempt["uid"] = "other" },
		"mismatched restore slug":      func(s *retirementStore) { s.ops[2].RestoreAttempt["slug"] = "bob" },
		"freshRuntimeStores false":     func(s *retirementStore) { s.ops[2].RestoreAttempt["freshRuntimeStores"] = false },
	} {
		t.Run(name, func(t *testing.T) {
			s, b := fixture(true)
			change(s)
			check(t, s, b, prior, false)
			check(t, s, b, returned, false)
		})
	}
}

func TestCompletedBuilderTargetDuringProvisioningLease(t *testing.T) {
	const prior = "mig-builder-activate-gw1-g2"
	const returned = "mig-builder-return-gw1-g2"
	check := func(t *testing.T, s *retirementStore, b middleware.BoundTenant, terminal string, want bool) {
		t.Helper()
		body := fmt.Sprintf(`{"nativeBoot":true,"completedTargetMigrationId":%q}`, terminal)
		id := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
		if id["bootMode"] != "prelaunch" || want && id["retiredTargetMigrationId"] != terminal || !want && id["retiredTargetMigrationId"] != nil {
			t.Fatalf("unexpected identity %v", id)
		}
	}
	fixture := func(legacy bool) (*retirementStore, middleware.BoundTenant) {
		s, b := retainedFixture(legacy)
		s.ops = s.ops[:4]
		s.users["u1"].ActivationLease = platformstate.UserActivationLease{
			"leaseId":               "lease",
			"targetGatewayId":       "gw1",
			"generation":            3,
			"sourceGatewayId":       "shared-c",
			"sourceAssignmentEpoch": 9,
			"builderSlug":           "alice",
			"status":                "provisioning",
		}
		return s, b
	}
	for _, legacy := range []bool{false, true} {
		s, b := fixture(legacy)
		check(t, s, b, prior, true)
		check(t, s, b, returned, true)
	}
	for name, change := range map[string]func(*retirementStore){
		"activating without pending op": func(s *retirementStore) {
			s.users["u1"].ActivationLease["status"] = "activating"
			s.users["u1"].ActivationLease["activationOperationId"] = "builder-activate-gw1-g3"
		},
		"activatingAt set": func(s *retirementStore) {
			s.users["u1"].ActivationLease["activatingAt"] = 50
			s.users["u1"].ActivationLease["activationOperationId"] = "builder-activate-gw1-g3"
		},
		"activationOperationId set": func(s *retirementStore) {
			s.users["u1"].ActivationLease["activationOperationId"] = "builder-activate-gw1-g3"
		},
		"nil builderSlug allowed": func(s *retirementStore) {
			delete(s.users["u1"].ActivationLease, "builderSlug")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, b := fixture(true)
			change(s)
			want := name == "nil builderSlug allowed"
			check(t, s, b, prior, want)
			check(t, s, b, returned, want)
		})
	}
}

func TestRolledBackBuilderTarget(t *testing.T) {
	const prior = "mig-builder-activate-gw1-g2"
	check := func(t *testing.T, s *retirementStore, b middleware.BoundTenant, field, terminal string, want bool) {
		t.Helper()
		body := fmt.Sprintf(`{"nativeBoot":true,%q:%q}`, field, terminal)
		id := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
		if id["bootMode"] != "prelaunch" || want && id["retiredTargetMigrationId"] != terminal || !want && id["retiredTargetMigrationId"] != nil {
			t.Fatalf("unexpected identity for %s=%s: %v", field, terminal, id)
		}
	}
	fixture := func(withSharedMoves bool) (*retirementStore, middleware.BoundTenant) {
		s, b := retainedFixture(false)
		u := s.users["u1"]
		actStart, actDone := int64(10), int64(25)
		act := platformstate.OperationRecord{
			ID:                       "builder-activate-gw1-g2",
			Kind:                     "migrate-user",
			InputUID:                 &u.UID,
			GatewayID:                new("gw1"),
			Status:                   "failed",
			RolledBack:               new(true),
			StartedAt:                &actStart,
			CompletedAt:              &actDone,
			SchedulerHandoffReleased: new(true),
			Input:                    map[string]any{"uid": u.UID, "userSlug": *u.Slug, "fromGatewayId": "shared-a", "toGatewayId": "gw1", "source": builderLeaseSource},
			Steps:                    []any{map[string]any{"name": "rollback:unmount-target", "status": "done"}},
			Output:                   map[string]any{"sharedMoveVersion": "1", "targetPodUid": b.PodName},
		}
		if !withSharedMoves {
			u.Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"}
			delete(s.assignments, "shared-c")
			s.assignments["shared-a"] = []platformstate.GatewayAssignment{{GatewayID: "shared-a", UID: u.UID, Slug: *u.Slug, Epoch: 7, State: "serving", Source: "provisioning", CreatedAt: 5}}
			s.roots["shared-a"] = &platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared"}
			u.ActivationLease["sourceGatewayId"] = "shared-a"
			u.ActivationLease["sourceAssignmentEpoch"] = 7
			next := s.ops[4]
			next.Input["fromGatewayId"] = "shared-a"
			s.ops = []platformstate.OperationRecord{act, next}
			return s, b
		}
		// Keep rebuild (shared-a -> shared-b, epoch 7 -> 8, start 30) and move (shared-b -> shared-c, epoch 8 -> 9, start 40) + pending g3.
		s.ops[2].Input["expectedSourceEpoch"] = 7
		s.ops[3].SchedulerHandoff["forwardRecovery"] = map[string]any{"phase": "source-flushed", "sourceEpoch": 8}
		s.ops = []platformstate.OperationRecord{act, s.ops[2], s.ops[3], s.ops[4]}
		return s, b
	}
	for _, withMoves := range []bool{false, true} {
		s, b := fixture(withMoves)
		check(t, s, b, "rolledBackTargetMigrationId", prior, true)
		check(t, s, b, "completedTargetMigrationId", prior, false)
		check(t, s, b, "rolledBackTargetMigrationId", "mig-builder-return-gw1-g2", false)
		check(t, s, b, "rolledBackTargetMigrationId", "mig-builder-activate-gw1-g3", false)
	}
	for name, change := range map[string]func(*retirementStore){
		"missing rollback unmount step": func(s *retirementStore) { s.ops[0].Steps = nil },
		"rolledBack false":              func(s *retirementStore) { s.ops[0].RolledBack = new(false) },
		"cutover committed":             func(s *retirementStore) { s.ops[0].CutoverCommittedAt = new(int64(20)) },
		"handoff not released":          func(s *retirementStore) { s.ops[0].SchedulerHandoffReleased = new(false) },
		"target pod mismatch":           func(s *retirementStore) { s.ops[0].Output["targetPodUid"] = "other-pod" },
		"epoch gap after rollback":      func(s *retirementStore) { s.ops[1].Input["expectedSourceEpoch"] = 6 },
		"fromGateway mismatch":          func(s *retirementStore) { s.ops[0].Input["fromGatewayId"] = "shared-other" },
		"move during rollback window":   func(s *retirementStore) { s.ops[1].CutoverCommittedAt = new(int64(15)) },
	} {
		t.Run(name, func(t *testing.T) {
			s, b := fixture(true)
			change(s)
			check(t, s, b, "rolledBackTargetMigrationId", prior, false)
		})
	}
}

func TestCompletedRebuiltTarget(t *testing.T) {
	type row = map[string]any
	terminal := "mig-rebuild-" + strings.Repeat("a", 64)
	for _, change := range []string{"valid", "wrong receipt", "rollback", "old generation", "other VM", "other pod", "changed disk", "not promoted", "missing ACK", "wrong rebuild epoch", "wrong input epoch", "return epoch",
		"no release", "stale rebuild release", "missing return release", "stale return release", "return not released", "rebuild not released",
		"current lease", "retired home", "pending retirement", "early dispatch", "late dispatch", "same instance", "wrong fresh store VM", "wrong promotion disk", "wrong candidate disk", "wrong checkpoint", "shared gap", "pending started", "extra cutover", "changed scope", "no return", "failed return"} {
		t.Run(change, func(t *testing.T) {
			s, b := retainedFixture(false)
			a, ret := &s.ops[0], &s.ops[1]
			u, rt := s.users[b.OwnerUID], s.fleet[b.GatewayID]
			// The rebuild promoted g1. A later cancelled request consumed g2.
			a.ID = strings.TrimPrefix(terminal, "mig-")
			a.Input = row{"source": "operator-durable-rebuild", "durableRebuild": true, "fromGatewayId": "former", "toGatewayId": "gw1",
				"uid": u.UID, "userSlug": "alice", "sourceInstanceId": "122", "targetInstanceId": "123", "expectedSourceEpoch": 5}
			a.Output = row{"rebuildVersion": "1", "phase": "complete"}
			a.SchedulerHandoff = row{"migrationId": terminal, "uid": u.UID, "slug": "alice", "fromGatewayId": "former", "toGatewayId": "gw1", "stageAfterCutover": true}
			a.SchedulerHandoffReleasedAt = a.CompletedAt
			disk := row{"id": "89", "source": "projects/test/zones/z/disks/home"}
			u.Home.HomeDisk = disk
			rt.VMHome = row{"checkpointAcknowledgedAt": 21, "lastCheckpoint": row{"instanceId": "123"},
				"durableRebuildCandidate": row{"phase": "promoted", "uid": u.UID, "instanceId": "123", "sourceGatewayId": "former", "sourceAssignmentEpoch": 5, "home": disk}}
			a.RestoreAttempt = row{"operationId": a.ID, "phase": "acknowledged", "uid": u.UID, "slug": "alice", "gatewayId": "gw1", "fromGatewayId": "former", "assignmentEpoch": 6,
				"acknowledgedAt": 11, "dispatchedAt": 10, "freshRuntimeStores": true, "freshRuntimeStoreReceipt": row{"podUid": "123"},
				"rebuildActivationScope":      row{"status": "active", "leaseId": "previous", "generation": 1, "targetGatewayId": "former"},
				"durableRebuildHomePromotion": row{"sourceInstanceId": "122", "targetInstanceId": "123", "targetHome": disk}}
			ret.ID = "builder-return-gw1-g1"
			ret.SchedulerHandoff["migrationId"] = "mig-" + ret.ID + ":scheduler:1:claim:20"
			ret.SchedulerHandoffReleasedAt = ret.CompletedAt
			ret.Output["returnInstance"] = "123"
			request, field := terminal, "completedTargetMigrationId"
			switch change {
			case "wrong receipt":
				request = "mig-rebuild-" + strings.Repeat("b", 64)
			case "rollback":
				field = "rolledBackTargetMigrationId"
			case "old generation":
				asObject(a.RestoreAttempt["rebuildActivationScope"])["generation"] = 3
				ret.ID = "builder-return-gw1-g3"
				ret.SchedulerHandoff["migrationId"] = "mig-" + ret.ID + ":scheduler:1:claim:20"
			case "other VM":
				ret.Output["returnInstance"] = "999"
			case "other pod":
				ret.Output["sourcePodUid"] = "other"
			case "changed disk":
				u.Home.HomeDisk = row{"id": "99", "source": "other"}
			case "not promoted":
				asObject(rt.VMHome["durableRebuildCandidate"])["phase"] = "unknown"
			case "missing ACK":
				delete(a.RestoreAttempt, "acknowledgedAt")
			case "wrong rebuild epoch":
				a.RestoreAttempt["assignmentEpoch"] = 7
			case "wrong input epoch":
				a.Input["expectedSourceEpoch"] = 4
			case "return epoch":
				asObject(ret.SchedulerHandoff["forwardRecovery"])["sourceEpoch"] = 7
			case "no release":
				a.SchedulerHandoffReleasedAt = nil
			case "stale rebuild release":
				a.SchedulerHandoffReleasedAt = new(*a.CompletedAt - 1)
			case "missing return release":
				ret.SchedulerHandoffReleasedAt = nil
			case "stale return release":
				ret.SchedulerHandoffReleasedAt = new(*ret.CompletedAt - 1)
			case "current lease":
				asObject(a.RestoreAttempt["rebuildActivationScope"])["leaseId"] = u.ActivationLease["leaseId"]
			case "retired home":
				rt.VMHome["durableRebuildRetiredHome"] = row{}
			case "pending retirement":
				u.Fences.PendingNativeSchedulerRetirement = row{}
			case "early dispatch":
				a.RestoreAttempt["dispatchedAt"] = *a.StartedAt - 1
			case "late dispatch":
				a.RestoreAttempt["dispatchedAt"] = *a.CutoverCommittedAt + 1
			case "same instance":
				a.Input["sourceInstanceId"] = b.PodUID
				asObject(a.RestoreAttempt["durableRebuildHomePromotion"])["sourceInstanceId"] = b.PodUID
			case "wrong fresh store VM":
				asObject(a.RestoreAttempt["freshRuntimeStoreReceipt"])["podUid"] = "999"
			case "wrong promotion disk":
				asObject(a.RestoreAttempt["durableRebuildHomePromotion"])["targetHome"] = row{"id": "99", "source": disk["source"]}
			case "wrong candidate disk":
				asObject(rt.VMHome["durableRebuildCandidate"])["home"] = row{"id": "99", "source": disk["source"]}
			case "rebuild not released":
				a.SchedulerHandoffReleased = new(false)
			case "return not released":
				ret.SchedulerHandoffReleased = new(false)
			case "wrong checkpoint":
				rt.VMHome["checkpointAcknowledgedAt"] = 20
			case "shared gap":
				s.ops = append(s.ops[:2], s.ops[3:]...)
			case "pending started":
				s.ops[4].StartedAt = new(int64(50))
			case "extra cutover":
				// A conflicting return committed between promotion and the recorded return.
				extra := platformstate.OperationRecord{
					ID: "intervening", Kind: "migrate-user", Status: "succeeded", InputUID: &u.UID, GatewayID: new("shared-other"),
					Input:     row{"source": builderLeaseSource, "uid": u.UID, "userSlug": *u.Slug, "fromGatewayId": "gw1", "toGatewayId": "shared-other"},
					StartedAt: new(int64(14)), CutoverCommittedAt: new(int64(15)), CompletedAt: new(int64(16)),
					SchedulerHandoff: row{"migrationId": "mig-intervening:scheduler:1:claim:14", "uid": u.UID, "slug": *u.Slug,
						"fromGatewayId": "gw1", "toGatewayId": "shared-other", "forwardRecovery": row{"phase": "source-flushed", "sourceEpoch": 6}},
					SchedulerHandoffReleased: new(true), SchedulerHandoffReleasedAt: new(int64(16)),
					Output: row{"sharedMoveVersion": "1", "sourcePodUid": b.PodName, "returnInstance": b.PodUID, "nativeSourcePark": row{"parked": "suspended"}},
				}
				s.ops = append(s.ops, extra)
			case "changed scope":
				asObject(a.RestoreAttempt["rebuildActivationScope"])["targetGatewayId"] = "elsewhere"
			case "no return":
				s.ops = append(s.ops[:1], s.ops[2:]...)
			case "failed return":
				ret.Status = "failed"
			}
			body := fmt.Sprintf(`{"nativeBoot":true,"durableRebuildHeld":true,%q:%q}`, field, request)
			id := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
			if change == "valid" {
				if id["bootMode"] != "prelaunch" || id["retiredTargetMigrationId"] != terminal {
					t.Fatalf("did not retire prior rebuild: %+v", id)
				}
				// Independently omit each required field from otherwise valid evidence.
				for group, fields := range map[string]row{
					"input": a.Input, "output": a.Output, "handoff": a.SchedulerHandoff, "restore": a.RestoreAttempt,
					"scope":      asObject(a.RestoreAttempt["rebuildActivationScope"]),
					"promotion":  asObject(a.RestoreAttempt["durableRebuildHomePromotion"]),
					"candidate":  asObject(rt.VMHome["durableRebuildCandidate"]),
					"checkpoint": asObject(rt.VMHome["lastCheckpoint"]), "return": ret.Output,
				} {
					for key, original := range fields {
						t.Run(group+"/"+key, func(t *testing.T) {
							delete(fields, key)
							defer func() { fields[key] = original }()
							got := asObject(postFleet(t, FleetDeps{Store: s}, b, "/builder-identity", body, 200)["identity"])
							if got["retiredTargetMigrationId"] != nil {
								t.Fatalf("retired without %s.%s", group, key)
							}
						})
					}
				}
			} else if id["retiredTargetMigrationId"] != nil {
				t.Fatalf("retired despite %s", change)
			}
		})
	}
}
