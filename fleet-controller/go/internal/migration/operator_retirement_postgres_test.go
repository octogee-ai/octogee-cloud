package migration

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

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
		p := map[string]any{"operatorMoveId": c.in.OperationID, "sourceAssignmentEpoch": c.in.Epoch, "sourceGatewayId": c.shared, "leaseId": c.in.BuilderLease, "generation": 1, "sizingKey": "small", "bootDiskId": "77"}
		if change != nil {
			change(p)
		}
		m := map[string]any{"phase": "complete", "preparedFor": p}
		f.check(f.db.Users.Patch(f.ctx, c.uid, map[string]any{"home": map[string]any{"homeMigration": m}}, nil))
		return c
	}

	for _, stage := range []string{"queued", "preparing", "quiesced", "committed", "retired"} {
		t.Run(stage, func(t *testing.T) {
			c := build(t, "operator-isolated", "", true, nil)
			c.stageTo(stage)
			s := c.readAccepts(t)
			c.stageHolds(t, stage, s)
			if p := s.operatorRebind(); (p != nil) != (stage == "quiesced" || stage == "preparing") {
				t.Fatalf("unexpected operator rebind proof at %s", stage)
			} else if p != nil && (p.UID != c.uid || p.SourceGatewayID != c.shared || p.SourceEpoch != c.in.Epoch ||
				p.LeaseID != c.in.BuilderLease || p.ClaimStartedAt != s.Request.ClaimStartedAt || p.TargetPodUID != "octogee-gateway-"+c.iso+"-vm-"+c.instance) {
				t.Fatal("rebind proof does not identify the transfer")
			}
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
	t.Run("warmed", func(t *testing.T) {
		c := build(t, "operator-isolated", "", true, nil)
		c.stageTo("quiesced")
		s := c.readAccepts(t)
		s.User.Fences.PendingNativeSchedulerRetirement = nil
		s.retirement = nil
		s.Target.Allocation.Generation = 2
		if s.operatorRebind() != nil {
			t.Fatal("accepted generation alone without a prewarm")
		}
		s.warm = &operatorGuest{prior: "previous-return", instance: c.instance}
		proof := s.operatorRebind()
		if proof == nil || proof.Generation != 2 || proof.ReturnMigrationID != "mig-previous-return" ||
			proof.TargetPodUID != compute.GatewayVMPodName(c.iso, c.instance) || proof.LeaseID != c.in.BuilderLease {
			t.Fatal("rebind proof does not identify the verified operator return")
		}
	})
	t.Run("boot-disk", func(t *testing.T) {
		c := build(t, "operator-isolated", "", true, nil)
		c.stageTo("quiesced")
		p := c.readAccepts(t).retirement
		disks := compute.GuestDisks{Home: map[string]any{"id": p.HomeID, "source": p.HomeSource}, BootDiskID: "77"}
		if err := p.verifyStorage(t.Context(), nil, disks); err != nil {
			t.Fatal(err)
		}
		disks.BootDiskID = "78"
		if p.verifyStorage(t.Context(), nil, disks) == nil {
			t.Fatal("replacement boot disk admitted against the original home")
		}
	})
	t.Run("missing-boot-disk", func(t *testing.T) {
		c := build(t, "operator-isolated", "", true, func(p map[string]any) { delete(p, "bootDiskId") })
		c.readRefuses(t, errRetirement.Error())
	})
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
