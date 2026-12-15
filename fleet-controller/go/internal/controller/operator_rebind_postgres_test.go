package controller

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresOperatorRebindMove(t *testing.T) {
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
