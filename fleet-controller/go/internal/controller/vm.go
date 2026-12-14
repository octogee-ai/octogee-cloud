package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func operateVM(ctx context.Context, client compute.VmClient, root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, action string, check func(context.Context) error) (*compute.VmDescription, error) {
	return operateFencedVM(ctx, client, root, rt, action, check, nil)
}
func operateFencedVM(ctx context.Context, client compute.VmClient, root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, action string, check func(context.Context) error, expectedFence map[string]any) (*compute.VmDescription, error) {
	id, zone, name := textField(rt.VM, "instanceId"), textField(rt.VM, "zone"), textField(rt.VM, "instanceName")
	if client == nil || id == "" || zone == "" || name == "" || root.GatewayID == "" || root.GatewayID != rt.GatewayID || root.GatewayClass != "isolated" || value(root.OwnerUID) == "" || value(rt.Runtime) != "gce-vm" || root.RetirementClaim != nil || !reflect.DeepEqual(root.RuntimeRestartFence, expectedFence) || root.DesiredStatus == "retired" {
		return nil, errors.New("missing or fenced VM identity")
	}
	read := func() (*compute.VmDescription, error) {
		vm, err := client.Get(ctx, zone, name)
		if err != nil {
			return nil, err
		}
		if vm == nil || vm.ID != id || vm.Name != name || vm.Zone != zone || vm.Metadata["gateway-id"] != root.GatewayID || vm.Metadata["octogee-owner-uid"] != *root.OwnerUID {
			return nil, errors.New("VM ownership changed")
		}
		return vm, nil
	}
	vm, err := read()
	if err != nil || action == "observe" {
		return vm, err
	}
	if err := check(ctx); err != nil {
		return nil, err
	}
	var goal string
	switch action {
	case "start":
		goal = "RUNNING"
		switch vm.Status {
		case "RUNNING":
			return vm, nil
		case "TERMINATED":
			changeModel := func(model compute.ProvisioningModel) error {
				if err := check(ctx); err != nil {
					return err
				}
				if err := client.SetProvisioningModel(ctx, zone, name, model); err != nil {
					return err
				}
				vm, err = read()
				if err != nil {
					return err
				}
				if vm.Status != "TERMINATED" || vm.ProvisioningModel != model {
					return errors.New("stopped VM scheduling changed")
				}
				return check(ctx)
			}
			if rt.VMSpec["provisioningModel"] == "SPOT" && vm.ProvisioningModel == compute.ProvisioningStandard && rt.VM["stopReason"] == "preempted" {
				if err := changeModel(compute.ProvisioningSpot); err != nil {
					return nil, err
				}
			}
			err = client.Start(ctx, zone, name)
			if err != nil && vm.ProvisioningModel == compute.ProvisioningSpot && compute.IsStockoutOrQuotaError(err) {
				vm, err = read()
				if err != nil {
					return nil, err
				}
				if vm.Status != "TERMINATED" || vm.ProvisioningModel != compute.ProvisioningSpot {
					return nil, errors.New("Spot VM changed before fallback")
				}
				if err := changeModel(compute.ProvisioningStandard); err != nil {
					return nil, err
				}
				err = client.Start(ctx, zone, name)
			}
		case "SUSPENDED":
			err = client.Resume(ctx, zone, name)
		default:
			return nil, fmt.Errorf("cannot start VM in %s", vm.Status)
		}
	case "stop":
		goal = "TERMINATED"
		switch vm.Status {
		case "TERMINATED":
			return vm, nil
		case "RUNNING":
			err = client.Stop(ctx, zone, name)
		default:
			return nil, fmt.Errorf("cannot stop VM in %s", vm.Status)
		}
	default:
		return nil, errors.New("unsupported VM transition")
	}
	if err != nil {
		return nil, err
	}
	vm, err = read()
	if err != nil {
		return nil, err
	}
	if vm.Status != goal {
		return nil, fmt.Errorf("VM %s incomplete: %s", action, vm.Status)
	}
	return vm, nil
}

func (d *deploymentReconciler) recordVM(ctx context.Context, root platformstate.GatewayRoot, vm *compute.VmDescription, action string) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.observe-vm"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision {
			return errors.New("VM gateway changed during observation")
		}
		rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if rt == nil || value(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != vm.ID || rt.VM["instanceName"] != vm.Name || rt.VM["zone"] != vm.Zone {
			return errors.New("VM registry ownership changed")
		}
		state := maps.Clone(rt.VM)
		state["status"], state["internalIp"], state["provisioningModel"] = vm.Status, vm.InternalIP, string(vm.ProvisioningModel)
		if vm.LastStartTimestamp != "" {
			started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
			if err != nil {
				return err
			}
			state["startedAt"] = float64(started.UnixMilli())
		}
		switch action {
		case "observe":
			if vm.Status == "RUNNING" && state["stopReason"] == "preempted" {
				state["stopReason"] = nil
			}
		case "preempted":
			if !activeVMStopped(root, rt, vm) {
				return errors.New("VM preemption superseded")
			}
			state["stopReason"] = "preempted"
		case "stop":
			state["stopReason"] = "operator"
		case "start":
			state["stopReason"] = nil
		}
		patch := map[string]any{"vm": state}
		if action == "start" && rt.VMInstance != nil {
			instance := maps.Clone(rt.VMInstance)
			instance["replicas"] = 1
			patch["vmInstance"] = instance
		}
		if len(patch) == 1 && reflect.DeepEqual(state, rt.VM) {
			return nil
		}
		state["updatedAt"] = d.now().UnixMilli()
		return tx.FleetRegistry.Patch(ctx, root.GatewayID, patch, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
	})
}
func (d *deploymentReconciler) observeVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	if rt == nil || rt.VM == nil {
		return d.firstBoot(ctx, root, rt)
	}
	vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if candidate := nestedMap(rt.VMHome, "durableRebuildCandidate"); candidate["phase"] == "preparing" {
		if root.LiveRelease == nil {
			return d.admitFirstVM(ctx, root, vm)
		}
		return nil
	}
	if root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.VMHome["returnOperationId"] == nil && number(rt.VMInstance["replicas"]) == 1 && (root.DesiredStatus == "paused" || root.DesiredStatus == "running" && rt.VMHome["parkRequestedAt"] != nil) {
		return d.parkAssignedVM(ctx, root, rt, vm)
	}
	if root.DesiredStatus == "running" && root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.VM["status"] == "SUSPENDED" {
		owner, err := d.store.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return err
		}
		if owner != nil && owner.ActivationLease["status"] == "provisioning" && owner.ActivationLease["targetGatewayId"] == root.GatewayID {
			return d.wakeRetained(ctx, root, rt, vm, owner)
		}
	}
	action := "observe"
	idle := rt.VM["stopReason"] == "idle" && number(rt.VMInstance["replicas"]) == 0 && (vm.Status == "SUSPENDED" || vm.Status == "TERMINATED")
	stoppedVM := vm
	restart := activeVMStopped(root, rt, stoppedVM)
	if root.DesiredStatus == "running" && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && (idle || restart) {
		bridge, err := d.bridgeIP(ctx)
		if err != nil {
			return err
		}
		check := func(ctx context.Context) error {
			return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.resume-lease", ReadOnly: true}, func(tx *platformstate.Store) error {
				current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
				if err != nil {
					return err
				}
				if current == nil || current.Revision != root.Revision {
					return errors.New("VM lease root changed")
				}
				live, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
				if err != nil {
					return err
				}
				if live == nil || live.VM["instanceId"] != vm.ID || live.VMInstance == nil || live.VMStopOnPark != nil || vmhealth.BootRecoveryBlocked(live) || live.VMHome["durableRebuildRetiredHome"] != nil || live.VMHome["durableRebuildCandidate"] != nil || live.VMHome["returnOperationId"] != nil || live.VMHome["parkRequestedAt"] != nil {
					return errors.New("VM no longer eligible for restart")
				}
				if restart {
					if !activeVMStopped(root, live, stoppedVM) {
						return errors.New("active VM changed during restart")
					}
					active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
					if err != nil {
						return err
					}
					for _, op := range active {
						if op.Input["gatewayId"] == root.GatewayID || value(op.GatewayID) == root.GatewayID || op.Input["fromGatewayId"] == root.GatewayID || op.Input["toGatewayId"] == root.GatewayID {
							return errors.New("active gateway operation owns VM")
						}
					}
				} else if live.VM["stopReason"] != "idle" || number(live.VMInstance["replicas"]) != 0 {
					return errors.New("VM no longer parked")
				}
				user, err := tx.Users.Get(ctx, value(root.OwnerUID))
				if err != nil {
					return err
				}
				if !leaseCurrent(root, user) {
					return errors.New("VM lease inactive or fenced")
				}
				assigned, err := tx.Gateways.GetAssignment(ctx, root.GatewayID, *root.OwnerUID)
				if err != nil {
					return err
				}
				if assigned == nil || assigned.State != "serving" || assigned.Slug != value(root.BuilderSlug) {
					return errors.New("VM assignment changed")
				}
				return d.checkPinnedVM(ctx, tx, root, bridge)
			})
		}
		if restart {
			if err := check(ctx); err != nil {
				return err
			}
			if err := d.recordVM(ctx, root, vm, "preempted"); err != nil {
				return err
			}
			rt, err = d.store.FleetRegistry.Get(ctx, root.GatewayID)
			if err != nil {
				return err
			}
			if rt == nil || !activeVMStopped(root, rt, vm) || rt.VM["stopReason"] != "preempted" {
				return errors.New("preempted VM authority changed")
			}
		}
		vm, err = operateVM(ctx, d.vm, root, *rt, "start", check)
		if err != nil {
			return err
		}
		if err := check(ctx); err != nil {
			return err
		}
		action = "start"
	}
	if err := d.recordVM(ctx, root, vm, action); err != nil {
		return err
	}
	if root.LiveRelease == nil && rt.Lifecycle == "provisioning" && rt.Release == 0 {
		return d.admitFirstVM(ctx, root, vm)
	}
	if root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || rt.Release != root.DesiredRelease {
		if root.UpdatedBy != "" && root.LiveRelease != nil {
			op, err := d.store.Journal.GetOperation(ctx, root.UpdatedBy)
			if err != nil {
				return err
			}
			if op != nil && op.Kind == "prewarm-gateway" && op.Status == "running" && value(op.GatewayID) == root.GatewayID && op.Output["retainedVersion"] == "1" {
				return nil
			}
		}

		return d.convergeVMRelease(ctx, root, vm)
	}
	return d.resumeOwnedVM(ctx, root, rt, vm)
}
func (d *deploymentReconciler) handleVMOperation(ctx context.Context, op platformstate.OperationRecord) operationResult {
	id, action := textField(op.Input, "gatewayId"), textField(op.Input, "action")
	if value(op.Origin) != "operator" || op.Input["force"] != nil || op.Input["ownerUid"] != nil {
		return failed("expected a journaled operator gateway request")
	}
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil {
		return failed(err.Error())
	}
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return failed(err.Error())
	}
	if root == nil || rt == nil || value(root.OwnerUID) == "" || root.Allocation == nil {
		return failed("VM allocation missing")
	}
	var bridge string
	if action == "start" {
		bridge, err = d.bridgeIP(ctx)
		if err != nil {
			return failed(err.Error())
		}
	}
	check := func(ctx context.Context) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.assert-vm-mutation", ReadOnly: true}, func(tx *platformstate.Store) error {
			latest, err := tx.Journal.GetOperation(ctx, op.ID)
			if err != nil {
				return err
			}
			if latest == nil || latest.Revision != op.Revision || latest.Status != "running" || latest.CancellationRequestedAt != nil {
				return errors.New("operation no longer owns VM transition")
			}
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision {
				return errors.New("gateway changed during VM transition")
			}
			observed, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			if observed == nil || observed.VM["instanceId"] != rt.VM["instanceId"] || observed.VM["zone"] != rt.VM["zone"] || observed.VM["instanceName"] != rt.VM["instanceName"] {
				return errors.New("VM identity changed during transition")
			}
			user, err := tx.Users.Get(ctx, *root.OwnerUID)
			if err != nil {
				return err
			}
			if user == nil || user.Gateway == nil || user.Gateway.GatewayID != id || user.Fences.RestoreFence != nil || user.Fences.SourceTransferFence != nil || user.Fences.Migration != nil || user.Fences.ComputerRecovery != nil || user.Fences.RuntimeReset != nil {
				return errors.New("user ownership unavailable for VM transition")
			}
			if action == "start" {
				if root.DesiredStatus != "running" || !leaseCurrent(*root, user) {
					return errors.New("VM lease unavailable for start")
				}
				return d.checkPinnedVM(ctx, tx, *root, bridge)
			}
			return ctx.Err()
		})
	}
	vm, err := operateVM(ctx, d.vm, *root, *rt, action, check)
	if err != nil {
		return failed(err.Error())
	}
	if err := check(ctx); err != nil {
		return failed(err.Error())
	}
	if err := d.recordVM(ctx, *root, vm, action); err != nil {
		return failed(err.Error())
	}
	if err := d.publishVMRoutes(ctx); err != nil {
		return failed(err.Error())
	}
	return operationResult{done: true, output: map[string]any{"instanceName": vm.Name, "status": vm.Status, "internalIp": vm.InternalIP, "fellBackToStandard": action == "start" && rt.VM["provisioningModel"] == "SPOT" && vm.ProvisioningModel == compute.ProvisioningStandard}}
}

func leaseCurrent(root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) bool {
	a := root.Allocation
	if a == nil || a.LeaseID == "" || a.Generation < 1 || u == nil || u.UID == "" || value(root.OwnerUID) != u.UID || a.ClaimedByUID != u.UID || value(root.BuilderSlug) != value(u.Slug) || u.Gateway == nil || u.Gateway.GatewayID != root.GatewayID {
		return false
	}
	f := u.Fences
	if f.RestoreFence != nil || f.SourceTransferFence != nil || f.Migration != nil || f.ComputerRecovery != nil || f.RuntimeReset != nil {
		return false
	}
	l := u.ActivationLease
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return false
	}
	if strings.HasPrefix(a.LeaseID, "operator-") && u.OpenClaw.ManagedBy == "operator" {
		return len(l) == 0 || l["status"] == "parked" && l["pendingDemand"] == nil
	}
	return l["status"] == "active" && l["leaseId"] == a.LeaseID && number(l["generation"]) == int64(a.Generation) && l["targetGatewayId"] == root.GatewayID
}

func activeVMStopped(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	return root.DesiredStatus == "running" && root.Allocation != nil && root.RetirementClaim == nil && root.RuntimeRestartFence == nil && value(root.OwnerUID) != "" && value(root.BuilderSlug) != "" &&
		rt != nil && rt.GatewayID == root.GatewayID && rt.VMInstance["ownerUid"] == *root.OwnerUID && rt.VMInstance["builderSlug"] == *root.BuilderSlug && number(rt.VMInstance["replicas"]) == 1 &&
		(rt.VM["stopReason"] == nil || rt.VM["stopReason"] == "preempted") && vm.Status == "TERMINATED" && vm.ID == rt.VM["instanceId"] && vm.Zone == rt.VM["zone"] && vm.Name == rt.VM["instanceName"]
}
