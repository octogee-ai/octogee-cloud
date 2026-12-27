package controller

import (
	"fmt"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// The pod still carries an eviction pin from the actual completed drain.
// Queue both that owner and an unrelated new signup for separate Builders.
func testBuilderAfterSharedDrain(t *testing.T, db *platformstate.Store, id, podID, imported string) {
	t.Helper()
	ctx := t.Context()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	type rec = map[string]any
	const fresh = "fresh-owner"
	epoch := 0
	// Rebuilt peers have their own operation and restore receipts. Together
	// with the live cutover above this reproduces seven overlapping pins.
	pins := []string{}
	for n := range 6 {
		slug := fmt.Sprintf("rebuilt-peer-%d", n)
		pins = append(pins, slug)
		opID := "restore-" + slug
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: slug, CreatedAt: 1}))
		check(db.Users.Admit(ctx, slug, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: slug, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 100, UpdatedAt: 100, UpdatedByOperationID: &opID}))
		check(db.Users.Patch(ctx, slug, rec{"gateway": rec{"gatewayId": id, "gatewayAssignedAt": 100}}, nil))
		check(db.Journal.CreateOperation(ctx, rec{
			"id": opID, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "steps": []any{},
			"completedAt": 101, "cutoverCommittedAt": 100, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 101,
			"inputUid": slug, "input": rec{"userSlug": slug, "uid": slug, "toGatewayId": id, "expectedSourceEpoch": 0, "durableRebuild": true, "plannedSharedRestore": rec{"targetPodUid": podID}},
			"restoreAttempt": rec{"operationId": opID, "phase": "acknowledged", "gatewayId": id, "uid": slug, "assignmentEpoch": 1, "freshRuntimeStoreReceipt": rec{"podUid": podID, "boundAt": 99}},
			"output":         rec{"sharedRebuildVersion": "1", "phase": "complete"},
		}))
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: fresh, CreatedAt: 1}))
	check(db.Users.Admit(ctx, fresh, platformstate.AdmitUserInput{Slug: fresh, Persona: rec{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: fresh, Slug: fresh, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.Patch(ctx, fresh, rec{"openclaw": rec{"status": "complete", "managedBy": "operator"}, "gateway": rec{"gatewayId": id, "gatewayAssignedAt": 100}}, nil))
	check(db.AgentStores.Put(ctx, fresh, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + fresh + "-coach", GatewayID: &id, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-000000000400", Schema: "agent_fresh", RecordedAt: 100}))
	queue := func(uid string) migration.MoveState {
		t.Helper()
		a, e := db.Gateways.GetAssignment(ctx, id, uid)
		check(e)
		target := "gw-after-drain-" + a.Slug
		lease := "lease"
		if uid == fresh {
			lease = "operator-fixture"
		}
		check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": target, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": a.Slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": rec{"controlUiEnabled": true}, "allocation": rec{"leaseId": lease, "generation": 1, "claimedByUid": uid}}))
		var opID string
		if uid == fresh {
			opID, e = db.Journal.EnqueueOperation(ctx, rec{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": target, "input": rec{"source": "operator-isolated-gateway", "uid": uid, "userSlug": a.Slug, "fromGatewayId": id, "toGatewayId": target}, "steps": []any{}})
			check(e)
		} else {
			check(db.Users.SetActivationLease(ctx, uid, rec{"leaseId": "lease", "generation": 1, "sourceGatewayId": id, "sourceAssignmentEpoch": a.Epoch, "targetGatewayId": target, "status": "provisioning"}, platformstate.ActivationLeaseFence{}))
			opID = testQueueActivation(t, db, uid, a.Slug, id, target, 1)
		}
		op, e := db.Journal.GetOperation(ctx, opID)
		check(e)
		state, e := migration.ReadMove(ctx, db, *op)
		check(e)
		return state
	}
	prior, e := db.Users.Get(ctx, imported)
	check(e)
	old, signup := queue(imported), queue(fresh)
	if len(selectOperations([]platformstate.OperationRecord{old.Operation, signup.Operation}, 1000)) != 1 {
		t.Fatal("Shared activations must be serialized")
	}
	gate := signedResumeGate(t, id, old.Request.Slug, podID, "aaaaaaa", 1)
	gate.ready = true
	rows, e := db.Gateways.ListAssignments(ctx, id, 0)
	check(e)
	gate.customers = nil
	for _, a := range rows {
		gate.customers = append(gate.customers, a.Slug)
	}
	pod := surge.SurgePod{UID: podID, PodIP: "10.0.0.2", Image: "reg/gw:aaaaaaa", Ready: true, GatewayContainerRunning: true}
	d := deploymentReconciler{store: db, surge: gate.client}
	pin := old.Request.Slug
	gate.pins = append(pins, pin)
	check(d.checkMoveRoster(ctx, id, pod, &signup))
	check(d.checkMoveRoster(ctx, id, pod, &old))
	refuse := func() {
		t.Helper()
		if d.checkMoveRoster(ctx, id, pod, &signup) == nil {
			t.Fatal("unverified Shared handoff accepted")
		}
	}
	for _, pins := range [][]string{{pin, pin}, {pin, "unassigned"}, {pin, fresh}} {
		gate.pins = pins
		refuse()
	}
	gate.pins = append(pins, pin)
	check(db.Journal.PatchOperation(ctx, "restore-"+pins[3], rec{"schedulerHandoffReleased": false}, nil))
	refuse()
	check(db.Journal.PatchOperation(ctx, "restore-"+pins[3], rec{"schedulerHandoffReleased": true}, nil))
	gate.reportUID = "old"
	refuse()
	gate.reportUID = podID
	check(db.Journal.PatchOperation(ctx, *old.Assignment.UpdatedByOperationID, rec{"schedulerHandoffReleased": false}, nil))
	refuse()
	if d.checkMoveRoster(ctx, id, pod, &old) == nil {
		t.Fatal("accepted an unreleased drain receipt for the departing owner")
	}
	check(db.Journal.PatchOperation(ctx, *old.Assignment.UpdatedByOperationID, rec{"schedulerHandoffReleased": true}, nil))
	check(db.Journal.PatchOperation(ctx, old.Operation.ID, rec{"firstStartedAt": 100}, nil))
	refuse()
	check(db.Journal.PatchOperation(ctx, old.Operation.ID, rec{"firstStartedAt": platformstate.Clear}, nil))
	check(db.Journal.PatchOperation(ctx, old.Operation.ID, rec{"status": "running"}, nil))
	refuse()
	check(db.Journal.DeleteOperation(ctx, old.Operation.ID))
	check(d.checkMoveRoster(ctx, id, pod, &signup))
	check(db.Journal.DeleteOperation(ctx, signup.Operation.ID))
	check(db.Users.SetActivationLease(ctx, imported, prior.ActivationLease, platformstate.ActivationLeaseFence{}))
	// A pending return also encounters the peer pin on the Shared target.
	incoming := migration.MoveState{Source: signup.Target, Target: signup.Source, Operation: platformstate.OperationRecord{Status: "pending"}, Request: migration.HandoffRequest{From: signup.Request.To, To: id, UID: "other-user", ReturnLease: "operator-other"}}
	check(d.checkMoveEndpoint(ctx, id, pod, nil, &incoming))
	incoming.Request.UID = imported
	if d.checkMoveEndpoint(ctx, id, pod, nil, &incoming) == nil {
		t.Fatal("return accepted a user already present on Shared")
	}

	for _, state := range []migration.MoveState{old, signup} {
		check(db.Gateways.DeleteRoot(ctx, state.Request.To, nil))
	}
	for _, slug := range append(pins, fresh) {
		check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.remove-peer"}, func(tx *platformstate.Store) error {
			if err := tx.Users.SetGatewayMirror(ctx, slug, nil, nil); err != nil {
				return err
			}
			return tx.Gateways.DeleteAssignment(ctx, id, slug, nil)
		}))
		if slug != fresh {
			check(db.Journal.DeleteOperation(ctx, "restore-"+slug))
		}
	}
}
