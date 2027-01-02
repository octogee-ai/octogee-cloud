package controller

import (
	"fmt"
	"maps"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// The native return commits epoch 186 to 187. A rollout drains the owner's Shared
// assignment before the first prewarm while the returned VM stays suspended.
func automaticReturn(t *testing.T) *heldGuestFixture {
	t.Helper()
	f := newHeldGuest(t)
	returned := f.op("builder-return-" + f.id + "-g3")
	type rec = map[string]any
	f.epoch = 187
	f.check(f.db.Gateways.PatchAssignment(t.Context(), f.source, f.uid, rec{"epoch": f.epoch}, nil))
	out := maps.Clone(returned.Output)
	out["sharedMoveVersion"] = "1"
	f.check(f.db.Journal.PatchOperation(t.Context(), returned.ID, rec{
		"output":           out,
		"schedulerHandoff": rec{"forwardRecovery": rec{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": f.epoch - 1}},
	}, nil))
	return f
}

func TestPostgresAutomaticReturnPrewarmAfterSharedDrain(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"live move", "durable rebuild"} {
		t.Run(name, func(t *testing.T) {
			f := automaticReturn(t)
			f.moveOwner("shared-replacement")
			f.demand()
			id := f.enqueue(3)
			if name == "durable rebuild" {
				ctx := t.Context()
				row, err := f.db.Gateways.GetAssignment(ctx, f.source, f.uid)
				f.check(err)
				move := f.op(*row.UpdatedByOperationID)
				type rec = map[string]any
				in := maps.Clone(move.Input)
				in["durableRebuild"], in["expectedSourceEpoch"] = true, row.Epoch-1
				f.check(f.db.Journal.PatchOperation(ctx, move.ID, rec{
					"input": in, "schedulerHandoff": rec{}, "output": rec{"sharedRebuildVersion": "1", "phase": "complete"},
				}, nil))
				if _, err := readParkedGuest(ctx, f.db, f.op(id), f.now); err == nil {
					t.Fatal("accepted a rebuild without a restore plan")
				}
				in["plannedSharedRestore"] = rec{"targetPodUid": "replacement-pod"}
				f.check(f.db.Journal.PatchOperation(ctx, move.ID, rec{"input": in}, nil))
			}
			f.finish(id, 3)
			f.expectWake()
		})
	}
}

func TestPostgresAutomaticReturnRequiresProvenSharedDrain(t *testing.T) {
	t.Parallel()
	f := automaticReturn(t)
	f.moveOwner("shared-replacement")
	ctx, db := t.Context(), f.db
	type rec = map[string]any
	row, err := db.Gateways.GetAssignment(ctx, f.source, f.uid)
	f.check(err)
	move := f.op(*row.UpdatedByOperationID)
	root, err := db.Gateways.GetRoot(ctx, f.id)
	f.check(err)
	rt := f.runtime()
	owner, err := db.Users.Get(ctx, f.uid)
	f.check(err)
	want := func(label string, operator string, expect bool) {
		t.Helper()
		if ok, err := adminapi.FrozenPrewarmReturn(ctx, db, root, rt, owner, f.now, operator); err != nil || ok != expect {
			t.Fatalf("%s: frozen return is %v, want %v: %v", label, ok, expect, err)
		}
	}
	want("intact single drain", "", true)
	want("operator return supplied", root.UpdatedBy, false)
	root.Allocation.Generation++
	want("different generation", "", false)
	root.Allocation.Generation--
	lease := root.Allocation.LeaseID
	root.Allocation.LeaseID = "operator-reserved"
	want("operator allocation", "", false)
	root.Allocation.LeaseID = lease
	managed := owner.OpenClaw.ManagedBy
	owner.OpenClaw.ManagedBy = "operator"
	want("operator management", "", false)
	owner.OpenClaw.ManagedBy = managed
	returned := f.op(root.UpdatedBy)
	other := maps.Clone(returned.Output)
	other["returnInstance"] = "456"
	for _, tc := range []struct {
		name, id, field   string
		invalid, original any
	}{
		{"other VM", returned.ID, "output", other, returned.Output},
		{"operator origin", returned.ID, "origin", "operator", "automatic"},
		{"unreleased scheduler", returned.ID, "schedulerHandoffReleased", false, true},
		{"missing epoch", move.ID, "schedulerHandoff", rec{}, move.SchedulerHandoff},
		{"cutover differs from assignment", move.ID, "cutoverCommittedAt", row.UpdatedAt - 1, row.UpdatedAt},
		{"manual move", move.ID, "origin", "operator", "automatic"},
	} {
		f.check(db.Journal.PatchOperation(ctx, tc.id, rec{tc.field: tc.invalid}, nil))
		want(tc.name, "", false)
		f.check(db.Journal.PatchOperation(ctx, tc.id, rec{tc.field: tc.original}, nil))
	}
	want("restored evidence", "", true)

	// A direct link to the current assignment is insufficient if two moves
	// claim the same source epoch.
	f.check(db.Journal.CreateOperation(ctx, rec{
		"id": "duplicate-drain", "kind": "migrate-user", "origin": "automatic", "status": "succeeded",
		"createdAt": move.CreatedAt, "startedAt": *move.StartedAt, "cutoverCommittedAt": *move.CutoverCommittedAt,
		"completedAt": *move.CompletedAt, "schedulerHandoffReleased": true, "schedulerHandoff": move.SchedulerHandoff,
		"createdBy": *move.CreatedBy, "inputUid": f.uid, "gatewayId": f.source,
		"input": move.Input, "output": move.Output, "steps": []any{},
	}))
	want("ambiguous epoch", "", false)
}

func TestPostgresAutomaticReturnAcrossSharedDrains(t *testing.T) {
	t.Parallel()
	f := automaticReturn(t)
	ctx, db := t.Context(), f.db
	f.check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "shared-d", "gatewayClass": "shared", "imageProfile": "standard", "configSchemaVersion": 1,
		"desiredStatus": "running", "desiredRelease": 1, "latestRelease": 1,
		"createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
	}))
	ids := drainSharedChain(t, ctx, db, f.uid, f.slug, f.epoch, f.now-60, f.source, "shared-b", "shared-c", "shared-d")
	root, err := db.Gateways.GetRoot(ctx, f.id)
	f.check(err)
	rt := f.runtime()
	owner, err := db.Users.Get(ctx, f.uid)
	f.check(err)
	requireSharedChain(t, ctx, db, ids, func() (bool, error) {
		return adminapi.FrozenReturn(ctx, db, root, rt, owner, f.now)
	})
}

// With matching releases a customer can wake the same VM directly, even
// when an unused request advanced the lease without claiming the guest.
func TestPostgresAutomaticReturnWakeAfterSharedDrain(t *testing.T) {
	t.Parallel()
	for _, generation := range []int{4, 5} {
		t.Run(fmt.Sprintf("generation-%d", generation), func(t *testing.T) {
			f := automaticReturn(t)
			f.moveOwner("shared-replacement")
			ctx, db := t.Context(), f.db
			_, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
				GatewayID: f.source, ExpectedLatestRelease: 1, CreatedAt: f.now, CreatedBy: "fixture", UpdatedBy: "fixture",
				Payload: f.release(1).Payload, PayloadHash: f.release(1).PayloadHash, Activate: true,
			})
			f.check(err)
			f.check(db.Gateways.PatchRoot(ctx, f.source, map[string]any{"liveRelease": 2}, nil))
			f.demand()
			if generation == 4 {
				f.expectWake()
			} else {
				requestAfterUnusedLease(t, f)
			}
			root, err := db.Gateways.GetRoot(ctx, f.id)
			f.check(err)
			owner, err := db.Users.Get(ctx, f.uid)
			f.check(err)
			rt := f.runtime()
			if root.Allocation.Generation != generation || root.Allocation.LeaseID != fmt.Sprintf("lease-g%d", generation) ||
				owner.ActivationLease["status"] != "provisioning" || owner.ActivationLease["targetGatewayId"] != f.id {
				t.Fatal("expected next generation provisioning")
			}
			// Reusing the return generation fails even if the lease and allocation agree.
			root.Allocation.Generation, owner.ActivationLease["generation"] = 3, 3
			if ok, err := adminapi.FrozenReturn(ctx, db, root, rt, owner, f.now); err != nil || ok {
				t.Fatalf("reused return generation: allowed=%v, err=%v", ok, err)
			}
			root.Allocation.Generation, owner.ActivationLease["generation"] = generation, generation
			for key, bad := range map[string]any{
				"leaseId": "another", "targetGatewayId": "gw-other", "sourceGatewayId": "shared-old",
				"sourceAssignmentEpoch": f.epoch - 1, "generation": generation + 1,
			} {
				old := owner.ActivationLease[key]
				owner.ActivationLease[key] = bad
				if ok, err := adminapi.FrozenReturn(ctx, db, root, rt, owner, f.now); err != nil || ok {
					t.Fatalf("wake with a different %s: allowed=%v err=%v", key, ok, err)
				}
				owner.ActivationLease[key] = old
			}
			f.now += 10
			f.check(f.d.observeVM(ctx, *root, rt))
			if f.guest.state.Status != "RUNNING" {
				t.Fatal("returned VM did not resume")
			}
		})
	}
}

func requestAfterUnusedLease(t *testing.T, f *heldGuestFixture) {
	t.Helper()
	ctx, db := t.Context(), f.db
	owner, err := db.Users.Get(ctx, f.uid)
	f.check(err)
	request := owner.ActivationLease
	fence := platformstate.ActivationLeaseFence{HasGeneration: true, Generation: new(4), HasLeaseID: true, LeaseID: new("lease-g4"), Statuses: []string{"requested"}}
	// Model Admin cancellation before the request claims a guest.
	if request["targetGatewayId"] != nil || request["activationOperationId"] != nil {
		t.Fatal("request already allocated")
	}
	f.now++
	parked := maps.Clone(request)
	parked["status"], parked["reason"] = "parked", "admin-cancel"
	parked["metadata"] = map[string]any{"cancelledAt": f.now, "cancelledBy": "fixture"}
	f.check(db.Users.SetActivationLease(ctx, f.uid, parked, fence))
	root, err := db.Gateways.GetRoot(ctx, f.id)
	f.check(err)
	if root.Allocation.Generation != 3 || root.DesiredStatus != "paused" || len(f.guest.events) > 0 {
		t.Fatal("unused request touched the parked guest")
	}
	f.now++
	request["leaseId"], request["generation"], request["requestedAt"] = "lease-g5", 5, f.now
	fence.Statuses = []string{"parked"}
	f.check(db.Users.SetActivationLease(ctx, f.uid, request, fence))
	body := fmt.Sprintf(`{"leaseId":"lease-g5","generation":5,"sourceGatewayId":%q,"sourceAssignmentEpoch":%d,"sizingKey":"retained","sizingTier":"s"}`, f.source, f.epoch)
	for _, step := range []string{"home/prepare", "isolated-gateway/allocate"} {
		if code, response := f.post("users/"+f.uid+"/"+step, body); code != 200 {
			t.Fatalf("%s: %d %s", step, code, response)
		}
	}
}

func TestPostgresCheckpointDuringPrewarm(t *testing.T) {
	t.Parallel()
	f := automaticReturn(t)
	ctx := t.Context()
	first := f.finish(f.enqueue(2), 2)
	f.moveOwner("shared-next")
	f.finish(f.enqueue(4), 4)
	f.moveOwner("shared-last")

	// A checkpoint from the first update can outlive both its guest release
	// and its Shared assignment. The acknowledgement still names the return.
	rt := f.runtime()
	last := rt.VMHome["lastCheckpoint"].(map[string]any)
	root, err := f.db.Gateways.GetRoot(ctx, f.id)
	f.check(err)
	owner, err := f.db.Users.Get(ctx, f.uid)
	f.check(err)
	expect := func(label string, at int64, want bool) {
		t.Helper()
		last["completedAt"] = at
		ok, err := adminapi.FrozenReturn(ctx, f.db, root, rt, owner, f.now)
		if err != nil || ok != want {
			t.Fatalf("%s: got %v, want %v: %v", label, ok, want, err)
		}
	}
	at := number(first.Output["guestVerifiedAt"]) - 1
	expect("before update", *first.StartedAt-1, false)
	expect("after verification", at+2, false)
	expect("between updates", *first.CompletedAt+1, false)
	expect("during verified update", at, true)

	type rec = map[string]any
	returned := f.op("builder-return-" + f.id + "-g3")
	f.check(f.db.Journal.PatchOperation(ctx, returned.ID, rec{"completedAt": *returned.CutoverCommittedAt - 1}, nil))
	expect("acknowledgement after return completion", at, false)
	f.check(f.db.Journal.PatchOperation(ctx, returned.ID, rec{"completedAt": *returned.CompletedAt}, nil))
	expect("acknowledgement within return", at, true)

	f.check(f.db.Journal.CreateOperation(ctx, rec{
		"id": "overlapping-update", "kind": first.Kind, "status": first.Status,
		"createdAt": first.CreatedAt, "startedAt": *first.StartedAt, "completedAt": *first.CompletedAt,
		"createdBy": "fixture", "gatewayId": f.id, "inputUid": f.uid,
		"input": first.Input, "output": first.Output, "steps": []any{},
	}))
	expect("two matching updates", at, false)
	f.check(f.db.Journal.PatchOperation(ctx, "overlapping-update", rec{"startedAt": platformstate.Clear, "status": "failed", "output": rec{"prewarmState": "superseded"}}, nil))
	expect("only one matching update", at, true)

	other := maps.Clone(first.Input)
	other["generation"] = 2
	f.check(f.db.Journal.PatchOperation(ctx, first.ID, rec{"input": other}, nil))
	expect("different lease generation", at, false)
	f.check(f.db.Journal.PatchOperation(ctx, first.ID, rec{"input": first.Input}, nil))
	for _, field := range []string{"retainedVersion", "homeDiskId", "bootDiskId", "bootImageId", "instanceId", "previousInstanceId"} {
		output := maps.Clone(first.Output)
		output[field] = "999"
		f.check(f.db.Journal.PatchOperation(ctx, first.ID, rec{"output": output}, nil))
		expect("changed "+field, at, false)
	}
	f.check(f.db.Journal.PatchOperation(ctx, first.ID, rec{"output": first.Output, "status": "failed"}, nil))
	expect("failed update", at, false)
	f.check(f.db.Journal.PatchOperation(ctx, first.ID, rec{"status": "succeeded"}, nil))
	f.check(f.db.FleetRegistry.Patch(ctx, f.id, rec{"vmHome": rt.VMHome}, nil))
	f.finish(f.enqueue(3), 3)
	f.demand()
	f.expectWake()
}
