package adminapi

import (
	"maps"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestAbsentSchedulerRetirement(t *testing.T) {
	if ok, err := ConfirmedSchedulerRetirement(t.Context(), nil, platformstate.PlatformUserRecord{}); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

func testSchedulerRetirement(t *testing.T, db *platformstate.Store) {
	type rec = map[string]any
	ctx := t.Context()
	slug := "alice"
	retirement := rec{"uid": "u1", "slug": slug, "returnOperationId": "prior", "migrationId": "move", "sourceGatewayId": "gw-home", "sharedGatewayId": "shared-new", "instanceName": "vm", "instanceId": "100", "zone": "zone", "homeDiskId": "disk", "homeDiskSource": "volume", "cutoverCommittedAt": 20, "completedAt": 25}
	u := platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
	u.Home.HomeDisk = rec{"id": "disk", "source": "volume"}
	u.Fences.PendingNativeSchedulerRetirement = retirement
	check := func(want bool) {
		t.Helper()
		if got, err := ConfirmedSchedulerRetirement(ctx, db, u); err != nil || got != want {
			t.Fatalf("confirmed=%v want=%v err=%v", got, want, err)
		}
	}
	check(false)
	input := rec{"uid": "u1", "fromGatewayId": "gw-home", "toGatewayId": "shared-new"}
	handoff := maps.Clone(input)
	handoff["slug"] = slug
	handoff["migrationId"] = "move"
	operation := rec{"id": "prior", "kind": "migrate-user", "status": "succeeded", "createdBy": "fixture", "createdAt": 1, "input": input, "steps": []any{}, "inputUid": "u1", "completedAt": 30, "cutoverCommittedAt": 20, "schedulerHandoff": handoff}
	if err := db.Journal.CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	check(true)
	for key, changed := range (rec{"uid": "u2", "slug": "other", "sourceGatewayId": "other", "sharedGatewayId": "other", "homeDiskSource": "other", "zone": "", "migrationId": "different", "completedAt": 31, "cutoverCommittedAt": 19}) {
		old := retirement[key]
		retirement[key] = changed
		check(false)
		retirement[key] = old
	}
	u.Home.HomeDisk = rec{"id": "new", "source": "restored"}
	check(false)
	u.ActivationLease = rec{"leaseId": "leased", "status": "parked", "targetGatewayId": "gw-home", "generation": 1}
	archive := rec{"leaseId": "leased", "phase": "restored", "targetGatewayId": "gw-home", "generation": 1, "gatewayId": "gw-home", "nativeSchedulerRetirement": maps.Clone(retirement), "snapshot": rec{"sourceDiskId": "disk", "sourceDisk": "volume"}, "restoredDisk": maps.Clone(u.Home.HomeDisk)}
	u.Home.HomeArchive = archive
	check(true)
	for key, changed := range (rec{"phase": "restoring", "leaseId": "other", "targetGatewayId": "other", "generation": 2, "nativeSchedulerRetirement": nil, "snapshot": nil, "restoredDisk": nil}) {
		old := archive[key]
		archive[key] = changed
		check(false)
		archive[key] = old
	}
	u.ActivationLease["status"] = "returning"
	check(false)
}
