package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testSharedEviction(t *testing.T, db *platformstate.Store) {
	type row = map[string]any
	const uid, slug, shared, builder = "fixtureSharedEviction", "sharedalice", "shared-eviction", "gw-eviction"
	const give, back, retire = "eviction-give", "eviction-return", "eviction-retire"
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const now = 1000000
	d := deploymentReconciler{store: db, now: func() time.Time { return time.UnixMilli(now) }}
	pod := surge.SurgePod{UID: "eviction-pod", Name: "shared-eviction-0", Ready: true, PodIP: "10.1.0.3", GatewayContainerRunning: true}

	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: row{"name": "Echo"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": shared, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	rt := initialRegistry(shared, 1)
	rt["runtime"], rt["release"], rt["lifecycle"] = "cluster", 1, "serving"
	rt["heartbeat"] = row{"status": "ready", "lastHeartbeatAt": now, "mountedCustomers": []string{slug}, "migratingIn": []string{}, "startedAt": 2, "version": "v1", "openclawVersion": "v1"}
	check(db.FleetRegistry.Create(ctx, rt))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": builder, "createdAt": 100, "createdBy": "fixture", "updatedAt": 400, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "retired", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug,
		"allocation":        row{"leaseId": "operator-eviction", "generation": 1, "claimedByUid": uid},
		"retirementVersion": 1, "retirementClaim": row{"operationId": retire, "version": 1, "phase": "claimed", "claimedAt": 400}}))
	for _, leg := range []struct {
		id, from, to string
		at           int
	}{{give, shared, builder, 100}, {back, builder, shared, 300}} {
		in := row{"uid": uid, "userSlug": slug, "fromGatewayId": leg.from, "toGatewayId": leg.to}
		out := row{"sharedMoveVersion": "1"}
		move := row{"id": leg.id, "kind": "migrate-user", "status": "succeeded", "gatewayId": leg.to, "createdAt": leg.at, "createdBy": "fixture", "startedAt": leg.at + 10, "cutoverCommittedAt": leg.at + 50, "completedAt": leg.at + 60,
			"inputUid": uid, "input": in, "output": out, "rolledBack": false, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": leg.at + 60,
			"schedulerHandoff": row{"uid": uid, "slug": slug, "fromGatewayId": leg.from, "toGatewayId": leg.to},
			"steps":            []any{row{"name": "unmount-source", "status": "done"}}}
		if leg.id == give {
			in["source"] = "operator-isolated-gateway"
			out["sourcePodUid"], out["targetPodUid"] = pod.UID, "builder-pod"
		} else {
			move["origin"] = "operator"
			out["sourcePodUid"], out["targetEndpoint"] = "builder-pod", pod
			out["nativeSourcePark"] = row{"parked": "suspended"}
		}
		check(db.Journal.CreateOperation(ctx, move))
	}
	check(db.Journal.CreateOperation(ctx, row{"id": retire, "kind": "retire-gateway", "status": "succeeded", "gatewayId": builder, "createdAt": 400, "createdBy": "fixture", "startedAt": 410, "completedAt": 430, "input": row{"gatewayId": builder, "retirementClaimVersion": 1}, "steps": []any{}}))
	assignment := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: shared, Source: "migrate-user", State: "serving", Epoch: 2, CreatedAt: 350, UpdatedAt: 350}
	check(db.Gateways.CreateAssignment(ctx, assignment))
	check(db.Users.Patch(ctx, uid, row{"gateway": row{"gatewayId": shared, "gatewayAssignedAt": 350}, "openclaw": row{"managedBy": "operator"}}, nil))
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: uid, Now: now - 10, EraseNow: true})
	check(err)
	defer func() {
		for _, id := range []string{plan.SuspensionOperationID, plan.ErasureOperationID} {
			check(db.Journal.PatchOperation(ctx, id, row{"status": "failed", "completedAt": now, "error": "end of fixture"}, nil))
		}
		check(db.FleetRegistry.Delete(ctx, shared))
		check(db.Gateways.DeleteRoot(ctx, shared, nil))
	}()
	load := func() platformstate.OperationRecord {
		op, err := db.Journal.GetOperation(ctx, plan.SuspensionOperationID)
		check(err)
		return *op
	}
	check(d.userErasure(ctx, load()))
	j, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
	check(err)
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, row{"cleanupContext": row{"uid": uid, "slug": slug, "currentGatewayId": shared}}, deletionFence(j)))
	op := load()
	want := surge.SuspensionProof{UID: uid, DeletionID: plan.DeletionID, PodUID: pod.UID, RetiredMigrationID: "mig-" + give, ReturnedMigrationID: "mig-" + back}
	verify := func(current surge.SurgePod, refusal string) {
		t.Helper()
		check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.shared-eviction", ReadOnly: true}, func(tx *platformstate.Store) error {
			got, err := d.sharedEvictionProof(ctx, tx, op, current)
			if refusal == "" {
				if err != nil || got != want {
					t.Errorf("wrong suspension scope: %+v, %v", got, err)
				}
			} else if !errors.Is(err, errDeletionChanged) || got != (surge.SuspensionProof{}) {
				t.Errorf("expected refusal for %s, got %+v, %v", refusal, got, err)
			}
			return nil
		}))
	}
	verify(pod, "")
	replacement := pod
	replacement.UID = "replacement"
	verify(replacement, "different Shared pod")
	check(db.Gateways.CreateAssignment(ctx, assignment))
	verify(pod, "reassignment")
	check(db.Gateways.DeleteAssignment(ctx, shared, uid, nil))
	check(db.Gateways.PatchRoot(ctx, builder, row{"retirementVersion": 2}, nil))
	verify(pod, "changed retirement claim")
	check(db.Gateways.PatchRoot(ctx, builder, row{"retirementVersion": 1}, nil))
	check(db.FleetRegistry.Create(ctx, initialRegistry(builder, 1)))
	verify(pod, "Builder still present")
	check(db.FleetRegistry.Delete(ctx, builder))
	for _, tc := range []struct {
		name, id, key string
		bad, good     any
	}{
		{"unreleased handoff", back, "schedulerHandoffReleased", false, true},
		{"source not unmounted", give, "steps", []any{}, []any{row{"name": "unmount-source", "status": "done"}}},
		{"retirement before return", retire, "completedAt", 320, 430},
		{"retirement after deletion", retire, "completedAt", now + 1, 430},
	} {
		check(db.Journal.PatchOperation(ctx, tc.id, row{tc.key: tc.bad}, nil))
		verify(pod, tc.name)
		check(db.Journal.PatchOperation(ctx, tc.id, row{tc.key: tc.good}, nil))
	}
	check(db.Journal.CreateOperation(ctx, row{"id": "competing-eviction", "kind": "suspend-user", "status": "pending", "inputUid": uid, "input": row{"uid": uid}, "createdBy": "fixture", "createdAt": now, "steps": []any{}}))
	verify(pod, "competing operation")
	check(db.Journal.PatchOperation(ctx, "competing-eviction", row{"status": "failed", "completedAt": now}, nil))
	verify(pod, "")
	check(db.Journal.CreateOperation(ctx, row{"id": "extra-eviction", "kind": "migrate-user", "status": "failed", "inputUid": uid, "input": row{"uid": uid}, "createdBy": "fixture", "createdAt": 500, "completedAt": 501, "steps": []any{}}))
	verify(pod, "ambiguous migration history")
}
