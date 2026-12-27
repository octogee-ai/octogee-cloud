package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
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
			if compute.IsStockoutOrQuotaError(err) {
				err = fmt.Errorf("%w: %w", errStartRefused, err)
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

const startRefused = vmhealth.StartRefused

var errStartRefused = errors.New("VM start refused")

func (d *deploymentReconciler) recordVM(ctx context.Context, root platformstate.GatewayRoot, vm *compute.VmDescription, action string) error {
	changed := false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.observe-vm"}, func(tx *platformstate.Store) error {
		changed = false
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
		var prevStatus, prevStop string
		if rt != nil {
			prevStatus, prevStop = textField(rt.VM, "status"), textField(rt.VM, "stopReason")
		}
		if err := d.recordObservedVM(ctx, tx, root, rt, vm, action); err != nil {
			return err
		}
		if rt != nil && vm != nil && (prevStatus != vm.Status ||
			(action == "stop" && prevStop != "operator") ||
			(action == "preempted" && prevStop != "preempted") ||
			(action == "start" && prevStop != "") ||
			(action == startRefused && prevStop != startRefused)) {
			changed = true
		}
		return nil
	})
	if err == nil && changed {
		d.notifyGatewayTransition(ctx, root.GatewayID)
	}
	return err
}

func (d *deploymentReconciler) recordObservedVM(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription, action string) error {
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
	// A start can be visible only after the next preemption. Preserve the
	// exact prior samples at every observed boot boundary, even if both
	// statuses are TERMINATED. Never count these samples toward admission.
	if root.LiveRelease == nil && rt.VM["provisioningModel"] == "SPOT" && rt.VMInstance["firstOperatorHome"] != nil {
		priorBoot, boot := number(rt.VM["startedAt"]), number(state["startedAt"])
		if boot < priorBoot || rt.VM["status"] == "TERMINATED" && vm.Status != "TERMINATED" && (vm.Status != "RUNNING" || boot == priorBoot) {
			return errors.New("waiting for a new first Spot boot timestamp")
		}
		if boot > priorBoot {
			delete(state, "priorPrelaunch")
			if priorBoot > 0 && rt.OpenClawHealthyBuild == nil {
				// The writers report independently. A new but incomplete
				// heartbeat must not invalidate the previous image proof.
				prior, _ := verifiedPrelaunch(rt, d.now().UnixMilli())
				prior["forBoot"] = state["startedAt"]
				state["priorPrelaunch"] = prior
			}
		}
	}
	switch action {
	case "observe":
		if vm.Status == "RUNNING" && (state["stopReason"] == "preempted" || state["stopReason"] == startRefused) {
			state["stopReason"] = nil
		}
	case "preempted":
		if !activeVMStopped(root, rt, vm) {
			return errors.New("VM preemption superseded")
		}
		state["stopReason"] = "preempted"
	case startRefused:
		if !activeVMStopped(root, rt, vm) {
			return errors.New("VM start refusal superseded")
		}
		state["stopReason"] = startRefused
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
		if intent := nestedMap(rt.VMHome, "idleSleep"); intent != nil {
			now := d.now().UnixMilli()
			delete(intent, "wakeAttemptAt")
			if intent["wokeAt"] != nil {
				// A second suspension invalidates the old cron upper bound and
				// the supervisor's per-epoch wake cache. Keep the replay floor.
				intent["wakeEpoch"] = max(number(intent["epoch"]), number(intent["wakeEpoch"]), now) + 1
				delete(intent, "wokeAt")
				intent["wakeRequestedAt"] = now
			} else if intent["wakeRequestedAt"] == nil {
				intent["wakeRequestedAt"] = now
			}
			patch["vmHome"] = rt.VMHome
		}
	}
	if len(patch) == 1 && reflect.DeepEqual(state, rt.VM) {
		return nil
	}
	state["updatedAt"] = d.now().UnixMilli()
	return tx.FleetRegistry.Patch(ctx, root.GatewayID, patch, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
}
func (d *deploymentReconciler) observeVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	if rt != nil && nestedMap(rt.VMHome, "durableRebuildCandidate")["phase"] == "preparing" {
		if retired, err := d.maybeRetireRebuildCandidate(ctx, root, rt); err != nil || retired {
			return err
		}
	}
	if rt == nil || rt.VM == nil {
		return d.firstBoot(ctx, root, rt)
	}
	vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	// Finish recovery against the pinned live release before staging a
	// rollout. Only this observation uses the old release. The persistent
	// desired release remains unchanged.
	desired := root.DesiredRelease
	rollout := rt.VMHome["idleSleep"] != nil && root.LiveRelease != nil && rt.Release == *root.LiveRelease && rt.Release != root.DesiredRelease
	if rollout {
		root.DesiredRelease = rt.Release
	}
	if handled, err := d.reconcileIdleVM(ctx, root, rt, vm, rollout); handled || err != nil {
		// A broken supervisor must not prevent deploying its own repair.
		// Keep the guest unrouted, try recovery on every pass, then allow the
		// usual fenced rollout after a full unsuccessful wake interval.
		if rollout && errors.Is(err, errIdleVMWakeUnavailable) && ctx.Err() == nil && eligibleVM(root, rt, vm) {
			intent := nestedMap(rt.VMHome, "idleSleep")
			began := number(intent["wakeAttemptAt"])
			if began == 0 {
				began = number(intent["wokeAt"])
			}
			if began > 0 && d.now().UnixMilli()-began >= idleVMTransitionMs {
				root.DesiredRelease = desired
				return d.convergeVMRelease(ctx, root, vm)
			}
		}
		return err
	}
	if candidate := nestedMap(rt.VMHome, "durableRebuildCandidate"); candidate["phase"] == "preparing" {
		if root.DesiredStatus == "paused" {
			if vm.Status == "RUNNING" {
				check := func(ctx context.Context) error {
					return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.stop-paused-rebuild-candidate", ReadOnly: true}, func(tx *platformstate.Store) error {
						current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
						if err != nil {
							return err
						}
						live, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
						if err != nil {
							return err
						}
						if current == nil || current.Revision != root.Revision || current.DesiredStatus != "paused" || current.RetirementClaim != nil || current.RuntimeRestartFence != nil || live == nil || live.VM["instanceId"] != vm.ID || nestedMap(live.VMHome, "durableRebuildCandidate")["phase"] != "preparing" {
							return errors.New("paused rebuild candidate changed before stop")
						}
						return nil
					})
				}
				stopped, err := operateVM(ctx, d.vm, root, *rt, "stop", check)
				if err != nil {
					return err
				}
				return d.recordVM(ctx, root, stopped, "stop")
			}
			return d.recordVM(ctx, root, vm, "observe")
		}
		if vm.Status == "TERMINATED" && rt.VM["status"] != vm.Status {
			return d.recordVM(ctx, root, vm, "observe")
		}
		if root.LiveRelease == nil {
			return d.admitFirstVM(ctx, root, vm)
		}
		return nil
	}
	if root.LiveRelease == nil && rt.Release == 0 && rt.Lifecycle == "provisioning" && root.Allocation != nil {
		// A paused or detached first boot cannot authorize a start. Persist the
		// actual provider observation independently of restart eligibility. A
		// paused request keeps failing, because nothing parks its computer.
		if root.DesiredStatus == "paused" && strings.HasPrefix(root.Allocation.LeaseID, "operator-") || vm.Status == "TERMINATED" && rt.VM["status"] != vm.Status {
			return d.recordVM(ctx, root, vm, "observe")
		}
		if vm.Status == "TERMINATED" {
			if rt.VMInstance["firstOperatorHome"] != nil && vm.ProvisioningModel == compute.ProvisioningSpot && vm.LastStartTimestamp != "" {
				started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
				if err != nil || started.UnixMilli() != number(rt.VM["startedAt"]) {
					return d.recordVM(ctx, root, vm, "observe")
				}
			}
			return d.restartFirstSpot(ctx, root, rt, vm)
		}
	}
	if root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.VMHome["returnOperationId"] == nil && number(rt.VMInstance["replicas"]) == 1 && (root.DesiredStatus == "paused" || root.DesiredStatus == "running" && rt.VMHome["parkRequestedAt"] != nil) {
		if root.DesiredStatus == "paused" && root.UpdatedBy == fmt.Sprintf("builder-activate-%s-g%d", root.GatewayID, root.Allocation.Generation) {
			return d.parkRolledBackGuest(ctx, root, rt, vm)
		}
		if root.DesiredStatus == "paused" {
			if handled, err := d.parkUnassignedPausedVM(ctx, root, rt, vm); handled || err != nil {
				return err
			}
		}
		return d.parkAssignedVM(ctx, root, rt, vm)
	}
	if root.DesiredStatus == "paused" && root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving" && rt.VMHome["returnOperationId"] == nil && number(rt.VMInstance["replicas"]) == 1 {
		if handled, err := d.parkUnassignedPausedVM(ctx, root, rt, vm); handled || err != nil {
			return err
		}
	}
	if rt.VMHome["idleSleep"] == nil && root.DesiredStatus == "running" && root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && (rt.VM["status"] == "SUSPENDED" || rt.VM["status"] == "TERMINATED" && rt.VM["stopReason"] == "idle") {
		owner, err := d.store.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return err
		}
		if owner != nil && (rt.VM["status"] == "SUSPENDED" || owner.Fences.PendingNativeSchedulerRetirement != nil) &&
			owner.ActivationLease["status"] == "provisioning" && owner.ActivationLease["targetGatewayId"] == root.GatewayID {
			return d.wakeRetained(ctx, root, rt, vm, owner)
		}
	}
	action := "observe"
	idle := rt.VM["stopReason"] == "idle" && number(rt.VMInstance["replicas"]) == 0 && (vm.Status == "SUSPENDED" || vm.Status == "TERMINATED" || vm.Status == "RUNNING" && rt.VMHome["idleSleep"] != nil)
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
				if live == nil || live.VM["instanceId"] != vm.ID || live.VMInstance == nil || live.VMStopOnPark != nil || idle && vmhealth.SuspendedCheckpointBlocked(live) || live.VMHome["durableRebuildRetiredHome"] != nil || live.VMHome["durableRebuildCandidate"] != nil {
					return errors.New("VM no longer eligible for restart")
				}
				var move *migration.MoveState
				if restart {
					if !activeVMStopped(root, live, stoppedVM) {
						return errors.New("active VM changed during restart")
					}
					if move, err = moveOwningStoppedVM(ctx, tx, root, live); err != nil {
						return err
					}
				}
				if move != nil && awaitingReturnCheckpoint(*move, live) {
					if vmhealth.ParkCheckpointBlocked(live) {
						return errors.New("VM no longer eligible for restart")
					}
				} else if vmhealth.BootRecoveryBlocked(live) && !idle || live.VMHome["returnOperationId"] != nil || live.VMHome["parkRequestedAt"] != nil {
					return errors.New("VM no longer eligible for restart")
				}
				if move != nil {
					return d.checkPinnedVM(ctx, tx, root, bridge)
				}
				if !restart && (live.VM["stopReason"] != "idle" || number(live.VMInstance["replicas"]) != 0) {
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
				if assigned == nil || assigned.State != "serving" || assigned.Slug != value(root.BuilderSlug) || live.VMHome["idleSleep"] != nil && !sameIdleVM(root, live, assigned) {
					return errors.New("VM assignment changed")
				}
				return d.checkPinnedVM(ctx, tx, root, bridge)
			})
		}
		if restart {
			if err := check(ctx); err != nil {
				if recordErr := d.recordVM(ctx, root, vm, "observe"); recordErr != nil {
					return errors.Join(err, recordErr)
				}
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
		if restart && errors.Is(err, errStartRefused) {
			if recordErr := d.recordVM(ctx, root, stoppedVM, startRefused); recordErr != nil {
				return errors.Join(err, recordErr)
			}
		}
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
	if rollout {
		return nil
	}
	if root.LiveRelease == nil && rt.Lifecycle == "provisioning" && rt.Release == 0 {
		if vm.Status != "RUNNING" {
			return errors.New("waiting for a running first boot guest")
		}
		return d.admitFirstVM(ctx, root, vm)
	}
	if root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || rt.Release != root.DesiredRelease {
		if root.DesiredStatus == "paused" && root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving" && number(rt.VMInstance["replicas"]) == 0 && (vm.Status == "TERMINATED" || vm.Status == "STOPPED" || vm.Status == "SUSPENDED") && value(root.OwnerUID) != "" {
			owner, err := d.store.Users.Get(ctx, *root.OwnerUID)
			if err != nil {
				return err
			}
			if unadmittedArchivedUpgrade(root, rt, owner, vm.ID) {
				err := verifiedDisposal(ctx, d.store, root, owner)
				if err == nil {
					return nil
				}
				if !errors.Is(err, errComputerChanged) {
					return err
				}
			}
		}
		if root.DesiredStatus == "running" && root.Allocation != nil && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving" && value(root.OwnerUID) != "" {
			owner, err := d.store.Users.Get(ctx, *root.OwnerUID)
			if err != nil {
				return err
			}
			if archivedFirstBootUpgrade(root, rt, owner, vm.ID) {
				return d.reconcileArchivedFirstBootUpgrade(ctx, root, owner, vm)
			}
		}
		if root.UpdatedBy != "" && root.LiveRelease != nil {
			op, err := d.store.Journal.GetOperation(ctx, root.UpdatedBy)
			if err != nil {
				return err
			}
			if op != nil && op.Kind == "prewarm-gateway" && op.Status == "running" && value(op.GatewayID) == root.GatewayID && op.Output["retainedVersion"] == retainedPrewarmVersion {
				return nil
			}
		}

		return d.convergeVMRelease(ctx, root, vm)
	}
	// OpenShell policy and opt-in can change independently of the gateway
	// release. Use the usual lease, pinned-release and revision fences to stage
	// drift. A staged bundle is left alone while the guest retries its apply.
	if eligibleVM(root, rt, vm) && rt.VMHome["returnOperationId"] == nil && rt.VMHome["durableRebuildCandidate"] == nil && rt.VMHome["checkpointRequestedAt"] == nil {
		now := d.now().UnixMilli()
		desired, err := resolveBuilderOpenShellConfigAt(d.env, root.GatewayID, d.env["GATEWAY_VM_SPEC_JSON"], rt.VMSpec, now)
		if err != nil {
			return err
		}
		previous, _, err := d.store.Gateways.GetVMRuntime(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if previous != nil && !bundleOpenShellMatchesAt(previous, desired, now) {
			return d.convergeVMRelease(ctx, root, vm)
		}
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
			if user == nil || user.Gateway == nil || user.Gateway.GatewayID != id || user.Fences.RestoreFence != nil || user.Fences.Migration != nil || user.Fences.ComputerRecovery != nil || user.Fences.RuntimeResetPending() {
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
	if f.RestoreFence != nil || f.Migration != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() {
		return false
	}
	l := u.ActivationLease
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return false
	}
	if strings.HasPrefix(a.LeaseID, "operator-") && u.OpenClaw.ManagedBy == "operator" {
		return migration.ActivationLeaseSettled(l)
	}
	return l["status"] == "active" && l["leaseId"] == a.LeaseID && number(l["generation"]) == int64(a.Generation) && l["targetGatewayId"] == root.GatewayID
}

func moveOwningStoppedVM(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, live *platformstate.FleetRegistryRecord) (*migration.MoveState, error) {
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	var owner *migration.MoveState
	for _, op := range active {
		if op.Input["gatewayId"] != root.GatewayID && value(op.GatewayID) != root.GatewayID && op.Input["fromGatewayId"] != root.GatewayID && op.Input["toGatewayId"] != root.GatewayID {
			continue
		}
		if op.Kind != "migrate-user" || op.Input["uid"] != value(root.OwnerUID) || owner != nil {
			return nil, errors.New("active gateway operation owns VM")
		}
		state, err := migration.ReadMove(ctx, tx, op)
		if err != nil {
			return nil, fmt.Errorf("active gateway operation owns VM: %w", err)
		}
		committed := state.Operation.CutoverCommittedAt != nil
		switch {
		case !committed && (state.Request.From == root.GatewayID || state.Request.To == root.GatewayID):
		case committed && state.Request.To == root.GatewayID && state.Assignment.GatewayID == root.GatewayID && state.Assignment.State == "serving":
		case committed && state.Request.From == root.GatewayID && awaitingReturnCheckpoint(state, live) && !state.StoppedParkChosen():
		default:
			return nil, errors.New("active gateway operation owns VM")
		}
		owner = &state
	}
	return owner, nil
}

func awaitingReturnCheckpoint(s migration.MoveState, live *platformstate.FleetRegistryRecord) bool {
	at := s.Operation.CutoverCommittedAt
	if at == nil || s.Request.ReturnInstance == "" || s.Request.ReturnInstance != live.VM["instanceId"] || s.Request.From != live.GatewayID {
		return false
	}
	home := live.VMHome
	return home["returnOperationId"] == s.Operation.ID && number(home["checkpointRequestedAt"]) == *at && number(home["parkRequestedAt"]) == *at && number(home["checkpointAcknowledgedAt"]) != *at
}

func activeVMStopped(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	return root.DesiredStatus == "running" && root.Allocation != nil && root.RetirementClaim == nil && root.RuntimeRestartFence == nil && value(root.OwnerUID) != "" && value(root.BuilderSlug) != "" &&
		rt != nil && rt.GatewayID == root.GatewayID && rt.VMInstance["ownerUid"] == *root.OwnerUID && rt.VMInstance["builderSlug"] == *root.BuilderSlug && number(rt.VMInstance["replicas"]) == 1 &&
		(rt.VM["stopReason"] == nil || rt.VM["stopReason"] == "preempted" || rt.VM["stopReason"] == startRefused) && vm.Status == "TERMINATED" && vm.ID == rt.VM["instanceId"] && vm.Zone == rt.VM["zone"] && vm.Name == rt.VM["instanceName"]
}

// Every start gives a request a new startup deadline. Stop restarting in time
// for a computer that never stays up to reach that deadline.
const requestedRestartWindow = 30 * time.Minute

func firstSpotOwnerRefusal(root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord, now time.Time) string {
	if checkVMStorage(root, u) != nil {
		return "home storage does not match"
	}
	operated, provisionedAt := strings.HasPrefix(root.Allocation.LeaseID, "operator-"), number(u.ActivationLease["provisionedAt"])
	switch {
	case u.Gateway == nil:
		return "no current gateway"
	case operated && u.OpenClaw.ManagedBy != "operator":
		return "not managed by an operator"
	case operated && !migration.ActivationLeaseSettled(u.ActivationLease):
		return "computer request is not settled"
	case !operated && (provisionedAt < 1 || now.Sub(time.UnixMilli(provisionedAt)) > requestedRestartWindow):
		return "computer request is too old"
	case u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active":
		return "account is not active"
	case u.Home.Computer != nil:
		return "another computer is on file"
	case len(u.Home.HomeErasure) > 0:
		return "home erasure is recorded"
	case u.Fences.Migration != nil:
		return "a migration holds the account"
	case u.Fences.RestoreFence != nil:
		return "a restore holds the account"
	case u.Fences.RuntimeResetPending():
		return "a runtime reset is pending"
	case u.Fences.ComputerRecovery != nil:
		return "computer recovery is pending"
	case u.Fences.PendingNativeSchedulerRetirement != nil:
		return "scheduler retirement is pending"
	}
	return ""
}

func currentEmptyPrelaunch(h map[string]any) bool {
	return h["emptyPrelaunchRoster"] == true && number(h["lastHeartbeatAt"]) > 0 &&
		h["prelaunchObservedAt"] == h["lastHeartbeatAt"] && textField(h, "prelaunchGeneration") != "" &&
		h["prelaunchGeneration"] == h["coachGeneration"]
}

func prelaunchSamples(rt *platformstate.FleetRegistryRecord) map[string]any {
	h := maps.Clone(rt.Heartbeat)
	delete(h, "configStatus") // The guest publishes config independently.
	return map[string]any{
		"receipt":   helm.CanonicalFingerprint(rt.VMInstance["firstOperatorHome"]),
		"heartbeat": helm.CanonicalFingerprint(h),
		"images":    helm.CanonicalFingerprint(rt.VMImages),
		"recovery":  helm.CanonicalFingerprint(rt.VMBootRecovery),
	}
}

// Return the fingerprints safe to carry across one observed boot boundary.
// A restart always requires every report to be valid at the same time.
func verifiedPrelaunch(rt *platformstate.FleetRegistryRecord, now int64) (map[string]any, bool) {
	boot := number(rt.VM["startedAt"])
	samples := prelaunchSamples(rt)
	prior := nestedMap(rt.VM, "priorPrelaunch")
	unchanged := func(key string) bool {
		return prior["forBoot"] == rt.VM["startedAt"] && prior["receipt"] == samples["receipt"] && prior[key] == samples[key]
	}
	valid := boot > 0 && rt.VMInstance["firstOperatorHome"] != nil
	if images := rt.VMImages; images != nil {
		observed := number(images["observedAt"])
		if images["instanceId"] != rt.VM["instanceId"] || observed > now || observed < boot && !unchanged("images") {
			delete(samples, "images")
			valid = false
		}
	}
	if number(rt.VMBootRecovery["observedAt"]) > now || vmhealth.BootRecoveryBlocked(rt) && (!unchanged("recovery") || vmhealth.EarlierBootSampleBlocked(rt)) {
		delete(samples, "recovery")
		valid = false
	}
	if !prelaunchHeartbeat(rt.Heartbeat, boot, now, unchanged("heartbeat")) {
		delete(samples, "heartbeat")
		valid = false
	}
	return samples, valid
}

// The stored mount list is filtered by assignment. A guest must explicitly
// report empty raw rosters and a held process, unless no heartbeat exists.
func prelaunchHeartbeat(h map[string]any, boot, now int64, unchanged bool) bool {
	if h["coachMount"] != nil && h["coachMount"] != "" {
		return false
	}
	if h["lastHeartbeatAt"] == nil && h["startedAt"] == nil {
		return h["status"] == "unknown" && h["openclawProcess"] == nil && h["configuredBuilder"] == nil
	}
	at := number(h["lastHeartbeatAt"])
	return at <= now && currentEmptyPrelaunch(h) && heldPrelaunchReport(h, boot, at, unchanged)
}

// Apply the same checks before classifying a poll and after locking its
// stored proof. A conflicting sample must never be treated as positive just
// because its raw rosters are empty. Only a previously validated fingerprint
// can exempt a stored report from the current boot boundary.
func heldPrelaunchReport(h map[string]any, boot, at int64, unchanged bool) bool {
	process, configured := nestedMap(h, "openclawProcess"), nestedMap(h, "configuredBuilder")
	started := number(h["startedAt"])
	return boot > 0 && started > 0 && started <= at && (started >= boot || unchanged) && h["status"] == "booting" &&
		process["state"] == "held" && process["migrationId"] == nil && configured["state"] == "claimed" && number(configured["generation"]) == 1
}

// restartFirstSpot is intentionally separate from assigned-owner recovery.
// Only an unstarted operator move, or the request that created it, authorizes
// starting this same interrupted guest. Never replace it, change its scheduling
// class, or admit it here.
func (d *deploymentReconciler) restartFirstSpot(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) error {
	id, uid, slug, a := root.GatewayID, value(root.OwnerUID), value(root.BuilderSlug), root.Allocation
	operated := strings.HasPrefix(a.LeaseID, "operator-")
	if root.DesiredStatus != "running" || root.DesiredRelease != 1 || root.LatestRelease != 1 || !activeVMStopped(root, rt, vm) ||
		operated && a.Generation != 1 || a.LeaseID == "" || a.Generation < 1 || a.ClaimedByUID != uid || a.EphemeralHomeGiB != nil ||
		rt.RetiredAt != nil || rt.VMHome != nil || rt.VMStopOnPark != nil ||
		rt.VMInstance["gatewayId"] != id || rt.VMSpec["provisioningModel"] != "SPOT" || rt.VM["provisioningModel"] != "SPOT" ||
		rt.OpenClawHealthyBuild != nil {
		return errors.New("first Spot boot is not eligible for restart")
	}
	partial := rt.VMImages != nil || rt.VMBootRecovery != nil || rt.Heartbeat["lastHeartbeatAt"] != nil || rt.Heartbeat["startedAt"] != nil || rt.Heartbeat["openclawProcess"] != nil || rt.Heartbeat["configuredBuilder"] != nil || rt.Heartbeat["status"] != "unknown"
	if partial {
		if _, ok := verifiedPrelaunch(rt, d.now().UnixMilli()); !ok {
			return errors.New("first Spot prelaunch evidence changed")
		}
	}
	for _, key := range []string{"mountedCustomers", "migratingIn"} {
		if items, ok := rt.Heartbeat[key].([]any); rt.Heartbeat[key] != nil && (!ok || len(items) != 0) {
			return errors.New("first Spot boot has roster evidence")
		}
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok {
		return errors.New("first Spot boot requires verified disks")
	}
	env := d.releaseEnvironment
	image := nestedMap(rt.VMInstance, "image")
	if env != "test" && env != "prod" || vm.Name != computerName(env, uid) || vm.ProvisioningModel != compute.ProvisioningSpot ||
		!vm.HasIdentity(textField(rt.VMSpec, "serviceAccountEmail")) || vm.ExternalIP != "" || vm.MachineType != rt.VMSpec["machineType"] ||
		vm.Labels["purpose"] != "octogee-computer" || vm.Labels["octogee-owner-uid"] != strings.ToLower(uid) ||
		vm.Labels["octogee-environment"] != env || vm.Labels["octogee-gateway-id"] != strings.ToLower(id) ||
		vm.Metadata["octogee-environment"] != env || vm.Metadata["octogee-api-url"] != "http://"+bridge+":3001" ||
		vm.Metadata["gateway-image"] != textField(image, "repository")+":"+textField(image, "tag") {
		return errors.New("first Spot guest identity changed")
	}
	// Snapshot allocation, assignment, source epoch and migration before the
	// provider reads. Repeat all DB checks immediately before requesting start.
	var proof [5]string
	check := func(disks *compute.GuestDisks) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.restart-first-spot", ReadOnly: true}, func(tx *platformstate.Store) error {
			current, e := tx.Gateways.GetRoot(ctx, id)
			if e != nil {
				return e
			}
			live, e := tx.FleetRegistry.Get(ctx, id)
			if e != nil {
				return e
			}
			if current == nil || current.Revision != root.Revision || live == nil || live.Revision != rt.Revision {
				return errors.New("first Spot allocation changed")
			}
			empty, e := tx.Gateways.IsEmpty(ctx, id)
			if e != nil {
				return e
			}
			user, e := tx.Users.Get(ctx, uid)
			if e != nil {
				return e
			}
			if !empty {
				return errors.New("first Spot computer already has an assignment")
			}
			if reason := firstSpotOwnerRefusal(root, user, d.now()); reason != "" {
				return errors.New("first Spot owner no longer eligible: " + reason)
			}
			sourceID := user.Gateway.GatewayID
			source, e := tx.Gateways.GetRoot(ctx, sourceID)
			if e != nil {
				return e
			}
			rows, e := tx.Gateways.ListAssignmentsForUID(ctx, uid)
			if e != nil {
				return e
			}
			if source == nil || source.GatewayClass != "shared" || source.RetirementClaim != nil || source.RuntimeRestartFence != nil ||
				source.DesiredStatus != "running" && source.DesiredStatus != "draining" || source.LiveRelease == nil || *source.LiveRelease != source.DesiredRelease ||
				len(rows) != 1 || rows[0].GatewayID != sourceID || rows[0].State != "serving" || rows[0].Slug != slug || rows[0].SharedSurgeForwardRecovery != nil {
				return errors.New("first Spot shared source changed")
			}
			if !operated {
				if e = firstSource(ctx, tx, root, user); e != nil {
					return e
				}
			}
			ops, e := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
			if e != nil {
				return e
			}
			var opRevision, move string
			for _, op := range ops {
				keys := resources(op)
				if !slices.Contains(keys, "g:"+id) && !slices.Contains(keys, "u:"+uid) && value(op.InputUID) != uid {
					continue
				}
				if !operated || opRevision != "" || !originalMoveTarget(&root, op) || op.Input["fromGatewayId"] != sourceID {
					return errors.New("conflicting operation before first Spot boot")
				}
				opRevision, move = op.Revision, op.ID
			}
			if operated && opRevision == "" {
				return errors.New("first Spot boot lacks pending operator move")
			}
			tasks, e := tx.MigrationTasks.ListByStatus(ctx, []string{"pending", "running"})
			if e != nil {
				return e
			}
			for _, task := range tasks {
				if task.SourceGatewayID == id || task.TargetGatewayID == id || task.Slug == slug {
					return errors.New("transfer active before first Spot boot")
				}
			}
			bundle, revision, e := tx.Gateways.GetVMRuntime(ctx, id)
			if e != nil {
				return e
			}
			rel, e := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
			if e != nil {
				return e
			}
			if e = verifyPinnedBundle(root, bundle, rel, bridge); e != nil {
				return e
			}
			if bundle["imageTag"] != image["tag"] {
				return errors.New("interrupted first Spot image changed")
			}
			stamp := [5]string{user.Revision, source.Revision, rows[0].Revision, opRevision, revision}
			if disks == nil {
				proof = stamp
				return nil
			}
			home := user.Home.HomeDisk
			if partial && (!user.Admitted || user.Home.HomeMigration != nil || user.Home.HomeArchive != nil || user.Home.HomeCheckpoint != nil || home["bootImage"] != nil ||
				!reflect.DeepEqual(rt.VMInstance["firstOperatorHome"], firstOperatorReceipt(root, move, sourceID, rows[0].Epoch, vm.ID, *disks))) {
				return errors.New("interrupted Spot guest no longer matches its original move and disks")
			}
			if stamp != proof || disks.BootDiskID == "" || disks.BootImageID == "" || !numericID.MatchString(textField(disks.Home, "id")) || textField(disks.Home, "source") == "" ||
				disks.Home["id"] != home["id"] || disks.Home["source"] != home["source"] || home["bootImage"] != nil && nestedMap(home, "bootImage")["id"] != disks.BootImageID {
				return errors.New("first Spot evidence changed during verification")
			}
			return ctx.Err()
		})
	}
	if err = check(nil); err != nil {
		return err
	}
	disks, err := verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
	if err != nil {
		return err
	}
	latest, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(vm, latest) {
		return errors.New("first Spot guest changed during verification")
	}
	if err = check(&disks); err != nil {
		return err
	}
	if err = d.vm.Start(ctx, vm.Zone, vm.Name); err != nil {
		return err
	}
	started, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if started.Status != "RUNNING" || started.ProvisioningModel != compute.ProvisioningSpot {
		return errors.New("first Spot restart incomplete")
	}
	return d.recordVM(ctx, root, started, "observe")
}
