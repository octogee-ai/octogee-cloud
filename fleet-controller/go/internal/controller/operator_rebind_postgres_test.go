package controller

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresOperatorRebindMove(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "operator-rebind")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("operator_rebind_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	type rec = map[string]any
	const uid, slug, source, target = "u-alice", "alice", "shared-a", "alice-hobby"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": source, "createdBy": "fixture", "updatedBy": "fixture", "createdAt": 1, "updatedAt": 1,
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"gatewayClass": "shared", "imageProfile": "standard", "configSchemaVersion": 1,
	}))
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": target, "createdBy": "actor", "updatedBy": "actor", "createdAt": 30, "updatedAt": 30,
		"latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1,
		"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug,
		"sizingProfile": "hobby", "allocation": rec{"leaseId": "operator-new", "generation": 1, "claimedByUid": uid},
	}))
	assignment := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: source, Epoch: 3, State: "serving", Source: "migrate-user", CreatedAt: 10, UpdatedAt: 10}
	check(db.Gateways.CreateAssignment(ctx, assignment))
	check(db.Users.Patch(ctx, uid, rec{
		"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 10},
		"openclaw": rec{"managedBy": "operator"},
		"home": rec{"homeMigration": rec{"phase": "complete", "preparedFor": rec{
			"operatorMoveId": "give", "sourceGatewayId": source, "sourceAssignmentEpoch": 3, "leaseId": "operator-new", "generation": 1, "sizingKey": "hobby", "bootDiskId": "77",
		}}},
	}, nil))
	check(db.Users.SetActivationLease(ctx, uid, rec{"status": "parked", "leaseId": "previous", "generation": 1}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	root, err := db.Gateways.GetRoot(ctx, target)
	check(err)
	user, err := db.Users.Get(ctx, uid)
	check(err)
	// CLI operator moves omit Origin and keep the original actor on both rows.
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "give", "kind": "migrate-user", "status": "pending", "createdAt": 30, "createdBy": "actor",
		"gatewayId": target, "inputUid": uid, "steps": []any{}, "input": rec{
			"source": "operator-isolated-gateway", "uid": uid, "userSlug": slug, "fromGatewayId": source, "toGatewayId": target,
		},
	}))
	move, epoch, err := operatorRebindMove(ctx, db, *root, user)
	check(err)
	if move != "give" || epoch != 3 || !preparedOperatorRebind(user.Home.HomeMigration, move, source, epoch) {
		t.Fatal("sole unstarted operator move did not match its receipt")
	}
	check(firstSource(ctx, db, *root, user))
	waiting, err := db.Journal.GetOperation(ctx, move)
	check(err)
	testFirstBootSelection(t, db, *waiting)
	assignment.Epoch++
	check(db.Gateways.PutAssignment(ctx, assignment))
	if firstSource(ctx, db, *root, user) == nil {
		t.Fatal("stale Shared assignment accepted at admission")
	}
	check(db.Journal.PatchOperation(ctx, move, rec{"cancellationRequestedAt": 40}, nil))
	if _, _, err := operatorRebindMove(ctx, db, *root, user); err == nil {
		t.Fatal("cancelled operator move permitted rebind")
	}
}

// The journal poll sees the new operator VM before its first release.
// A second customer on the same Shared has a ready retained Builder.
func testFirstBootSelection(t *testing.T, db *platformstate.Store, waiting platformstate.OperationRecord) {
	t.Helper()
	ctx := t.Context()
	type op = platformstate.OperationRecord
	type row = map[string]any
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(1000) }}
	source, target := textField(waiting.Input, "fromGatewayId"), *waiting.GatewayID
	owner := *waiting.InputUID
	readyID, readyUID := "retained", "second"
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": readyID, "createdAt": 1, "updatedAt": 1, "createdBy": "fixture", "updatedBy": "fixture",
		"gatewayClass": "isolated", "imageProfile": "isolated", "desiredStatus": "running", "configSchemaVersion": 1, "desiredRelease": 1, "latestRelease": 1, "liveRelease": 1,
		"ownerUid": readyUID, "builderSlug": "bob", "allocation": row{"leaseId": "lease", "generation": 20, "claimedByUid": readyUID}}))
	ready := op{ID: "builder-activate-retained-g20", Kind: "migrate-user", Status: "pending", CreatedAt: 40, GatewayID: &readyID, InputUID: &readyUID, Input: row{"source": "builder-activation-lease", "uid": readyUID, "userSlug": "bob", "fromGatewayId": source, "toGatewayId": readyID}}
	third := op{ID: "third", Kind: "migrate-user", Status: "pending", CreatedAt: 50, Input: row{"uid": "third", "fromGatewayId": source, "toGatewayId": "shared-other"}}
	independent := op{ID: "independent", Kind: "migrate-user", Status: "pending", CreatedAt: 60, Input: row{"uid": "fourth", "fromGatewayId": "shared-west", "toGatewayId": "shared-east"}}
	sameOwner := op{ID: "same-owner", Kind: "gateway-vm", Status: "pending", CreatedAt: 31, Input: row{"ownerUid": owner, "gatewayId": "other", "action": "stop"}}
	sameTarget := op{ID: "same-target", Kind: "rollout", Status: "pending", CreatedAt: 32, Input: row{"gatewayId": target}}
	deletion := op{ID: "suspend", Kind: "suspend-user", Status: "pending", CreatedAt: 45, InputUID: &owner, Input: row{"uid": owner, "deletionId": "job"}}
	selectIDs := func(items ...op) []string {
		t.Helper()
		selected, err := d.runnableOperations(ctx, items)
		check(err)
		var ids []string
		for _, item := range selected {
			ids = append(ids, item.ID)
		}
		return ids
	}
	assert := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("selected %v, want %v", got, want)
		}
	}
	// Reproduce the old selection and confirm it made no journal progress.
	previous := selectOperations([]op{waiting, ready}, d.now().UnixMilli())
	if len(previous) != 1 || previous[0].ID != waiting.ID {
		t.Fatal("expected the old queue to select only the cold move")
	}
	check(d.advanceOperation(ctx, previous[0]))
	after, err := db.Journal.GetOperation(ctx, waiting.ID)
	check(err)
	if after == nil || after.Revision != waiting.Revision {
		t.Fatal("ordinary first-boot wait should not claim or mutate the move")
	}
	assert(selectIDs(waiting, ready, deletion, sameOwner, sameTarget), deletion.ID)
	sourceWork := op{ID: "source-work", Kind: "rollout", Status: "pending", CreatedAt: 42, Input: row{"gatewayId": source}}
	assert(selectIDs(waiting, sourceWork, independent), sourceWork.ID, independent.ID)
	started, parked, later, changed := waiting, waiting, waiting, waiting
	started.Status = "running"
	started.Output = row{"sharedMoveVersion": "1"}
	parked.StallPark = row{"reason": "stalled"}
	until := int64(5000)
	later.NextAttemptAt = &until
	changed.CreatedAt++
	assert(selectIDs(started, ready, independent), waiting.ID, independent.ID)
	assert(selectIDs(parked, ready, sameOwner, sameTarget, independent), ready.ID, independent.ID)
	parkedStarted := started
	parkedStarted.StallPark = parked.StallPark
	assert(selectIDs(parkedStarted, ready, independent), independent.ID)
	assert(selectIDs(changed, ready), waiting.ID)
	assert(selectIDs(later, sameOwner, ready), sameOwner.ID, ready.ID)
	held := third
	held.StallPark = parked.StallPark
	assert(selectIDs(waiting, ready, held, independent), ready.ID, independent.ID)
	heldRebuild := held
	heldRebuild.RestoreAttempt = row{"phase": "dispatched"}
	assert(selectIDs(waiting, ready, heldRebuild, independent), independent.ID)
	picked := selectIDs(third, sameOwner, independent, ready, sameTarget, waiting)
	check(db.Gateways.PatchRoot(ctx, target, row{"liveRelease": 1}, nil))
	// Readiness arriving after selection cannot add a second move.
	assert(picked, ready.ID, independent.ID)
	active := ready
	active.Status = "running"
	active.Output = started.Output
	assert(selectIDs(waiting, active, third), ready.ID)
	assert(selectIDs(ready, waiting, third), waiting.ID)
	check(db.Gateways.PatchRoot(ctx, target, row{"liveRelease": platformstate.Clear}, nil))
}
