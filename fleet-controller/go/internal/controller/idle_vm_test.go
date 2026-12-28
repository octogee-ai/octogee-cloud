package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

// Pause the initiating pass as soon as PostgreSQL commits the first
// replay window. A second reconciler can then dispatch that window.
type afterVMCommit struct {
	queryCounter
	after func()
}

func (c *afterVMCommit) TraceQueryEnd(_ context.Context, _ *pgx.Conn, event pgx.TraceQueryEndData) {
	if event.CommandTag.String() == "COMMIT" && c.after != nil {
		c.after()
	}
}

// Advance the fixture's inactivity window without advancing PostgreSQL time.
func ageIdleVM(t *testing.T, db *platformstate.Store, rt *platformstate.FleetRegistryRecord) *platformstate.FleetRegistryRecord {
	t.Helper()
	at, err := db.FleetRegistry.ServerNowMillis(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt.VMHome["idleActivityAt"] = at - 1_000_000
	if err := db.FleetRegistry.Patch(t.Context(), rt.GatewayID, map[string]any{"vmHome": rt.VMHome}, nil); err != nil {
		t.Fatal(err)
	}
	rt, err = db.FleetRegistry.Get(t.Context(), rt.GatewayID)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func verifyIdleVMInterleavings(t *testing.T, d *deploymentReconciler, guest *warmVM, root *platformstate.GatewayRoot, now *int64) {
	id, uid := root.GatewayID, value(root.OwnerUID)
	db := d.store
	start, originalHook, originalVM := *now, d.vmSleep, *guest
	before, err := db.FleetRegistry.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := db.Gateways.GetAssignment(t.Context(), id, uid)
	if err != nil || assignment == nil {
		t.Fatal("missing fixture assignment", err)
	}
	for _, scenario := range []string{
		"activity", "unstarted", "pending", "return", "instance", "generation",
		"assignment", "rollout", "pause", "stale", "imminent-schedule", "near-checkpoint",
		"scheduled", "cancel", "missing-activity", "removed", "unsupported", "unavailable",
		"busy-on-claim", "busy-on-enroll", "late-wake", "move-wake", "held-wake", "hydrated-wake",
		"busy-on-prepare", "future-owner", "new-deadline", "new-job", "terminated", "bad-schedule",
		"lost-prepare", "wake-before-rpc", "clock-jump", "zero-epoch", "wrong-slug", "reassign-before-rpc",
		"owner-lock", "late-lease", "late-return", "db-activity", "paused-unassigned", "prepare-lock", "reassigned-post", "wake-contention", "invalid-replacement",
		"overlap", "renewed-post", "dispatch-claim", "parallel-ingress", "root-change", "crash-before-dispatch", "delayed-claim",
		"late-prepare", "lease-before-rpc", "renew-after-retirement", "post-before-activation", "epoch-before-activation", "active-ticket", "later-ticket",
	} {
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
				check(db.Gateways.PutAssignment(ctx, *assignment))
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
					ageIdleVM(t, db, observe())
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
			old := ageIdleVM(t, db, observe())
			enrolled := number(old.VMHome["idleActivityAt"])
			if scenario == "rollout" || scenario == "unavailable" || stuckProcess || scenario == "paused-unassigned" {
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
			verifyOwnerLock := func() {
				for _, table := range []string{"users", "gateway_assignments"} {
					_, e := db.Pool().Exec(ctx, "SELECT 1 FROM "+db.Schema()+"."+table+" WHERE uid=$1 FOR NO KEY UPDATE NOWAIT", uid)
					var pgErr *pgconn.PgError
					if !errors.As(e, &pgErr) || pgErr.Code != "55P03" {
						t.Errorf("owner writable during lifecycle: %s %v", table, e)
					}
				}
			}
			// Trigger a competing pass immediately after a committed claim or
			// lifecycle call, before the first pass can persist its next step.
			afterCommit := func() *afterVMCommit {
				trace := &afterVMCommit{}
				cfg := db.Pool().Config()
				cfg.ConnConfig.Tracer = trace
				pool, e := pgxpool.NewWithConfig(ctx, cfg)
				check(e)
				t.Cleanup(func() { d.store = db; pool.Close() })
				d.store = platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: db.Schema()})
				return trace
			}
			if scenario == "late-prepare" {
				hook.unrecordedPreparation = true
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				trace := afterCommit()
				hook.onPrepare = func() {
					trace.after = func() {
						trace.after = nil
						hook.fail = true
						if !errors.Is(d.observeVM(ctx, *current, live()), errIdleVMWakeUnavailable) || hook.replays != 1 {
							t.Fatal("expected uncertain wake before persisting preparation")
						}
						hook.fail = false
					}
				}
				e = d.observeVM(ctx, *current, live())
				if e != nil && !errors.Is(e, errIdleVMChanged) {
					t.Fatal(e)
				}
				if rt := live(); nestedMap(rt.VMHome, "idleSleep")["lastSeenPostByChannel"] != nil || rt.VMHome["parkRequestedAt"] != nil {
					t.Fatal("late preparation overwrote dispatched wake")
				}
				if observe().ParkUnsettled() || hook.replays != 2 {
					t.Fatal("failed to complete interrupted wake")
				}
				return
			}
			if scenario == "lease-before-rpc" {
				owner, e := db.Users.Get(ctx, uid)
				check(e)
				defer func() {
					check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
				}()
				trace := afterCommit()
				updated := false
				trace.after = func() {
					if nestedMap(live().VMHome, "idleSleep")["stage"] != "preparing" {
						return
					}
					trace.after = nil
					lease := maps.Clone(owner.ActivationLease)
					lease["lastActiveAt"] = *now - 1
					check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
					updated = true
				}
				if observe().ParkUnsettled() || hook.prepared != 0 || hook.replays != 0 || !updated {
					t.Fatal("prepared despite recent activity committed just before dispatch")
				}
				return
			}
			if scenario == "overlap" {
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				hook.onPrepare = func() {
					target := sleepdriver.GatewaySleepTarget{GatewayID: id, SleepEpoch: *now, PreviousOrigin: "http://" + guest.state.InternalIP}
					_ = d.postWakeIdleVM(ctx, *current, live(), target)
					if hook.replays != 0 || !live().ParkUnsettled() {
						t.Fatal("recovery overlapped active preparation")
					}
				}
				observe()
				if hook.prepared == 0 {
					t.Fatal("preparation did not run")
				}
				return
			}
			if scenario == "parallel-ingress" {
				other := "shared-independent"
				check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": other, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
				defer func() { check(db.Gateways.DeleteRoot(ctx, other, nil)) }()
				hook.onPrepare = func() {
					short, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					// Simulate a webhook referencing this gateway and an
					// independent controller changing a shared gateway.
					_, e := db.Pool().Exec(short, "SELECT 1 FROM "+db.Schema()+".gateways WHERE gateway_id=$1 FOR KEY SHARE NOWAIT", id)
					check(e)
					check(db.Gateways.PatchRoot(short, other, map[string]any{"updatedBy": "shared"}, nil))
					check(db.SleepState.RequestMattermostWake(short, id, *now))
					check(db.Transaction(short, platformstate.TransactionOptions{Label: "other-gateway", ReadOnly: true}, func(tx *platformstate.Store) error {
						_, e := tx.Gateways.GetRoot(short, other)
						return e
					}))
				}
				if rt := observe(); nestedMap(rt.VMHome, "idleSleep")["wakeRequestedAt"] == nil || rt.VMHome["parkRequestedAt"] != nil {
					t.Fatal("ingress not recorded during prepare")
				}
				return
			}
			if scenario == "prepare-lock" {
				hook.onPrepare = verifyOwnerLock
				if !observe().ParkUnsettled() || hook.prepared == 0 {
					t.Fatal("could not prepare under ownership lock")
				}
				return
			}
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
			if scenario == "db-activity" {
				posted, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
				check(db.SleepState.RequestMattermostWake(ctx, id, posted))
				if observe().ParkUnsettled() || hook.prepared != 0 {
					t.Fatal("fast controller slept after fresh database activity")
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
			dbTime := func() int64 {
				at, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
				return at
			}
			schedule := func() func() {
				at := dbTime()
				ticket := platformstate.GatewayTicket{TicketID: scenario, UID: uid, GatewayID: id, ExpiresAt: at + 300_000, Grant: map[string]any{"purpose": "owner-automation-schedule", "nextRunAtMs": at + 10_000}}
				switch scenario {
				case "active-ticket":
					delete(ticket.Grant, "nextRunAtMs")
				case "later-ticket":
					ticket.ExpiresAt = at + 2_000_000
					ticket.Grant["nextRunAtMs"] = at + 240_000
				}
				check(db.Access.PutScheduleTicket(ctx, ticket))
				return func() {
					liveTicket, e := db.Access.GetGatewayTicket(ctx, scenario)
					check(e)
					check(db.Access.DeleteGatewayTicket(ctx, scenario, liveTicket.Revision))
				}
			}
			if scenario == "active-ticket" || scenario == "later-ticket" {
				defer schedule()()
				rt := observe()
				if scenario == "active-ticket" && (rt.ParkUnsettled() || hook.prepared != 0) {
					t.Fatal("controller skew expired an active ticket with no known run time")
				}
				if scenario == "later-ticket" && (rt.VMHome["parkRequestedAt"] == nil || hook.prepared == 0) {
					t.Fatal("controller skew treated a future schedule as imminent")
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
					nestedMap(old.VMHome, "idleSleep")["nextWakeAt"] = dbTime() + 20000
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
			switch scenario {
			case "clock-jump":
				// The supervisor pins the end when it accepts the wake,
				// independent of the controller clock.
				*now += 30000
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				observe()
				observe()
				if hook.replays != 1 || hook.wokeAt != 0 {
					t.Fatal("controller supplied a cron cutoff", hook.wokeAt)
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
					intent["nextWakeAt"] = dbTime() + 20000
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
			case "late-wake", "late-lease", "late-return":
				at := cp.VMHome["parkRequestedAt"]
				cp.VMHome["checkpointAcknowledgedAt"] = at
				cp.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": guest.state.ID}
				patch(cp.VMHome)
				stale := live()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				if scenario == "late-wake" {
					check(db.SleepState.RequestMattermostWake(ctx, id, *now))
					_ = d.observeVM(ctx, *current, stale)
				} else {
					owner, e := db.Users.Get(ctx, uid)
					check(e)
					lease := maps.Clone(owner.ActivationLease)
					key := "lastActiveAt"
					if scenario == "late-return" {
						key = "returnRequestedAt"
					}
					lease[key] = *now - 1001 // activity predates prepare but committed after it
					check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
					defer func() {
						check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
					}()
					_ = d.parkAssignedVM(ctx, *current, stale, &guest.state)
					if len(guest.events) > 0 {
						t.Fatal("suspended despite renewed lease demand", key)
					}
					observe()
				}
				if guest.state.Status != "RUNNING" || len(guest.events) > 0 {
					t.Fatal("suspended after a post committed before park validation")
				}
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 {
					t.Fatal("interrupted park lost wake recovery")
				}
				return
			case "delayed-claim":
				posted := number(intent["eventFromMs"]) - 1
				check(db.SleepState.RequestMattermostWake(ctx, id, posted))
				if home := live().VMHome; number(home["idleActivityAt"]) != posted || number(nestedMap(home, "idleSleep")["wakeRequestedAt"]) != posted {
					t.Fatal("missed activity immediately preceding the sleep claim")
				}
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 || hook.sleptAt > posted {
					t.Fatal("recovery excluded delayed post")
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
				check(db.SleepState.RequestMattermostWake(ctx, id, posted-d.idleVMDurationMs()-1000))
				if home := live().VMHome; nestedMap(home, "idleSleep")["wakeRequestedAt"] != nil || number(home["idleActivityAt"]) != enrolled {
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
				if observe().ParkUnsettled() || hook.sleptAt <= posted-d.idleVMDurationMs()-1000 || hook.sleptAt > posted {
					t.Fatal("replay window missed current post", hook.sleptAt, posted)
				}
				return
			case "return":
				intent["wakeRequestedAt"], intent["returnRequestedAt"] = *now, *now
				patch(cp.VMHome)
				observe()
				observe()
				deadline := *now + int64(5*time.Minute/time.Millisecond)
				if rt := observe(); rt.ParkUnsettled() || number(rt.VMHome["idleActivityAt"]) != enrolled || number(rt.VMHome["idleRetryAfter"]) != deadline {
					t.Fatal("return retry lost its hold or reset user activity")
				}
				*now = deadline - 1
				if observe().ParkUnsettled() {
					t.Fatal("return retry window expired early")
				}
				*now = deadline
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
			case "renew-after-retirement", "post-before-activation", "epoch-before-activation":
				intent["generation"] = root.Allocation.Generation - 1
				patch(cp.VMHome)
				owner, e := db.Users.Get(ctx, uid)
				check(e)
				defer func() {
					check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
				}()
				lease := maps.Clone(owner.ActivationLease)
				lease["status"] = "activating"
				check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
				if rt := observe(); rt.ParkUnsettled() || !rt.IdleCoachPending() || hook.replays != 0 {
					t.Fatal("failed to retire obsolete receipt during activation")
				}
				assigned := dbTime()
				posted, activated := assigned+1, assigned
				if scenario != "renew-after-retirement" {
					// Cutover creates the serving assignment before the active
					// lease is published. A post can arrive in between.
					replacement := *assignment
					replacement.Epoch++
					replacement.UpdatedAt = assigned
					if scenario == "post-before-activation" {
						replacement.CreatedAt = assigned
					}
					check(db.Gateways.PutAssignment(ctx, replacement))
					check(db.SleepState.RequestMattermostWake(ctx, id, posted))
					activated = posted + 1
				}
				lease["status"], lease["activeAt"] = "active", activated
				check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
				if scenario == "renew-after-retirement" {
					check(db.SleepState.RequestMattermostWake(ctx, id, posted))
				}
				hook.recoveryFloor = assigned
				fresh := live()
				heartbeat := maps.Clone(fresh.Heartbeat)
				heartbeat["lastHeartbeatAt"], heartbeat["coachObservedAt"] = posted+1, posted+1
				heartbeat["coachAssignment"], heartbeat["coachReadyForBoot"] = fresh.WakeAssignment, fresh.VM["startedAt"]
				check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": heartbeat}, nil))
				defer func() { check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": before.Heartbeat}, nil)) }()
				fresh = live()
				routes, e := vmRoutes([]platformstate.FleetRegistryRecord{*fresh})
				check(e)
				if !fresh.WakeOwnerMatches() || !fresh.WakeReceiptCurrent() || !fresh.IdleCoachPending() || routes[id] != "" {
					t.Fatal("fresh Coach heartbeat bypassed required same-owner replay")
				}
				if rt := observe(); !rt.ParkUnsettled() || hook.replays != 0 {
					t.Fatal("lost pending reconnect after lease activation")
				}
				if rt := observe(); rt.ParkUnsettled() || rt.IdleCoachPending() || hook.replays != 1 || hook.sleptAt != assigned {
					t.Fatal("active lease did not recover from serving boundary", hook.sleptAt, assigned)
				}
				return
			case "invalid-replacement":
				check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 2}, nil))
				owner, e := db.Users.Get(ctx, uid)
				check(e)
				lease := maps.Clone(owner.ActivationLease)
				lease["generation"] = 4
				check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
				defer func() {
					check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
				}()
				if rt := observe(); rt.ParkUnsettled() || !rt.IdleCoachPending() || hook.replays != 0 {
					t.Fatal("obsolete sleep blocked disconnected retirement")
				}
				return
			case "reassigned-post", "renewed-post":
				assigned, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
				if scenario == "renewed-post" {
					intent["generation"] = root.Allocation.Generation - 1
					patch(cp.VMHome)
					owner, e := db.Users.Get(ctx, uid)
					check(e)
					lease := maps.Clone(owner.ActivationLease)
					lease["activeAt"] = assigned
					check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
					defer func() {
						check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
					}()
				} else {
					check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 2, "updatedAt": assigned}, nil))
				}
				posted, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
				check(db.SleepState.RequestMattermostWake(ctx, id, posted))
				hook.recoveryFloor = assigned
				observe()
				if observe().ParkUnsettled() || hook.replays != 1 || hook.sleptAt > posted {
					t.Fatal("post between reassignment and retirement excluded", assigned, posted, hook.sleptAt)
				}
				return
			case "crash-before-dispatch":
				check(db.SleepState.RequestMattermostWake(ctx, id, *now))
				home := observe().VMHome
				// Simulate a committed claim from a controller that died before
				// dispatch. Jobs can become due before its successor takes over.
				s := nestedMap(home, "idleSleep")
				s["wakeDispatch"], s["wokeAt"] = 1, number(s["eventFromMs"])
				patch(home)
				*now += 30000
				if observe().ParkUnsettled() || hook.replays != 1 || hook.wokeAt != 0 {
					t.Fatal("inherited an undispatched cron cutoff")
				}
				return
			case "dispatch-claim", "root-change":
				check(db.SleepState.RequestMattermostWake(ctx, id, *now))
				observe()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				trace := afterCommit()
				holder, e := db.Pool().Begin(ctx)
				check(e)
				defer holder.Rollback(ctx)
				trace.after = func() {
					rt := live()
					if nestedMap(rt.VMHome, "idleSleep")["wakeDispatch"] == nil {
						return
					}
					trace.after = nil
					if scenario == "root-change" {
						check(db.Gateways.PatchRoot(ctx, id, map[string]any{"updatedBy": "new-observation"}, nil))
						return
					}
					hook.fail = true
					if d.observeVM(ctx, *current, rt) == nil || hook.replays != 1 {
						t.Fatal("second pass did not dispatch")
					}
					_, e := holder.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users WHERE uid=$1 FOR NO KEY UPDATE", uid)
					check(e)
				}
				if scenario == "root-change" {
					if d.observeVM(ctx, *current, live()) == nil || hook.replays != 0 || nestedMap(live().VMHome, "idleSleep")["wokeAt"] != nil {
						t.Fatal("stale root retained an undispatched cutoff")
					}
					if observe().ParkUnsettled() || hook.replays != 1 {
						t.Fatal("recovery did not complete after revision change")
					}
					return
				}
				if d.observeVM(ctx, *current, live()) == nil || hook.replays != 1 {
					t.Fatal("expected creator to lose lock")
				}
				if number(nestedMap(live().VMHome, "idleSleep")["wakeDispatch"]) != 2 {
					t.Fatal("creator erased dispatched recovery window")
				}
				check(holder.Rollback(ctx))
				hook.fail = false
				if observe().ParkUnsettled() || hook.replays != 2 {
					t.Fatal("recovery did not complete")
				}
				return
			case "wake-contention":
				check(db.SleepState.RequestMattermostWake(ctx, id, *now))
				observe()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				holder, e := db.Pool().Begin(ctx)
				check(e)
				defer holder.Rollback(ctx)
				_, e = holder.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".users WHERE uid=$1 FOR NO KEY UPDATE", uid)
				check(e)
				if d.observeVM(ctx, *current, live()) == nil || hook.replays != 0 {
					t.Fatal("replayed during ownership conflict")
				}
				check(holder.Rollback(ctx))
				if observe().ParkUnsettled() || hook.replays != 1 || hook.wokeAt != 0 {
					t.Fatal("undispatched wake retained stale cron cutoff", hook.wokeAt)
				}
				return
			case "reassign-before-rpc", "owner-lock":
				check(db.SleepState.RequestMattermostWake(ctx, id, *now))
				observe()
				schema := db.Schema()
				if scenario == "owner-lock" {
					hook.onReplay = verifyOwnerLock
					if observe().ParkUnsettled() || hook.replays != 1 {
						t.Fatal("owner lock prevented recovery")
					}
					return
				}
				_, e := db.Pool().Exec(ctx, `CREATE FUNCTION `+schema+`.change_owner() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					UPDATE `+schema+`.gateway_assignments SET epoch=epoch+1 WHERE gateway_id=NEW.gateway_id;
					RETURN NEW;
				END $$;
				CREATE TRIGGER change_owner AFTER UPDATE ON `+schema+`.fleet_registry FOR EACH ROW
				WHEN (OLD.vm_home#>>'{idleSleep,wakeDispatch}' IS NULL AND NEW.vm_home#>>'{idleSleep,wakeDispatch}' IS NOT NULL)
				EXECUTE FUNCTION `+schema+`.change_owner()`)
				check(e)
				defer func() {
					_, e := db.Pool().Exec(ctx, "DROP TRIGGER change_owner ON "+schema+".fleet_registry; DROP FUNCTION "+schema+".change_owner()")
					check(e)
				}()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				if d.observeVM(ctx, *current, live()) == nil || hook.replays != 0 || !live().ParkUnsettled() {
					t.Fatal("old assignment replayed after wake commit")
				}
				return
			case "wrong-slug", "paused-unassigned":
				a, e := db.Gateways.GetAssignment(ctx, id, uid)
				check(e)
				if scenario == "wrong-slug" {
					defer func() { check(db.Gateways.PutAssignment(ctx, *a)) }()
					check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"slug": "different"}, nil))
				} else {
					check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "remove-owner"}, func(tx *platformstate.Store) error {
						if e := tx.Gateways.DeleteAssignment(ctx, id, uid, nil); e != nil {
							return e
						}
						return tx.Users.SetGatewayMirror(ctx, uid, nil, nil)
					}))
					defer func() {
						check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "restore-owner"}, func(tx *platformstate.Store) error {
							if e := tx.Gateways.PutAssignment(ctx, *a); e != nil {
								return e
							}
							return tx.Users.SetGatewayMirror(ctx, uid, map[string]any{"gatewayId": id, "gatewayAssignedAt": a.CreatedAt}, nil)
						}))
					}()
					check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused", "desiredRelease": 2}, nil))
				}
				if observe().ParkUnsettled() || hook.replays != 0 {
					t.Fatal("unassigned guest kept prior sleep")
				}
				return
			case "instance", "generation", "assignment", "zero-epoch":
				switch scenario {
				case "zero-epoch":
					intent["epoch"] = 0
				case "instance":
					intent["instanceId"] = "111"
				case "generation":
					intent["generation"] = root.Allocation.Generation - 1
				case "assignment":
					check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 2}, nil))
				}
				patch(cp.VMHome)
				check(db.FleetRegistry.RequestIdleVMWake(ctx, id, *now))
				floor, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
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
				hook.recoveryFloor = floor
				posted, e := db.FleetRegistry.ServerNowMillis(ctx)
				check(e)
				if observe().ParkUnsettled() || hook.sleptAt > posted || hook.replays != 1 {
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
				intent["nextWakeAt"] = dbTime() + 240_000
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
				parked := observe()
				if guest.state.Status != "SUSPENDED" {
					t.Fatal("early wake on controller time")
				}
				nestedMap(parked.VMHome, "idleSleep")["nextWakeAt"] = dbTime() + 20_000
				patch(parked.VMHome)
				home := observe().VMHome
				if guest.state.Status != "RUNNING" || number(nestedMap(home, "idleSleep")["wakeRequestedAt"]) != *now {
					t.Fatal("missing scheduled wake transition time")
				}
				return
			}
			if scenario == "rollout" {
				runtime, rev, e := db.Gateways.GetVMRuntime(ctx, id)
				check(e)
				defer func() {
					check(db.Gateways.PutVMRuntime(ctx, id, runtime))
					check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": before.VMImages, "heartbeat": before.Heartbeat}, nil))
				}()
				hook.onReplay = func() {
					current, e := db.Gateways.GetRoot(ctx, id)
					check(e)
					_, observed, e := db.Gateways.GetVMRuntime(ctx, id)
					check(e)
					rt := live()
					if current.LiveRelease == nil || *current.LiveRelease != 1 || rt.Release != 1 || rt.VMInstance["deploymentIntentFingerprint"] != "previous-release" || rev != observed {
						t.Fatal("staged successor before recovering pinned guest")
					}
				}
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
				observe()
				images, heartbeat := maps.Clone(before.VMImages), maps.Clone(before.Heartbeat)
				images["observedAt"], heartbeat["lastHeartbeatAt"] = *now, *now
				check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": images, "heartbeat": heartbeat}, nil))
				rt := observe()
				current, e := db.Gateways.GetRoot(ctx, id)
				check(e)
				if current.LiveRelease == nil || *current.LiveRelease != 2 || rt.Release != 2 || hook.replays != 1 {
					t.Fatal("successor did not converge after replay")
				}
				return
			}
			hook.fail = true
			current, e := db.Gateways.GetRoot(ctx, id)
			check(e)
			if e = d.observeVM(ctx, *current, live()); e == nil || hook.wakeEpoch == 0 {
				t.Fatal("expected failed replay")
			}
			firstEpoch := hook.wakeEpoch
			hook.fail = false
			*now += 1000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
			ack(observe())
			*now += 50000
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
			observe()
			if observe().ParkUnsettled() || hook.wokeAt != 0 || hook.wakeEpoch <= firstEpoch {
				t.Fatal("replay window omitted second suspension")
			}
		})
	}
}
