package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func (d *deploymentReconciler) runtimeSecrets() func(context.Context, string, string) (string, error) {
	cache := make(map[string]map[string]any)
	return func(ctx context.Context, name, key string) (string, error) {
		data, ok := cache[name]
		if !ok {
			item, exists, err := d.k8s.GetResource(ctx, "v1", "Secret", d.namespace, name)
			if err != nil {
				return "", err
			}
			if !exists {
				return "", errors.New("runtime dependency unavailable")
			}
			data, _ = item["data"].(map[string]any)
			cache[name] = data
		}
		value, err := base64.StdEncoding.DecodeString(textField(data, key))
		return string(value), err
	}
}

func (d *deploymentReconciler) renderVMRelease(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, user *platformstate.PlatformUserRecord, opts helm.UpsertInstanceOpts, bridge string, previous map[string]any) (map[string]any, error) {
	var spec struct{ Desktop, ServiceAccountEmail string }
	if err := json.Unmarshal([]byte(d.env["GATEWAY_VM_SPEC_JSON"]), &spec); err != nil {
		return nil, errors.New("invalid VM spec")
	}
	if prior := textField(rt.VMSpec, "desktop"); prior != "" {
		spec.Desktop = prior
	}
	if spec.Desktop != "omarchy" && spec.Desktop != "x11" {
		return nil, errors.New("unsupported desktop")
	}
	cert, err := os.ReadFile(valueOr(d.env["GATEWAY_VM_KUBERNETES_CA_PATH"], "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"))
	if err != nil {
		return nil, err
	}
	args, err := helm.BuildTemplateArgs(opts, helm.ReleaseNameForGateway(root.GatewayID), "")
	if err != nil {
		return nil, err
	}
	args = append(args, "--set", "computerDesktop="+spec.Desktop, "--set", "runtimeKind=gce-vm")
	runner := kube.ExecCommandRunner{Timeout: 30 * time.Second}
	rendered, _, err := runner.Run(ctx, "helm", args...)
	if err != nil {
		return nil, errors.New("gateway VM chart render failed")
	}
	disk, _ := user.Home.HomeStorage["disk"].(map[string]any)
	if _, ok := disk["id"]; ok && textField(disk, "id") == "" {
		return nil, errors.New("malformed user disk ID")
	}
	var registryVMSpec map[string]any
	if rt != nil {
		registryVMSpec = rt.VMSpec
	}
	openshellCfg, err := resolveBuilderOpenShellConfig(d.env, root.GatewayID, d.env["GATEWAY_VM_SPEC_JSON"], registryVMSpec)
	if err != nil {
		return nil, err
	}
	return helm.RenderRuntimeBundle(ctx, helm.RuntimeBundleInput{
		Options: opts, OwnerUID: *root.OwnerUID, BuilderSlug: *root.BuilderSlug, LeaseID: root.Allocation.LeaseID, Generation: root.Allocation.Generation,
		HomeStorageID: textField(disk, "id"), BridgeIP: bridge, Desktop: spec.Desktop, ServiceAccountEmail: spec.ServiceAccountEmail, ProjectID: d.env["GATEWAY_COMPUTE_PROJECT_ID"],
		APIHost: d.env["GATEWAY_VM_KUBERNETES_API_HOST"], APIPort: valueOr(d.env["GATEWAY_VM_KUBERNETES_API_PORT"], "443"), CACert: string(cert),
		Previous: previous, Serving: leaseCurrent(root, user), ReadSecret: d.runtimeSecrets(), RenderedAt: d.now().UnixMilli(),
		OpenShell: openshellCfg,
	}, rendered)
}

func deploymentInstance(o helm.UpsertInstanceOpts, root platformstate.GatewayRoot) map[string]any {
	instance := map[string]any{"enabled": true, "image": map[string]string{"repository": o.ImageRepository, "tag": o.ImageTag}, "gatewayId": o.GatewayID, "ownerUid": *root.OwnerUID, "builderSlug": *root.BuilderSlug,
		"chartFingerprint": o.ChartFingerprint, "deploymentIntentFingerprint": o.DeploymentIntentFingerprint, "serviceAccountName": o.ServiceAccountName,
		"gatewayClass": o.GatewayClass, "imageProfile": o.ImageProfile, "replicas": *o.Replicas}
	if o.Profile != "" {
		instance["profile"] = o.Profile
	}
	if o.SizingTier != "" {
		instance["sizingTier"] = o.SizingTier
	}
	if o.ServiceAccount != nil {
		instance["serviceAccount"] = o.ServiceAccount
	}
	if o.GatewayContainerSecurityContext != nil {
		instance["gatewayContainerSecurityContext"] = o.GatewayContainerSecurityContext
	}
	if o.UserAccess != nil {
		instance["builderAccess"] = o.UserAccess
	}
	return instance
}
func eligibleVM(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	return rt != nil && rt.Lifecycle == "serving" && currentOwnerVM(root, rt, vm)
}
func currentOwnerVM(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	return rt != nil && !vmhealth.BootRecoveryBlocked(rt) && currentOwnerVMIdentity(root, rt, vm)
}
func currentOwnerVMIdentity(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription) bool {
	return root.GatewayClass == "isolated" && root.DesiredStatus == "running" && root.RetirementClaim == nil && root.RuntimeRestartFence == nil && root.Allocation != nil && value(root.OwnerUID) != "" && value(root.BuilderSlug) != "" &&
		rt != nil && rt.GatewayID == root.GatewayID && value(rt.Runtime) == "gce-vm" && rt.VMStopOnPark == nil && rt.VM["status"] == "RUNNING" &&
		vm != nil && vm.Status == "RUNNING" && vm.ID != "" && rt.VM["instanceId"] == vm.ID && rt.VM["instanceName"] == vm.Name && rt.VM["zone"] == vm.Zone && rt.VM["internalIp"] == vm.InternalIP && vm.Metadata["gateway-id"] == root.GatewayID && vm.Metadata["octogee-owner-uid"] == *root.OwnerUID &&
		rt.VMInstance["ownerUid"] == *root.OwnerUID && rt.VMInstance["builderSlug"] == *root.BuilderSlug && number(rt.VMInstance["replicas"]) == 1
}
func (d *deploymentReconciler) convergeVMRelease(ctx context.Context, root platformstate.GatewayRoot, vm *compute.VmDescription) error {
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if !eligibleVM(root, rt, vm) || d.chartFP == "" || d.chartFP == "unknown" {
		return errors.New("VM release waiting for an active owned runtime")
	}
	user, err := d.store.Users.Get(ctx, *root.OwnerUID)
	if err != nil {
		return err
	}
	if !leaseCurrent(root, user) {
		return errors.New("VM release waiting for current lease")
	}
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	opts, openshellCfg, err := d.vmReleaseOptions(ctx, root, rt, rel)
	if err != nil {
		return err
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	previous, revision, err := d.store.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return err
	}
	if previous == nil || revision == "" || previous["homeRestoreCheckpoint"] != nil {
		return errors.New("VM release unavailable during provisioning or home restore")
	}
	staged := vmBundleStaged(rt, opts, root, previous, rel, bridge, openshellCfg)
	bundle := previous
	if !staged {
		if root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease {
			return errors.New("VM release needs a new deployment intent")
		}
		bundle, err = d.renderVMRelease(ctx, root, rt, user, opts, bridge, previous)
		if err != nil {
			return err
		}
		if err = verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
			return err
		}
	} else if !guestReady(root, rt, rel, bundle, d.now().UnixMilli()) {
		return errors.New("waiting for installed guest release")
	}
	observed, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.publish-release"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		runtime, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		owner, err := tx.Users.Get(ctx, *root.OwnerUID)
		if err != nil {
			return err
		}
		assignment, err := tx.Gateways.GetAssignment(ctx, id, *root.OwnerUID)
		if err != nil {
			return err
		}
		_, currentRev, err := tx.Gateways.GetVMRuntime(ctx, id)
		if err != nil {
			return err
		}
		liveRel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || !eligibleVM(root, runtime, observed) || !reflect.DeepEqual(runtime.VMInstance, rt.VMInstance) || !reflect.DeepEqual(runtime.VMSpec, rt.VMSpec) || !leaseCurrent(root, owner) || !reflect.DeepEqual(user.Home.HomeStorage, owner.Home.HomeStorage) || assignment == nil || assignment.State != "serving" || assignment.Slug != *root.BuilderSlug || currentRev != revision || liveRel == nil || liveRel.PayloadHash != rel.PayloadHash || verifyPinnedBundle(root, bundle, liveRel, bridge) != nil {
			return errors.New("VM deployment superseded during convergence")
		}
		fence := &platformstate.FleetRegistryFence{Revision: runtime.Revision, HasVMInstID: true, VMInstanceID: &vm.ID}
		if staged {
			if !guestReady(root, runtime, rel, bundle, d.now().UnixMilli()) {
				return errors.New("guest health superseded")
			}
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": root.DesiredRelease}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
				return err
			}
			return tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": root.DesiredRelease}, fence)
		}
		volumes, _ := bundle["volumes"].([]any)
		for _, volume := range volumes {
			v, _ := volume.(map[string]any)
			if v["name"] == "project-materializations" && v["kind"] == "ephemeral" {
				if err := tx.Users.Patch(ctx, owner.UID, map[string]any{"home": map[string]any{"projectStorageNativeBoot": true}}, &platformstate.UserFence{Revision: owner.Revision}); err != nil {
					return err
				}
				break
			}
		}
		if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
			return err
		}
		instance := maps.Clone(runtime.VMInstance)
		maps.Copy(instance, deploymentInstance(opts, root))
		return tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": instance}, fence)
	})
}
func guestReady(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, bundle map[string]any, now int64) bool {
	at := number(bundle["renderedAt"])
	return at > 0 && at <= now && number(rt.VMImages["observedAt"]) >= at && number(rt.Heartbeat["lastHeartbeatAt"]) >= at && adminapi.GuestRunsRelease(root, rt, rel.Payload, now)
}
