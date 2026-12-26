package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type committedGuestMove struct {
	*stoppedGuestMove
	vm              *warmVM
	sends           map[string]int
	stopAfterCommit bool
	duringFinal     func()
}

func (c *committedGuestMove) guestIP() string { return "10.1.1.2" }

func (c *committedGuestMove) serve(req *http.Request) (*http.Response, error) {
	if req.URL.Hostname() == c.guestIP() && c.vm.state.Status != "RUNNING" {
		return nil, errors.New("connect: no route to host")
	}
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	slug := "ann"
	action := strings.Split(req.URL.Path, "/")[1]
	rsp := map[string]any{"slug": slug, "migrationId": "mig-" + c.opID}
	agent := "octogee-ann-coach"
	switch action {
	case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
		rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
		action += "-" + fmt.Sprint(body["mode"])
		if action == "finish-rsync-import-final" && c.duringFinal != nil {
			c.duringFinal()
		}
		if action == "finish-rsync-import-final" && !c.returning {
			op := c.load()
			rsp["builderHandoff"] = map[string]any{"uid": c.uid, "slug": slug, "migrationId": "mig-" + c.opID, "sourceGatewayId": c.shared, "gatewayId": c.iso, "sourceEpoch": 1, "claimStartedAt": *op.StartedAt, "targetPodUid": compute.GatewayVMPodName(c.iso, "123"), "systemConfigCommit": strings.Repeat("a", 40), "transferAttemptId": body["transferAttemptId"]}
		}
	case "abort-rsync-import":
		rsp["imported"] = false
	case "quiesce":
		rsp["drained"], rsp["runningCount"] = true, 0
	case "source-activation-ready":
		rsp["exportable"] = true
	case "scheduler":
		action = fmt.Sprint(body["phase"])
		rsp["operationId"], rsp["phase"], rsp["drained"], rsp["agentIds"] = body["migrationId"], action, true, []string{agent}
		switch action {
		case "stage-requester":
			rsp["stageRequesterProfileId"] = "fixture"
			rsp["agentIds"] = []string{}
		case "export":
			rsp["snapshot"] = map[string]any{"version": 1, "operationId": body["migrationId"], "agentIds": []string{agent}, "jobs": []any{}, "scratch": []any{}, "retainedJobIds": []string{}}
		}
		action = "scheduler-" + action
	case "schedules":
		rsp["op"] = body["op"]
		action = "schedules-" + fmt.Sprint(body["op"])
		switch body["op"] {
		case "snapshot":
			rsp["records"], rsp["skipped"] = []any{map[string]any{"agentId": agent, "job": map[string]any{"name": "daily", "enabled": true}, "sourceJobId": "j"}}, []any{}
		case "remove":
			rsp["removed"], rsp["failed"] = 1, []any{}
		case "restore":
			rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
		}
	case "flush":
		rsp["ok"] = true
	case "resume":
		rsp["resumed"] = true
	case "verify":
		rsp["ready"] = true
	case "unmount":
		rsp["unmounted"] = true
	default:
		return nil, errors.New("unexpected gateway call " + action)
	}
	c.sends[action+"@"+req.URL.Hostname()]++
	rec := httptest.NewRecorder()
	if err := json.NewEncoder(rec).Encode(rsp); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

func newCommittedGuestMove(t *testing.T, returning bool) *committedGuestMove {
	m := newStoppedGuestMove(t, returning)
	c := &committedGuestMove{stoppedGuestMove: m, sends: map[string]int{}}
	c.vm = &warmVM{testVM: *m.guest, disks: compute.GuestDisks{Home: map[string]any{"id": "88", "source": "projects/project/zones/zone/disks/home"}, BootImageID: "21", BootDiskID: "22"}}
	m.guest = &c.vm.testVM
	m.d.vm = c.vm
	m.check(m.db.Users.Patch(m.ctx, m.uid, map[string]any{"home": map[string]any{"homeDisk": c.vm.disks.Home}}, nil))
	return c
}

func (c *committedGuestMove) move() migration.SharedMove {
	client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(c.t), Now: func() time.Time { return *c.clock }, Transport: registryTransport(c.serve)}
	guestPod := surge.SurgePod{UID: compute.GatewayVMPodName(c.iso, "123"), Name: compute.GatewayVMPodName(c.iso, "123"), PodIP: c.guestIP(), Ready: true, GatewayContainerRunning: true}
	sharedPod := surge.SurgePod{UID: "shared-pod", Name: "shared-pod", PodIP: "10.2.0.2", Ready: true, GatewayContainerRunning: true}
	sm := migration.SharedMove{
		VM: c.vm,
		Worker: migration.TransferWorker{DB: c.db, Client: client, Now: func() time.Time { return *c.clock }, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
			Recover: func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
		Source: guestPod,
		Target: sharedPod,
		Park:   c.d.parkReturnedVM,
		CheckPair: func(ctx context.Context, s migration.MoveState) error {
			if s.Operation.CutoverCommittedAt == nil {
				return nil
			}
			if c.stopAfterCommit {
				c.stopAfterCommit = false
				c.vm.state.Status = "TERMINATED"
				return errors.New("guest preempted")
			}
			if !c.returning {
				_, err := c.d.isolatedEndpoint(ctx, s.Target, true, s.Request.MigrationID)
				return err
			}
			rt, err := c.db.FleetRegistry.Get(ctx, c.iso)
			if err != nil {
				return err
			}
			if rt.VM["instanceId"] != s.Request.ReturnInstance || rt.VM["internalIp"] != c.guestIP() {
				return errors.New("committed guest changed")
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
	}
	if !c.returning {
		sm.Source, sm.Target = sharedPod, guestPod
	}
	return sm
}

func (c *committedGuestMove) guestAgent() {
	if c.vm.state.Status != "RUNNING" {
		return
	}
	c.report()
	rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
	c.check(err)
	requested, ok := rt.VMHome["checkpointRequestedAt"]
	if !ok || requested == nil || rt.VMHome["checkpointAcknowledgedAt"] == requested {
		return
	}
	home := map[string]any{}
	for k, v := range rt.VMHome {
		home[k] = v
	}
	home["lastCheckpoint"] = map[string]any{"name": "home", "instanceId": "123", "completedAt": c.clock.UnixMilli()}
	home["checkpointAcknowledgedAt"] = requested
	c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
}

func (c *committedGuestMove) tick(sm migration.SharedMove) error {
	selected := selectOperations([]platformstate.OperationRecord{c.load()}, c.clock.UnixMilli())
	if len(selected) == 0 {
		return nil
	}
	op := selected[0]
	start := c.clock.UnixMilli()
	err := sm.Run(c.ctx, op)
	if err != nil {
		if _, e := c.d.recordFailure(c.ctx, op, start, err); e != nil {
			return errors.Join(err, e)
		}
	}
	return err
}

type committedEnd struct {
	op       platformstate.OperationRecord
	served   string
	restarts int
	lastErr  error
	observed error
}

func (c *committedGuestMove) drive(sm migration.SharedMove, span time.Duration) committedEnd {
	metrics := adminapi.NewMetricsRegistry()
	deadline := c.clock.Add(span)
	var end committedEnd
	before := c.vm.writes
	for ticks := 1; c.clock.Before(deadline); ticks++ {
		c.guestAgent()
		if err := c.tick(sm); err != nil {
			end.lastErr = err
		}
		end.observed = c.observe()
		c.guestAgent()
		c.check(c.d.observeStalls(c.ctx, metrics))
		_, err := loops.RunStuckOpReaperTick(c.ctx, loops.ReaperDeps{Store: c.db, Now: func() time.Time { return *c.clock }})
		c.check(err)
		_ = c.d.releaseNativeHolds(c.ctx)
		if ticks%60 == 0 {
			_, err = loops.ResumeOrphanedOperations(c.ctx, loops.ResumeOrphanedDeps{Store: c.db, ControllerStartedAt: c.clock.UnixMilli(), Now: func() time.Time { return *c.clock }})
			c.check(err)
		}
		if c.load().Status != "running" {
			break
		}
		*c.clock = c.clock.Add(time.Minute)
	}
	end.op = c.load()
	end.restarts = c.vm.writes - before
	rows, err := c.db.Gateways.ListAssignmentsForUID(c.ctx, c.uid)
	c.check(err)
	if len(rows) == 1 && rows[0].State == "serving" {
		end.served = rows[0].GatewayID
	}
	return end
}

func (c *committedGuestMove) commitThenStop(t *testing.T) migration.SharedMove {
	sm := c.move()
	c.stopAfterCommit = true
	for i := 0; i < 40 && c.load().CutoverCommittedAt == nil; i++ {
		c.guestAgent()
		if err := c.tick(sm); err != nil && c.load().CutoverCommittedAt == nil {
			t.Logf("before commit: %v", err)
		}
		*c.clock = c.clock.Add(time.Minute)
	}
	op := c.load()
	if op.CutoverCommittedAt == nil || op.Status != "running" || c.vm.state.Status != "TERMINATED" {
		t.Fatalf("move did not commit and lose its guest: status %s committed %v guest %s sends %v", op.Status, op.CutoverCommittedAt, c.vm.state.Status, c.sends)
	}
	return sm
}

func TestPostgresCommittedReturnFinishesAfterItsGuestStops(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, true)
	sm := c.commitThenStop(t)
	end := c.drive(sm, 6*time.Hour)
	rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
	c.check(err)
	t.Logf("after 6h: operation %s phase %v waitingOn %v error %v; served on %s; guest %s, %d restarts; vmHome %v; last tick %v; observe %v",
		end.op.Status, lastStep(end.op), value(end.op.WaitingOn), value(end.op.Error), end.served, c.vm.state.Status, end.restarts, rt.VMHome, end.lastErr, end.observed)
	if end.op.Status != "succeeded" || end.served != c.shared {
		t.Fatalf("a committed return whose guest stopped never finished: %s at %v", end.op.Status, lastStep(end.op))
	}
	root, err := c.db.Gateways.GetRoot(c.ctx, c.iso)
	c.check(err)
	if c.vm.state.Status != "SUSPENDED" || root.DesiredStatus != "paused" || rt.VMHome["returnOperationId"] != nil {
		t.Fatalf("the restarted source was not parked: %s %s %v", c.vm.state.Status, root.DesiredStatus, rt.VMHome)
	}
	if c.sends["unmount@"+c.guestIP()] != 1 || c.sends["scheduler-retire@"+c.guestIP()] != 1 || c.sends["resume@"+c.guestIP()] != 0 {
		t.Fatalf("the restarted source was not retired once without resuming: %v", c.sends)
	}
	if end.restarts != 1 || c.vm.state.ID != "123" {
		t.Fatalf("expected one in-place restart, got %d", end.restarts)
	}
}

func TestPostgresCommittedActivationServesAfterItsGuestStops(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, false)
	sm := c.commitThenStop(t)
	end := c.drive(sm, 6*time.Hour)
	t.Logf("after 6h: operation %s phase %v waitingOn %v error %v; served on %s; guest %s, %d restarts; last tick %v; observe %v",
		end.op.Status, lastStep(end.op), value(end.op.WaitingOn), value(end.op.Error), end.served, c.vm.state.Status, end.restarts, end.lastErr, end.observed)
	if end.served != c.iso || c.vm.state.Status != "RUNNING" {
		t.Fatalf("the user is served on %q by a %s guest", end.served, c.vm.state.Status)
	}
	if end.op.Status != "succeeded" {
		t.Fatalf("a committed activation whose guest stopped never finished: %s at %v", end.op.Status, lastStep(end.op))
	}
	if end.restarts != 1 || c.vm.state.ID != "123" {
		t.Fatalf("expected one in-place restart, got %d", end.restarts)
	}
}

func lastStep(op platformstate.OperationRecord) any {
	if len(op.Steps) == 0 {
		return nil
	}
	last, _ := op.Steps[len(op.Steps)-1].(map[string]any)
	return last["name"]
}

func TestPostgresGuestMoveFinishesWhileItsGuestRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		returning bool
		served    string
	}{{"return", true, "shared-b"}, {"activation", false, "gw-ann"}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCommittedGuestMove(t, tc.returning)
			end := c.drive(c.move(), 2*time.Hour)
			if end.op.Status != "succeeded" || end.served != tc.served || end.restarts != 0 {
				t.Fatalf("the move did not finish: %s at %v, served on %q, %v", end.op.Status, lastStep(end.op), end.served, end.lastErr)
			}
		})
	}
}

func TestPostgresCommittedMoveStillRefusesOtherRestarts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		returning bool
		change    func(c *committedGuestMove)
	}{
		{"operator stop", false, func(c *committedGuestMove) {
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			vm := map[string]any{}
			for k, v := range rt.VM {
				vm[k] = v
			}
			vm["status"], vm["stopReason"] = "TERMINATED", "operator"
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vm": vm}, nil))
		}},
		{"another operation", false, func(c *committedGuestMove) {
			c.check(c.db.Journal.CreateOperation(c.ctx, map[string]any{"id": "pending-stop", "status": "pending", "kind": "gateway-vm", "createdAt": 1, "gatewayId": c.iso, "input": map[string]any{"gatewayId": c.iso, "action": "stop"}, "steps": []any{}}))
		}},
		{"parked guest", false, func(c *committedGuestMove) {
			c.check(c.db.Gateways.PatchRoot(c.ctx, c.iso, map[string]any{"desiredStatus": "paused"}, nil))
		}},
		{"retired guest", false, func(c *committedGuestMove) {
			c.check(c.db.Gateways.PatchRoot(c.ctx, c.iso, map[string]any{"desiredStatus": "retired"}, nil))
		}},
		{"return past its checkpoint", true, func(c *committedGuestMove) {
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			home := map[string]any{}
			for k, v := range rt.VMHome {
				home[k] = v
			}
			home["checkpointAcknowledgedAt"] = home["checkpointRequestedAt"]
			home["lastCheckpoint"] = map[string]any{"name": "home", "instanceId": "123", "completedAt": c.clock.UnixMilli()}
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCommittedGuestMove(t, tc.returning)
			c.commitThenStop(t)
			tc.change(c)
			*c.clock = c.clock.Add(time.Minute)
			_ = c.observe()
			if c.vm.writes != 0 || c.vm.state.Status != "TERMINATED" {
				t.Fatalf("restarted the guest: %d starts, %s", c.vm.writes, c.vm.state.Status)
			}
		})
	}
}

type unstartableWarmVM struct {
	*warmVM
	starts int
	err    error
}

func (v *unstartableWarmVM) Start(context.Context, string, string) error {
	v.starts++
	if v.err != nil {
		return v.err
	}
	return &compute.ComputeError{StatusCode: 500, Reason: "ZONE_RESOURCE_POOL_EXHAUSTED", Message: "zone does not have enough resources"}
}

func TestPostgresCommittedActivationWithAnUnstartableGuest(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, false)
	sm := c.commitThenStop(t)
	failing := &unstartableWarmVM{warmVM: c.vm}
	c.d.vm = failing
	end := c.drive(sm, 6*time.Hour)
	rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
	c.check(err)
	t.Logf("after 6h: %s at %v, parked %v waitingOn %v; %d start attempts; registry %v/%v; observe %v", end.op.Status, lastStep(end.op), end.op.StallPark != nil, value(end.op.WaitingOn), failing.starts, rt.VM["status"], rt.VM["stopReason"], end.observed)
	if rt.VM["status"] != "TERMINATED" || rt.VM["stopReason"] != startRefused || end.observed == nil || !strings.Contains(end.observed.Error(), "ZONE_RESOURCE_POOL_EXHAUSTED") || failing.starts > 6*60+1 {
		t.Fatalf("the failing restart was hidden or unbounded: %v %v", rt.VM, end.observed)
	}
	if end.op.StallPark == nil || value(end.op.WaitingOn) == "" {
		t.Fatalf("the committed activation was not parked for an operator: %+v", end.op)
	}
}

func TestPostgresReturnFinishesWhileItsGatewaysRecordErrors(t *testing.T) {
	t.Parallel()
	c := newCommittedGuestMove(t, true)
	report := func(gateway string) {
		c.check(c.db.Gateways.PatchRoot(c.ctx, gateway, map[string]any{"lastError": map[string]any{"slug": "another-user", "message": "provisioning failed", "at": platformstate.ServerNowMarker}}, nil))
	}
	c.duringFinal = func() { report(c.shared) }
	sm := c.move()
	park, parks := sm.Park, 0
	sm.Park = func(ctx context.Context, s migration.MoveState, stop *compute.GuestDisks, check func(context.Context) error) error {
		err := park(ctx, s, stop, check)
		parks++
		report(c.iso)
		return err
	}
	end := c.drive(sm, time.Hour)
	root, err := c.db.Gateways.GetRoot(c.ctx, c.iso)
	c.check(err)
	if end.op.Status != "succeeded" || end.served != c.shared || root.DesiredStatus != "paused" {
		t.Fatal("the return did not finish", end.op.Status, lastStep(end.op), end.lastErr, end.served, root.DesiredStatus)
	}
	if finals := c.sends["finish-rsync-import-final@10.2.0.2"]; finals != 1 || parks == 0 {
		t.Fatal("the final transfer ran again or the source was never parked", finals, parks)
	}
}
