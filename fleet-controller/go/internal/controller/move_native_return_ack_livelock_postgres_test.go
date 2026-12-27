package controller

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresNativeReturnHealsWipedCheckpointAckLivelock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		wipePhase string
	}{
		{name: "wiped during restore-schedules", wipePhase: "restore-schedules"},
		{name: "wiped during retire-source-scheduler", wipePhase: "retire-source-scheduler"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, vmPod, oldShared, _ := newNativeReturnMoveFixture(t)
			agent := "octogee-ann-coach"
			exportSnap := testNativeExportSnapshot(agent)
			fake := newPodScopedSchedulerFake(c.serve, exportSnap)

			sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, false)
			schedID, _ := c.load().SchedulerHandoff["migrationId"].(string)
			fake.stagedByPod[oldShared.PodIP+":"+schedID] = exportSnap
			c.wireFakeClient(t, &sm, fake)

			// Advance past final-sync-state using CheckPair to pause right at tc.wipePhase
			// (after nativeTransition(retire-source-scheduler) verified
			// checkpointAcknowledgedAt == cutoverCommittedAt and deleted the request keys).
			stopAtPhase := sm
			stopAtPhase.CheckPair = func(ctx context.Context, s migration.MoveState) error {
				if lastStep(s.Operation) == tc.wipePhase {
					return errStopMove
				}
				return sm.CheckPair(ctx, s)
			}
			deadline := c.clock.Add(time.Hour)
			for c.clock.Before(deadline) {
				op := c.load()
				if lastStep(op) == tc.wipePhase {
					break
				}
				if op.Status != "running" {
					t.Fatalf("expected move to reach %s, got status=%s step=%s err=%v", tc.wipePhase, op.Status, lastStep(op), op.Error)
				}
				if err := stopAtPhase.Run(c.ctx, op); err != nil && err != errStopMove && !strings.Contains(err.Error(), "stopped") {
					t.Fatalf("unexpected error advancing to %s (step=%s): %v", tc.wipePhase, lastStep(c.load()), err)
				}
				c.guestAgent()
				*c.clock = c.clock.Add(time.Second)
			}
			op := c.load()
			if lastStep(op) != tc.wipePhase || op.CutoverCommittedAt == nil {
				t.Fatalf("did not reach %s with cutoverCommittedAt: step=%s cutover=%v", tc.wipePhase, lastStep(op), op.CutoverCommittedAt)
			}
			cutover := *op.CutoverCommittedAt

			// Simulate the periodic home checkpoint sent by the still-running VM after
			// checkpointRequestedAt was deleted (pre-fix vm_home.go:209 wipes
			// checkpointAcknowledgedAt to nil while advancing lastCheckpoint.completedAt).
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			if rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMHome["returnOperationId"] != nil {
				t.Fatalf("expected request keys already cleared at %s, got %v", tc.wipePhase, rt.VMHome)
			}
			wipedHome := maps.Clone(rt.VMHome)
			wipedHome["checkpointAcknowledgedAt"] = nil
			wipedHome["lastCheckpoint"] = map[string]any{
				"instanceId":  "123",
				"completedAt": cutover + 5_000,
				"name":        "20261221T011500Z.tar.gz",
			}
			*c.clock = time.UnixMilli(cutover + 6_000)
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": wipedHome}, nil))

			// Drive to completion: must NOT livelock waiting for checkpointAcknowledgedAt.
			end := c.drive(sm, 2*time.Minute)
			if end.op.Status != "succeeded" || end.served != c.shared {
				t.Fatalf("native return livelocked after periodic checkpoint wiped ack: status=%s step=%s waitingOn=%v err=%v", end.op.Status, lastStep(end.op), value(end.op.WaitingOn), end.lastErr)
			}
			if c.vm.state.Status != "SUSPENDED" {
				t.Fatalf("expected source VM SUSPENDED, got %s", c.vm.state.Status)
			}
			rt, err = c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			if number(rt.VMHome["checkpointAcknowledgedAt"]) != cutover {
				t.Fatalf("expected checkpointAcknowledgedAt restored to %d, got %v", cutover, rt.VMHome["checkpointAcknowledgedAt"])
			}
			root, err := c.db.Gateways.GetRoot(c.ctx, c.iso)
			c.check(err)
			if root.DesiredStatus != "paused" {
				t.Fatalf("expected source gateway desiredStatus=paused, got %s", root.DesiredStatus)
			}
			u, err := c.db.Users.Get(c.ctx, c.uid)
			c.check(err)
			// Verify the parked retained Builder passes FrozenReturn wake check once the
			// VM agent reports its post-cutover frozen image and boot-recovery samples.
			// (Also confirm FrozenReturn still fails closed if checkpointAcknowledgedAt is nil.)
			sampleAt := c.clock.UnixMilli()
			images := maps.Clone(rt.VMImages)
			images["observedAt"] = sampleAt
			bootSample := map[string]any{
				"instanceId":     "123",
				"ready":          false,
				"bundleVersion":  "unavailable",
				"observedAt":     sampleAt,
				"freeBytes":      int64(3 << 30),
				"retainedPoints": 1,
				"currentPointId": "boot-" + strings.Repeat("d", 32),
			}
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmImages": images, "vmBootRecovery": bootSample}, nil))
			rt, err = c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			wakeable, err := adminapi.FrozenReturn(c.ctx, c.db, root, rt, u, sampleAt)
			if err != nil || !wakeable {
				t.Fatalf("expected parked returned Builder to pass FrozenReturn wake check: ok=%v err=%v vmHome=%v", wakeable, err, rt.VMHome)
			}
			unacked := *rt
			unacked.VMHome = maps.Clone(rt.VMHome)
			unacked.VMHome["checkpointAcknowledgedAt"] = nil
			if ok, err := adminapi.FrozenReturn(c.ctx, c.db, root, &unacked, u, sampleAt); err != nil || ok {
				t.Fatalf("expected FrozenReturn to reject nil checkpointAcknowledgedAt: ok=%v err=%v", ok, err)
			}
		})
	}
}

func TestPostgresNativeReturnWipedAckFailClosedCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(t *testing.T, c *committedGuestMove, cutover int64)
	}{
		{
			name: "stale non-nil checkpointAcknowledgedAt is not overwritten",
			mutate: func(t *testing.T, c *committedGuestMove, cutover int64) {
				rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
				c.check(err)
				home := maps.Clone(rt.VMHome)
				home["checkpointAcknowledgedAt"] = cutover - 1
				home["lastCheckpoint"] = map[string]any{"instanceId": "123", "completedAt": cutover + 5_000}
				c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
			},
		},
		{
			name: "checkpoint request key still held is not healed",
			mutate: func(t *testing.T, c *committedGuestMove, cutover int64) {
				rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
				c.check(err)
				home := maps.Clone(rt.VMHome)
				home["checkpointAcknowledgedAt"] = nil
				home["checkpointRequestedAt"] = cutover
				home["lastCheckpoint"] = map[string]any{"instanceId": "123", "completedAt": cutover + 5_000}
				c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
			},
		},
		{
			name: "mismatched lastCheckpoint instanceId is not healed",
			mutate: func(t *testing.T, c *committedGuestMove, cutover int64) {
				rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
				c.check(err)
				home := maps.Clone(rt.VMHome)
				home["checkpointAcknowledgedAt"] = nil
				home["lastCheckpoint"] = map[string]any{"instanceId": "999", "completedAt": cutover + 5_000}
				c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
			},
		},
		{
			name: "lastCheckpoint completedAt predating cutover is not healed",
			mutate: func(t *testing.T, c *committedGuestMove, cutover int64) {
				rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
				c.check(err)
				home := maps.Clone(rt.VMHome)
				home["checkpointAcknowledgedAt"] = nil
				home["lastCheckpoint"] = map[string]any{"instanceId": "123", "completedAt": cutover - 1}
				c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmHome": home}, nil))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, vmPod, oldShared, _ := newNativeReturnMoveFixture(t)
			agent := "octogee-ann-coach"
			exportSnap := testNativeExportSnapshot(agent)
			fake := newPodScopedSchedulerFake(c.serve, exportSnap)

			sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, false)
			schedID, _ := c.load().SchedulerHandoff["migrationId"].(string)
			fake.stagedByPod[oldShared.PodIP+":"+schedID] = exportSnap
			c.driveToRestore(t, sm, fake)
			c.wireFakeClient(t, &sm, fake)

			op := c.load()
			cutover := *op.CutoverCommittedAt
			tc.mutate(t, c, cutover)

			// One tick must NOT advance past restore-schedules or succeed.
			_ = sm.Run(c.ctx, c.load())
			after := c.load()
			if after.Status == "succeeded" || lastStep(after) != "restore-schedules" {
				t.Fatalf("fail-closed case %q unexpectedly advanced: status=%s step=%s", tc.name, after.Status, lastStep(after))
			}
			rt, err := c.db.FleetRegistry.Get(c.ctx, c.iso)
			c.check(err)
			if number(rt.VMHome["checkpointAcknowledgedAt"]) == cutover {
				t.Fatalf("fail-closed case %q unexpectedly restored checkpointAcknowledgedAt: %v", tc.name, rt.VMHome)
			}
		})
	}
}
