package controller

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

var errVMStillAssigned = errors.New("VM still assigned")

func unadmittedArchivedUpgrade(root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord, vmID string) bool {
	if live == nil || u == nil || root.Allocation == nil || root.LiveRelease == nil || *root.LiveRelease >= root.DesiredRelease || root.DesiredRelease != root.LatestRelease || live.Release != *root.LiveRelease || live.Lifecycle != "serving" || vmID == "" {
		return false
	}
	a := u.Home.HomeArchive
	return a != nil && a["phase"] == "restored" && a["gatewayId"] == root.GatewayID && a["targetGatewayId"] == root.GatewayID &&
		a["restoredInstanceId"] == vmID && a["releaseProvenForActivation"] == nil &&
		a["leaseId"] == root.Allocation.LeaseID && number(a["generation"]) == int64(root.Allocation.Generation)
}

// parkUnassignedPausedVM observes or stops an isolated VM marked paused after
// its owner is already serving elsewhere and no operation targets this gateway.
// Assigned VMs return handled=false so parkAssignedVM retains full custody checks.
func (d *deploymentReconciler) parkUnassignedPausedVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) (bool, error) {
	if root.DesiredStatus != "paused" || rt == nil || value(rt.Runtime) != "gce-vm" ||
		rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil ||
		rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil ||
		rt.VMStopOnPark != nil || number(rt.VMInstance["replicas"]) != 1 {
		return false, nil
	}
	id, uid := root.GatewayID, value(root.OwnerUID)
	invalid := errors.New("assigned VM parking authority changed")
	check := func(commit bool, observed *compute.VmDescription, stopped bool) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.park-unassigned", ReadOnly: !commit}, func(tx *platformstate.Store) error {
			assigned, err := tx.Gateways.GetAssignment(ctx, id, uid)
			if err != nil {
				return err
			}
			if !commit && observed == nil && assigned != nil {
				return errVMStillAssigned
			}
			if assigned != nil {
				return invalid
			}
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			live, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			releaseMatches := live != nil && live.Release == root.DesiredRelease
			unadmittedUpgrade := live != nil && !releaseMatches && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && live.Release == *root.LiveRelease && live.Lifecycle == "serving"
			if current == nil || current.Revision != root.Revision || current.DesiredStatus != "paused" || current.RetirementClaim != nil || current.RuntimeRestartFence != nil ||
				live == nil || (!releaseMatches && !unadmittedUpgrade) || live.VM["instanceId"] != vm.ID || live.VM["zone"] != vm.Zone || live.VM["instanceName"] != vm.Name ||
				live.VMInstance["ownerUid"] != uid || live.VMInstance["builderSlug"] != value(root.BuilderSlug) || number(live.VMInstance["replicas"]) != 1 ||
				live.VMHome["returnOperationId"] != nil || live.VMHome["checkpointRequestedAt"] != nil || live.VMHome["parkRequestedAt"] != nil ||
				live.VMHome["durableRebuildCandidate"] != nil || live.VMHome["durableRebuildRetiredHome"] != nil || live.VMStopOnPark != nil {
				return invalid
			}
			for _, key := range []string{"mountedCustomers", "migratingIn"} {
				if items, ok := live.Heartbeat[key].([]any); ok && len(items) > 0 {
					return invalid
				}
			}
			empty, err := tx.Gateways.IsEmpty(ctx, id)
			if err != nil {
				return err
			}
			if !empty {
				return invalid
			}
			user, err := tx.Users.Get(ctx, uid)
			if err != nil {
				return err
			}
			if user == nil || user.UID != uid || value(user.Slug) != value(root.BuilderSlug) || user.Gateway == nil || user.Gateway.GatewayID == id {
				return invalid
			}
			if unadmittedUpgrade {
				if !unadmittedArchivedUpgrade(*current, live, user, vm.ID) {
					return invalid
				}
				if err := verifiedDisposal(ctx, tx, *current, user); err != nil {
					if errors.Is(err, errComputerChanged) {
						return invalid
					}
					return err
				}
			}
			rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
			if err != nil {
				return err
			}
			if len(rows) != 1 || rows[0].GatewayID != user.Gateway.GatewayID || rows[0].GatewayID == id || rows[0].State != "serving" {
				return invalid
			}
			ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
			if err != nil {
				return err
			}
			for _, op := range ops {
				if slices.Contains(resources(op), "g:"+id) {
					return invalid
				}
			}
			tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"pending", "running"})
			if err != nil {
				return err
			}
			for _, task := range tasks {
				if task.SourceGatewayID == id || task.TargetGatewayID == id {
					return invalid
				}
			}
			if !commit {
				return nil
			}
			state := maps.Clone(live.VM)
			state["status"], state["internalIp"], state["provisioningModel"] = observed.Status, observed.InternalIP, string(observed.ProvisioningModel)
			if observed.LastStartTimestamp != "" {
				started, err := time.Parse(time.RFC3339Nano, observed.LastStartTimestamp)
				if err != nil {
					return err
				}
				state["startedAt"] = float64(started.UnixMilli())
			}
			if stopped {
				state["stopReason"] = "operator"
			}
			state["updatedAt"] = d.now().UnixMilli()
			instance := maps.Clone(live.VMInstance)
			instance["replicas"] = 0
			return tx.FleetRegistry.Patch(ctx, id, map[string]any{"vm": state, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
		})
	}
	if err := check(false, nil, false); err != nil {
		if errors.Is(err, errVMStillAssigned) {
			return false, nil
		}
		return true, err
	}
	switch vm.Status {
	case "TERMINATED", "STOPPED", "SUSPENDED":
		if err := check(true, vm, false); err != nil {
			return true, err
		}
		if rt.VM["status"] != vm.Status {
			d.notifyGatewayTransition(ctx, id)
		}
		return true, nil
	case "RUNNING":
		if d.surge != nil && rt.VM["internalIp"] == vm.InternalIP && net.ParseIP(vm.InternalIP).IsPrivate() {
			pod := surge.SurgePod{UID: compute.GatewayVMPodName(id, vm.ID), PodIP: vm.InternalIP, GatewayContainerRunning: true}
			if h, err := d.surge.ReadPodHealth(ctx, pod, id); err == nil && h != nil && (len(h.MountedCustomers) != 0 || len(h.MigratingIn) != 0) {
				return true, invalid
			}
		}
		stopped, err := operateVM(ctx, d.vm, root, *rt, "stop", func(ctx context.Context) error {
			return check(false, vm, false)
		})
		if err != nil {
			return true, err
		}
		if err := check(true, stopped, true); err != nil {
			return true, err
		}
		d.notifyGatewayTransition(ctx, id)
		return true, nil
	default:
		return true, d.recordVM(ctx, root, vm, "observe")
	}
}

func (d *deploymentReconciler) parkAssignedVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) error {
	id, uid := root.GatewayID, value(root.OwnerUID)
	invalid := errors.New("assigned VM parking authority changed")
	home := rt.VMHome
	requested := number(home["parkRequestedAt"])
	intent := nestedMap(home, "idleSleep")
	// A terminated guest cannot finish a checkpoint. Cancel only the
	// pending idle hold, retaining the receipt for fenced restart/replay.
	stopped := root.DesiredStatus == "running" && intent != nil && requested > 0 && (vm.Status == "TERMINATED" || vm.Status == "STOPPED")
	if vm.Status != "RUNNING" && vm.Status != "SUSPENDED" && !stopped {
		return invalid
	}
	if home["returnOperationId"] != nil || home["checkpointRequestedAt"] != home["parkRequestedAt"] || rt.VMStopOnPark != nil || vmhealth.ParkCheckpointBlocked(rt) || rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != value(root.BuilderSlug) {
		return invalid
	}
	cancel := root.DesiredStatus == "running" && (intent == nil || stopped || intent["wakeRequestedAt"] != nil && vm.Status == "RUNNING")
	request := requested <= 0 && !cancel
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
			// A migration may already be waiting on this wake. Pending
			// operations veto power changes, but must not block releasing
			// an idle hold or recording an already suspended guest.
			releasingIdleHold := intent != nil && root.DesiredStatus == "running" && (cancel || vm.Status == "SUSPENDED")
			if !leaseCurrent(root, user) || assigned == nil || assigned.Slug != value(root.BuilderSlug) || assigned.State != "serving" || len(ops) != 0 && !releasingIdleHold {
				return invalid
			}
			if intent != nil {
				actual := nestedMap(live.VMHome, "idleSleep")
				if !sameIdleVM(root, live, assigned) || number(actual["epoch"]) != number(intent["epoch"]) {
					return invalid
				}
				// Posts can request a wake without changing the epoch.
				// Recheck before invoking GCE. If suspension already happened,
				// still record it so the next pass can resume the guest.
				if !cancel && root.DesiredStatus == "running" && vm.Status == "RUNNING" && (actual["wakeRequestedAt"] != nil ||
					user.ActivationLease["returnRequestedAt"] != nil || number(user.ActivationLease["lastActiveAt"]) >= number(actual["epoch"])) {
					return invalid
				}
			}
			if !cancel && !request && (user.Home.HomeDisk["id"] != proof.Home["id"] || user.Home.HomeDisk["source"] != proof.Home["source"]) {
				return invalid
			}
			if !cancel && !request {
				last := nestedMap(live.VMHome, "lastCheckpoint")
				if last["instanceId"] != vm.ID || number(last["completedAt"]) < requested || number(live.VMHome["checkpointAcknowledgedAt"]) != requested || number(live.VM["startedAt"]) > requested {
					return invalid
				}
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
			return tx.FleetRegistry.Patch(ctx, id, patch, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
		})
	}
	if cancel || request {
		return check(true)
	}
	if number(home["checkpointAcknowledgedAt"]) != requested {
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
