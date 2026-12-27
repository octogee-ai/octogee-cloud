package controller

import (
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testRetiredBuilderLogins(t *testing.T, db *platformstate.Store) {
	type row = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug = "retired-user", "retained"
	current := gatewayStore{id: "retained-current", uid: uid, scope: "fleet-test"}
	root := func(id string) {
		check(db.Gateways.CreateRoot(ctx, row{"gatewayId": id, "gatewayClass": "isolated", "ownerUid": uid, "builderSlug": slug, "desiredStatus": "running", "desiredRelease": 1, "latestRelease": 1, "imageProfile": "isolated", "configSchemaVersion": 1, "createdAt": 300, "updatedAt": 300, "createdBy": "fixture", "updatedBy": "fixture"}))
	}
	root(current.id)
	move := func(from, to string) row {
		return row{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}
	}
	receipt := func(name, kind, id string, input row, done int) {
		record := row{"id": "old-store-" + name, "kind": kind, "status": "succeeded", "createdAt": done - 1, "completedAt": done, "createdBy": "fixture", "gatewayId": id, "inputUid": uid, "input": input, "steps": []any{}}
		if kind == "retire-gateway" {
			delete(record, "inputUid")
		} else if id != "no-cutover" {
			record["cutoverCommittedAt"] = done
		}
		check(db.Journal.CreateOperation(ctx, record))
	}
	for _, id := range []string{"old-a", "old-b", "no-cutover", "missing", "late", "no-version", "wrong-uid", "wrong-slug", "wrong-id", "live-root", "live-registry", "conflict", "future"} {
		input := row{"gatewayId": id, "uid": uid, "userSlug": slug, "retirementClaimVersion": 1}
		gw, done := id, 200
		switch id {
		case "no-version":
			input["retirementClaimVersion"] = 0
		case "late":
			done = 300
		case "wrong-uid":
			input["uid"] = "other"
		case "wrong-slug":
			input["userSlug"] = "other"
		case "wrong-id":
			gw = "different"
		case "live-root":
			root(id)
		case "live-registry":
			check(db.FleetRegistry.Create(ctx, row{"gatewayId": id, "release": 1, "lifecycle": "serving", "createdAt": 1, "heartbeat": row{}, "helm": row{}, "lastError": row{}}))
		case "old-a":
			receipt("duplicate", "retire-gateway", id, input, done)
		}
		receipt("retire-"+id, "retire-gateway", gw, input, done)
		switch id {
		case "missing":
			continue
		case "old-b":
			receipt("move-"+id, "migrate-user", id, move("shared-one", id), 100)
			continue
		case "future":
			receipt("move-"+id, "migrate-user", id, move(id, "shared-one"), 250)
			continue
		case "conflict":
			other := move(id, "shared-one")
			other["userSlug"] = "other"
			receipt("other-slug", "migrate-user", id, other, 110)
		}
		receipt("move-"+id, "migrate-user", id, move(id, "shared-one"), 100)
	}
	want := []string{storeRole("gateway", current.scope+":old-a"), storeRole("gateway", current.scope+":old-b")}
	for _, owner := range []string{uid, "other-retired-user"} {
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: owner, CreatedAt: 1}))
	}
	for _, id := range []string{"failed-first", "returned-empty", "missing-receipt", "wrong-actor", "wrong-generation", "wrong-receipt", "early", "late-receipt", "late-request", "foreign", "duplicate-receipt", "activated", "unindexed-success", "cutover", "bad-success"} {
		retire := "placement-retire-" + uid + "-" + id + "-g2"
		op := row{"id": retire, "kind": "retire-gateway", "status": "succeeded", "origin": "automatic", "createdBy": "glm-controller-placement-policy",
			"createdAt": 150, "completedAt": 200, "gatewayId": id, "steps": []any{},
			"input": row{"gatewayId": id, "uid": uid, "userSlug": slug, "retirementClaimVersion": 1}}
		p := row{"leaseId": id, "generation": 2, "gatewayId": id, "kind": "activation-failed", "requestedAt": 95, "at": 160, "builderSlug": slug, "operatorTerminated": false, "retirementOperationId": retire}
		switch id {
		case "failed-first", "returned-empty":
			want = append(want, storeRole("gateway", current.scope+":"+id))
			if id == "returned-empty" {
				p["kind"] = "returned"
				check(db.Users.CreatePlacementReceipt(ctx, uid, row{"leaseId": id, "generation": 1, "gatewayId": id, "kind": "activation-failed", "requestedAt": 70, "at": 100, "builderSlug": slug, "operatorTerminated": false}))
			}
		case "wrong-actor":
			op["createdBy"] = "other"
		case "wrong-generation":
			p["generation"] = 1
		case "wrong-receipt":
			p["retirementOperationId"] = "another-op"
		case "early":
			p["at"] = 149
		case "late-receipt":
			p["at"] = 201
		case "late-request":
			p["requestedAt"] = 151
		case "foreign":
			check(db.Users.CreatePlacementReceipt(ctx, "other-retired-user", p))
		case "duplicate-receipt":
			check(db.Users.CreatePlacementReceipt(ctx, uid, p))
			p["leaseId"] = id + "-extra"
		case "activated":
			p["kind"] = "activated"
		}
		check(db.Journal.CreateOperation(ctx, op))
		if id != "missing-receipt" {
			check(db.Users.CreatePlacementReceipt(ctx, uid, p))
		}
		if id == "returned-empty" || id == "unindexed-success" || id == "cutover" || id == "bad-success" {
			m := row{"id": "old-attempt-" + id, "kind": "migrate-user", "status": "failed", "createdBy": "fixture",
				"createdAt": 110, "completedAt": 125, "gatewayId": id, "inputUid": uid, "input": move("shared-one", id), "steps": []any{}}
			switch id {
			case "unindexed-success":
				m["status"], m["cutoverCommittedAt"] = "succeeded", 120
				delete(m, "inputUid")
				delete(m, "gatewayId")
			case "cutover":
				m["cutoverCommittedAt"] = 120
			case "bad-success":
				m["status"] = "succeeded"
			}
			check(db.Journal.CreateOperation(ctx, m))
		}
	}
	slices.Sort(want)
	check(db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "test.retired-logins"}, func(tx *platformstate.Store) error {
		for id, expect := range map[string]bool{"failed-first": false, "returned-empty": true, "unindexed-success": true, "shared-one": true} {
			found, err := tx.Journal.HasGatewayMigration(ctx, id)
			check(err)
			if found != expect {
				t.Fatalf("gateway %s: migration present = %v, want %v", id, found, expect)
			}
		}
		got, err := retiredBuilderLogins(ctx, tx, current, slug)
		if err != nil {
			return err
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v want %v", got, want)
		}
		got, err = retiredBuilderLogins(ctx, tx, current, "other")
		if len(got) != 0 {
			t.Fatal("accepted a changed owner")
		}
		return err
	}))
}
