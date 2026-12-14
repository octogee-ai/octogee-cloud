package migration

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

// ParkedRetirement carries the same immutable proof across the physical
// rebind and the guarded registry publication. It grants no scheduler access.
type ParkedRetirement struct{ plan *retirementPlan }

func ReadParkedRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, target string, now int64) (ParkedRetirement, error) {
	if u.Fences.PendingNativeSchedulerRetirement == nil {
		return ParkedRetirement{}, nil
	}
	p, err := readRetirementHistory(ctx, tx, u, u.Home.Computer, target, now)
	return ParkedRetirement{p}, err
}

// Verify checks the retained machine at rest and again after it starts.
// The controller verifies the old and new gateway bindings and disk attachments.
func (r ParkedRetirement) Verify(ctx context.Context, vm compute.VmClient, guest compute.VmDescription, disks compute.GuestDisks) error {
	p := r.plan
	if p == nil {
		return nil
	}
	if guest.Name != p.Name || guest.Zone != p.Zone || guest.ID != p.Instance || guest.Metadata["octogee-owner-uid"] != p.Receipt["uid"] {
		return errRetirement
	}
	return p.verifyStorage(ctx, vm, disks)
}
