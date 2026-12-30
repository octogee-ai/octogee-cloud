package controller

import (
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

// With matching releases a customer can wake the same VM directly. The
// allocation advances one generation before the controller rechecks custody.
func TestPostgresAutomaticReturnWakeAfterSharedDrain(t *testing.T) {
	t.Parallel()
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
	f.expectWake()
	root, err := db.Gateways.GetRoot(ctx, f.id)
	f.check(err)
	owner, err := db.Users.Get(ctx, f.uid)
	f.check(err)
	rt := f.runtime()
	if root.Allocation.Generation != 4 || owner.ActivationLease["status"] != "provisioning" {
		t.Fatal("expected next generation provisioning")
	}
	// An unused lease can skip generation 4. Reusing the old return's
	// own generation must fail even when the lease and allocation agree.
	for gen, want := range map[int]bool{3: false, 5: true} {
		root.Allocation.Generation, owner.ActivationLease["generation"] = gen, gen
		if ok, err := adminapi.FrozenReturn(ctx, db, root, rt, owner, f.now); err != nil || ok != want {
			t.Fatalf("provisioning generation %d: allowed=%v, want %v: %v", gen, ok, want, err)
		}
	}
	root.Allocation.Generation, owner.ActivationLease["generation"] = 4, 4
	for key, bad := range map[string]any{
		"leaseId": "another", "targetGatewayId": "gw-other", "sourceGatewayId": "shared-old",
		"sourceAssignmentEpoch": f.epoch - 1, "generation": 5,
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
}
