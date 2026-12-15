package migration

import "testing"

func TestPostgresRetainedOperatorMove(t *testing.T) {
	f := builderCutoverDB(t)
	build := func(t *testing.T, flow, lease string, pin bool, change func(map[string]any)) *builderCutoverCase {
		t.Helper()
		c := f.build(t, "activate", flow, "", func(_ *builderCutoverCase, s *builderCutoverSpec) {
			s.Retirement, s.PinRetirement = true, pin
			if lease != "" {
				s.AllocLease = lease
			}
		})
		p := map[string]any{"operatorMoveId": c.in.OperationID, "sourceAssignmentEpoch": c.in.Epoch, "sourceGatewayId": c.shared, "leaseId": c.in.BuilderLease, "generation": 1, "sizingKey": "small"}
		if change != nil {
			change(p)
		}
		m := map[string]any{"phase": "complete", "preparedFor": p}
		f.check(f.db.Users.Patch(f.ctx, c.uid, map[string]any{"home": map[string]any{"homeMigration": m}}, nil))
		return c
	}

	for _, stage := range []string{"queued", "quiesced", "committed", "retired"} {
		t.Run(stage, func(t *testing.T) {
			c := build(t, "operator-isolated", "", true, nil)
			c.stageTo(stage)
			s := c.readAccepts(t)
			c.stageHolds(t, stage, s)
			if (s.retirement != nil) != (stage != "retired") {
				t.Fatalf("unexpected retirement proof at %s", stage)
			}
		})
	}
	for key, other := range map[string]any{"operatorMoveId": "other", "sourceAssignmentEpoch": 2, "sourceGatewayId": "shared-other", "leaseId": "operator-other", "generation": 2, "sizingKey": "large"} {
		t.Run(key, func(t *testing.T) {
			c := build(t, "operator-isolated", "", true, func(p map[string]any) { p[key] = other })
			c.readRefuses(t, builderReadScope)
			c.refuse(t, "user migration ownership changed")
		})
	}
	t.Run("explicit-zero-epoch", func(t *testing.T) {
		s := build(t, "operator-isolated", "", true, nil).readAccepts(t)
		s.Request.Epoch = 0
		p := retirementObject(s.User.Home.HomeMigration, "preparedFor")
		valid := func() bool {
			return validMoveOwner(s.Request, s.Source, s.Target, s.User, s.Operation, s.retirement)
		}
		p["sourceAssignmentEpoch"] = float64(0)
		if !valid() {
			t.Fatal("explicit epoch zero rejected")
		}
		delete(p, "sourceAssignmentEpoch")
		if valid() {
			t.Fatal("missing epoch accepted as zero")
		}
	})
	t.Run("manual", func(t *testing.T) {
		c := build(t, "manual", "", true, nil)
		c.readRefuses(t, builderReadScope)
		c.refuse(t, "user migration ownership changed")
	})
	t.Run("customer-allocation", func(t *testing.T) {
		c := build(t, "operator-isolated", "customer", true, nil)
		c.readRefuses(t, builderReadScope)
		c.refuse(t, "user migration ownership changed")
	})
	t.Run("lost-pin", func(t *testing.T) {
		c := build(t, "operator-isolated", "", false, nil)
		c.readRefuses(t, errRetirement.Error())
		c.refuse(t, errRetirement.Error())
	})
}
