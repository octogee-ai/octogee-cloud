package controller

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func quarantineEndpointEligible(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, bundle map[string]any, now int64) bool {
	if rel == nil || rt == nil {
		return false
	}
	ip, instance := textField(rt.VM, "internalIp"), textField(rt.VM, "instanceId")
	if !guestID.MatchString(instance) || !net.ParseIP(ip).IsPrivate() ||
		rt.Release != root.DesiredRelease || rt.VMStopOnPark != nil ||
		rt.VMInstance["ownerUid"] != value(root.OwnerUID) ||
		rt.VMInstance["builderSlug"] != value(root.BuilderSlug) ||
		number(rt.VMInstance["replicas"]) != 1 {
		return false
	}
	ready := guestReady(root, rt, rel, bundle, now) && rt.Lifecycle == "serving" && !vmhealth.BootRecoveryBlocked(rt)
	held := heldGuest(root, rt, rel, bundle, now, "") &&
		(!vmhealth.BootRecoveryBlocked(rt) || vmhealth.UnavailableBootSample(rt, now)) &&
		(rt.Lifecycle == "serving" || rt.Lifecycle == "provisioning")
	return ready || held
}

func (d *deploymentReconciler) isolatedQuarantineEndpoint(ctx context.Context, root platformstate.GatewayRoot) (surge.SurgePod, error) {
	var empty surge.SurgePod
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return empty, err
	}
	if rt == nil {
		return empty, errIsolatedTargetNotDeployed
	}
	if value(rt.Runtime) != "gce-vm" {
		return empty, errors.New("isolated runtime changed")
	}
	invalid := errIsolatedGuestNotCurrent
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return empty, err
	}
	bundle, _, err := d.store.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return empty, err
	}
	now := d.now().UnixMilli()
	if !quarantineEndpointEligible(root, rt, rel, bundle, now) {
		return empty, invalid
	}
	vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return empty, err
	}
	if !currentOwnerVMIdentity(root, rt, vm) {
		return empty, invalid
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return empty, err
	}
	if err := verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
		return empty, err
	}
	ip, instance := textField(rt.VM, "internalIp"), textField(rt.VM, "instanceId")
	name := compute.GatewayVMPodName(id, instance)
	gateway, edge := adminapi.GuestImageRefs(rel.Payload)
	image := isolatedReleaseImage(rel.Payload)
	return surge.SurgePod{
		UID:                     name,
		Name:                    name,
		PodIP:                   ip,
		Ready:                   true,
		GatewayContainerRunning: true,
		Image:                   textField(image, "imageRepository") + ":" + textField(image, "imageTag"),
		ObservedGatewayImage:    gateway,
		ObservedEdgeImage:       edge,
		GatewayContainerID:      name + "/gateway",
		EdgeContainerID:         name + "/gateway-edge",
	}, nil
}

func (d *deploymentReconciler) quarantineOrphanedAgentsRPC(ctx context.Context, req adminapi.QuarantineOrphanedAgentsRequest) (map[string]any, error) {
	if d.surge == nil || d.store == nil {
		return nil, errors.New("gateway transport unavailable")
	}
	root, err := d.store.Gateways.GetRoot(ctx, req.GatewayID)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != req.OwnerUID || value(root.BuilderSlug) != req.Slug {
		return nil, errors.New("isolated gateway identity changed")
	}
	pod, err := d.isolatedQuarantineEndpoint(ctx, *root)
	if err != nil {
		return nil, err
	}
	if pod.UID == "" || pod.UID != req.TargetPodUID {
		return nil, errors.New("isolated VM endpoint changed")
	}
	at := surge.MoveEndpoint{
		GatewayID:   req.GatewayID,
		Pod:         pod,
		MigrationID: "mig-quarantine-" + req.OperationID,
		Slug:        req.Slug,
	}
	body := map[string]any{
		"ownerUid":     req.OwnerUID,
		"targetPodUid": req.TargetPodUID,
		"operationId":  req.OperationID,
		"dryRun":       req.DryRun,
	}
	return d.surge.RebuildRequest(ctx, at, "quarantine-orphaned-agents", body, 60*time.Second)
}
