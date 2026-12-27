package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

func checkObservation(t *testing.T, superseded bool, err error) {
	t.Helper()
	if superseded {
		if !errors.Is(err, heartbeat.ErrObservationSuperseded) {
			t.Fatalf("expected a superseded heartbeat, got %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestPostgresWakeCoach(t *testing.T) {
	db, cleanup := openWakeTestStore(t)
	defer cleanup()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id, slug = "gw-wake", "alice"
	seedWakeGateway(t, db, id, "isolated", 1, "running")
	assign := func(uid, name string) {
		t.Helper()
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "wake.assign"}, func(tx *platformstate.Store) error {
			if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: name, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, uid, map[string]any{"slug": name, "gateway": map[string]any{"gatewayId": id}}, nil)
		}))
	}
	assign("u", slug)
	mount := strings.Repeat("a", 64)
	seen := make(chan [2]string, 2)
	replies := make(chan any, 1)
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		probe, _ := body["wakeCoachSlug"].(string)
		scope, _ := body["wakeCoachScope"].(string)
		seen <- [2]string{probe, scope}
		result := map[string]any{"status": "ready", "customers": []string{slug}, "gatewayId": id}
		at := <-replies
		if at != nil || probe == "" {
			result["coachMount"] = mount
		}
		if probe != "" && at != nil {
			result["coachConfirmedAt"] = at
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	defer guest.Close()
	now := time.Now()
	start := now.UnixMilli() - 10000
	rt := initialRegistry(id, 1)
	rt["lifecycle"] = "serving"
	rt["runtime"] = "gce-vm"
	rt["vm"] = map[string]any{"instanceName": "name", "internalIp": "127.0.0.1", "status": "RUNNING"}
	rt["vmInstance"] = map[string]any{"builderSlug": slug, "replicas": 1, "ownerUid": "u"}
	check(db.FleetRegistry.Create(ctx, rt))
	d := deploymentReconciler{store: db, namespace: "fixture", now: func() time.Time { return now }, env: map[string]string{
		"FLEET_CONTROLLER_PRIVATE_KEY": testFleetPrivateKeyPEM(t), "FLEET_CONTROLLER_PORT": strings.TrimPrefix(guest.URL, "http://127.0.0.1:")}}
	var notifications atomic.Int64
	d.wakeOperations = func() { notifications.Add(1) }
	deps := d.heartbeatDeps(nil)
	deps.EvictSlug = nil
	poller := heartbeat.NewPoller(deps)
	var lastScope string
	tick := func(at any, request string, want any) {
		t.Helper()
		replies <- at
		check(poller.PollOnce(ctx))
		select {
		case pair := <-seen:
			probe, scope := pair[0], pair[1]
			if (probe == "" && scope != "") || (probe != "" && len(scope) != 64) {
				t.Errorf("unexpected probe scope length %d for %q", len(scope), probe)
			}
			if scope != "" {
				lastScope = scope
			}
			if probe != request {
				t.Errorf("got probe %q, want %q", probe, request)
			}
		default:
			t.Fatal("guest was not polled")
		}
		rec, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if rec.Heartbeat["status"] != "ready" || rec.Heartbeat["coachReadyForBoot"] != want {
			t.Errorf("unexpected heartbeat %+v, want boot %v", rec.Heartbeat, want)
		}
	}
	snapshot := func() heartbeat.PollerDeps {
		t.Helper()
		poll := d.heartbeatDeps(nil)
		_, err := poll.ListGatewayIDs(ctx)
		check(err)
		return poll
	}
	current := func() *platformstate.FleetRegistryRecord {
		t.Helper()
		live, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		return live
	}
	reject := func(label string, poll heartbeat.PollerDeps, response heartbeat.GatewayHeartbeatRecord) {
		t.Helper()
		before := current().Revision
		response.Version = label // Do not suppress a write as an identical heartbeat.
		checkObservation(t, true, poll.WriteHeartbeat(ctx, id, response))
		if current().Revision != before {
			t.Errorf("stale heartbeat was published: %s", label)
		}
	}
	reboot := func(boot int64) {
		t.Helper()
		rt["vm"].(map[string]any)["startedAt"] = boot
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": rt["vm"]}, nil))
	}
	legacy := heartbeat.GatewayHeartbeatRecord{Status: "ready", HasAssignment: true, MountedCustomers: []string{slug}}
	unknown := snapshot()
	reboot(start - 1)
	reject("missing boot", unknown, legacy)
	oldBoot := snapshot()
	reboot(start)
	reject("legacy after reboot", oldBoot, legacy)
	tick(nil, slug, nil) // Old guest.
	// The identical response must still refresh a pre-boot heartbeat.
	h := current().Heartbeat
	h["coachObservedAt"], h["lastHeartbeatAt"] = start-1, start-1
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": h}, nil))
	tick(nil, slug, nil)
	if current().Heartbeat["lastHeartbeatAt"].(float64) < float64(start) {
		t.Error("fresh legacy heartbeat suppressed by a pre-boot observation")
	}
	tick(0, slug, float64(0))
	tick(start-1, slug, float64(0))
	tick(start+7000, slug, float64(0)) // Three seconds before suspension, guest ten seconds fast.
	tick(start+15000, slug, float64(0))
	tick(now.UnixMilli()+15001, slug, float64(0))
	tick("invalid", slug, float64(0))
	// The first poll samples a live Coach, then the second finds the
	// workspace unmounted before either poll commits. Require a fresh
	// probe in either completion order, even from an already empty roster.
	// Advance the simulated poll clock beyond the database write stamp,
	// but stay inside the normal 45-second deduplication window.
	now = now.Add(10 * time.Second)
	slow := snapshot()
	unmounted := heartbeat.GatewayHeartbeatRecord{Status: "ready", HasAssignment: true}
	for _, confirmationFirst := range []bool{true, false, true} {
		confirm := snapshot()
		positive := legacy
		positive.CoachConfirmedAt = new(start + 15001)
		positive.CoachMount = mount
		lost := snapshot()
		if confirmationFirst {
			check(confirm.WriteHeartbeat(ctx, id, positive))
		}
		count := notifications.Load()
		checkObservation(t, confirmationFirst, lost.WriteHeartbeat(ctx, id, unmounted))
		if confirmationFirst && notifications.Load() != count+1 {
			t.Error("no transition notification on replayed unmount")
		}
		if !confirmationFirst {
			checkObservation(t, true, confirm.WriteHeartbeat(ctx, id, positive))
		}
		live := current()
		if live.Heartbeat["coachReadyForBoot"] != float64(0) || len(live.Heartbeat["mountedCustomers"].([]any)) != 0 {
			t.Errorf("unconfirmed overlap retained readiness (confirmationFirst=%v)", confirmationFirst)
		}
	}
	tick(start+15001, slug, float64(start))
	reject("unmount from before first mount", slow, unmounted)
	tick(nil, "", float64(start))

	// Fleet misses both transitions. The slug, boot and owner did not
	// change. A cheap poll must revoke the old mount on identity alone.
	beforeReplacement := snapshot()
	mount = strings.Repeat("b", 64)
	tick(nil, "", float64(0))
	tick(0, slug, float64(0))
	tick(start+16000, slug, float64(start))
	tick(nil, "", float64(start))
	reject("old unmount after missed remount", beforeReplacement, unmounted)

	// A competing transaction can release its lock without changing the
	// registry. Losing an unmount would let an older ready poll win.
	for _, table := range []string{"gateways", "gateway_assignments"} {
		lost, late := snapshot(), snapshot()
		holder, err := db.Pool().Begin(ctx)
		check(err)
		defer holder.Rollback(ctx)
		_, err = holder.Exec(ctx, "SELECT 1 FROM "+db.Schema()+"."+table+" WHERE gateway_id=$1 FOR UPDATE", id)
		check(err)
		tryUnmount := func(ctx context.Context) <-chan error {
			before := db.Pool().Stat()
			result := make(chan error, 1)
			go func() { result <- lost.WriteHeartbeat(ctx, id, unmounted) }()
			// Wait for an actual transaction to release its connection while
			// the lock is held. No other worker uses this fixture pool.
			waitForCondition(t, 4*time.Second, func() bool {
				now := db.Pool().Stat()
				return now.AcquireCount() > before.AcquireCount() && now.AcquiredConns() == before.AcquiredConns()
			}, "unmount did not release locks between attempts")
			return result
		}
		blocked, cancel := context.WithCancel(ctx)
		cancelled := tryUnmount(blocked)
		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled unmount returned %v", err)
		}
		retry := tryUnmount(ctx)
		check(holder.Rollback(ctx))
		check(<-retry)
		stale := legacy
		stale.CoachMount = mount
		stale.Version = "stale"
		checkObservation(t, true, late.WriteHeartbeat(ctx, id, stale))
		if live := current(); live.Heartbeat["coachReadyForBoot"] != float64(0) || len(live.Heartbeat["mountedCustomers"].([]any)) != 0 {
			t.Fatalf("lost unmount after competing %s lock rolled back", table)
		}
		tick(start+16000, slug, float64(start))
	}
	// Two polls saw the same confirmed boot. An unmount must revoke the
	// receipt in either completion order, even across a version refresh.
	for _, refreshFirst := range []bool{false, true} {
		overlap := snapshot()
		_, err := deps.ListGatewayIDs(ctx)
		check(err)
		refresh := func() {
			t.Helper()
			checkObservation(t, !refreshFirst, overlap.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{
				Status: "ready", MountedCustomers: []string{slug}, HasAssignment: true, CoachMount: mount, Version: "refreshed"}))
		}
		if refreshFirst {
			refresh()
		}
		checkObservation(t, refreshFirst, deps.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{Status: "ready", HasAssignment: true}))
		if !refreshFirst {
			refresh()
		}
		live, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if live.Heartbeat["coachReadyForBoot"] != float64(0) || len(live.Heartbeat["mountedCustomers"].([]any)) != 0 {
			t.Fatalf("overlapping refresh restored revoked readiness (refreshFirst=%v)", refreshFirst)
		}
		if refreshFirst && live.Heartbeat["version"] != "refreshed" {
			t.Error("unmount replay overwrote newer runtime version")
		}
		if refreshFirst {
			if live.Heartbeat["coachMount"] != "" {
				t.Error("unmount replay retained the previous mount marker")
			}
			// A fresh confirmation and an empty observation both started
			// after replay. A new marker must not fence out this second loss.
			empty := snapshot()
			mount = strings.Repeat("c", 64)
			tick(start+16000, slug, float64(start))
			checkObservation(t, true, empty.WriteHeartbeat(ctx, id, unmounted))
			if current().Heartbeat["coachReadyForBoot"] != float64(0) {
				t.Error("confirmation after replay suppressed a concurrent unmount")
			}
		}
		tick(start+15001, slug, float64(start))
	}

	// A changed marker with the same roster is also a revocation.
	// Exercise both commit orders and an older writer updating only health.
	for i, order := range []string{"replacement first", "refresh first", "legacy refresh first"} {
		if order == "legacy refresh first" {
			// Keep the stamps distinct even on a sub-millisecond test run.
			h := current().Heartbeat
			h["lastHeartbeatAt"], h["coachObservedAt"] = start, start
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": h}, nil))
		}
		refresh, replace := snapshot(), snapshot()
		versioned := legacy
		versioned.CoachMount, versioned.Version = mount, "updated-"+mount[:1]
		before := current().WakeGeneration()
		switch order {
		case "refresh first":
			check(refresh.WriteHeartbeat(ctx, id, versioned))
		case "legacy refresh first":
			check(db.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"version": versioned.Version}))
		}
		next := legacy
		mount = strings.Repeat("def"[i:i+1], 64)
		next.CoachMount = mount
		checkObservation(t, order != "replacement first", replace.WriteHeartbeat(ctx, id, next))
		if order == "replacement first" {
			checkObservation(t, true, refresh.WriteHeartbeat(ctx, id, versioned))
		}
		live := current()
		if live.Heartbeat["coachReadyForBoot"] != float64(0) || live.Heartbeat["coachMount"] != mount ||
			live.WakeGeneration() == before || len(live.Heartbeat["mountedCustomers"].([]any)) != 1 {
			t.Errorf("mount replacement lost across %s", order)
		}
		if order != "replacement first" && live.Heartbeat["version"] != versioned.Version {
			t.Errorf("mount replacement overwrote version across %s", order)
		}
		tick(start+16000, slug, float64(start))
		reject("replacement replay after reconfirmation", replace, next)
	}
	// Two polls start with no mount identity. One confirms a socket and
	// the other sees a different mounted guest without a confirmation.
	// Neither completion order can establish which identity is current.
	for _, readyFirst := range []bool{true, false} {
		check(snapshot().WriteHeartbeat(ctx, id, unmounted))
		starting := current().WakeGeneration()
		ready, pending := snapshot(), snapshot()
		a, b := legacy, legacy
		a.CoachMount, a.CoachConfirmedAt = strings.Repeat("a", 64), new(start+16000)
		b.CoachMount, b.CoachConfirmedAt = strings.Repeat("b", 64), new(int64)
		if readyFirst {
			check(ready.WriteHeartbeat(ctx, id, a))
		}
		checkObservation(t, readyFirst, pending.WriteHeartbeat(ctx, id, b))
		if !readyFirst {
			checkObservation(t, true, ready.WriteHeartbeat(ctx, id, a))
		}
		live := current()
		if live.Heartbeat["coachReadyForBoot"] != float64(0) || live.WakeGeneration() == starting {
			t.Errorf("conflicting first markers did not restart confirmation (readyFirst=%v)", readyFirst)
		}
	}

	// A probe that discovers a replacement for a pending mount belongs
	// to the old generation. Even if it succeeds, it cannot confirm the
	// new generation while a concurrent poll observes an empty roster.
	for _, replaceFirst := range []bool{true, false} {
		check(snapshot().WriteHeartbeat(ctx, id, unmounted))
		mount = strings.Repeat("a", 64)
		tick(0, slug, float64(0))
		starting := current().WakeGeneration()
		replace, empty := snapshot(), snapshot()
		mount = strings.Repeat("b", 64)
		next := legacy
		next.CoachMount, next.CoachConfirmedAt = mount, new(start+16000)
		if replaceFirst {
			check(replace.WriteHeartbeat(ctx, id, next))
			if live := current(); live.Heartbeat["coachReadyForBoot"] != float64(0) ||
				live.Heartbeat["coachMount"] != mount || live.WakeGeneration() == starting {
				t.Error("replacement probe incorrectly confirmed its own new generation")
			}
		}
		checkObservation(t, replaceFirst, empty.WriteHeartbeat(ctx, id, unmounted))
		if !replaceFirst {
			checkObservation(t, true, replace.WriteHeartbeat(ctx, id, next))
		}
		if current().Heartbeat["coachReadyForBoot"] != float64(0) {
			t.Errorf("replacement stayed ready after an overlapping unmount (replaceFirst=%v)", replaceFirst)
		}
		tick(start+16000, slug, float64(start))
	}

	// A real remount after the first unmount starts a new confirmation,
	// even when boot, assignment and connection timestamp are identical.
	delayed := snapshot()
	check(snapshot().WriteHeartbeat(ctx, id, unmounted))
	slow = snapshot()
	tick(start+15001, slug, float64(start))
	timeout := legacy
	timeout.CoachConfirmedAt = new(int64)
	reject("delayed Coach timeout", slow, timeout)
	reject("unmount from before reconfirmation", delayed, unmounted)

	oldBoot = snapshot()
	reboot(start + 1)
	reject("pre-reboot unmount", oldBoot, unmounted)
	tick(start, slug, float64(0))
	tick(start+16000, slug, float64(start+1))
	// Simulate a delayed report from the old assignment arriving after
	// cutover on a running VM. A newer epoch must probe again.
	former := snapshot()
	check(db.Gateways.PatchAssignment(ctx, id, "u", map[string]any{"epoch": 2}, nil))
	reject("old epoch", former, legacy)
	oldScope := lastScope
	tick(0, slug, float64(0))
	if oldScope == lastScope {
		t.Error("new assignment joined previous probe scope")
	}
	tick(start+16000, slug, float64(start+1))
	former = snapshot()
	// A return removes the owner. The empty VM must never wait on Coach.
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "wake.return"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.DeleteAssignment(ctx, id, "u", nil); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u", nil, nil)
	}))
	tick(nil, "", nil)
	idle := current().Revision
	tick(nil, "", nil)
	if current().Revision != idle {
		t.Error("an idle unassigned guest rewrote an unchanged heartbeat")
	}
	vacant := snapshot()
	assign("v", "bob")
	conflict := snapshot() // Registry still names the previous occupant.
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": map[string]any{
		"ownerUid": "v", "builderSlug": "bob", "replicas": 1}}, nil))
	reject("vacant", vacant, heartbeat.GatewayHeartbeatRecord{Status: "ready"})
	reject("conflicting owner", conflict, legacy)
	connected := start + 16000
	check(snapshot().WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{
		Status: "ready", HasAssignment: true, MountedCustomers: []string{"bob"}, CoachConfirmedAt: &connected, CoachMount: mount}))
	if live := current(); !live.WakeOwnerMatches() || live.Heartbeat["coachReadyForBoot"] != float64(start+1) {
		t.Fatal("replacement owner was not confirmed")
	}
	reject("old owner unmount after new confirmation", former, unmounted)

	// Hold just the registry lock. Change the assignment once PostgreSQL
	// confirms the heartbeat is waiting, without changing the registry row.
	queued := snapshot()
	before := current().Revision
	holder, err := db.Pool().Begin(ctx)
	check(err)
	defer holder.Rollback(ctx)
	_, err = holder.Exec(ctx, "SELECT 1 FROM "+db.Schema()+".fleet_registry WHERE gateway_id=$1 FOR UPDATE", id)
	check(err)
	done := make(chan error, 1)
	go func() {
		done <- queued.WriteHeartbeat(ctx, id, heartbeat.GatewayHeartbeatRecord{
			Status: "ready", MountedCustomers: []string{"bob"}, HasAssignment: true, Version: "waiting"})
	}()
	waitForCondition(t, 4*time.Second, func() bool {
		var waiting bool
		check(db.Pool().QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND $1::int = ANY(pg_blocking_pids(pid)))", holder.Conn().PgConn().PID()).Scan(&waiting))
		return waiting
	}, "heartbeat did not wait for the registry row")
	_, err = holder.Exec(ctx, "UPDATE "+db.Schema()+".gateway_assignments SET epoch=epoch+1 WHERE gateway_id=$1", id)
	check(err)
	check(holder.Commit(ctx))
	checkObservation(t, true, <-done)
	if current().Revision != before {
		t.Error("heartbeat accepted the assignment epoch from before the lock wait")
	}
}
