package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func (d *deploymentReconciler) runtimeSecretNamespaces(targetNS string) []string {
	namespaces := make([]string, 0, 3)
	add := func(ns string) {
		ns = strings.TrimSpace(ns)
		if ns != "" && !slices.Contains(namespaces, ns) {
			namespaces = append(namespaces, ns)
		}
	}
	add(targetNS)
	for _, ns := range d.gatewayNamespaces() {
		add(ns)
	}
	if len(namespaces) == 0 && d.k8s != nil {
		add(d.k8s.Namespace)
	}
	return namespaces
}

var errControlPlaneSecretForbidden = &readableFact{"control-plane runtime Secret read forbidden"}

func (d *deploymentReconciler) runtimeSecrets(targetNS string) func(context.Context, string, string) (string, error) {
	cache := make(map[string]map[string]any)
	namespaces := d.runtimeSecretNamespaces(targetNS)
	return func(ctx context.Context, name, key string) (string, error) {
		data, ok := cache[name]
		if !ok {
			var found bool
			for _, ns := range namespaces {
				item, exists, err := d.k8s.GetResource(ctx, "v1", "Secret", ns, name)
				if err != nil {
					var apiErr *kube.APIError
					if ns == d.namespace && ns != targetNS && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
						return "", fmt.Errorf("%w: %w", errControlPlaneSecretForbidden, err)
					}
					return "", err
				}
				if exists {
					data, _ = item["data"].(map[string]any)
					found = true
					break
				}
			}
			if !found {
				return "", fmt.Errorf("runtime dependency unavailable: %w", helm.ErrSecretNotFound)
			}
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
	if d.k8s != nil {
		registerFn := d.registerTurnKey
		inspectFn := d.inspectTurnState
		if d.store != nil {
			if registerFn == nil {
				registerFn = func(ctx context.Context, gatewayID, expectedRev, pubPEM, kid string) error {
					return registerTurnCapabilityKey(ctx, d.store, d.now, gatewayID, expectedRev, pubPEM, kid)
				}
			}
			if inspectFn == nil {
				inspectFn = func(ctx context.Context, gatewayID string) (helm.TurnCapabilityGatewayState, error) {
					return inspectTurnCapabilityGatewayState(ctx, d.store, gatewayID)
				}
			}
		}
		effectiveSecretName, _, err := helm.EnsureAndRegisterTurnCapabilitySecret(ctx, helm.TurnCapabilityEnsureParams{
			Namespace:             opts.Namespace,
			GatewayID:             root.GatewayID,
			GatewayRootRevision:   root.Revision,
			SecretName:            opts.TurnCapabilitySecretName,
			AuthEnsurer:           &kube.AuthSecretEnsurer{Client: d.k8s},
			RegisterTurnPublicKey: registerFn,
			InspectGatewayState:   inspectFn,
			Logger:                d.logger,
		})
		if err != nil {
			return nil, err
		}
		opts.TurnCapabilitySecretName = effectiveSecretName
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
	openshellCfg, err := resolveBuilderOpenShellConfigAt(d.env, root.GatewayID, d.env["GATEWAY_VM_SPEC_JSON"], registryVMSpec, d.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if openshellCfg != nil && (openshellCfg.Gateway != helm.OpenShellLocalGateway || openshellCfg.GatewayEndpoint != helm.OpenShellLocalEndpoint) {
		return nil, errors.New("Builder OpenShell requires the local gateway and endpoint")
	}
	if openshellCfg != nil && previous != nil {
		if err := d.verifyOpenShellDesktop(ctx, root, rt); err != nil {
			return nil, err
		}
	}
	return helm.RenderRuntimeBundle(ctx, helm.RuntimeBundleInput{
		Options: opts, OwnerUID: *root.OwnerUID, BuilderSlug: *root.BuilderSlug, LeaseID: root.Allocation.LeaseID, Generation: root.Allocation.Generation,
		HomeStorageID: textField(disk, "id"), BridgeIP: bridge, Desktop: spec.Desktop, ServiceAccountEmail: spec.ServiceAccountEmail, ProjectID: d.env["GATEWAY_COMPUTE_PROJECT_ID"],
		APIHost: d.env["GATEWAY_VM_KUBERNETES_API_HOST"], APIPort: valueOr(d.env["GATEWAY_VM_KUBERNETES_API_PORT"], "443"), CACert: string(cert),
		Previous: previous, Serving: leaseCurrent(root, user), ReadSecret: d.runtimeSecrets(opts.Namespace), RenderedAt: d.now().UnixMilli(),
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
	return allocatedVM(root, rt, vm) && root.GatewayClass == "isolated" && value(rt.Runtime) == "gce-vm" && rt.VMStopOnPark == nil &&
		rt.VM["status"] == "RUNNING" && vm.Status == "RUNNING" && vm.ID != "" && rt.VM["internalIp"] == vm.InternalIP &&
		vm.Metadata["gateway-id"] == root.GatewayID && vm.Metadata["octogee-owner-uid"] == *root.OwnerUID
}
func parkedActivationTarget(ctx context.Context, db *platformstate.Store, root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) (string, bool, error) {
	if !eligibleLeaseOwner(root, u) || value(root.BuilderSlug) == "" ||
		u.ActivationLease["status"] != "activating" || !allocationMatchesLease(root, u.ActivationLease) {
		return "", false, nil
	}
	unclaimed := u.Fences.Migration == nil
	opID := textField(u.Fences.Migration, "operationId")
	if unclaimed {
		opID = fmt.Sprintf("builder-activate-%s-g%d", root.GatewayID, root.Allocation.Generation)
		if u.ActivationLease["activationOperationId"] != opID || root.Allocation.ClaimedByUID != u.UID ||
			root.Allocation.EphemeralHomeGiB != nil || u.OpenClaw.ManagedBy == "operator" || strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
			return "", false, nil
		}
	}
	if opID == "" {
		return "", false, nil
	}
	op, err := db.Journal.GetOperation(ctx, opID)
	if err != nil || op == nil {
		return "", false, err
	}
	from := textField(op.Input, "fromGatewayId")
	if unclaimed {
		if unclaimedActivationTarget(*op) != "g:"+root.GatewayID || u.ActivationLease["sourceGatewayId"] != from {
			return "", false, nil
		}
	} else if op.Status != "running" || !hasClaimStallPark(*op) {
		return "", false, nil
	}
	if op.Kind != "migrate-user" ||
		op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.CutoverCommittedAt != nil ||
		textField(op.Input, "uid") != u.UID || textField(op.Input, "userSlug") != *root.BuilderSlug ||
		textField(op.Input, "toGatewayId") != root.GatewayID || from == "" || from == root.GatewayID ||
		u.Gateway == nil || u.Gateway.GatewayID != from {
		return "", false, nil
	}
	ops, err := db.Journal.ListOperationsForUID(ctx, u.UID, "", []string{"pending", "running"})
	if err != nil {
		return "", false, err
	}
	if len(ops) != 1 || ops[0].ID != op.ID {
		return "", false, nil
	}
	occupants, err := db.Gateways.ListAssignments(ctx, root.GatewayID, 1)
	if err != nil || len(occupants) != 0 {
		return "", false, err
	}
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, u.UID)
	if err != nil || len(rows) != 1 {
		return "", false, err
	}
	as := rows[0]
	if unclaimed && (as.State != "serving" || as.SharedSurgeForwardRecovery != nil || u.ActivationLease["sourceAssignmentEpoch"] != float64(as.Epoch)) {
		return "", false, nil
	}
	if as.GatewayID != from || as.Slug != *root.BuilderSlug ||
		(as.State != "serving" && (as.State != "quiescing" || value(as.UpdatedByOperationID) != op.ID)) {
		return "", false, nil
	}
	return "mig-" + op.ID, true, nil
}

func (d *deploymentReconciler) verifyHeldGuestRelease(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, vm *compute.VmDescription, parkedMig string) error {
	if d.surge == nil {
		return errors.New("surge client unavailable for held guest release")
	}
	if vm == nil || !net.ParseIP(vm.InternalIP).IsPrivate() {
		return convergenceWait("waiting for installed guest release")
	}
	img := isolatedReleaseImage(rel.Payload)
	pod := surge.SurgePod{UID: compute.GatewayVMPodName(root.GatewayID, vm.ID), PodIP: vm.InternalIP, GatewayContainerRunning: true, Image: textField(img, "imageRepository") + ":" + textField(img, "imageTag")}
	h, err := d.surge.ReadPodHealth(ctx, pod, root.GatewayID)
	if err != nil {
		return err
	}
	if !validPrelaunch(root, pod, h, parkedMig) {
		return convergenceWait("waiting for installed guest release")
	}
	return nil
}

func vmReleaseRuntimeError(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription, now int64) error {
	const msg = "VM release waiting for an active owned runtime"
	if rt == nil || vm == nil || root.GatewayClass != "isolated" || value(rt.Runtime) != "gce-vm" {
		return errors.New(msg)
	}
	if vm.ID == "" || vm.Metadata["gateway-id"] != root.GatewayID || vm.Metadata["octogee-owner-uid"] != value(root.OwnerUID) || !rt.VMOwnedBy(value(root.OwnerUID), value(root.BuilderSlug)) {
		return errors.New(msg)
	}
	if recordedID := textField(rt.VM, "instanceId"); recordedID != "" && recordedID != vm.ID {
		return errors.New(msg)
	}
	if rt.Lifecycle == "failed" || rt.Lifecycle == "retired" || vmhealth.BootRecoveryBlocked(rt) {
		return errors.New(msg)
	}
	since := max(number(rt.VM["updatedAt"]), root.UpdatedAt, rt.CreatedAt)
	if since > 0 && now-since >= podConvergenceWaitEscalation.Milliseconds() {
		return errors.New(msg)
	}
	return convergenceWait(msg)
}

func (d *deploymentReconciler) convergeVMRelease(ctx context.Context, root platformstate.GatewayRoot, vm *compute.VmDescription) error {
	if d.chartFP == "" || d.chartFP == "unknown" || value(root.OwnerUID) == "" {
		return errors.New("VM release waiting for an active owned runtime")
	}
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	user, err := d.store.Users.Get(ctx, *root.OwnerUID)
	if err != nil {
		return err
	}
	now := d.now().UnixMilli()
	servingLease := leaseCurrent(root, user)
	var parkedMig string
	if !servingLease {
		var ok bool
		parkedMig, ok, err = parkedActivationTarget(ctx, d.store, root, user)
		if err != nil {
			return err
		}
		if !ok {
			if !eligibleVM(root, rt, vm) {
				return vmReleaseRuntimeError(root, rt, vm, now)
			}
			return convergenceWait("VM release waiting for current lease")
		}
	}
	validVM := func(live *platformstate.FleetRegistryRecord, obs *compute.VmDescription, ts int64) bool {
		if eligibleVM(root, live, obs) {
			return true
		}
		return parkedMig != "" && live != nil && live.Lifecycle == "serving" &&
			currentOwnerVMIdentity(root, live, obs) && vmhealth.UnavailableBootSample(live, ts)
	}
	if !validVM(rt, vm, now) {
		return vmReleaseRuntimeError(root, rt, vm, now)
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
	staged := vmBundleStagedAt(rt, opts, root, previous, rel, bridge, openshellCfg, now)
	bundle := previous
	held := false
	if !staged {
		if root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease &&
			!canConvergeOpenShellInPlace(root, previous, rel, bridge, openshellCfg, now) {
			return errors.New("VM release needs a new deployment intent")
		}
		bundle, err = d.renderVMRelease(ctx, root, rt, user, opts, bridge, previous)
		if err != nil {
			return err
		}
		if err = verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
			return err
		}
	} else {
		ready := !vmhealth.BootRecoveryBlocked(rt) && guestReady(root, rt, rel, bundle, now)
		if !ready && parkedMig != "" && heldGuest(root, rt, rel, bundle, now, parkedMig) {
			if err := d.verifyHeldGuestRelease(ctx, root, rel, vm, parkedMig); err != nil {
				return err
			}
			held = true
			ready = true
		}
		if !ready {
			renderedAt := number(bundle["renderedAt"])
			if parkedMig != "" && (now-number(rt.VMImages["observedAt"]) > 180000 || (renderedAt > 0 && now-renderedAt > 60000)) {
				if updater, ok := d.vm.(guestUpdater); ok {
					observed, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
					if err != nil {
						return err
					}
					desired, _ := adminapi.GuestImageRefs(rel.Payload)
					if desired != "" && surge.ImmutableImage(observed.Metadata["gateway-image"]) != desired {
						return updater.PublishGuestImage(ctx, *observed, id, *root.OwnerUID, desired)
					}
				}
			}
			return convergenceWait("waiting for installed guest release")
		}
	}
	observed, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
	if err != nil {
		return err
	}
	verifyAuthority := func(tx *platformstate.Store) (*platformstate.FleetRegistryRecord, *platformstate.PlatformUserRecord, error) {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		runtime, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		owner, err := tx.Users.Get(ctx, *root.OwnerUID)
		if err != nil {
			return nil, nil, err
		}
		_, currentRev, err := tx.Gateways.GetVMRuntime(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		liveRel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		if err != nil {
			return nil, nil, err
		}
		txNow := d.now().UnixMilli()
		authorityOK := false
		if parkedMig != "" {
			liveMig, ok, err := parkedActivationTarget(ctx, tx, root, owner)
			if err != nil {
				return nil, nil, err
			}
			authorityOK = ok && liveMig == parkedMig
		} else {
			assignment, err := tx.Gateways.GetAssignment(ctx, id, *root.OwnerUID)
			if err != nil {
				return nil, nil, err
			}
			authorityOK = leaseCurrent(root, owner) && assignment != nil && assignment.State == "serving" && assignment.Slug == *root.BuilderSlug
		}
		if current == nil || current.Revision != root.Revision || !validVM(runtime, observed, txNow) || !reflect.DeepEqual(runtime.VMInstance, rt.VMInstance) || !reflect.DeepEqual(runtime.VMSpec, rt.VMSpec) || !authorityOK || !reflect.DeepEqual(user.Home.HomeStorage, owner.Home.HomeStorage) || currentRev != revision || liveRel == nil || liveRel.PayloadHash != rel.PayloadHash || verifyPinnedBundle(root, bundle, liveRel, bridge) != nil {
			return nil, nil, errors.New("VM deployment superseded during convergence")
		}
		if staged {
			if held {
				if !heldGuest(root, runtime, rel, bundle, txNow, parkedMig) {
					return nil, nil, errors.New("guest health superseded")
				}
			} else if vmhealth.BootRecoveryBlocked(runtime) || !guestReady(root, runtime, rel, bundle, txNow) {
				return nil, nil, errors.New("guest health superseded")
			}
		}
		return runtime, owner, nil
	}
	if staged {
		if updater, ok := d.vm.(guestUpdater); ok {
			desired, _ := adminapi.GuestImageRefs(rel.Payload)
			if desired != "" && surge.ImmutableImage(observed.Metadata["gateway-image"]) != desired {
				if err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.publish-guest-image", ReadOnly: true}, func(tx *platformstate.Store) error {
					_, _, err := verifyAuthority(tx)
					return err
				}); err != nil {
					return err
				}
				return updater.PublishGuestImage(ctx, *observed, id, *root.OwnerUID, desired)
			}
		}
	}
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.publish-release"}, func(tx *platformstate.Store) error {
		runtime, owner, err := verifyAuthority(tx)
		if err != nil {
			return err
		}
		fence := &platformstate.FleetRegistryFence{Revision: runtime.Revision, HasVMInstID: true, VMInstanceID: &vm.ID}
		if staged {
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
	if err == nil && staged {
		d.notifyGatewayTransition(ctx, id)
	}
	return err
}
func guestReady(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease, bundle map[string]any, now int64) bool {
	at := number(bundle["renderedAt"])
	return at > 0 && at <= now && number(rt.VMImages["observedAt"]) >= at && number(rt.Heartbeat["lastHeartbeatAt"]) >= at && vmhealth.OpenShellConverged(rt, bundle, now) && adminapi.GuestRunsRelease(root, rt, rel.Payload, now)
}
