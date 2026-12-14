package platformstate

import "testing"

func TestPostgresDeletionProofExpiry(t *testing.T) {
	db, cleanup := openTestPool(t, "deletion_proof_expiry_fixture")
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type row = map[string]any
	const uid = "expired-custody"
	check(db.Users.Create(ctx, NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, AdmitUserInput{Slug: uid, Persona: row{"name": "Test"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", row{"returnOperationId": "return", "uid": uid}, "absent"))
	check(db.Users.Patch(ctx, uid, row{"home": row{"homeArchive": row{"operationId": "archive", "gatewayId": "old"}}}, nil))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": "held-root", "createdAt": 1, "createdBy": "fixture", "updatedAt": 500, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "retired", "configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s", "ownerUid": uid, "builderSlug": uid, "retirementVersion": 1, "retirementClaim": row{"version": 1, "claimedAt": 150, "phase": "claimed", "operationId": "retire-root", "previousDesiredStatus": "paused"}}))
	plan, err := db.ScheduleCustomerDeletion(ctx, DeletionRequest{UID: uid, Actor: uid, Now: 500})
	check(err)
	check(db.Journal.PatchOperation(ctx, plan.SuspensionOperationID, row{"status": "succeeded", "completedAt": 700}, nil))
	legacyID := "delete-retire-" + plan.DeletionID + "-legacy"
	check(db.Journal.CreateOperation(ctx, row{"id": legacyID, "kind": "retire-gateway", "status": "succeeded", "createdBy": "fixture", "createdAt": 500, "completedAt": 625, "gatewayId": "legacy", "input": row{"gatewayId": "legacy", "retirementClaimVersion": 1}, "steps": []any{}}))
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"status": "hibernating", "suspendedAt": 700, "retiredGatewayProofs": row{
		"legacy": row{"gatewayId": "legacy", "operationId": legacyID, "runtime": "gce-vm", "version": 1, "completedAt": 625},
		"vm":     row{"gatewayId": "vm", "operationId": "retire", "version": 1, "completedAt": 650, "runtime": "gce-vm"},
		"wrong":  row{"gatewayId": "wrong", "operationId": "foreign", "version": 1, "completedAt": 650, "runtime": "gce-vm"},
	}}, nil))
	for _, tc := range []struct {
		id, kind, actor, gateway string
		at                       int64
	}{
		{"archive", "gateway-vm", uid, "old", 400},
		{"return", "migrate-user", uid, "shared", 200},
		{"retire", "retire-gateway", uid, "vm", 650},
		{"retire-root", "retire-gateway", uid, "held-root", 480},
		{"other", "migrate-user", uid, "shared", 800},
		{"foreign", "retire-gateway", "another", "wrong", 650},
	} {
		check(db.Journal.CreateOperation(ctx, row{"id": tc.id, "status": "succeeded", "kind": tc.kind, "createdAt": 10, "createdBy": "fixture", "completedAt": tc.at, "gatewayId": tc.gateway, "inputUid": tc.actor, "input": row{"uid": tc.actor, "ownerUid": tc.actor, "action": "archive", "gatewayId": tc.gateway, "retirementClaimVersion": 1}, "output": row{"ownerUid": tc.actor}, "steps": []any{}}))
	}
	// Terminal records normally expire after 30 days, but self erasure waits 90.
	sweep := func(limit, want int) {
		t.Helper()
		got, err := db.SweepExpired(ctx, plan.EraseAfter, limit)
		check(err)
		if got.Operations != want {
			t.Fatalf("expired %d operations, want %d", got.Operations, want)
		}
	}
	sweep(1, 1)
	sweep(10, 1)
	for _, id := range []string{"archive", "return", "retire", "retire-root", legacyID, plan.SuspensionOperationID, "other", "foreign"} {
		op, e := db.Journal.GetOperation(ctx, id)
		check(e)
		needed := id != "other" && id != "foreign"
		if (op != nil) != needed {
			t.Fatalf("%s retained=%v, needed=%v", id, op != nil, needed)
		}
	}
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"status": "verified"}, nil))
	sweep(10, 6)
}
