package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func operateVM(ctx context.Context, client compute.VmClient, root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, action string, check func(context.Context) error) (*compute.VmDescription, error) {
	id, zone, name := textField(rt.VM, "instanceId"), textField(rt.VM, "zone"), textField(rt.VM, "instanceName")
	if client == nil || id == "" || zone == "" || name == "" || root.GatewayID == "" || root.GatewayID != rt.GatewayID || root.GatewayClass != "isolated" || value(root.OwnerUID) == "" || value(rt.Runtime) != "gce-vm" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus == "retired" {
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
			err = client.Start(ctx, zone, name)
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
		case "stop":
			state["stopReason"] = "operator"
		case "start":
			state["stopReason"] = nil
		}
		if reflect.DeepEqual(state, rt.VM) {
			return nil
		}
		state["updatedAt"] = d.now().UnixMilli()
		return tx.FleetRegistry.Patch(ctx, root.GatewayID, map[string]any{"vm": state}, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
	})
}
func (d *deploymentReconciler) observeVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	if rt == nil || rt.VM == nil {
		return errors.New("waiting for VM provisioning")
	}
	vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if err := d.recordVM(ctx, root, vm, "observe"); err != nil {
		return err
	}
	if root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || rt.Release != root.DesiredRelease {
		return errors.New("VM release waiting for verified guest installation")
	}
	return nil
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
	return operationResult{done: true, output: map[string]any{"instanceName": vm.Name, "status": vm.Status, "internalIp": vm.InternalIP, "fellBackToStandard": false}}
}
