package controller

import (
	"context"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// A completed isolated rebuild retains the old home but no longer needs
// its writer. Bind that one login to the current return's assignment.
func (d *deploymentReconciler) replacedStore(ctx context.Context, tx *platformstate.Store, state migration.MoveState, h *migration.StoreHandoff, admin string) (func() error, error) {
	id := state.RebuildPredecessor()
	if id == "" {
		return nil, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil || !replacedComputer(rt) {
		return nil, err
	}
	retained := nestedMap(rt.VMHome, "durableRebuildRetiredHome")
	op, err := tx.Journal.GetOperation(ctx, textField(retained, "operationId"))
	if err != nil {
		return nil, err
	}
	if err := state.VerifyRebuiltReturn(ctx, tx, op); err != nil {
		return nil, err
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	home := nestedMap(retained, "home")
	promotion := nestedMap(op.RestoreAttempt, "durableRebuildHomePromotion")
	disks := nestedMap(op.SourceRuntimeRecovery, "disks")
	if root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "paused" || root.UpdatedBy != op.ID ||
		root.Allocation == nil || root.Allocation.EphemeralHomeGiB != nil || root.Allocation.LeaseID != state.Request.ReturnLease ||
		root.Allocation.Generation != state.Source.Allocation.Generation || root.Allocation.ClaimedByUID != h.UID ||
		value(root.OwnerUID) != h.UID || value(root.BuilderSlug) != h.Slug || !rt.VMOwnedBy(h.UID, h.Slug) || rt.VM["status"] != "TERMINATED" || rt.VMStopOnPark != nil ||
		retained["uid"] != h.UID || retained["instanceId"] != op.Input["sourceInstanceId"] || !reflect.DeepEqual(rebuildWriter(rt), op.SourceRuntimeRecovery["source"]) ||
		!otherHome(home, state.User.Home.HomeDisk) || !reflect.DeepEqual(home, promotion["sourceHome"]) || disks["sourceHomeDiskId"] != home["id"] ||
		!guestID.MatchString(textField(disks, "sourceBootDiskId")) {
		return nil, errRebuildOwner
	}
	if err := adminapi.RetirementUnoccupied(ctx, tx, id, op.ID); err != nil {
		return nil, err
	}
	old, err := resolveStore(*root, &state.User, d.env)
	if err != nil {
		return nil, err
	}
	if old.scope != h.Database || old.admin != admin || old.binding().Owner != h.Source.Owner {
		return nil, errRebuildOwner
	}
	h.Replaced = &migration.ReplacedLogin{Gateway: id, Login: old.login(), Operation: op.ID, Revision: op.Revision}
	// Keep Compute calls outside the platform transaction. resolveHandoff
	// repeats this check under the store locks and again before commit.
	return func() error {
		vm, err := operateVM(ctx, d.vm, *root, *rt, "observe", nil)
		if err != nil {
			return err
		}
		verify, ok := d.vm.(diskVerifier)
		if !ok || vm.Status != "TERMINATED" {
			return errRebuildOwner
		}
		attached, err := verify.VerifiedGuestDisks(ctx, *vm, h.UID, id)
		if err != nil {
			return err
		}
		if attached.Home["id"] != home["id"] || attached.Home["source"] != home["source"] || attached.BootDiskID != disks["sourceBootDiskId"] {
			return errRebuildOwner
		}
		return nil
	}, nil
}
