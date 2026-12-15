package controller

import (
	"testing"
	"time"
)

func TestPostgresCommittedReturnEndsWhenItsGuestNeverStarts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unstartable func(c *committedGuestMove)
	}{
		{"every start refused", func(c *committedGuestMove) { c.d.vm = &unstartableWarmVM{warmVM: c.vm} }},
		{"boot recovery blocked", func(c *committedGuestMove) {
			c.check(c.db.FleetRegistry.Patch(c.ctx, c.iso, map[string]any{"vmBootRecovery": map[string]any{"instanceId": "123", "observedAt": c.clock.UnixMilli(), "freeBytes": 1, "ready": true, "bundleVersion": "v", "retainedPoints": 0, "currentPointId": nil}}, nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCommittedGuestMove(t, true)
			sm := c.commitThenStop(t)
			tc.unstartable(c)
			end := c.drive(sm, 6*time.Hour)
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
			if root.DesiredStatus != "paused" || u.Home.HomeDisk["id"] != "88" || c.vm.state.Status != "TERMINATED" {
				t.Fatalf("retained computer not parked on its home disk: root %s home %v guest %s", root.DesiredStatus, u.Home.HomeDisk, c.vm.state.Status)
			}
		})
	}
}
