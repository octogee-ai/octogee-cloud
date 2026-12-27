package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// completedMove is a move that the placement policy made for the owner.
func completedMove(id, uid, slug, from, to, source, target string, at int64) map[string]any {
	type row = map[string]any
	out := row{"sharedMoveVersion": "1", "sourcePodUid": source, "targetEndpoint": row{"uid": target}}
	if strings.HasPrefix(to, "shared-") {
		out["returnInstance"], out["nativeSourcePark"] = source, row{"parked": "suspended"}
	} else {
		out["targetPodUid"] = target
	}
	return row{"id": id, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "gatewayId": to, "createdAt": at, "createdBy": "placement-policy", "startedAt": at + 10, "cutoverCommittedAt": at + 50, "completedAt": at + 60,
		"inputUid": uid, "input": row{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": "builder-activation-lease"},
		"output": out, "rolledBack": false, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": at + 60,
		"schedulerHandoff": row{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": to},
		"steps":            []any{row{"name": "unmount-source", "status": "done"}}}
}

func testSharedEviction(t *testing.T, db *platformstate.Store) {
	type row = map[string]any
	const uid, slug, shared, builder = "fixtureSharedEviction", "sharedalice", "shared-eviction", "gw-eviction"
	const give, back = "eviction-give", "eviction-return"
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
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": builder, "createdAt": 100, "createdBy": "fixture", "updatedAt": 750, "updatedBy": back, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug,
		"allocation": row{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-eviction", "generation": 2, "claimedByUid": uid}}))
	check(db.FleetRegistry.Create(ctx, initialRegistry(builder, 1)))
	// A computer can be replaced while its owner works on it, so a return
	// can leave another machine than the one the owner moved to.
	for _, leg := range []struct {
		id, from, to, source, target string
		at                           int64
	}{
		{"a-first-give", shared, builder, pod.UID, "computer-1", 100},
		{"z-first-return", builder, shared, "computer-1", pod.UID, 300},
		{give, shared, builder, pod.UID, "computer-2", 500},
		{back, builder, shared, "computer-3", pod.UID, 700},
	} {
		check(db.Journal.CreateOperation(ctx, completedMove(leg.id, uid, slug, leg.from, leg.to, leg.source, leg.target, leg.at)))
	}
	assignment := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: shared, Source: "migrate-user", State: "serving", Epoch: 4, CreatedAt: 750, UpdatedAt: 750}
	check(db.Gateways.CreateAssignment(ctx, assignment))
	check(db.Users.Patch(ctx, uid, row{"gateway": row{"gatewayId": shared, "gatewayAssignedAt": 750}}, nil))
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
	for _, tc := range []struct {
		name, id, key string
		bad, good     any
	}{
		{"unreleased handoff", back, "schedulerHandoffReleased", false, true},
		{"source not unmounted", give, "steps", []any{}, []any{row{"name": "unmount-source", "status": "done"}}},
		{"departure after the return", give, "completedAt", 900, 560},
		{"return after the request", back, "completedAt", now + 1, 760},
	} {
		fields := func(v any) row {
			if tc.key == "completedAt" {
				return row{tc.key: v, "schedulerHandoffReleasedAt": v}
			}
			return row{tc.key: v}
		}
		check(db.Journal.PatchOperation(ctx, tc.id, fields(tc.bad), nil))
		verify(pod, tc.name)
		check(db.Journal.PatchOperation(ctx, tc.id, fields(tc.good), nil))
	}
	check(db.Journal.CreateOperation(ctx, row{"id": "competing-eviction", "kind": "suspend-user", "status": "pending", "inputUid": uid, "input": row{"uid": uid}, "createdBy": "fixture", "createdAt": now, "steps": []any{}}))
	verify(pod, "competing operation")
	check(db.Journal.PatchOperation(ctx, "competing-eviction", row{"status": "failed", "completedAt": now}, nil))

	// Only a return from a computer records how that computer was parked.
	check(db.Journal.PatchOperation(ctx, back, row{"output": row{"sharedMoveVersion": "1", "sourcePodUid": "isolated-pod", "targetEndpoint": row{"uid": pod.UID}}}, nil))
	verify(pod, "")
	check(db.Journal.CreateOperation(ctx, row{"id": "failed-eviction", "kind": "migrate-user", "status": "failed", "inputUid": uid, "input": row{"uid": uid}, "createdBy": "fixture", "createdAt": 800, "completedAt": 801, "steps": []any{}}))
	verify(pod, "")
	check(db.FleetRegistry.Delete(ctx, builder))
	check(db.Gateways.DeleteRoot(ctx, builder, nil))
	verify(pod, "")
	for id, change := range map[string]row{
		give: {"origin": "operator", "input": row{"uid": uid, "userSlug": slug, "fromGatewayId": shared, "toGatewayId": builder, "source": "operator-isolated-gateway"}},
		back: {"origin": "operator", "input": row{"uid": uid, "userSlug": slug, "fromGatewayId": builder, "toGatewayId": shared}},
	} {
		check(db.Journal.PatchOperation(ctx, id, change, nil))
	}
	verify(pod, "")
}
