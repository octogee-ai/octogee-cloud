package controller

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresCommittedReturnParksItsStoppedGuest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		freeBytes   int64
		unstartable bool
		restarted   bool
	}{{"stopped", 4 << 30, false, true}, {"every start refused", 4 << 30, true, false}, {"boot recovery blocked", 1, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCommittedGuestMove(t, true)
			sm := c.commitThenStop(t)
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmBootRecovery": map[string]any{"instanceId": "123", "observedAt": c.clock.UnixMilli(), "freeBytes": tc.freeBytes, "ready": true, "bundleVersion": "v", "retainedPoints": 0, "currentPointId": nil}}, nil))
			refusing := &unstartableWarmVM{warmVM: c.vm}
			if tc.unstartable {
				c.d.vm = refusing
				*c.clock = c.clock.Add(time.Minute)
				err := c.observe()
				rt, e := c.db.FleetRegistry.Get(c.ctx, c.iso)
				c.check(e)
				if err == nil || !strings.Contains(err.Error(), "ZONE_RESOURCE_POOL_EXHAUSTED") || rt.VM["status"] != "TERMINATED" || rt.VM["stopReason"] != startRefused {
					t.Fatalf("refused start not surfaced and recorded: %v %v", err, rt.VM)
				}
			}
			writes := c.vm.writes
			end := c.drive(sm, 6*time.Hour)
			if tc.unstartable && refusing.starts != 1 {
				t.Fatalf("the return parked after %d start attempts, want the first refusal", refusing.starts)
			}
			if end.op.Status != "succeeded" || end.served != "shared-b" {
				t.Fatalf("committed return still holds its gateway after 6h: status %s at %v waitingOn %v served %q observe %v tick %v", end.op.Status, lastStep(end.op), value(end.op.WaitingOn), end.served, end.observed, end.lastErr)
			}
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			for _, held := range []string{"returnOperationId", "checkpointRequestedAt", "parkRequestedAt"} {
				if rt.VMHome[held] != nil {
					t.Fatalf("return left %s on the retained home: %v", held, rt.VMHome)
				}
			}
			root, err := c.db.Gateways.GetRoot(c.ctx, c.iso)
			c.check(err)
			u, err := c.db.Users.Get(c.ctx, c.uid)
			c.check(err)
			if root.DesiredStatus != "paused" || u.Home.HomeDisk["id"] != "88" {
				t.Fatalf("retained computer not parked on its home disk: root %s home %v", root.DesiredStatus, u.Home.HomeDisk)
			}
			if active, err := c.db.Journal.ListOperationsForUID(c.ctx, c.uid, "", []string{"pending", "running"}); err != nil || len(active) != 0 {
				t.Fatalf("operations still hold the user: %v %v", active, err)
			}
			req := httptest.NewRequest("POST", "/api/admin/users/"+c.uid+"/unassign?dryRun=true", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			adminapi.NewServer(adminapi.ServerDeps{Store: c.db, Identity: fixtureAdminIdentity(), Now: func() time.Time { return *c.clock }}).Handler().ServeHTTP(rec, req)
			if rec.Code != 409 || !strings.Contains(rec.Body.String(), "placement-required") {
				t.Fatalf("unassign must keep the completed return on Shared: %d %s", rec.Code, rec.Body.String())
			}
			if tc.restarted {
				if end.restarts != 1 || c.vm.state.Status != "SUSPENDED" || rt.VMHome["checkpointAcknowledgedAt"] == nil {
					t.Fatalf("a restartable guest was not restarted, checkpointed and suspended: %d restarts, %s, %v", end.restarts, c.vm.state.Status, rt.VMHome)
				}
				return
			}
			if c.vm.state.Status != "TERMINATED" {
				t.Fatalf("stopped guest was not parked stopped: %s", c.vm.state.Status)
			}
			park, _ := end.op.Output["nativeSourcePark"].(map[string]any)
			if park["parked"] != "stopped" || !strings.Contains(textField(park, "stopReason"), "last home checkpoint predates this return") || u.Fences.PendingNativeSchedulerRetirement == nil {
				t.Fatalf("stopped park does not say its checkpoint predates the return: %v receipt %v", park, u.Fences.PendingNativeSchedulerRetirement)
			}
			if c.vm.writes != writes {
				t.Fatalf("parking a stopped guest changed it: %d provider writes", c.vm.writes-writes)
			}
			wakeable, err := adminapi.FrozenReturn(c.ctx, c.db, root, rt, u, c.clock.UnixMilli())
			if err != nil || wakeable != (tc.freeBytes > 1) {
				t.Fatalf("wake decision for the parked computer is %v with %d free bytes: %v", wakeable, tc.freeBytes, err)
			}
			for _, started := range []any{nil, "x"} {
				unproven := *rt
				unproven.VM = map[string]any{}
				for k, v := range rt.VM {
					unproven.VM[k] = v
				}
				unproven.VM["startedAt"] = started
				if started == nil {
					delete(unproven.VM, "startedAt")
				}
				if ok, err := adminapi.FrozenReturn(c.ctx, c.db, root, &unproven, u, c.clock.UnixMilli()); ok || err != nil {
					t.Fatalf("woke a parked guest without a valid start time %v: %v %v", started, ok, err)
				}
			}
			if !wakeable {
				return
			}
			served, err := c.db.Gateways.GetAssignment(c.ctx, "shared-b", c.uid)
			c.check(err)
			c.check(c.db.Gateways.CreateRoot(c.ctx, map[string]any{"gatewayId": "shared-chaine", "gatewayClass": "shared", "imageProfile": "standard", "configSchemaVersion": 1, "desiredStatus": "running", "desiredRelease": 1, "latestRelease": 1, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture"}))
			now := *end.op.CompletedAt + 100
			ids := drainSharedChain(t, c.ctx, c.db, c.uid, served.Slug, served.Epoch, now-60, "shared-b", "shared-chainc", "shared-chaind", "shared-chaine")
			u, err = c.db.Users.Get(c.ctx, c.uid)
			c.check(err)
			requireSharedChain(t, c.ctx, c.db, ids, func() (bool, error) {
				return adminapi.FrozenReturn(c.ctx, c.db, root, rt, u, max(now, c.clock.UnixMilli()))
			})
		})
	}
}

func TestPostgresStoppedReturnParkRefusesAGuestThatCameUp(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, true)
	sm := c.commitThenStop(t)
	c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmBootRecovery": map[string]any{"instanceId": "123", "observedAt": c.clock.UnixMilli(), "freeBytes": 1, "ready": true, "bundleVersion": "v", "retainedPoints": 0, "currentPointId": nil}}, nil))
	_ = c.observe()
	park := sm.Park
	sm.Park = func(ctx context.Context, s migration.MoveState, stop *compute.GuestDisks, check func(context.Context) error) error {
		c.vm.state.Status = "RUNNING"
		return park(ctx, s, stop, check)
	}
	writes := c.vm.writes
	if err := c.tick(sm); err == nil || lastStep(c.load()) != "stop-native-computer" || c.vm.writes != writes || c.vm.state.Status != "RUNNING" {
		t.Fatalf("parked a guest that came up after the stopped park was chosen: %v at %v, %d writes, %s", err, lastStep(c.load()), c.vm.writes-writes, c.vm.state.Status)
	}
	c.vm.state.Status = "TERMINATED"
	c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmBootRecovery": map[string]any{"instanceId": "123", "observedAt": c.clock.UnixMilli(), "freeBytes": 4 << 30, "ready": true, "bundleVersion": "v", "retainedPoints": 0, "currentPointId": nil}}, nil))
	*c.clock = c.clock.Add(time.Minute)
	_ = c.observe()
	if lastStep(c.load()) != "stop-native-computer" || c.vm.writes != writes || c.vm.state.Status != "TERMINATED" {
		t.Fatalf("recovery restarted a guest whose return chose the stopped park: step %v, %d writes, %s", lastStep(c.load()), c.vm.writes-writes, c.vm.state.Status)
	}
}

type onceRefusedVM struct {
	*warmVM
	refused bool
}

func (v *onceRefusedVM) Start(ctx context.Context, zone, name string) error {
	if !v.refused {
		v.refused = true
		return &compute.ComputeError{StatusCode: 500, Reason: "ZONE_RESOURCE_POOL_EXHAUSTED", Message: "zone does not have enough resources"}
	}
	return v.warmVM.Start(ctx, zone, name)
}

func TestPostgresCommittedReturnFinishesWhenARefusedStartSucceedsOnRetry(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, true)
	sm := c.commitThenStop(t)
	c.d.vm = &onceRefusedVM{warmVM: c.vm}
	if err := c.observe(); err == nil {
		t.Fatal("the first start was not refused")
	}
	rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
	c.check(err)
	if rt.VM["stopReason"] != startRefused {
		t.Fatalf("refused start not recorded: %v", rt.VM)
	}
	*c.clock = c.clock.Add(time.Minute)
	c.check(c.observe())
	end := c.drive(sm, 6*time.Hour)
	if end.op.Status != "succeeded" || c.vm.state.Status != "SUSPENDED" || end.op.Output["nativeSourcePark"].(map[string]any)["parked"] != "suspended" {
		t.Fatalf("a guest that started on retry did not finish its return normally: %s at %v, guest %s, park %v", end.op.Status, lastStep(end.op), c.vm.state.Status, end.op.Output["nativeSourcePark"])
	}
}

func TestPostgresCommittedReturnRetriesATransientStartError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"server error", &compute.ComputeError{StatusCode: 503, Reason: "backendError", Message: "service unavailable"}},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCommittedGuestMove(t, true)
			sm := c.commitThenStop(t)
			failing := &unstartableWarmVM{warmVM: c.vm, err: tc.err}
			c.d.vm = failing
			end := c.drive(sm, time.Hour)
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			if end.op.Status != "running" || end.op.Output["nativeSourcePark"] != nil || rt.VM["stopReason"] != "preempted" || failing.starts < 30 {
				t.Fatalf("a transient start error was treated as a refusal: %s at %v, park %v, registry %v, %d starts", end.op.Status, lastStep(end.op), end.op.Output["nativeSourcePark"], rt.VM, failing.starts)
			}
		})
	}
}
