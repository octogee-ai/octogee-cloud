package controller

import (
	"slices"
	"strconv"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testExpiredRebuildLogin(t *testing.T, db *platformstate.Store) {
	type row = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug = "expired-user", "expired"
	current := gatewayStore{id: "expiry-current", uid: uid, scope: "fleet-test"}
	root := func(id string) row {
		return row{"gatewayId": id, "gatewayClass": "isolated", "ownerUid": uid, "builderSlug": slug, "desiredStatus": "running", "desiredRelease": 1, "latestRelease": 1, "imageProfile": "isolated", "configSchemaVersion": 1, "createdAt": 100, "updatedAt": 100, "createdBy": "fixture", "updatedBy": "fixture"}
	}
	check(db.Gateways.CreateRoot(ctx, root(current.id)))
	const at = 1800100
	for n, variant := range []string{"ok", "changed-claim", "changed-owner", "promoted", "running", "changed-id", "different-user", "early", "used", "missing-disk"} {
		id := "expiry-" + variant
		retire := "expired-rebuild-preparation-" + id
		old := root(id)
		claim := row{"operationId": retire, "version": 1, "phase": "claimed", "claimedAt": at}
		old["desiredStatus"], old["retirementClaim"], old["retirementVersion"] = "retired", claim, 1
		disk := row{"id": "345", "name": "home", "zone": "zone", "projectId": "project", "source": "projects/project/zones/zone/disks/home", "sizeGb": 20, "diskType": "pd-balanced"}
		marker := row{"instanceId": strconv.Itoa(110000 + n), "home": disk, "uid": uid, "phase": "preparing"}
		vm := row{"instanceId": strconv.Itoa(110000 + n), "status": "TERMINATED"}
		switch variant {
		case "changed-claim":
			claim["operationId"] = "other"
		case "changed-owner":
			old["ownerUid"] = "other"
		case "promoted":
			marker["phase"] = "promoted"
		case "running":
			vm["status"] = "RUNNING"
		case "changed-id":
			marker["instanceId"] = "9999999"
		case "different-user":
			marker["uid"] = "other"
		case "early":
			old["createdAt"] = 101
		case "used":
			check(db.Journal.CreateOperation(ctx, row{"id": "wrong-owner-move", "kind": "migrate-user", "status": "failed", "input": row{"uid": "other", "fromGatewayId": id}, "steps": []any{}, "createdAt": 140, "createdBy": "fixture"}))
		case "missing-disk":
			delete(marker, "home")
		}
		check(db.Gateways.CreateRoot(ctx, old))
		check(db.FleetRegistry.Create(ctx, row{"gatewayId": id, "runtime": "gce-vm", "release": 1, "lifecycle": "failed", "createdAt": 100, "retiredAt": at + 1, "vm": vm, "vmHome": row{"durableRebuildCandidate": marker}, "heartbeat": row{"status": "unknown"}, "helm": row{}, "lastError": row{}}))
		check(db.Journal.CreateOperation(ctx, row{"id": retire, "kind": "retire-gateway", "gatewayId": id, "origin": "automatic", "status": "succeeded", "createdBy": "durable-rebuild-preparation-expiry", "createdAt": at, "completedAt": at + 2, "steps": []any{}, "input": row{"uid": uid, "gatewayId": id, "expiredDurableRebuildPreparation": true, "retirementClaimVersion": 1}}))
	}
	bound, err := db.Gateways.GetRoot(ctx, current.id)
	check(err)
	got, err := retiredBuilderLogins(ctx, db, current, bound)
	check(err)
	if !slices.Equal(got, []string{storeRole("gateway", current.scope+":expiry-ok")}) {
		t.Fatalf("expected only the unused and expired candidate, got %v", got)
	}
}
