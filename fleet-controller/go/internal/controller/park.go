package controller

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
	"maps"
)

func (d *deploymentReconciler) parkAssignedVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) error {
	return d.parkCurrentVM(ctx, root, rt, vm, nil)
}

func (d *deploymentReconciler) parkCurrentVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription, deletion *platformstate.OperationRecord) error {
	id, uid := root.GatewayID, value(root.OwnerUID)
	invalid := errors.New("assigned VM parking authority changed")
	if vm.Status != "RUNNING" && vm.Status != "SUSPENDED" {
		return invalid
	}
	home := rt.VMHome
	requested := number(home["parkRequestedAt"])
	if home["returnOperationId"] != nil || home["checkpointRequestedAt"] != home["parkRequestedAt"] || rt.VMStopOnPark != nil || vmhealth.ParkCheckpointBlocked(rt) || rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != value(root.BuilderSlug) {
		return invalid
	}
	cancelledTarget := deletion != nil && hasUnmount(deletion.Steps)
	delivery := deletion != nil && !cancelledTarget && (root.DesiredStatus == "running" || deletion.Output[firstDeliveryPark] != nil || root.UpdatedBy == deletion.ID)
	ownedPark := cancelledTarget || delivery
	cancel := root.DesiredStatus == "running" && !ownedPark
	request := requested <= 0 && !cancel
	if deletion != nil && !ownedPark && (cancel || request || root.DesiredStatus != "paused") {
		return errDeletionChanged
	}
	if deletion != nil && (root.RetireAfter != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || root.Allocation == nil || root.Allocation.ClaimedByUID != uid) {
		return errDeletionChanged
	}
	var proof compute.GuestDisks
	check := func(commit bool) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.park-assigned", ReadOnly: !commit}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			live, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			user, err := tx.Users.Get(ctx, uid)
			if err != nil {
				return err
			}
			assigned, err := tx.Gateways.GetAssignment(ctx, id, uid)
			if err != nil {
				return err
			}
			ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || live == nil || live.Release != root.DesiredRelease || live.VM["instanceId"] != vm.ID || live.VM["zone"] != vm.Zone || live.VM["instanceName"] != vm.Name || live.VMInstance["ownerUid"] != uid || live.VMInstance["builderSlug"] != value(root.BuilderSlug) || number(live.VMInstance["replicas"]) != 1 || live.VMHome["returnOperationId"] != nil || live.VMHome["checkpointRequestedAt"] != home["checkpointRequestedAt"] || live.VMHome["parkRequestedAt"] != home["parkRequestedAt"] || vmhealth.ParkCheckpointBlocked(live) || live.VMStopOnPark != nil || checkVMStorage(root, user) != nil {
				return invalid
			}
			if deletion != nil {
				if err := checkDeletingPark(ctx, tx, *deletion, root, live, ops, requested, d.now().UnixMilli(), delivery, proof); err != nil {
					return err
				}
			} else if !leaseCurrent(root, user) || assigned == nil || assigned.Slug != value(root.BuilderSlug) || assigned.State != "serving" || len(ops) != 0 {
				return invalid
			}
			if cancelledTarget && (user.OpenClaw.ManagedBy != "operator" || user.Home.Computer != nil || user.Home.HomeArchive != nil) {
				return errDeletionChanged
			}
			if !cancel && (!request || ownedPark) && (user.Home.HomeDisk["id"] != proof.Home["id"] || user.Home.HomeDisk["source"] != proof.Home["source"]) {
				return invalid
			}
			if !cancel && !request {
				last := nestedMap(live.VMHome, "lastCheckpoint")
				if last["instanceId"] != vm.ID || number(last["completedAt"]) < requested || number(live.VMHome["checkpointAcknowledgedAt"]) != requested || number(live.VM["startedAt"]) > requested {
					return invalid
				}
			}
			if ownedPark && !request && !matchesDeletionPark(*deletion, id, vm.ID, proof, live, requested) {
				return errDeletionChanged
			}
			if !commit {
				return nil
			}
			next := map[string]any{}
			maps.Copy(next, live.VMHome)
			patch := map[string]any{"vmHome": next}
			now := d.now().UnixMilli()
			if request {
				next["checkpointRequestedAt"], next["parkRequestedAt"] = now, now
				if ownedPark {
					if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": deletion.ID}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
						return err
					}
				}
			} else {
				delete(next, "checkpointRequestedAt")
				delete(next, "parkRequestedAt")
				// The ACK identifies the hold while the guest is suspended.
				// Without a request the guest thaws on its next poll.
				if vm.Status != "SUSPENDED" {
					delete(next, "checkpointAcknowledgedAt")
				} else {
					instance := maps.Clone(live.VMInstance)
					instance["replicas"] = 0
					state := maps.Clone(live.VM)
					state["status"], state["updatedAt"], state["stopReason"] = "SUSPENDED", now, "idle"
					patch["vm"], patch["vmInstance"] = state, instance
				}
			}
			if err := tx.FleetRegistry.Patch(ctx, id, patch, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &vm.ID}); err != nil {
				return err
			}
			if ownedPark {
				if !request && vm.Status != "SUSPENDED" {
					return errDeletionChanged
				}
				return recordDeletionPark(ctx, tx, *deletion, id, vm.ID, proof, live, requested, now)
			}
			if deletion == nil {
				return nil
			}
			if vm.Status != "SUSPENDED" {
				return errDeletionChanged
			}
			// The deletion fence already forbids wake. Retirement checks
			// the provider again before confirming writer exclusion.
			return tx.Journal.PatchOperation(ctx, deletion.ID, map[string]any{"steps": []any{map[string]any{"name": suspendedWriterStep, "status": "done", "gatewayId": id, "instanceId": vm.ID, "requestedAt": requested}}, "lastProgressAt": now}, opFence(*deletion))
		})
	}
	if cancel || request && !ownedPark {
		return check(true)
	}
	if !request && number(home["checkpointAcknowledgedAt"]) != requested {
		return nil
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok {
		return invalid
	}
	var err error
	proof, err = verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
	if err != nil {
		return err
	}
	if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) || !guestID.MatchString(textField(proof.Home, "id")) || textField(proof.Home, "source") == "" {
		return invalid
	}
	if request {
		if vm.Status != "RUNNING" {
			return invalid
		}
		return check(true)
	}
	if err := check(false); err != nil {
		return err
	}
	if vm.Status == "RUNNING" {
		if err := d.vm.Suspend(ctx, vm.Zone, vm.Name); err != nil {
			return err
		}
		current, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return err
		}
		vm = current
		if vm.Status != "SUSPENDED" {
			return errors.New("assigned VM suspension pending")
		}
	}
	return check(true)
}
