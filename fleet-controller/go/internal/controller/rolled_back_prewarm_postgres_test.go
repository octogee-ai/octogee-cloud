package controller

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func (f *heldGuestFixture) power() (on, parked string) {
	if f.cold {
		return "start", "TERMINATED"
	}
	return "resume", "SUSPENDED"
}

func (f *heldGuestFixture) stop() {
	f.t.Helper()
	ctx := f.t.Context()
	type rec = map[string]any
	f.cold = true
	f.d.vm = &coldVM{f.guest}
	f.guest.state.Status = "TERMINATED"
	id := "builder-return-" + f.id + "-g3"
	park, receipt := stoppedReturn(f.uid, f.id, f.source, id, f.guest.disks.Home, 150, 190)
	f.check(f.db.Journal.PatchOperation(ctx, id, rec{
		"output":           rec{"returnInstance": "123", "nativeSourcePark": park},
		"schedulerHandoff": rec{"uid": f.uid, "slug": f.slug, "fromGatewayId": f.id, "toGatewayId": f.source, "migrationId": receipt["migrationId"]},
	}, nil))
	f.check(f.db.Users.SetFence(ctx, f.uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
	vm := f.runtime().VM
	vm["status"] = "TERMINATED"
	f.check(f.db.FleetRegistry.Patch(ctx, f.id, rec{"vm": vm}, nil))
}

func (f *heldGuestFixture) timeOut(release int, report func()) platformstate.OperationRecord {
	f.t.Helper()
	id := f.enqueue(release)
	f.guest.events = nil
	for i := range 3 {
		f.now += 10
		f.tick(id)
		if i == 2 && f.afterResume != nil {
			f.afterResume()
		}
	}
	powerOn, parked := f.power()
	if !slices.Equal(f.guest.events, []string{powerOn}) {
		f.t.Fatalf("update did not boot the guest: %v %+v", f.guest.events, f.op(id))
	}
	f.now = number(f.runtime().VM["startedAt"]) + guestResumeReportBound.Milliseconds()
	f.tick(id)
	if got := f.op(id).Output["prewarmState"]; got != "rolling-back" {
		f.t.Fatalf("overdue update is %v", got)
	}
	if report != nil {
		f.now += 10
		report()
	}
	for range 3 {
		f.now += 60_000
		f.tick(id)
	}
	op := f.op(id)
	if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.Output["prewarmState"] != "parked" || f.guest.state.Status != parked {
		f.t.Fatalf("overdue update was not rolled back: %+v", op)
	}
	f.guest.events = nil
	return op
}

// verify runs an update until its guest has proven the release and is told to
// suspend. It returns the provider call that powered the guest on.
func (f *heldGuestFixture) verify(id string, release int) string {
	f.t.Helper()
	f.guest.events = nil
	powerOn, _ := f.power()
	f.cold = false
	for i := range 3 {
		f.now += 10
		f.tick(id)
		if i == 1 && f.afterResume != nil {
			f.afterResume()
		}
	}
	f.now += 10
	f.report(release)
	f.now += 10
	f.tick(id)
	// Simulate the restarted octo-gateway-agent checking in after PublishGuestImage.
	f.now += 10
	f.report(release)
	f.now += 10
	f.tick(id)
	if got := f.op(id).Output["prewarmState"]; got != "parking" {
		f.t.Fatalf("verified update is %v", got)
	}
	return powerOn
}

// wait ticks an update that may be waiting on its guest.
func (f *heldGuestFixture) wait(id string) {
	f.t.Helper()
	if at := f.op(id).NextAttemptAt; at != nil && *at > f.now {
		f.now = *at
	}
	if err := f.d.operationTick(f.t.Context()); err != nil && !isDependencyWait(err) {
		f.t.Fatal(err)
	}
}

func (f *heldGuestFixture) finish(id string, release int) platformstate.OperationRecord {
	f.t.Helper()
	powerOn := f.verify(id, release)
	for range 3 {
		f.now += 10
		f.tick(id)
	}
	op := f.op(id)
	if op.Status != "succeeded" || f.guest.events[0] != powerOn || f.guest.events[len(f.guest.events)-1] != "suspend" || f.guest.state.Metadata["gateway-image"] != "registry/octogee-gateway-builder@"+heldDigest(release) {
		f.t.Fatalf("update did not finish on the same guest: %v %+v", f.guest.events, op)
	}
	return op
}

func (f *heldGuestFixture) moveOwner(to string) {
	f.t.Helper()
	ctx := f.t.Context()
	type rec = map[string]any
	f.now += 100
	f.check(f.db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": to, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	f.check(f.db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: to, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: f.release(3).Payload, PayloadHash: f.release(3).PayloadHash,
	}))
	drainSharedChain(f.t, ctx, f.db, f.uid, f.slug, f.epoch, f.now-50, f.source, to)
	f.source, f.epoch = to, f.epoch+1
}

func (f *heldGuestFixture) expectWake() {
	f.t.Helper()
	for _, step := range []string{"home/prepare", "isolated-gateway/allocate"} {
		if code, body := f.wake(step); code != 200 {
			f.t.Fatalf("%s: %d %s", step, code, body)
		}
	}
}

func TestPostgresTimedOutPrewarmIsRetried(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		target int
		report func(*heldGuestFixture)
	}{
		{"after installing the new release", 3, func(f *heldGuestFixture) {
			f.report(4)
			f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmImages": f.images(4, f.now+90, true)}, nil))
		}},
		{"with the previous release", 3, func(f *heldGuestFixture) { f.report(2) }},
		{"going back to the previous release", 2, func(f *heldGuestFixture) { f.report(2) }},
		{"with unreadable recovery points", 3, func(f *heldGuestFixture) {
			f.report(2)
			f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmBootRecovery": map[string]any{
				"instanceId": "123", "observedAt": f.now, "ready": false, "bundleVersion": "unavailable", "retainedPoints": 1000, "currentPointId": nil, "freeBytes": 0,
			}}, nil))
		}},
		{"without running containers", 4, func(f *heldGuestFixture) {
			f.report(4)
			f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmImages": map[string]any{"instanceId": "123", "observedAt": f.now, "containers": []any{}}}, nil))
		}},
		{"without any report", 3, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			f.finish(f.enqueue(2), 2)
			f.moveOwner("shared-before")
			var report func()
			if c.report != nil {
				report = func() { c.report(f) }
			}
			f.timeOut(4, report)
			f.moveOwner("shared-after")
			f.now += 15 * 60_000
			if got := releaseAction(t, f.admin, f.id, f.release(c.target).SourceSHA); got != "prewarm" {
				t.Fatalf("release decision: %s", got)
			}
			f.finish(f.enqueue(c.target), c.target)
			if c.target == 3 {
				f.demand()
				f.expectWake()
			}
		})
	}
}

func TestPostgresPrewarmRollsBackWhenInitKeepsFailing(t *testing.T) {
	t.Parallel()
	f := newHeldGuest(t)
	id := f.enqueue(2)
	f.guest.events = nil
	for range 3 {
		f.now += 10
		f.tick(id)
	}
	bundle, _, err := f.db.Gateways.GetVMRuntime(t.Context(), f.id)
	f.check(err)
	report := func(renderedAt int64, failures int) {
		t.Helper()
		f.now += 30_000
		f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{
			"vmBootRecovery": f.sample(f.now),
			"vmImages": map[string]any{"instanceId": "123", "observedAt": f.now, "containers": []any{}, "initFailure": map[string]any{
				"bundleVersion": bundle["version"], "renderedAt": renderedAt, "failures": failures, "error": "init container fix-perms exited 1: Permission denied",
			}},
		}, nil))
		f.tick(id)
	}
	rendered := number(bundle["renderedAt"])
	report(rendered-1, 9)
	report(rendered, 4)
	if got := f.op(id).Output["prewarmState"]; got != "booting" {
		t.Fatalf("a guest that may still start is %v", got)
	}
	report(rendered, 5)
	if got := f.op(id).Output["prewarmState"]; got != "rolling-back" {
		t.Fatalf("a guest that cannot start is %v", got)
	}
	for range 3 {
		f.now += 60_000
		f.tick(id)
	}
	op := f.op(id)
	if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || f.guest.state.Status != "SUSPENDED" ||
		value(op.Error) != "resumed guest cannot start: init failed 5 times in a row: init container fix-perms exited 1: Permission denied" {
		t.Fatalf("failed update was not rolled back with its cause: %s %+v", value(op.Error), op)
	}
	f.now += 15 * 60_000
	f.finish(f.enqueue(3), 3)
}

func TestPostgresPrewarmRollsBackWhenTheSuspendedGuestStaysUnverified(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                           string
		cold, notServing, observedLate bool
	}{
		{"a suspended computer whose gateway stopped", false, false, false},
		{"a suspended computer whose gateway stopped serving", false, true, false},
		{"a stopped computer whose power changes are recorded as they happen", true, false, false},
		{"a stopped computer whose power changes are recorded after the rollback", true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			previous, parked, power := 1, "TERMINATED", []string{"suspend", "resume", "stop"}
			if c.cold {
				f.stop()
			} else {
				f.finish(f.enqueue(2), 2)
				previous, parked, power = 2, "SUSPENDED", []string{"suspend"}
			}
			target := previous + 1
			id := f.enqueue(target)
			f.verify(id, target)
			// The gateway stops, or stops serving, just before the guest is
			// suspended. A suspended guest sends no further report, so this one
			// cannot prove the release.
			f.now += 10
			sample := f.sample(f.now)
			if c.notServing {
				sample["bundleVersion"] = "20261228"
			}
			f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmBootRecovery": sample, "vmImages": f.images(target, f.now, c.notServing)}, nil))
			// The gateway reconciler records the provider's power state.
			observe := func() {
				root, err := f.db.Gateways.GetRoot(t.Context(), f.id)
				f.check(err)
				f.check(f.d.recordVM(t.Context(), *root, &f.guest.state, "observe"))
			}
			settle := func() platformstate.OperationRecord {
				for range 5 {
					f.now += 10_000
					f.wait(id)
					if !c.observedLate {
						observe()
					}
				}
				return f.op(id)
			}
			f.guest.events = nil
			op := settle()
			if !slices.Equal(f.guest.events, []string{"suspend"}) || op.Status != "running" || op.Output["prewarmState"] != "parking" {
				t.Fatalf("unproven guest did not keep its update waiting: %v %+v", f.guest.events, op)
			}
			f.now = number(op.Output["guestVerifiedAt"]) + guestResumeReportBound.Milliseconds()
			op = settle()
			observe()
			root, err := f.db.Gateways.GetRoot(t.Context(), f.id)
			f.check(err)
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || !slices.Equal(f.guest.events, power) ||
				f.guest.state.Status != parked || f.runtime().VM["status"] != parked ||
				value(op.Error) != "suspended guest did not prove its release within 20m0s" ||
				*root.LiveRelease != previous || root.DesiredRelease != previous || f.runtime().Release != previous {
				t.Fatalf("update that cannot finish was not rolled back to the previous release: %s %v %+v", value(op.Error), f.guest.events, op)
			}
			f.cold = c.cold
			f.now += 15 * 60_000
			f.finish(f.enqueue(3), 3)
			f.demand()
			f.expectWake()
		})
	}
}

func TestPostgresTimedOutColdPrewarmIsRetried(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		report func(*heldGuestFixture)
	}{
		{"after a report", func(f *heldGuestFixture) { f.report(2) }},
		{"without any report", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			f.stop()
			var report func()
			if c.report != nil {
				report = func() { c.report(f) }
			}
			f.timeOut(2, report)
			f.now += 15 * 60_000
			if got := releaseAction(t, f.admin, f.id, f.release(3).SourceSHA); got != "prewarm" {
				t.Fatalf("release decision: %s", got)
			}
			f.finish(f.enqueue(3), 3)
			f.timeOut(4, nil)
			update := f.finish(f.enqueue(3), 3)
			f.demand()
			output := maps.Clone(update.Output)
			output["bootDiskId"] = "99"
			f.check(f.db.Journal.PatchOperation(t.Context(), update.ID, map[string]any{"output": output}, nil))
			if code, body := f.wake("home/prepare"); code != 409 {
				t.Fatalf("wake with another boot disk: %d %s", code, body)
			}
			f.check(f.db.Journal.PatchOperation(t.Context(), update.ID, map[string]any{"output": update.Output}, nil))
			f.expectWake()
		})
	}
}

func TestPostgresRetryFinishesWhenObservationRecordsTheBootFirst(t *testing.T) {
	t.Parallel()
	for name, cold := range map[string]bool{"suspended": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			if cold {
				f.stop()
			}
			f.timeOut(2, func() { f.report(2) })
			f.afterResume = func() {
				root, err := f.db.Gateways.GetRoot(t.Context(), f.id)
				f.check(err)
				f.check(f.d.observeVM(t.Context(), *root, f.runtime()))
				if status := f.runtime().VM["status"]; status != "RUNNING" {
					t.Fatalf("observation did not record the boot: %v", status)
				}
			}
			f.finish(f.enqueue(3), 3)
		})
	}
}

func TestPostgresTimedOutPrewarmIsRetriedAgain(t *testing.T) {
	t.Parallel()
	f := newHeldGuest(t)
	f.timeOut(2, func() { f.report(2) })
	f.timeOut(3, nil)
	unreadable := map[string]any{"instanceId": "123", "ready": false, "bundleVersion": "unavailable", "retainedPoints": 1000, "currentPointId": nil, "freeBytes": 0}
	f.afterResume = func() {
		unreadable["observedAt"] = f.now + 20
		f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmBootRecovery": unreadable}, nil))
	}
	f.timeOut(3, nil)
	f.afterResume = func() {
		if status := f.runtime().VM["status"]; status != "SUSPENDED" {
			t.Fatalf("resume was already recorded: %v", status)
		}
		f.check(f.db.FleetRegistry.Patch(t.Context(), f.id, map[string]any{"vmBootRecovery": f.sample(f.now)}, nil))
	}
	f.finish(f.enqueue(3), 3)
}

func TestPostgresWakeWaitsForPrewarmAfterTimeout(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cold              bool
		installed, target int
	}{{false, 1, 1}, {false, 2, 1}, {false, 2, 2}, {false, 2, 3}, {true, 0, 1}, {true, 1, 1}, {true, 2, 3}} {
		t.Run(fmt.Sprintf("stopped %v release %d installed then %d", c.cold, c.installed, c.target), func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			if c.cold {
				f.stop()
			}
			var report func()
			if c.installed > 0 {
				report = func() { f.report(c.installed) }
			}
			f.timeOut(2, report)
			f.demand()
			wake := func(want int) {
				t.Helper()
				if code, body := f.wake("home/prepare"); code != want {
					t.Fatalf("wake: %d %s", code, body)
				}
			}
			wake(409)
			f.now += 30_000
			if got := releaseAction(t, f.admin, f.id, f.release(c.target).SourceSHA); got != "prewarm" {
				t.Fatalf("release decision: %s", got)
			}
			id := f.enqueue(c.target)
			wake(409)
			if op := f.finish(id, c.target); op.Output["prewarmState"] != "demand-won" {
				t.Fatalf("update after demand: %+v", op)
			}
			wake(200)
		})
	}
}

func TestPostgresTimedOutPrewarmRetryRefusals(t *testing.T) {
	t.Parallel()
	for name, cold := range map[string]bool{"suspended": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHeldGuest(t)
			if cold {
				f.stop()
			}
			ctx := t.Context()
			type rec = map[string]any
			prior := f.timeOut(2, func() { f.report(2) })
			rt := f.runtime()
			id := f.enqueue(3)
			refused := func(name string) {
				t.Helper()
				if at := f.op(id).NextAttemptAt; at != nil {
					f.now = max(f.now, *at)
				}
				if err := f.d.operationTick(ctx); err == nil {
					t.Fatalf("%s: update was not refused", name)
				}
				if op := f.op(id); op.Status != "pending" || len(f.guest.events) != 0 {
					t.Fatalf("%s: booted the guest: %v %+v", name, f.guest.events, op)
				}
			}
			patchRoot := func(patch rec) { t.Helper(); f.check(f.db.Gateways.PatchRoot(ctx, f.id, patch, nil)) }
			patchOp := func(patch rec) { t.Helper(); f.check(f.db.Journal.PatchOperation(ctx, prior.ID, patch, nil)) }
			patchRuntime := func(patch rec) { t.Helper(); f.check(f.db.FleetRegistry.Patch(ctx, f.id, patch, nil)) }
			with := func(m rec, key string, v any) rec {
				out := rec{key: v}
				for k, old := range m {
					if k != key {
						out[k] = old
					}
				}
				return out
			}

			patchRuntime(rec{"vm": with(rt.VM, "instanceId", "999"), "vmBootRecovery": with(rt.VMBootRecovery, "instanceId", "999"), "vmImages": with(rt.VMImages, "instanceId", "999")})
			f.guest.state.ID = "999"
			refused("other instance")
			patchRuntime(rec{"vm": rt.VM, "vmBootRecovery": rt.VMBootRecovery, "vmImages": rt.VMImages})
			f.guest.state.ID = "123"

			f.guest.disks.BootDiskID = "99"
			refused("other boot disk")
			f.guest.disks.BootDiskID = "55"

			patchOp(rec{"output": with(prior.Output, "guestDisks", rec{"bootDiskId": "55", "bootImageId": "77", "homeDiskId": "44"})})
			refused("other home disk")
			patchOp(rec{"output": prior.Output})

			patchOp(rec{"input": with(prior.Input, "generation", 2)})
			refused("other generation")
			patchOp(rec{"input": prior.Input})

			patchOp(rec{"inputUid": "u-other"})
			refused("other owner")
			patchOp(rec{"inputUid": f.uid})

			patchOp(rec{"cancellationRequestedAt": f.now})
			refused("cancelled update")
			patchOp(rec{"cancellationRequestedAt": platformstate.Clear})

			bundle, _, err := f.db.Gateways.GetVMRuntime(ctx, f.id)
			f.check(err)
			f.check(f.db.Gateways.PutVMRuntime(ctx, f.id, with(bundle, "renderedAt", 51)))
			refused("runtime changed since")
			f.check(f.db.Gateways.PutVMRuntime(ctx, f.id, bundle))

			patchRuntime(rec{"vm": with(rt.VM, "stopReason", "operator")})
			refused("stopped for another reason")
			patchRuntime(rec{"vm": rt.VM})

			if cold {
				owner, err := f.db.Users.Get(ctx, f.uid)
				f.check(err)
				receipt := owner.Fences.PendingNativeSchedulerRetirement
				patchOp(rec{"output": with(prior.Output, "stoppedReturn", "other-return")})
				refused("other return")
				patchOp(rec{"output": with(prior.Output, "rollbackBootAt", 1)})
				refused("booted since")
				patchOp(rec{"output": prior.Output})
				f.check(f.db.Users.SetFence(ctx, f.uid, "pendingNativeSchedulerRetirement", platformstate.Clear, receipt))
				refused("missing return receipt")
				f.check(f.db.Users.SetFence(ctx, f.uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
			}

			allocation := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-g3", "generation": 3, "claimedByUid": f.uid}
			patchRoot(rec{"allocation": with(allocation, "leaseId", "operator-g3")})
			refused("operator allocation")
			patchRoot(rec{"allocation": allocation})

			patchRoot(rec{"updatedBy": "other-change"})
			refused("gateway changed since")
			patchRoot(rec{"updatedBy": prior.ID})

			f.check(f.db.Journal.CreateOperation(ctx, rec{
				"id": "computer-restart", "kind": "gateway-vm", "status": "failed", "createdAt": f.now - 3, "startedAt": f.now - 2, "completedAt": f.now - 1,
				"createdBy": "fixture", "gatewayId": f.id, "inputUid": f.uid, "input": rec{"gatewayId": f.id, "uid": f.uid}, "steps": []any{},
			}))
			refused("other operation since")
			f.check(f.db.Journal.PatchOperation(ctx, "computer-restart", rec{"startedAt": platformstate.Clear}, nil))

			f.tick(id)
			f.finish(id, 3)
		})
	}
}
