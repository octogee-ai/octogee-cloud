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
	for _, scenario := range []string{"activity", "unstarted", "pending", "return", "instance", "generation", "assignment", "rollout", "pause", "stale", "imminent-schedule", "near-checkpoint", "scheduled", "cancel", "missing-activity", "removed", "unsupported", "unavailable", "busy-on-claim", "busy-on-enroll", "late-wake", "move-wake", "held-wake", "hydrated-wake", "busy-on-prepare", "future-owner", "new-deadline", "new-job", "terminated", "bad-schedule", "lost-prepare", "wake-before-rpc", "clock-jump"} {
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
			pendingMove := func() func() {
				check(db.Journal.CreateOperation(ctx, map[string]any{"id": scenario, "kind": "migrate-user", "status": "pending", "createdAt": *now, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "fromGatewayId": id}, "steps": []any{}}))
				return func() {
					check(db.Journal.PatchOperation(ctx, scenario, map[string]any{"status": "failed", "completedAt": *now + 100}, nil))
				}
			}
			if scenario == "busy-on-enroll" || scenario == "busy-on-claim" {
				if scenario == "busy-on-claim" {
					observe()
					*now += 1_000_000
				}
				defer pendingMove()()
				guest.state.LastStartTimestamp = "1970-01-01T00:00:00.123Z"
				if rt := observe(); number(rt.VM["startedAt"]) != 123 || rt.ParkUnsettled() || hook.prepared != 0 {
					t.Fatal("pending work stalled normal observation")
				}
				return
			}
			stuckProcess := scenario == "held-wake" || scenario == "hydrated-wake"
			hook.unsupported = scenario == "unsupported"
			old := observe()
			if scenario == "rollout" || scenario == "unavailable" || stuckProcess {
				// Use the fixture's previous release for the running guest,
				// then select its staged successor while suspended.
				rel, e := db.Gateways.GetRelease(ctx, id, 2)
				check(e)
				rel.Release = 1
				previous, e := db.Gateways.GetRelease(ctx, id, 1)
				check(e)
				if previous == nil {
					check(db.Gateways.CreateInitialRelease(ctx, *rel))
				}
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1, "desiredRelease": 1}, nil))
				instance := live().VMInstance
				instance["deploymentIntentFingerprint"] = "previous-release"
				check(db.FleetRegistry.Patch(ctx, id, map[string]any{"release": 1, "vmInstance": instance}, nil))
			}
			*now += 1_000_000
			if scenario == "lost-prepare" {
				hook.unavailable = true
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				if d.observeVM(ctx, *current, live()) == nil {
					t.Fatal("expected lost prepare reply")
				}
				// A repeated prepare would return busy. The first may
				// already have disconnected the guest, so require recovery.
				hook.unavailable, hook.busy, hook.fail = false, true, true
				if d.observeVM(ctx, *current, live()) == nil || !live().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("uncertain preparation cleared before confirmed recovery")
				}
				hook.fail = false
				if observe().ParkUnsettled() || hook.replays != 2 {
					t.Fatal("lost preparation failed to recover")
				}
				return
			}
			if scenario == "wake-before-rpc" {
				// Commit wake demand with the preparation transition so the
				// controller's local snapshot predates it.
				schema := db.Schema()
				_, e := db.Pool().Exec(ctx, `CREATE FUNCTION `+schema+`.wake_during_claim() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					NEW.vm_home := jsonb_set(NEW.vm_home,'{idleSleep,wakeRequestedAt}',NEW.vm_home#>'{idleSleep,epoch}');
					RETURN NEW;
				END $$;
				CREATE TRIGGER wake_during_claim BEFORE UPDATE ON `+schema+`.fleet_registry FOR EACH ROW
				WHEN (OLD.vm_home#>>'{idleSleep,stage}'='requested' AND NEW.vm_home#>>'{idleSleep,stage}'='preparing')
				EXECUTE FUNCTION `+schema+`.wake_during_claim()`)
				check(e)
				defer func() {
					_, e := db.Pool().Exec(ctx, "DROP TRIGGER wake_during_claim ON "+schema+".fleet_registry; DROP FUNCTION "+schema+".wake_during_claim()")
					check(e)
				}()
				if observe().ParkUnsettled() || hook.prepared != 0 || hook.replays != 0 {
					t.Fatal("disconnected after a post committed before preparation")
				}
				return
			}
			if scenario == "unsupported" {
				if observe().ParkUnsettled() || hook.prepared != 0 {
					t.Fatal("guest without lifecycle support lost its route")
				}
				return
			}
			if scenario == "unavailable" || stuckProcess {
				hook.unavailable = true
				step := func() error {
					current, e := db.Gateways.GetRoot(ctx, id)
					check(e)
					return d.observeVM(ctx, *current, live())
				}
				if step() == nil {
					t.Fatal("expected uncertain prepare")
				}
				if stuckProcess {
					state := "held"
					if scenario == "hydrated-wake" {
						state = "hydrated"
					}
					hb := live().Heartbeat
					hb["openclawProcess"] = map[string]any{"state": state}
					check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": hb}, nil))
					defer func() { check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": before.Heartbeat}, nil)) }()
				}
				*now += 100000
				if step() == nil && !stuckProcess || !live().ParkUnsettled() {
					t.Fatal("guest with failed wake was published")
				}
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2}, nil))
				*now += 100000
				beforeRuntime, beforeRev, e := db.Gateways.GetVMRuntime(ctx, id)
				check(e)
				defer func() { check(db.Gateways.PutVMRuntime(ctx, id, beforeRuntime)) }()
				e = step()
				_, afterRev, er := db.Gateways.GetVMRuntime(ctx, id)
				check(er)
				current, er := db.Gateways.GetRoot(ctx, id)
				check(er)
				if !live().ParkUnsettled() || (beforeRev == afterRev && *current.LiveRelease == 1) {
					t.Fatal("unavailable supervisor blocked repair rollout", e)
				}
				return
			}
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
			if scenario == "future-owner" {
				a, e := db.Gateways.GetAssignment(ctx, id, uid)
				check(e)
				defer func(old platformstate.GatewayAssignment) { check(db.Gateways.PutAssignment(ctx, old)) }(*a)
				a.CreatedAt = *now + 1
				check(db.Gateways.PutAssignment(ctx, *a))
				if observe().ParkUnsettled() || hook.prepared != 0 {
					t.Fatal("claimed sleep before assignment creation")
				}
				return
			}
			if scenario == "bad-schedule" {
				rename := func(from, to string) {
					_, e := db.Pool().Exec(ctx, "ALTER TABLE "+db.Schema()+"."+from+" RENAME TO "+to)
					check(e)
				}
				rename("gateway_tickets", "unavailable_tickets")
				defer rename("unavailable_tickets", "gateway_tickets")
				guest.state.LastStartTimestamp = "1970-01-01T00:00:00.123Z"
				if rt := observe(); number(rt.VM["startedAt"]) != 123 || rt.ParkUnsettled() || hook.prepared != 0 {
					t.Fatal("unavailable schedule blocked VM observation")
				}
				return
			}
			if scenario == "unstarted" || scenario == "stale" || scenario == "imminent-schedule" || scenario == "busy-on-prepare" {
				old.VMHome["idleSleep"] = map[string]any{"epoch": *now, "uid": uid, "slug": value(root.BuilderSlug), "leaseId": root.Allocation.LeaseID, "generation": root.Allocation.Generation, "instanceId": guest.state.ID, "assignmentEpoch": 1, "assignedAt": 1, "stage": "requested"}
				if scenario == "imminent-schedule" {
					nestedMap(old.VMHome, "idleSleep")["nextWakeAt"] = *now + 100000
					patch(old.VMHome)
					*now += 80000
					if observe().ParkUnsettled() || hook.prepared != 0 {
						t.Fatal("started preparation with work imminent")
					}
					return
				}
				patch(old.VMHome)
				if scenario == "busy-on-prepare" {
					defer pendingMove()()
					if observe().ParkUnsettled() || hook.prepared != 0 {
						t.Fatal("pending migration did not cancel unstarted sleep")
					}
					return
				}
				if scenario == "stale" {
					stale := live()
					current, e := db.Gateways.GetRoot(ctx, id)
					check(e)
					observe()
					*now += 100000
					_ = d.observeVM(ctx, *current, stale)
					if rt := live(); nestedMap(rt.VMHome, "idleSleep")["prepared"] != true || rt.VMHome["parkRequestedAt"] == nil {
						t.Fatal("stale request erased a prepared sleep")
					}
					return
				}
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
			schedule := func() func() {
				ticket := platformstate.GatewayTicket{TicketID: scenario, UID: uid, GatewayID: id, ExpiresAt: *now + 1_000_000, Grant: map[string]any{"purpose": "owner-automation-schedule", "nextRunAtMs": *now + 10_000}}
				check(db.Access.PutScheduleTicket(ctx, ticket))
				return func() {
					liveTicket, e := db.Access.GetGatewayTicket(ctx, scenario)
					check(e)
					check(db.Access.DeleteGatewayTicket(ctx, scenario, liveTicket.Revision))
				}
			}
			switch scenario {
			case "clock-jump":
				// A controller delay or clock change cannot bring the
				// database's cron replay cutoff into the future.
				*now += 30000
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				observe()
				observe()
				var dbNow int64
				check(db.Pool().QueryRow(ctx, "SELECT (extract(epoch FROM clock_timestamp())*1000)::bigint").Scan(&dbNow))
				if hook.replays != 1 || hook.wokeAt > dbNow {
					t.Fatal("cron wake extended past database time", hook.wokeAt, dbNow)
				}
				return
			case "new-deadline":
				defer schedule()()
				at := cp.VMHome["parkRequestedAt"]
				cp.VMHome["checkpointAcknowledgedAt"] = at
				cp.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": guest.state.ID}
				patch(cp.VMHome)
				observe()
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 || len(guest.events) != 0 {
					t.Fatal("suspended through newly scheduled job")
				}
				return
			case "terminated":
				guest.state.Status = "TERMINATED"
				if rt := observe(); rt.VMHome["parkRequestedAt"] != nil || !rt.ParkUnsettled() {
					t.Fatal("terminated guest kept checkpoint request or lost replay")
				}
				observe()
				if guest.state.Status != "RUNNING" || observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("terminated guest did not restart and recover")
				}
				return
			case "near-checkpoint", "cancel", "missing-activity":
				if scenario == "near-checkpoint" {
					intent["nextWakeAt"] = *now + 100000
					*now += 80000
				} else {
					*now += 100000
				}
				if scenario == "missing-activity" {
					delete(cp.VMHome, "idleActivityAt")
				}
				patch(cp.VMHome)
				home := observe().VMHome
				if nestedMap(home, "idleSleep")["wakeRequestedAt"] == nil || home["idleActivityAt"] != cp.VMHome["idleActivityAt"] {
					t.Fatal("checkpoint cancellation lost wake or changed user activity")
				}
				observe()
				if rt := observe(); rt.ParkUnsettled() || rt.VMHome["idleActivityAt"] != cp.VMHome["idleActivityAt"] {
					t.Fatal("cancelled park reset user activity")
				}
				return
			case "move-wake":
				defer pendingMove()()
				intent["wakeRequestedAt"] = *now
				patch(cp.VMHome)
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 || len(guest.events) != 0 {
					t.Fatal("waiting migration prevented wake cancellation")
				}
				return
			case "late-wake":
				at := cp.VMHome["parkRequestedAt"]
				cp.VMHome["checkpointAcknowledgedAt"] = at
				cp.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": guest.state.ID}
				patch(cp.VMHome)
				stale := live()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				check(db.SleepState.RequestMattermostWake(ctx, id, *now))
				_ = d.observeVM(ctx, *current, stale)
				if guest.state.Status != "RUNNING" || len(guest.events) > 0 {
					t.Fatal("suspended after a post committed before park validation")
				}
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("interrupted park lost wake recovery")
				}
				return
			case "pending":
				if e := db.SleepState.RequestMattermostWake(ctx, id, 0); e == nil {
					t.Fatal("invalid wake accepted")
				}
				// Ingress timestamps are on the database clock, while the
				// controller has advanced ahead of it since enrollment.
				var posted int64
				check(db.Pool().QueryRow(ctx, "SELECT floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint").Scan(&posted))
				check(db.SleepState.RequestMattermostWake(ctx, id, posted-10000))
				if home := live().VMHome; nestedMap(home, "idleSleep")["wakeRequestedAt"] != nil || number(home["idleActivityAt"]) != start {
					t.Fatal("delayed pre-sleep post woke the guest")
				}
				check(db.SleepState.RequestMattermostWake(ctx, id, posted))
				if number(nestedMap(live().VMHome, "idleSleep")["wakeRequestedAt"]) != posted {
					t.Fatal("controller clock skew dropped current post")
				}
				*now += 3000
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				home := live().VMHome
				if number(nestedMap(home, "idleSleep")["wakeRequestedAt"]) != posted || number(home["idleActivityAt"]) != *now {
					t.Fatal("second post reset wake transition time or lost activity")
				}
				observe()
				if observe().ParkUnsettled() || hook.sleptAt <= posted-10000 || hook.sleptAt > posted {
					t.Fatal("replay window missed current post", hook.sleptAt, posted)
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
			case "removed":
				check(db.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": nil}, nil))
				defer func() {
					check(db.Gateways.PatchRoot(ctx, id, map[string]any{"allocation": map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": root.Allocation.LeaseID, "generation": root.Allocation.Generation, "claimedByUid": uid}}, nil))
				}()
				rt := observe()
				if rt.ParkUnsettled() || hook.replays != 0 {
					t.Fatal("removed allocation retained the prior owner's sleep receipt")
				}
				routes, e := vmRoutes([]platformstate.FleetRegistryRecord{*rt})
				check(e)
				if routes[id] != "" {
					t.Fatal("unconfirmed guest published after allocation removal")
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
				rt := observe()
				if hook.replays != 0 || len(guest.events) > 0 {
					t.Fatal("obsolete receipt caused replay")
				}
				if scenario == "instance" {
					if rt.ParkUnsettled() {
						t.Fatal("obsolete receipt blocked replacement")
					}
					return
				}
				routes, e := vmRoutes([]platformstate.FleetRegistryRecord{*rt})
				check(e)
				if !rt.ParkUnsettled() || routes[id] != "" {
					t.Fatal("unrecovered VM published after assignment change")
				}
				hook.recoveryFloor = *now
				if observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("current owner failed to recover")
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
			if scenario == "scheduled" {
				intent["nextWakeAt"] = *now + 1_000_000
			}
			ack(cp)
			if scenario == "new-job" {
				defer schedule()()
				observe()
				if guest.state.Status != "RUNNING" || observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("new job did not wake suspended guest")
				}
				return
			}
			if scenario == "scheduled" {
				*now += 1_000_000
				home := observe().VMHome
				if guest.state.Status != "RUNNING" || number(nestedMap(home, "idleSleep")["wakeRequestedAt"]) != *now {
					t.Fatal("missing scheduled wake transition time")
				}
				return
			}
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
			firstEpoch, firstWake := hook.wakeEpoch, hook.wokeAt
			hook.fail, hook.wokeAt = false, 0
			*now += 1000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
			ack(observe())
			*now += 50000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
			observe()
			if observe().ParkUnsettled() || hook.wokeAt <= firstWake || hook.wakeEpoch <= firstEpoch {
				t.Fatal("replay window omitted second suspension")
			}
		})
	}
}
