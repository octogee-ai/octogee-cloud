package controller

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func verifyIdleVMInterleavings(t *testing.T, d *deploymentReconciler, guest *warmVM, root *platformstate.GatewayRoot, now *int64) {
	id, uid := root.GatewayID, value(root.OwnerUID)
	db := d.store
	start, originalHook, originalVM := *now, d.vmSleep, *guest
	before, err := db.FleetRegistry.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"activity", "unstarted", "pending", "return", "instance", "generation", "assignment", "rollout", "pause"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			defer func() {
				*now, d.vmSleep, *guest = start, originalHook, originalVM
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running", "desiredRelease": 2, "liveRelease": 2}, nil))
				check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 1}, nil))
				check(db.FleetRegistry.Patch(ctx, id, map[string]any{"release": before.Release, "vmHome": before.VMHome, "vm": before.VM, "vmInstance": before.VMInstance}, nil))
			}()
			hook := &idleVMHook{t: t, id: id, vm: guest}
			d.vmSleep = hook
			live := func() *platformstate.FleetRegistryRecord { rt, e := db.FleetRegistry.Get(ctx, id); check(e); return rt }
			observe := func() *platformstate.FleetRegistryRecord {
				t.Helper()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				check(d.observeVM(ctx, *current, live()))
				return live()
			}
			patch := func(home map[string]any) { check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": home}, nil)) }
			old := observe()
			if scenario == "rollout" {
				// Use the fixture's previous release for the running guest,
				// then select its staged successor while suspended.
				rel, e := db.Gateways.GetRelease(ctx, id, 2)
				check(e)
				rel.Release = 1
				check(db.Gateways.CreateInitialRelease(ctx, *rel))
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1, "desiredRelease": 1}, nil))
				check(db.FleetRegistry.Patch(ctx, id, map[string]any{"release": 1}, nil))
			}
			*now += 1_000_000
			if scenario == "activity" {
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				check(d.observeVM(ctx, *current, old))
				if hook.prepared != 0 || live().ParkUnsettled() {
					t.Fatal("slept after activity raced enrollment")
				}
				return
			}
			if scenario == "unstarted" {
				old.VMHome["idleSleep"] = map[string]any{"epoch": *now, "uid": uid, "slug": value(root.BuilderSlug), "leaseId": root.Allocation.LeaseID, "generation": root.Allocation.Generation, "instanceId": guest.state.ID, "assignmentEpoch": 1, "assignedAt": 1, "stage": "requested"}
				patch(old.VMHome)
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				if observe().ParkUnsettled() || hook.prepared != 0 || hook.replays != 0 {
					t.Fatal("unstarted sleep replayed")
				}
				return
			}
			cp := observe()
			intent := nestedMap(cp.VMHome, "idleSleep")
			if intent["prepared"] != true {
				t.Fatal("not prepared")
			}
			*now += 1000
			switch scenario {
			case "pending":
				first := *now
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, first))
				*now += 3000
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				home := live().VMHome
				if number(nestedMap(home, "idleSleep")["wakeRequestedAt"]) != first || number(home["idleActivityAt"]) != *now {
					t.Fatal("second post reset wake transition time or lost activity")
				}
				return
			case "return":
				intent["wakeRequestedAt"], intent["returnRequestedAt"] = *now, *now
				patch(cp.VMHome)
				observe()
				observe()
				if rt := observe(); rt.ParkUnsettled() || number(rt.VMHome["idleActivityAt"]) != start {
					t.Fatal("return retry lost its hold or reset user activity")
				}
				*now += 1_000_000
				if !observe().ParkUnsettled() {
					t.Fatal("abandoned return blocked sleep indefinitely")
				}
				return
			case "instance", "generation", "assignment":
				switch scenario {
				case "instance":
					intent["instanceId"] = "111"
				case "generation":
					intent["generation"] = root.Allocation.Generation - 1
				case "assignment":
					check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 2}, nil))
				}
				patch(cp.VMHome)
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				if rt := observe(); rt.ParkUnsettled() || hook.replays != 0 || len(guest.events) > 0 {
					t.Fatal("obsolete receipt blocked new owner or caused replay")
				}
				return
			}
			ack := func(rt *platformstate.FleetRegistryRecord) {
				at := rt.VMHome["parkRequestedAt"]
				rt.VMHome["checkpointAcknowledgedAt"] = at
				rt.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": guest.state.ID}
				patch(rt.VMHome)
				if observe().VM["status"] != "SUSPENDED" {
					t.Fatal("not parked")
				}
			}
			ack(cp)
			if scenario == "rollout" {
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2}, nil))
			}
			check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
			observe()
			if guest.state.Status != "RUNNING" {
				t.Fatal("pinned guest did not wake")
			}
			if scenario == "rollout" {
				if observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("no replay before rollout")
				}
				return
			}
			hook.fail = true
			current, e := db.Gateways.GetRoot(ctx, id)
			check(e)
			if e = d.observeVM(ctx, *current, live()); e == nil || hook.wokeAt == 0 {
				t.Fatal("expected failed replay")
			}
			firstEpoch := hook.wakeEpoch
			hook.fail, hook.wokeAt = false, 0
			*now += 1000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
			ack(observe())
			*now += 50000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
			observe()
			if observe().ParkUnsettled() || hook.wokeAt != *now || hook.wakeEpoch <= firstEpoch {
				t.Fatal("replay window omitted second suspension")
			}
		})
	}
}
