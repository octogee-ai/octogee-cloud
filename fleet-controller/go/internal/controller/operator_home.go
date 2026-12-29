package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// Operators request an isolated move directly, without a customer activation
// lease. Bind preparation to the single pending move and serving assignment.
// Do not create another computer if the previous one is still parked.
func (d *deploymentReconciler) prepareOperatorHome(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	a := root.Allocation
	if a == nil || !strings.HasPrefix(a.LeaseID, "operator-") || root.LiveRelease != nil || rt == nil || rt.VM != nil || rt.VMHome != nil {
		return nil
	}
	u, err := d.store.Users.Get(ctx, value(root.OwnerUID))
	if err != nil {
		return err
	}
	if u != nil && u.Home.Computer == nil {
		return d.prepareKeptHome(ctx, root, rt, u)
	}
	if u == nil || u.Home.HomeMigration != nil {
		return nil
	}
	if u.Fences.PendingNativeSchedulerRetirement == nil || checkVMStorage(root, u) != nil || rt.VMInstance != nil || rt.VMStopOnPark != nil || rt.Lifecycle != "provisioning" || rt.Release != 0 || rt.VMSpec == nil || value(rt.Runtime) != "gce-vm" || value(root.SizingProfile) == "" {
		return errComputerChanged
	}
	move, epoch, err := operatorRebindMove(ctx, d.store, root, u)
	if err != nil {
		return err
	}
	if err = adminapi.DetachedOperatorComputer(ctx, d.store, u); err != nil {
		return err
	}
	proof, err := parkedLineage(ctx, d.store, root, u, d.now().UnixMilli())
	if err != nil {
		return err
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok || (d.releaseEnvironment != "test" && d.releaseEnvironment != "prod") {
		return errComputerChanged
	}
	machines, err := d.vm.List(ctx, "", map[string]string{"octogee-environment": d.releaseEnvironment, "octogee-owner-uid": strings.ToLower(u.UID), "purpose": "octogee-computer"})
	if err != nil {
		return err
	}
	if len(machines) != 1 {
		return errComputerChanged
	}
	guest := machines[0]
	old := textField(u.Home.Computer, "gatewayId")
	if guest.Status != "SUSPENDED" || old == "" || guest.Metadata["gateway-id"] != old || !recordedComputer(guest, u, d.releaseEnvironment) || !compatibleDetached(guest, rt.VMSpec, u.Home.HomeDisk) {
		return errComputerChanged
	}
	disks, err := verifier.VerifiedGuestDisks(ctx, guest, u.UID, old)
	if err != nil {
		return err
	}
	if !numericID.MatchString(disks.BootDiskID) || disks.Home["id"] != u.Home.HomeDisk["id"] || disks.Home["source"] != u.Home.HomeDisk["source"] || number(disks.Home["sizeGb"]) != number(u.Home.HomeDisk["sizeGb"]) {
		return errComputerChanged
	}
	if err = proof.Verify(ctx, d.vm, guest, disks); err != nil {
		return err
	}
	if err = d.beforeWrite(ctx, root); err != nil {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "operator-home.prepare"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		reg, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		owner, err := tx.Users.Get(ctx, u.UID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || owner == nil || owner.Revision != u.Revision || reg == nil || reg.Revision != rt.Revision || !reflect.DeepEqual(reg.VMSpec, rt.VMSpec) {
			return errComputerChanged
		}
		id, version, err := operatorRebindMove(ctx, tx, *current, owner)
		if err != nil {
			return err
		}
		if id != move || version != epoch {
			return errComputerChanged
		}
		if err = adminapi.DetachedOperatorComputer(ctx, tx, owner); err != nil {
			return err
		}
		if _, err = parkedLineage(ctx, tx, *current, owner, d.now().UnixMilli()); err != nil {
			return err
		}
		prepared := map[string]any{"operatorMoveId": move, "sourceGatewayId": u.Gateway.GatewayID, "sourceAssignmentEpoch": epoch, "leaseId": a.LeaseID, "generation": a.Generation, "sizingKey": value(root.SizingProfile), "bootDiskId": disks.BootDiskID}
		receipt := map[string]any{"phase": "complete", "preparedFor": prepared}
		return tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeMigration": receipt}}, &platformstate.UserFence{Revision: u.Revision})
	})
}

// A rebuilt computer leaves the owner only the home disk. Bind that disk to
// the single pending move, so first boot attaches it to a new computer.
func (d *deploymentReconciler) prepareKeptHome(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord) error {
	a, h := root.Allocation, u.Home
	old := textField(nestedMap(nestedMap(h.HomeDisk, "bootImage"), "sourceComputer"), "gatewayId")
	if old == "" || old == root.GatewayID || nestedMap(h.HomeMigration, "preparedFor")["leaseId"] == a.LeaseID {
		return nil
	}
	replaced, err := adminapi.ReplacedComputer(ctx, d.store, old, u)
	if err != nil || !replaced {
		return err
	}
	verifier, ok := d.vm.(retainedHomeVerifier)
	if !ok || h.HomeMigration != nil && h.HomeMigration["phase"] != "complete" || u.Fences.PendingNativeSchedulerRetirement != nil || checkVMStorage(root, u) != nil || rt.VMInstance != nil || rt.VMStopOnPark != nil || rt.Lifecycle != "provisioning" || rt.Release != 0 || rt.VMSpec == nil || value(rt.Runtime) != "gce-vm" || value(root.SizingProfile) == "" {
		return errComputerChanged
	}
	if _, _, err = operatorRebindMove(ctx, d.store, root, u); err != nil {
		return err
	}
	if err = verifier.VerifyDetachedOwnerHome(ctx, h.HomeDisk, u.UID); err != nil {
		return err
	}
	if err = d.beforeWrite(ctx, root); err != nil {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "operator-home.prepare-kept"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		reg, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		owner, err := tx.Users.Get(ctx, u.UID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || owner == nil || owner.Revision != u.Revision || reg == nil || reg.Revision != rt.Revision {
			return errComputerChanged
		}
		if _, _, err = operatorRebindMove(ctx, tx, *current, owner); err != nil {
			return err
		}
		if replaced, err := adminapi.ReplacedComputer(ctx, tx, old, owner); err != nil || !replaced {
			return errors.Join(err, errComputerChanged)
		}
		receipt := map[string]any{}
		maps.Copy(receipt, h.HomeMigration)
		receipt["phase"] = "complete"
		receipt["preparedFor"] = map[string]any{"leaseId": a.LeaseID, "generation": a.Generation, "sizingKey": value(root.SizingProfile)}
		return tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeMigration": receipt}}, &platformstate.UserFence{Revision: u.Revision})
	})
}
