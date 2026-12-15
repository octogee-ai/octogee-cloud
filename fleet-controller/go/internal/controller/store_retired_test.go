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
	slices.Sort(want)
	check(db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "test.retired-logins"}, func(tx *platformstate.Store) error {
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
