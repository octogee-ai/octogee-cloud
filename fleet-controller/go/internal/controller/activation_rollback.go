package controller

import (
	"context"
	"errors"
	"maps"
	"net"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// The retained computer is empty. Never ask it to checkpoint the owner's home:
// the authoritative copy is still serving on Shared.
func (d *deploymentReconciler) parkRolledBackGuest(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) error {
	id, uid := root.GatewayID, value(root.OwnerUID)
	refuse := errors.New("rolled-back guest custody changed")
	verifier, ok := d.vm.(diskVerifier)
	if !ok || vm.Status != "RUNNING" && vm.Status != "SUSPENDED" {
		return refuse
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	check := func(suspended bool) error {
		proof, err := verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
		if err != nil {
			return err
		}
		if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) || !guestID.MatchString(textField(proof.Home, "id")) || textField(proof.Home, "source") == "" {
			return refuse
		}
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.park-rollback", ReadOnly: !suspended}, func(tx *platformstate.Store) error {
			now := d.now().UnixMilli()
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			live, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || current.DesiredStatus != "paused" || live == nil || live.VM["instanceId"] != vm.ID || live.VM["zone"] != vm.Zone || live.VM["instanceName"] != vm.Name || live.VM["startedAt"] != rt.VM["startedAt"] {
				return refuse
			}
			if err = adminapi.CheckRollbackPark(ctx, tx, *current, live, root.UpdatedBy, now, suspended); err != nil {
				return err
			}
			u, err := tx.Users.Get(ctx, uid)
			if err != nil {
				return err
			}
			if checkVMStorage(root, u) != nil || u.Home.HomeDisk["id"] != proof.Home["id"] || u.Home.HomeDisk["source"] != proof.Home["source"] {
				return refuse
			}
			rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
			if err != nil {
				return err
			}
			bundle, _, err := tx.Gateways.GetVMRuntime(ctx, id)
			if err != nil {
				return err
			}
			if err = verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
				return err
			}
			desired, _ := adminapi.GuestImageRefs(rel.Payload)
			heldUnreserved := live.Heartbeat["status"] == "booting" && vmhealth.UnavailableBootSample(live, now) && adminapi.PrelaunchGuest(*current, live, rel.Payload, now, "")
			if desired == "" || surge.ImmutableImage(vm.Metadata["gateway-image"]) != desired || (!heldUnreserved && live.VMBootRecovery["bundleVersion"] != bundle["version"]) {
				return refuse
			}
			if !suspended {
				return nil
			}
			if err = adminapi.FinishRollbackPark(ctx, tx, u, root, now); err != nil {
				return err
			}
			state, instance := maps.Clone(live.VM), maps.Clone(live.VMInstance)
			state["status"], state["updatedAt"], state["stopReason"], instance["replicas"] = "SUSPENDED", now, "idle", 0
			return tx.FleetRegistry.Patch(ctx, id, map[string]any{"vm": state, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
		})
	}
	if vm.Status == "RUNNING" {
		if d.surge == nil || rt.VM["internalIp"] != vm.InternalIP || !net.ParseIP(vm.InternalIP).IsPrivate() {
			return refuse
		}
		pod := surge.SurgePod{UID: compute.GatewayVMPodName(id, vm.ID), PodIP: vm.InternalIP, GatewayContainerRunning: true}
		h, err := d.surge.ReadPodHealth(ctx, pod, id)
		if err == nil {
			if h == nil || h.Status != "ready" || h.StartedAt <= 0 || !h.HandoffReleased || h.PrelaunchState != "serving" || h.TerminalTarget != nil || h.HeldMigrationID != "" || len(h.MountedCustomers) != 0 || len(h.MigratingIn) != 0 {
				return refuse
			}
		} else {
			if root.Allocation == nil {
				return err
			}
			at := surge.MoveEndpoint{Pod: pod, GatewayID: id, Slug: value(root.BuilderSlug), MigrationID: "mig-" + root.UpdatedBy}
			unreserved, uErr := d.surge.ReadUnreservedHeldOwnerHealth(ctx, at, root.Allocation.Generation)
			if uErr != nil {
				return err
			}
			if unreserved == nil || unreserved.Status != "booting" || unreserved.PrelaunchState != "held" || unreserved.TerminalTarget != nil || unreserved.HeldMigrationID != "" || len(unreserved.MountedCustomers) != 0 || len(unreserved.MigratingIn) != 0 {
				return refuse
			}
		}
		if err = check(false); err != nil {
			return err
		}
		if err = d.vm.Suspend(ctx, vm.Zone, vm.Name); err != nil {
			return err
		}
		vm, err = operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return err
		}
		if vm.Status != "SUSPENDED" {
			return errors.New("rolled-back guest suspension pending")
		}
	}
	return check(true)
}
