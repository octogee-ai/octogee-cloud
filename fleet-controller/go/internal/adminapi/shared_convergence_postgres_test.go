package adminapi

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type drainPrewarmCase int

const (
	noPrewarm drainPrewarmCase = iota
	rolledBackRetry
	stalledBeforeStart
)

func TestPostgresSharedDrainWithRequestedLease(t *testing.T) {
	testRequestedLeaseDrain(t, noPrewarm)
}

func TestPostgresSharedDrainWithStalledPrewarmAfterRollback(t *testing.T) {
	testRequestedLeaseDrain(t, rolledBackRetry)
}

func TestPostgresSharedDrainWithUnstartedPrewarm(t *testing.T) {
	testRequestedLeaseDrain(t, stalledBeforeStart)
}

func testRequestedLeaseDrain(t *testing.T, scenario drainPrewarmCase) {
	t.Helper()
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	const uid, slug, from, to = "req-owner", "mara", "shared-old", "shared-new"
	f.root(from, placementRow{"desiredStatus": "draining"})
	f.root(to, nil)
	f.runtime(to, f.ready(), nil)
	f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
	f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}, "provisioning": placementRow{"status": "complete"}})
	epoch := 4
	a := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: from, Epoch: epoch, Source: "migrate-user", State: "serving", CreatedAt: 1000, UpdatedAt: 1000}
	f.check(f.db.Gateways.CreateAssignment(ctx, a))
	f.mirror(uid, from)
	f.check(f.db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &a.GatewayID, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-123456789099", Schema: "agent_req_fixture", RecordedAt: 1000}))
	f.lease(uid, placementRow{
		"status":                "requested",
		"leaseId":               "wake-lease",
		"generation":            2,
		"sourceGatewayId":       from,
		"sourceAssignmentEpoch": epoch,
		"targetGatewayId":       nil,
		"entitlementTier":       "builder-m",
		"sizingTier":            "m",
	})

	move := SharedDrainMove(a, to, 0)
	move.Pair = ""

	// Non-drain placement must stay blocked on a requested lease.
	nonDrain := move
	nonDrain.Drain = false
	if _, err := nonDrain.Enqueue(ctx, f.db, f.now, true); err == nil {
		t.Fatal("non-drain placement should reject requested lease")
	}

	// Requested lease with targetGatewayId already set must stay blocked even on drain.
	f.check(f.db.Users.SetActivationLease(ctx, uid, placementRow{"status": "requested", "leaseId": "wake-lease", "generation": 2, "sourceGatewayId": from, "sourceAssignmentEpoch": epoch, "targetGatewayId": "builder-mara"}, platformstate.ActivationLeaseFence{}))
	if _, err := move.Enqueue(ctx, f.db, f.now, true); err == nil {
		t.Fatal("drain should reject requested lease with targetGatewayId set")
	}

	// Targetless requested lease on draining source is admitted.
	f.check(f.db.Users.SetActivationLease(ctx, uid, placementRow{"status": "requested", "leaseId": "wake-lease", "generation": 2, "sourceGatewayId": from, "sourceAssignmentEpoch": epoch, "targetGatewayId": nil, "entitlementTier": "builder-m", "sizingTier": "m"}, platformstate.ActivationLeaseFence{}))
	var verify func()
	if scenario != noPrewarm {
		verify = prepareStalledPrewarm(t, f, a, &move, scenario == rolledBackRetry)
	}
	for _, dry := range []bool{true, false} {
		if _, err := move.Enqueue(ctx, f.db, f.now, dry); err != nil {
			t.Fatalf("drain enqueue (dry=%v) failed: %v", dry, err)
		}
	}

	if verify != nil {
		verify()
	}
	f.cutOver(move, a)

	after, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	if after.Gateway == nil || after.Gateway.GatewayID != to {
		t.Fatalf("expected user gateway %s after cutover, got %#v", to, after.Gateway)
	}
	if after.ActivationLease["status"] != "requested" || after.ActivationLease["sourceGatewayId"] != to || after.ActivationLease["sourceAssignmentEpoch"] != float64(epoch+1) || after.ActivationLease["targetGatewayId"] != nil || after.ActivationLease["leaseId"] != "wake-lease" {
		t.Fatalf("expected requested lease rebound to (%s, %d), got %#v", to, epoch+1, after.ActivationLease)
	}
}

// cutOver runs an admitted drain through its committed change of assignment.
func (f *placementFixture) cutOver(move PlacementMove, a platformstate.GatewayAssignment) {
	f.t.Helper()
	ctx := f.t.Context()
	op, err := f.db.Journal.GetOperation(ctx, move.ID)
	f.check(err)
	state, err := migration.ReadMove(ctx, f.db, *op)
	f.check(err)
	in := state.Request
	in.ClaimStartedAt = f.now + 1
	f.check(f.db.Journal.PatchOperation(ctx, op.ID, placementRow{"status": "running", "startedAt": in.ClaimStartedAt, "schedulerHandoff": placementRow{"migrationId": in.MigrationID, "scheduleTransfer": true}, "output": placementRow{"sharedMoveVersion": "1"}}, nil))
	f.check(f.db.Users.SetFence(ctx, a.UID, "migration", placementRow{"operationId": op.ID, "state": "moving"}, "absent"))
	f.check(f.db.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, placementRow{"state": "quiescing", "updatedByOperationId": op.ID}, &platformstate.GatewayAssignmentFence{Epoch: &a.Epoch}))
	f.check(f.db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: a.UID, MigrationID: in.MigrationID, Slug: a.Slug, SourceGatewayID: a.GatewayID, TargetGatewayID: move.To, SnapshotAt: f.now + 2, Records: []any{}, Skipped: []any{}}))
	for _, mode := range []string{"keys", "pre", "final"} {
		taskID := platformstate.MigrationTransferTaskID(in.MigrationID, mode)
		owner := "controller-test"
		expires := f.now + 60000
		task := platformstate.MigrationTransferTask{
			ID: taskID, Kind: "gateway-rsync-transfer", Mode: mode, MigrationID: in.MigrationID,
			Slug: a.Slug, SourceGatewayID: a.GatewayID, TargetGatewayID: move.To, Status: "running",
			Attempt: 1, AttemptID: "a1", LeaseOwner: &owner,
			LeasePod:       &platformstate.MigrationTransferLeasePod{Name: "controller", UID: "controller-uid"},
			LeaseExpiresAt: &expires, CreatedAt: f.now + 1, UpdatedAt: f.now + 1, StartedAt: f.now + 1,
		}
		f.check(f.db.MigrationTasks.Claim(ctx, task, "", true))
		f.check(f.db.MigrationTasks.Finish(ctx, taskID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "a1", LeaseOwner: owner}, f.now+2, nil))
	}
	op, err = f.db.Journal.GetOperation(ctx, move.ID)
	f.check(err)
	f.check(migration.CommitSharedCutover(ctx, f.db, in, f.now+3, op.Revision))
}

func TestPostgresPreCutoverRolledBackActivation(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	const uid, slug, from, to, guest = "rb-owner", "cleo", "shared-src", "shared-dst", "builder-cleo"
	const actID = "builder-activate-" + guest + "-g2"
	f.root(from, placementRow{"desiredStatus": "draining"})
	f.root(to, nil)
	f.runtime(to, f.ready(), nil)
	f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
	f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}, "provisioning": placementRow{"status": "complete"}})
	epoch := 4
	a := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: from, Epoch: epoch, Source: "migrate-user", State: "serving", CreatedAt: 1000, UpdatedAt: 1000}
	f.check(f.db.Gateways.CreateAssignment(ctx, a))
	f.mirror(uid, from)
	f.check(f.db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &a.GatewayID, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-123456789088", Schema: "agent_rb_fixture", RecordedAt: 1000}))

	// Isolated root exists in desiredStatus="retired", with no FleetRegistry entry.
	f.isolated(guest, uid, slug, placementRow{"desiredStatus": "retired"})
	f.check(f.db.FleetRegistry.Delete(ctx, guest))

	expiry := f.now + (24 * time.Hour).Milliseconds() + 1000
	f.operation(actID, placementRow{
		"expireAt": expiry, "kind": "migrate-user", "status": "failed",
		"inputUid": uid, "gatewayId": guest, "createdAt": 1500, "completedAt": 2000,
		"rolledBack": true, "schedulerHandoff": placementRow{"uid": uid}, "schedulerHandoffReleased": true,
		"input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": guest, "source": leaseSource},
	})
	lease := placementRow{
		"status":                "failed",
		"leaseId":               "rb-lease",
		"generation":            2,
		"sourceGatewayId":       from,
		"sourceAssignmentEpoch": epoch,
		"targetGatewayId":       guest,
		"activationOperationId": actID,
		"failedAt":              2500,
	}
	f.lease(uid, lease)

	u, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	// Automatic drain accepts pre-cutover rolled-back activation with retired isolated root.
	ok, err := migration.ConfirmedSupersededActivation(ctx, f.db, *u, a, f.now)
	f.check(err)
	if !ok {
		t.Fatal("expected ConfirmedSupersededActivation to accept pre-cutover rolled-back activation with retired root")
	}

	// Negative checks on lease fields.
	for k, v := range (placementRow{"sourceGatewayId": "shared-other", "failedAt": int64(999), "failedAtFuture": f.now + 1, "pendingDemand": placementRow{}, "activeAt": int64(100)}) {
		mut := maps.Clone(u.ActivationLease)
		if k == "failedAtFuture" {
			mut["failedAt"] = v
		} else {
			mut[k] = v
		}
		tmp := *u
		tmp.ActivationLease = mut
		got, e := migration.ConfirmedSupersededActivation(ctx, f.db, tmp, a, f.now)
		f.check(e)
		if got {
			t.Fatalf("accepted invalid lease mutation %s=%v", k, v)
		}
	}

	// Negative check: unreleased scheduler handoff must be rejected.
	f.check(f.db.Journal.PatchOperation(ctx, actID, placementRow{"schedulerHandoffReleased": false}, nil))
	if got, e := migration.ConfirmedSupersededActivation(ctx, f.db, *u, a, f.now); e != nil || got {
		t.Fatalf("accepted unreleased scheduler handoff: got=%v err=%v", got, e)
	}
	f.check(f.db.Journal.PatchOperation(ctx, actID, placementRow{"schedulerHandoffReleased": true}, nil))

	// Negative check: non-retired isolated root must be rejected.
	f.check(f.db.Gateways.PatchRoot(ctx, guest, placementRow{"desiredStatus": "running"}, nil))
	if got, e := migration.ConfirmedSupersededActivation(ctx, f.db, *u, a, f.now); e != nil || got {
		t.Fatalf("accepted running isolated root: got=%v err=%v", got, e)
	}
	f.check(f.db.Gateways.PatchRoot(ctx, guest, placementRow{"desiredStatus": "retired"}, nil))

	// Negative check: live FleetRegistry record must be rejected.
	f.runtime(guest, f.ready(), nil)
	if got, e := migration.ConfirmedSupersededActivation(ctx, f.db, *u, a, f.now); e != nil || got {
		t.Fatalf("accepted live FleetRegistry entry: got=%v err=%v", got, e)
	}
	f.check(f.db.FleetRegistry.Delete(ctx, guest))

	// Automatic Shared drain enqueues, reads, and plans cleanly.
	move := SharedDrainMove(a, to, 0)
	move.Pair = ""
	for _, dry := range []bool{true, false} {
		if _, err := move.Enqueue(ctx, f.db, f.now, dry); err != nil {
			var held *HTTPRefusalError
			if errors.As(err, &held) {
				t.Fatalf("drain enqueue held unexpectedly (dry=%v): %v", dry, held.Body)
			}
			t.Fatalf("drain enqueue failed (dry=%v): %v", dry, err)
		}
	}
	drainOp, err := f.db.Journal.GetOperation(ctx, move.ID)
	f.check(err)
	if _, err := migration.ReadMove(ctx, f.db, *drainOp); err != nil {
		t.Fatalf("ReadMove rejected automatic drain after pre-cutover rollback: %v", err)
	}

	// Operator Shared->Shared move works on BOTH draining and running sources, and with managedBy=operator.
	f.check(f.db.Users.Patch(ctx, uid, placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}}, nil))
	opUser, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	if got, e := migration.ConfirmedSupersededActivation(ctx, f.db, *opUser, a, f.now); e != nil || got {
		t.Fatalf("automatic drain helper accepted managedBy=operator: got=%v err=%v", got, e)
	}
	f.check(f.db.Journal.PatchOperation(ctx, move.ID, placementRow{"status": "failed", "completedAt": f.now + 1}, nil))
	for i, srcStatus := range []string{"draining", "running"} {
		opID := "op-rb-move-" + srcStatus
		f.operation(opID, placementRow{
			"kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "admin-uid",
			"createdAt": f.now + int64(2+i*10), "inputUid": uid, "gatewayId": to,
			"input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to},
			"steps": []any{},
		})
		opMove, err := f.db.Journal.GetOperation(ctx, opID)
		f.check(err)
		f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"desiredStatus": srcStatus}, nil))
		state, err := migration.ReadMove(ctx, f.db, *opMove)
		if err != nil {
			t.Fatalf("ReadMove rejected operator move with srcStatus=%s: %v", srcStatus, err)
		}
		in := state.Request
		in.ClaimStartedAt = f.now + int64(3+i*10)
		f.check(f.db.Journal.PatchOperation(ctx, opID, placementRow{"status": "running", "startedAt": in.ClaimStartedAt, "schedulerHandoff": placementRow{"migrationId": in.MigrationID, "scheduleTransfer": true}, "output": placementRow{"sharedMoveVersion": "1"}}, nil))
		f.check(f.db.Users.SetFence(ctx, uid, "migration", placementRow{"operationId": opID, "state": "moving"}, "absent"))
		f.check(f.db.Gateways.PatchAssignment(ctx, from, uid, placementRow{"state": "quiescing", "updatedByOperationId": opID}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
		f.check(f.db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: uid, MigrationID: in.MigrationID, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: f.now + int64(4+i*10), Records: []any{}, Skipped: []any{}}))
		cutover, err := migration.ReadStoreHandoff(ctx, f.db, in, f.now+int64(5+i*10), false)
		f.check(err)
		if _, _, err := migration.PlanSharedCutover(cutover, f.now+int64(5+i*10)); err != nil {
			t.Fatalf("PlanSharedCutover rejected operator move with srcStatus=%s: %v", srcStatus, err)
		}
		// Reset user and assignment state before the next source status iteration.
		f.check(f.db.Gateways.PatchAssignment(ctx, from, uid, placementRow{"state": "serving", "updatedByOperationId": platformstate.Clear}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
		f.check(f.db.Users.SetFence(ctx, uid, "migration", platformstate.Clear, map[string]any{"operationId": opID, "state": "moving"}))
		f.check(f.db.Journal.PatchOperation(ctx, opID, placementRow{"status": "failed", "completedAt": f.now + int64(6+i*10)}, nil))
	}
}
