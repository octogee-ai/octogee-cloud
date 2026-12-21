package controller

import (
	"context"
	"net"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// A cold boot may lose the local handoff marker. Only resume an installed
// guest for the existing serving assignment. First boot, prewarm, return
// and rebuild each have a separate authority for opening their process gate.
func (d *deploymentReconciler) resumeOwnedVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) error {
	state := nestedMap(rt.Heartbeat, "openclawProcess")["state"]
	if state != "held" && state != "hydrated" || !eligibleVM(root, rt, vm) || root.Allocation.Kind != "disposable-builder" || root.EphemeralWriter != nil || !guestID.MatchString(vm.ID) || !net.ParseIP(vm.InternalIP).IsPrivate() {
		return nil
	}
	id := root.GatewayID
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	if rel == nil {
		return errResumeChanged
	}
	pod := surge.SurgePod{UID: compute.GatewayVMPodName(id, vm.ID), Name: vm.Name, PodIP: vm.InternalIP, GatewayContainerRunning: true}
	mig := "surge-" + id + "-" + pod.UID
	started := number(rt.VM["startedAt"])
	held := func(live *platformstate.FleetRegistryRecord) bool {
		home := live.VMHome
		mounted, ok := live.Heartbeat["mountedCustomers"].([]any)
		return live.VM["stopReason"] == nil && number(live.VM["startedAt"]) == started &&
			home["parkRequestedAt"] == nil && home["checkpointRequestedAt"] == nil && home["returnOperationId"] == nil &&
			home["durableRebuildCandidate"] == nil && home["durableRebuildRetiredHome"] == nil &&
			ok && (len(mounted) == 0 || len(mounted) == 1 && mounted[0] == value(root.BuilderSlug)) &&
			adminapi.HeldGuestObservation(root, live, rel.Payload, d.now().UnixMilli(), mig)
	}
	if !held(rt) {
		return nil
	}
	if d.surge == nil {
		return errResumeChanged
	}
	var bridge string
	confirmGuest := func() error {
		current, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return err
		}
		if !eligibleVM(root, rt, current) || current.LastStartTimestamp != vm.LastStartTimestamp {
			return errResumeChanged
		}
		bridge, err = d.bridgeIP(ctx)
		return err
	}
	confirmRegistry := func(tx *platformstate.Store, live *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord) error {
		if !eligibleVM(root, live, vm) || !held(live) || checkVMStorage(root, owner) != nil {
			return errResumeChanged
		}
		bundle, _, err := tx.Gateways.GetVMRuntime(ctx, id)
		if err != nil {
			return err
		}
		rendered := number(bundle["renderedAt"])
		if !vmhealth.OpenShellConverged(live, bundle, d.now().UnixMilli()) || rendered <= 0 || number(live.VMImages["observedAt"]) < rendered || number(live.Heartbeat["lastHeartbeatAt"]) < rendered {
			return errResumeChanged
		}
		return verifyPinnedBundle(root, bundle, rel, bridge)
	}
	return d.resumeOwnedEndpoint(ctx, root, rel, pod, textField(isolatedReleaseImage(rel.Payload), "imageTag"), confirmGuest, confirmRegistry)
}
