package adminapi

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresSharedDrainAfterSupersededActivation(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t), now: 50000}
	const uid, slug, from, to, old, guest = "owner-one", "nora", "shared-current", "shared-next", "shared-old", "builder-nora"
	const id = "builder-activate-" + guest + "-g2"
	f.root(from, placementRow{"desiredStatus": "draining"})
	f.root(to, nil)
	f.runtime(to, f.ready(), nil)
	f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
	f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}, "provisioning": placementRow{"status": "complete"}})
	epoch := 4
	a := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: from, Epoch: epoch, Source: "migrate-user", State: "serving", CreatedAt: 1000, UpdatedAt: 1000}
	f.check(f.db.Gateways.CreateAssignment(ctx, a))
	f.mirror(uid, from)
	f.check(f.db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &a.GatewayID, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-123456789012", Schema: "agent_fixture", RecordedAt: 1000}))
	f.lease(uid, placementRow{"status": "failed", "leaseId": "old-lease", "generation": 2, "sourceGatewayId": old, "sourceAssignmentEpoch": 0, "targetGatewayId": guest, "activationOperationId": id, "failedAt": 300})
	move := SharedDrainMove(a, to, 0)
	move.Pair = ""
	var held *HTTPRefusalError
	if _, err := move.Enqueue(ctx, f.db, f.now, true); !errors.As(err, &held) || held.Status != 409 || held.Body["reasonCode"] != "user-held" {
		t.Fatalf("expected a skippable hold without evidence, got %v", err)
	}
	// One millisecond inside the admission window. Crossing the boundary
	// must hold new drains without stranding the one already admitted.
	expiry := f.now + (24 * time.Hour).Milliseconds() + 1
	f.operation(id, placementRow{"expireAt": expiry, "kind": "migrate-user", "status": "failed", "inputUid": uid, "gatewayId": guest, "createdAt": 100, "completedAt": 200, "rolledBack": true, "input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": old, "toGatewayId": guest, "source": leaseSource}})
	if _, err := move.Enqueue(ctx, f.db, f.now+1, true); !errors.As(err, &held) || held.Body["reasonCode"] != "user-held" {
		t.Fatalf("expected a hold at 24h remaining, got %v", err)
	}
	u, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	for k, v := range (placementRow{"pendingDemand": placementRow{}, "sourceAssignmentEpoch": float64(epoch), "failedAt": a.CreatedAt, "activeAt": 100, "generation": 3, "status": "active"}) {
		prev := u.ActivationLease[k]
		u.ActivationLease[k] = v
		ok, e := migration.ConfirmedSupersededActivation(ctx, f.db, *u, a, f.now)
		f.check(e)
		if ok {
			t.Fatalf("accepted changed %s", k)
		}
		u.ActivationLease[k] = prev
	}
	notDrain := move
	notDrain.Drain = false
	if _, err := notDrain.Enqueue(ctx, f.db, f.now, true); err == nil {
		t.Fatal("broadened regular placement")
	}
	for _, dry := range []bool{true, false} {
		_, err = move.Enqueue(ctx, f.db, f.now, dry)
		f.check(err)
	}
	op, err := f.db.Journal.GetOperation(ctx, move.ID)
	f.check(err)
	if op == nil {
		t.Fatal("missing drain")
	}
	for _, field := range []string{"builderLease", "returnLease"} {
		input := maps.Clone(op.Input)
		input[field] = "other-lease"
		f.check(f.db.Journal.PatchOperation(ctx, op.ID, placementRow{"input": input}, nil))
		changed, e := f.db.Journal.GetOperation(ctx, op.ID)
		f.check(e)
		if _, e = migration.ReadMove(ctx, f.db, *changed); e == nil {
			t.Errorf("accepted a Shared drain with %s", field)
		}
	}
	f.check(f.db.Journal.PatchOperation(ctx, op.ID, placementRow{"input": op.Input}, nil))
	op, err = f.db.Journal.GetOperation(ctx, op.ID)
	f.check(err)
	state, err := migration.ReadMove(ctx, f.db, *op)
	f.check(err)
	after, err := f.db.Users.Get(ctx, uid)
	f.check(err)
	if after.Revision != u.Revision {
		t.Fatal("changed historical lease during admission")
	}
	// A detached target must remain absent at the actual handoff.
	in := state.Request
	in.ClaimStartedAt = f.now + 1
	f.check(f.db.Journal.PatchOperation(ctx, op.ID, placementRow{"status": "running", "startedAt": in.ClaimStartedAt, "schedulerHandoff": placementRow{"migrationId": in.MigrationID, "scheduleTransfer": true}, "output": placementRow{"sharedMoveVersion": "1"}}, nil))
	f.check(f.db.Users.SetFence(ctx, uid, "migration", placementRow{"operationId": op.ID, "state": "moving"}, "absent"))
	f.check(f.db.Gateways.PatchAssignment(ctx, from, uid, placementRow{"state": "quiescing", "updatedByOperationId": op.ID}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
	f.check(f.db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: uid, MigrationID: in.MigrationID, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: f.now + 2, Records: []any{}, Skipped: []any{}}))
	plan := func() error {
		cutover, e := migration.ReadSharedCutover(ctx, f.db, in)
		f.check(e)
		_, _, e = migration.PlanSharedCutover(in, cutover, f.now+3)
		return e
	}
	f.check(plan())
	f.isolated(guest, uid, slug, nil)
	if plan() == nil {
		t.Fatal("accepted a reappeared isolated target")
	}
}
