package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func fleetURL(rt platformstate.FleetRegistryRecord, ns, port string) string {
	host := "octogee-gateway-" + rt.GatewayID + "." + ns + ".svc.cluster.local"
	if rt.Runtime != nil && *rt.Runtime == "gce-vm" && textField(rt.VM, "instanceName") != "" {
		if ip := net.ParseIP(textField(rt.VM, "internalIp")); ip != nil {
			host = ip.String()
		}
	}
	return "http://" + net.JoinHostPort(host, port)
}
func textField(m map[string]any, key string) string { v, _ := m[key].(string); return v }
func heartbeatReport(id, ns string, rec heartbeat.GatewayHeartbeatRecord) map[string]any {
	if rec.MountedCustomers == nil {
		rec.MountedCustomers = []string{}
	}
	raw, _ := json.Marshal(rec)
	var report map[string]any
	_ = json.Unmarshal(raw, &report)
	report["internalUrl"] = "http://octogee-gateway-" + id + "." + ns + ".svc.cluster.local:18789"
	return report
}
func sameHeartbeat(stored, next map[string]any, now int64) bool {
	at, ok := stored["lastHeartbeatAt"].(float64)
	if !ok || now < int64(at) || now-int64(at) >= 45000 {
		return false
	}
	for key, val := range next {
		v, ok := stored[key]
		if !ok || !reflect.DeepEqual(v, val) {
			return false
		}
	}
	return true
}

type deploymentReconciler struct {
	fleet                                       *fleetPool
	transcriptRead                              func(context.Context, transcriptScope, bool, func() error) error
	storeHandoff                                func(context.Context, migration.HandoffRequest, func(context.Context) error, storeHandoffMode) ([]migration.SourceAnchor, error)
	emit                                        func(string)
	apiEgress                                   func(context.Context) ([]string, error)
	openshellCleaner                            migration.OpenShellWorkspaceCleaner
	initializeSharedConfig                      func(context.Context, string, string, int64, int64) (string, error)
	registry                                    *registryAuthority
	releaseEnvironment                          string
	routesMu                                    sync.Mutex
	operationsMu                                sync.Mutex
	inFlightOps                                 map[string]struct{}
	routinesDir                                 string
	rehearsalLockWait                           time.Duration
	failedClosingSamples                        []adminapi.StalledOperationSample
	heldDrainSamples                            []adminapi.StalledOperationSample
	wakeOperations                              func()
	sharedPairMu                                sync.Mutex
	sharedPairCache                             map[string]sharedPairCacheEntry
	sharedPairOrder                             []string
	probeRunner                                 kube.CommandRunner
	mutatingGateways                            sync.Map
	k8s                                         *kube.Client
	surge                                       *surge.SurgeRuntimeClient
	sleepDriver                                 sleepdriver.SandboxSleepDriver
	vmSleep                                     vmSleepClient
	wakeGateway                                 func(ctx context.Context, gatewayID, reason string) error
	getSleepState                               func(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
	registerTurnKey                             func(ctx context.Context, gatewayID, expectedGatewayRevision, pubPEM, kid string) error
	inspectTurnState                            func(ctx context.Context, gatewayID string) (helm.TurnCapabilityGatewayState, error)
	vm                                          compute.VmClient
	runner                                      helm.Runner
	sharedSecrets                               *kube.SharedGatewaySecretsEnsurer
	namespace, gatewayNamespace, chart, chartFP string
	env                                         map[string]string
	beforeWrite                                 func(context.Context, platformstate.GatewayRoot) error
	record                                      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error
	cache                                       *kube.FleetInformerCache
	store                                       *platformstate.Store
	metrics                                     *adminapi.MetricsRegistry
	logger                                      *servicelogger.Logger
	now                                         func() time.Time
	reconcileConcurrency                        int
}

const defaultReconcileConcurrency = 8

func (d *deploymentReconciler) isWarmPoolManaged(root platformstate.GatewayRoot, ss *platformstate.GatewaySleepState) bool {
	if d.sleepDriver == nil || d.sleepDriver.Name() != sleepdriver.WarmPoolGCSDriverName {
		return false
	}
	if root.GatewayClass != "isolated" || value(root.SizingTier) != "s" {
		return false
	}
	if strings.HasPrefix(value(root.ServiceAccountName), sleepdriver.WarmSlotSAPrefix) {
		return true
	}
	if root.EphemeralWriter != nil {
		if podName, _ := root.EphemeralWriter["podName"].(string); strings.HasPrefix(strings.TrimSpace(podName), sleepdriver.WarmSlotPodPrefix) {
			return true
		}
	}
	return ss != nil && ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS
}

func (d *deploymentReconciler) deletePausedWarmPods(ctx context.Context, targetNS, gatewayID string, pods []kube.K8sObject) error {
	if d.k8s == nil {
		return errors.New("kubernetes client unavailable to delete paused warm-pool pod")
	}
	var errs []error
	for _, pod := range pods {
		if strings.TrimSpace(pod.Metadata.DeletionTimestamp) != "" {
			continue
		}
		if len(pod.Metadata.OwnerReferences) > 0 {
			continue
		}
		if pod.Metadata.Labels["gateway-id"] != gatewayID || pod.Metadata.Labels[sleepdriver.WarmPoolStateLabelKey] != "claimed" {
			continue
		}
		path, err := kube.ResourcePath("v1", "Pod", targetNS, pod.Metadata.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var deleteOpts any
		if uid := strings.TrimSpace(pod.Metadata.UID); uid != "" {
			deleteOpts = map[string]any{
				"apiVersion": "v1",
				"kind":       "DeleteOptions",
				"preconditions": map[string]any{
					"uid": uid,
				},
			}
		}
		if _, err := d.k8s.DeleteWithOptions(ctx, path, nil, deleteOpts); err != nil && !kube.IsNotFoundError(err) && !kube.IsConflictError(err) {
			errs = append(errs, fmt.Errorf("delete paused warm-pool pod %s/%s: %w", targetNS, pod.Metadata.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (d *deploymentReconciler) gatewayNS() string {
	if ns := strings.TrimSpace(d.gatewayNamespace); ns != "" {
		return ns
	}
	return d.namespace
}

func (d *deploymentReconciler) gatewayNamespaces() []string {
	gw := strings.TrimSpace(d.gatewayNS())
	ctrl := strings.TrimSpace(d.namespace)
	if gw == "" {
		if ctrl == "" {
			return nil
		}
		return []string{ctrl}
	}
	if ctrl == "" || ctrl == gw {
		return []string{gw}
	}
	return []string{gw, ctrl}
}

type gatewayNamespaceContextKey struct{}

func withGatewayNamespace(ctx context.Context, ns string) context.Context {
	if trimmed := strings.TrimSpace(ns); trimmed != "" {
		return context.WithValue(ctx, gatewayNamespaceContextKey{}, trimmed)
	}
	return ctx
}

func (d *deploymentReconciler) effectiveGatewayNS(ctx context.Context) string {
	if ctx != nil {
		if ns, ok := ctx.Value(gatewayNamespaceContextKey{}).(string); ok && ns != "" {
			return ns
		}
	}
	return d.gatewayNS()
}

func (d *deploymentReconciler) targetNamespaceFor(current *helm.HelmInstance) string {
	if current != nil {
		if ns := strings.TrimSpace(current.Namespace); ns != "" {
			return ns
		}
	}
	return d.gatewayNS()
}

func (d *deploymentReconciler) k8sForNamespace(ns string) *kube.Client {
	if d.k8s == nil {
		return nil
	}
	ns = strings.TrimSpace(ns)
	if ns == "" || ns == d.k8s.Namespace {
		return d.k8s
	}
	return kube.NewClient(ns, d.k8s.Transport)
}

func (d *deploymentReconciler) readDeployedInstances(ctx context.Context) (map[string]helm.HelmInstance, map[string]error, error) {
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		instances, err := d.runner.ReadDeployedInstances(ctx, d.gatewayNS())
		return instances, nil, err
	}
	merged := map[string]helm.HelmInstance{}
	conflicts := map[string]error{}
	for _, ns := range namespaces {
		instances, err := d.runner.ReadDeployedInstances(ctx, ns)
		if err != nil {
			return nil, nil, err
		}
		for id, inst := range instances {
			if conflictErr, conflicted := conflicts[id]; conflicted {
				conflicts[id] = fmt.Errorf("%w; also present in %s", conflictErr, ns)
				continue
			}
			if existing, exists := merged[id]; exists {
				delete(merged, id)
				conflicts[id] = fmt.Errorf("gateway %s exists in multiple namespaces (%s and %s)", id, existing.Namespace, ns)
				continue
			}
			if inst.Namespace == "" {
				inst.Namespace = ns
			}
			merged[id] = inst
		}
	}
	return merged, conflicts, nil
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func (d *deploymentReconciler) readSleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	if d.getSleepState != nil {
		return d.getSleepState(ctx, gatewayID)
	}
	if d.store == nil || d.store.SleepState == nil || d.store.Pool() == nil {
		return nil, nil
	}
	return d.store.SleepState.Get(ctx, gatewayID)
}

func (d *deploymentReconciler) isGatewaySleeping(ctx context.Context, gatewayID string) (bool, error) {
	ss, err := d.readSleepState(ctx, gatewayID)
	if err != nil || ss == nil {
		return false, err
	}
	return ss.SleepState == platformstate.SleepStateSleeping, nil
}

func (d *deploymentReconciler) releaseOptions(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, sleepState ...string) (helm.UpsertInstanceOpts, convergence.ReleasePayload, error) {
	return d.releaseOptionsInNamespace(ctx, root, rel, d.gatewayNS(), sleepState...)
}

func (d *deploymentReconciler) releaseOptionsInNamespace(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, targetNS string, sleepState ...string) (helm.UpsertInstanceOpts, convergence.ReleasePayload, error) {
	if rel == nil || rel.Release != root.DesiredRelease || rel.GatewayID != root.GatewayID || helm.CanonicalFingerprint(rel.Payload) != rel.PayloadHash {
		return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, errors.New("invalid release evidence")
	}
	var payload convergence.ReleasePayload
	b, err := json.Marshal(rel.Payload)
	if err != nil {
		return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
	}
	if err = json.Unmarshal(b, &payload); err != nil {
		return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
	}
	if p, ok := payload.ProfileImages["builder"]; ok && len(payload.ProfileImages) == 1 {
		payload.ProfileImages["isolated"] = p
	}
	img, err := convergence.GatewayImageFor(root, payload)
	if err != nil {
		return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
	}
	edge, _ := rel.Payload["gatewayEdgeImage"].(map[string]any)
	edgeRepo, edgeTag := textField(edge, "imageRepository"), textField(edge, "imageTag")
	if !imageTagPattern.MatchString(img.ImageTag) || !imageTagPattern.MatchString(edgeTag) || !strings.HasSuffix(payload.ImageRepository, "/octogee-gateway") || edgeRepo != strings.TrimSuffix(payload.ImageRepository, "/octogee-gateway")+"/gateway-edge" {
		return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, errors.New("invalid paired release images")
	}
	if strings.TrimSpace(targetNS) == "" {
		targetNS = d.gatewayNS()
	}
	replicas := convergence.DesiredReplicas(root, sleepState...)
	wait := false
	opts := helm.UpsertInstanceOpts{Namespace: targetNS, ControlPlaneNamespace: d.namespace, GatewayID: root.GatewayID, GatewayRootRevision: root.Revision, ImageRepository: img.ImageRepository, ImageTag: img.ImageTag, GatewayEdgeImageRepository: edgeRepo, GatewayEdgeImageTag: edgeTag, ServiceAccountName: helm.EffectiveGatewayServiceAccountName(root.GatewayID, value(root.ServiceAccountName)), GatewayContainerSecurityContext: root.GatewayContainerSecurityContext, UserAccess: root.BuilderAccess, ChartPath: d.chart, ValuesFile: d.env["GATEWAY_VALUES_FILE"], ChartFingerprint: d.chartFP, Profile: value(root.Profile), GatewayClass: root.GatewayClass, ImageProfile: convergence.ResolveGatewayImageProfile(root), SizingTier: value(root.SizingTier), Replicas: &replicas, GCPProject: value(root.GCPProject), KMSKeyName: d.env["OCTOGEE_KMS_KEY_NAME"], DeploymentTargetID: d.env["DEPLOYMENT_TARGET_ID"], DeploymentProjectID: d.env["GCP_PROJECT_ID"], GatewayServiceAccount: d.env["GATEWAY_SERVICE_ACCOUNT"], RollStrategy: "surge", WaitForReady: &wait}
	// A single stable ID scopes the canary across surge revisions. Keep its
	// settings out of the values file shared by all pods and Builder VMs.
	if root.GatewayClass == "shared" && root.GatewayID != "" && root.GatewayID == d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_ID"] {
		if err := json.Unmarshal([]byte(d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"]), &opts.SharedOpenShell); err != nil || opts.SharedOpenShell["enabled"] != true {
			return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, errors.New("invalid Shared OpenShell canary configuration")
		}
	}
	if root.GatewayClass == "isolated" {
		opts.RollStrategy = "recreate"
		if d.apiEgress != nil {
			cidrs, resolveErr := d.apiEgress(ctx)
			if len(cidrs) > 0 {
				opts.UserAccess = make(map[string]any, len(root.BuilderAccess)+1)
				maps.Copy(opts.UserAccess, root.BuilderAccess)
				opts.UserAccess["kubeApiServerEgressCidrs"] = cidrs
			} else {
				fallback := reflect.ValueOf(root.BuilderAccess["kubeApiServerEgressCidrs"])
				if fallback.Kind() != reflect.Slice || fallback.Len() == 0 {
					return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, errors.Join(fmt.Errorf("isolated gateway %s has no API-server egress CIDRs", root.GatewayID), resolveErr)
				}
			}
		}
	}
	if root.ServiceAccount != nil {
		var spec kube.GatewayServiceAccountSpec
		raw, err := json.Marshal(root.ServiceAccount)
		if err != nil {
			return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
		}
		if err := json.Unmarshal(raw, &spec); err != nil {
			return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
		}
		opts.ServiceAccount = kube.WithoutGatewayWorkloadIdentity(&spec)
	}
	if root.Allocation != nil {
		opts.EphemeralHomeGiB = root.Allocation.EphemeralHomeGiB
	}
	var sleepRec *platformstate.GatewaySleepState
	if d.sleepDriver != nil && d.sleepDriver.Name() == sleepdriver.WarmPoolGCSDriverName &&
		root.GatewayClass == "isolated" && value(root.SizingTier) == "s" &&
		!d.isWarmPoolManaged(root, nil) {
		sleepRec, err = d.readSleepState(ctx, root.GatewayID)
		if err != nil {
			return helm.UpsertInstanceOpts{}, convergence.ReleasePayload{}, err
		}
	}
	opts.WarmPoolManaged = d.isWarmPoolManaged(root, sleepRec)
	opts.DeploymentIntentFingerprint = convergence.GatewayDeploymentIntentFingerprint(opts)
	return opts, payload, nil
}
func (d *deploymentReconciler) reconcilePod(ctx context.Context, root platformstate.GatewayRoot, rel *platformstate.GatewayRelease, current *helm.HelmInstance, rt *platformstate.FleetRegistryRecord, ready bool, sleepState ...string) error {
	if root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus == "retired" {
		return nil
	}
	if root.DesiredStatus != "running" && root.DesiredStatus != "paused" && root.DesiredStatus != "draining" {
		return errors.New("invalid gateway desired status")
	}
	ss := ""
	if len(sleepState) > 0 {
		ss = sleepState[0]
	}
	if ss == platformstate.SleepStateSleeping || ss == platformstate.SleepStateWaking {
		return nil
	}
	targetNS := d.targetNamespaceFor(current)
	opts, payload, err := d.releaseOptionsInNamespace(ctx, root, rel, targetNS, ss)
	if err != nil {
		return err
	}
	edgeRepo, edgeTag := opts.GatewayEdgeImageRepository, opts.GatewayEdgeImageTag
	replicas := *opts.Replicas
	var observed *convergence.ObservedHelmInstance
	if current != nil {
		observed = &convergence.ObservedHelmInstance{ImageRepository: current.Image.Repository, ImageTag: current.Image.Tag, Replicas: current.Replicas, ChartFingerprint: current.ChartFingerprint, DeploymentIntentFingerprint: current.DeploymentIntentFingerprint}
		if current.GatewayEdgeImage != nil && (current.GatewayEdgeImage.ImageRepository != edgeRepo || current.GatewayEdgeImage.ImageTag != edgeTag) {
			observed.ImageTag = ""
		}
	}
	desiredFingerprint := opts.DeploymentIntentFingerprint
	nonReplicaIntentMatches := false
	if observed != nil && !convergence.GatewayReleaseAuthorizesChartDrift(root) && observed.ChartFingerprint != "" {
		comparison := opts
		comparison.ChartFingerprint = observed.ChartFingerprint
		desiredFingerprint = convergence.GatewayDeploymentIntentFingerprint(comparison)
		if observed.Replicas != nil && *observed.Replicas != replicas && observed.DeploymentIntentFingerprint != "" {
			sameReplicas := *observed.Replicas
			comparison.Replicas = &sameReplicas
			nonReplicaIntentMatches = observed.DeploymentIntentFingerprint == convergence.GatewayDeploymentIntentFingerprint(comparison)
		}
	}
	action, err := convergence.PlanGatewayConvergence(convergence.GatewayConvergencePlanInput{Gateway: root, SleepState: ss, Artifact: &payload, Helm: observed, DesiredChartFingerprint: d.chartFP, DesiredDeploymentIntentFingerprint: desiredFingerprint, NonReplicaIntentMatches: nonReplicaIntentMatches, DeploymentReady: ready})
	if err != nil {
		return err
	}
	if ready && root.GatewayClass == "shared" && d.store != nil && (action.Kind == convergence.ActionMarkLive || action.Kind == convergence.ActionSteady) {
		if err := d.activateShared(ctx, root); err != nil {
			return err
		}
	}
	switch action.Kind {
	case convergence.ActionHoldMissingRelease, convergence.ActionHoldUnreleasedChart:
		return errors.New(action.Error)
	case convergence.ActionUpsert:
		if root.GatewayClass == "isolated" && replicas > 0 && opts.EphemeralHomeGiB == nil && !opts.WarmPoolManaged {
			if err := d.ensurePodHomeInNamespace(ctx, root, targetNS); err != nil {
				return err
			}
		}
		running := observed != nil && (observed.Replicas == nil || *observed.Replicas > 0)
		if root.GatewayClass == "shared" && d.store != nil {
			if err := d.checkMoveWrite(ctx, root.GatewayID, root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && running); err != nil {
				return err
			}
		}
		if root.GatewayClass == "isolated" && d.store != nil {
			if err := d.checkMoveWrite(ctx, root.GatewayID, running && replicas > 0); err != nil {
				return err
			}
		}
		if err := d.beforeWrite(withGatewayNamespace(ctx, targetNS), root); err != nil {
			return err
		}
		if err := d.runner.UpsertInstance(ctx, opts); err != nil {
			return err
		}
		return d.record(ctx, root, opts, false)
	case convergence.ActionMarkLive:
		return d.record(ctx, root, opts, true)
	case convergence.ActionSteady:
		if !ready && replicas > 0 && root.GatewayClass == "isolated" {
			return d.admitHeldPod(ctx, root, rt, rel, opts)
		}
		if !ready && replicas > 0 && root.GatewayClass == "shared" {
			return d.sharedReadiness(withGatewayNamespace(ctx, targetNS), root, rel.Payload)
		}
		if ready && replicas > 0 && (rt == nil || rt.Lifecycle != "serving" || rt.Release != root.DesiredRelease) {
			return d.record(ctx, root, opts, true)
		}
		return nil
	default:
		return fmt.Errorf("no verified deployment action for %q", action.Kind)
	}
}
func (d *deploymentReconciler) checkWrite(ctx context.Context, root platformstate.GatewayRoot) error {
	current, err := d.store.Gateways.GetRoot(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	if current == nil || current.Revision != root.Revision || current.DesiredRelease != root.DesiredRelease {
		return errors.New("gateway changed during observation")
	}
	return ctx.Err()
}
func (d *deploymentReconciler) recordDeployment(ctx context.Context, root platformstate.GatewayRoot, opts helm.UpsertInstanceOpts, live bool) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.record-deployment"}, func(tx *platformstate.Store) error {
		id := root.GatewayID
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || !convergence.FleetControllerMayMarkGatewayLive(current, root.DesiredRelease) {
			return errors.New("superseded release")
		}
		now := d.now().UnixMilli()
		if live {
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": root.DesiredRelease}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
				return err
			}
		}
		available := 0
		lifecycle := "provisioning"
		if live && root.DesiredStatus != "paused" {
			available = 1
			lifecycle = "serving"
		}
		spec := map[string]any{"namespace": opts.Namespace, "releaseName": helm.ReleaseNameForGateway(id), "deploymentName": "octogee-gateway-" + id, "gatewayServiceName": "octogee-gateway-" + id, "gatewayEdgeServiceName": "gateway-edge-" + id, "serviceAccountName": opts.ServiceAccountName, "imageRepository": opts.ImageRepository, "imageTag": opts.ImageTag, "replicas": *opts.Replicas, "availableReplicas": available, "lastAppliedAt": now}
		base := initialRegistry(id, now)
		base["release"], base["lifecycle"], base["helm"], base["runtime"] = root.DesiredRelease, lifecycle, spec, "cluster"
		patch := map[string]any{"release": root.DesiredRelease, "helm": spec}
		if live && root.DesiredStatus != "paused" {
			patch["lifecycle"] = lifecycle
		}
		return tx.FleetRegistry.Upsert(ctx, id, base, patch)
	})
}
func podReady(id string, pod kube.K8sObject, release map[string]any) bool {
	observed, err := observeSurgePods(id, []kube.K8sObject{pod})
	if err != nil || !observed[0].Ready {
		return false
	}
	edge, _ := release["gatewayEdgeImage"].(map[string]any)
	return observed[0].Image == textField(release, "imageRepository")+":"+textField(release, "imageTag") &&
		observed[0].EdgeImage == textField(edge, "imageRepository")+":"+textField(edge, "imageTag")
}
func (d *deploymentReconciler) modelKeyEnsurer() (*kube.ModelKeySecretEnsurer, error) {
	source, err := d.credentialStore()
	if err != nil {
		return nil, err
	}
	return &kube.ModelKeySecretEnsurer{
		Client: d.k8s, Source: source,
		IssueURL: d.env["GATEWAY_MODEL_KEY_ISSUER_URL"], RevokeURL: d.env["GATEWAY_MODEL_KEY_REVOKE_URL"],
		Bearer: d.env["GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN"],
		HTTP:   &http.Client{Timeout: parsePositiveDurationMs(d.env, "GATEWAY_MODEL_KEY_ISSUER_TIMEOUT_MS", 10*time.Second), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (d *deploymentReconciler) syncSharedGatewaySecrets(ctx context.Context) error {
	if d.sharedSecrets == nil || d.namespace == "" || d.gatewayNS() == "" || d.namespace == d.gatewayNS() {
		return nil
	}
	return d.sharedSecrets.EnsureSharedGatewaySecrets(ctx, d.namespace, d.gatewayNS())
}

type convergenceWaitError struct{ err error }

func (e convergenceWaitError) Error() string { return e.err.Error() }
func (e convergenceWaitError) Unwrap() error { return e.err }

func convergenceWait(msg string) error {
	return convergenceWaitError{err: errors.New(msg)}
}

func convergenceWaitf(format string, args ...any) error {
	return convergenceWaitError{err: fmt.Errorf(format, args...)}
}

func isConvergenceWaitError(err error) bool {
	var waitErr convergenceWaitError
	return errors.As(err, &waitErr) || errors.Is(err, errDependencyWait)
}

func recordGatewayConvergenceError(logger *servicelogger.Logger, failedIDs *[]string, id, stage string, err error) {
	*failedIDs = append(*failedIDs, id)
	fields := servicelogger.Fields{"gatewayId": id, "stage": stage, "error": err.Error()}
	if isConvergenceWaitError(err) {
		logger.Debug("gateway convergence waiting", fields)
		return
	}
	logger.Warn("gateway convergence failed", fields)
}

func forEachRootBounded(ctx context.Context, ordered []platformstate.GatewayRoot, concurrency int, fn func(platformstate.GatewayRoot)) error {
	if concurrency <= 0 {
		concurrency = defaultReconcileConcurrency
	}
	if len(ordered) > 0 && concurrency > len(ordered) {
		concurrency = len(ordered)
	}
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
rootLoop:
	for _, root := range ordered {
		if err := ctx.Err(); err != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break rootLoop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(r platformstate.GatewayRoot) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(r)
		}(root)
	}
	wg.Wait()
	return ctx.Err()
}

func (d *deploymentReconciler) tick(ctx context.Context, pending pendingReleases, metrics *adminapi.MetricsRegistry, logger *servicelogger.Logger) error {
	if d.cache == nil {
		return errors.New("gateway convergence needs Kubernetes observation")
	}
	if err := d.cache.SyncOnce(ctx); err != nil {
		clear(pending)
		return err
	}
	var errs []error
	if err := d.syncSharedGatewaySecrets(ctx); err != nil {
		errs = append(errs, fmt.Errorf("shared gateway secrets: %w", err))
	}
	roots, err := d.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
	if err != nil {
		return err
	}
	current, conflicts, err := d.readDeployedInstances(ctx)
	if err != nil {
		return err
	}
	var keys *kube.ModelKeySecretEnsurer
	if d.env["SECRET_STORE_BACKEND"] != "" || d.env["GATEWAY_MODEL_KEY_ISSUER_URL"] != "" {
		keys, err = d.modelKeyEnsurer()
		if err != nil {
			return err
		}
	}
	// Per-gateway waits and failures must not stop the fleet sweep clock.
	// Bound-parallelize convergence so fast cluster "s" roots never block behind
	// slow GCE VM operations.
	ordered := convergence.OrderGatewaysForConvergence(roots)
	sort.SliceStable(ordered, func(i, j int) bool {
		iFast := ordered[i].GatewayClass == "isolated" && value(ordered[i].SizingTier) == "s"
		jFast := ordered[j].GatewayClass == "isolated" && value(ordered[j].SizingTier) == "s"
		return iFast && !jFast
	})

	var failedMu sync.Mutex
	failedIDs := []string{}
	report := func(id, stage string, e error) {
		failedMu.Lock()
		defer failedMu.Unlock()
		recordGatewayConvergenceError(logger, &failedIDs, id, stage, e)
	}

	var pendingMu sync.Mutex
	if err := forEachRootBounded(ctx, ordered, d.reconcileConcurrency, func(r platformstate.GatewayRoot) {
		localCurrent := make(map[string]helm.HelmInstance, 1)
		if inst, ok := current[r.GatewayID]; ok {
			localCurrent[r.GatewayID] = inst
		}
		localPending := make(pendingReleases, 1)
		pendingMu.Lock()
		if pr, ok := pending[r.GatewayID]; ok {
			localPending[r.GatewayID] = pr
		}
		pendingMu.Unlock()

		stage, rErr := d.convergeRoot(ctx, r, localCurrent, conflicts, localPending, keys)

		pendingMu.Lock()
		if pr, ok := localPending[r.GatewayID]; ok {
			pending[r.GatewayID] = pr
		} else {
			delete(pending, r.GatewayID)
		}
		pendingMu.Unlock()

		if rErr != nil {
			report(r.GatewayID, stage, rErr)
		}
	}); err != nil {
		return err
	}
	sort.Strings(failedIDs)
	metrics.RecordGatewayFailures(failedIDs)
	if err := d.syncEdgeIngress(ctx); err != nil {
		errs = append(errs, fmt.Errorf("fleet ingress: %w", err))
	}
	if err := d.publishVMRoutes(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// A retirement can be admitted after the final database fence but before
// Helm or the provider returns. Serialize those external effects within the
// leader. Never wait behind another loop: poll again with fresh observations.
func (d *deploymentReconciler) tryGatewayMutation(id string) func() {
	if _, busy := d.mutatingGateways.LoadOrStore(id, struct{}{}); busy {
		return nil
	}
	return func() { d.mutatingGateways.Delete(id) }
}

func (d *deploymentReconciler) readHelmReleaseForNamespace(ctx context.Context, targetNS, releaseName string) (*kube.DecodedHelmRelease, bool, error) {
	if d.cache != nil && d.cache.NamespaceName() == targetNS {
		return d.cache.ReadHelmRelease(releaseName)
	}
	if d.k8s == nil {
		return nil, false, errors.New("helm release observation unavailable for namespace " + targetNS)
	}
	return d.k8s.ReadHelmReleaseInNamespace(ctx, targetNS, releaseName)
}

func (d *deploymentReconciler) convergeRoot(ctx context.Context, root platformstate.GatewayRoot, current map[string]helm.HelmInstance, conflicts map[string]error, pending pendingReleases, keys *kube.ModelKeySecretEnsurer) (string, error) {
	if conflictErr := conflicts[root.GatewayID]; conflictErr != nil {
		delete(pending, root.GatewayID)
		return "helm-observation", conflictErr
	}
	var currentInst *helm.HelmInstance
	if inst, ok := current[root.GatewayID]; ok {
		currentInst = &inst
	}
	targetNS := d.targetNamespaceFor(currentInst)
	release, _, err := d.readHelmReleaseForNamespace(ctx, targetNS, helm.ReleaseNameForGateway(root.GatewayID))
	if err != nil {
		delete(pending, root.GatewayID)
		return "helm-observation", err
	}
	return d.convergeGateway(ctx, root, current, release, pending, keys)
}

func (d *deploymentReconciler) convergeGateway(ctx context.Context, root platformstate.GatewayRoot, current map[string]helm.HelmInstance, release *kube.DecodedHelmRelease, pending pendingReleases, keys *kube.ModelKeySecretEnsurer) (string, error) {
	id := root.GatewayID
	if root.DesiredStatus == "retired" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		delete(pending, id)
		return "", nil
	}
	releaseMutation := d.tryGatewayMutation(id)
	if releaseMutation == nil {
		return "", nil
	}
	defer releaseMutation()
	if err := ctx.Err(); err != nil {
		return "gateway", err
	}
	var currentInst *helm.HelmInstance
	if inst, ok := current[id]; ok {
		currentInst = &inst
	}
	targetNS := d.targetNamespaceFor(currentInst)
	if hold, err := d.holdPendingInNamespace(ctx, root, targetNS, release, pending); hold {
		return "pending-helm", err
	}
	if inst, ok := current[id]; ok && release != nil && release.Status == "failed" {
		inst.Image.Tag = ""
		current[id] = inst
	}
	if keys != nil {
		if _, err := keys.Sync(ctx, targetNS, id, value(root.OwnerUID), root.GatewayClass == "isolated", func() error { return d.checkWrite(ctx, root) }); err != nil {
			return "model-projection", err
		}
	}
	return "gateway", d.reconcile(ctx, root, current)
}

func (d *deploymentReconciler) observeReconcilePods(ctx context.Context, targetNS, id string) ([]kube.K8sObject, error) {
	if d.cache != nil && d.cache.NamespaceName() == targetNS {
		return d.cache.ListGatewayPods(id), nil
	}
	if d.k8s == nil {
		return nil, errors.New("gateway pod observation unavailable for namespace " + targetNS)
	}
	list, err := d.k8s.ListResources(ctx, "v1", "Pod", targetNS, "app=octogee-gateway,gateway-id="+id)
	if err != nil {
		return nil, err
	}
	if list == nil || list.Items == nil || list.Metadata.Continue != "" {
		return nil, errors.New("incomplete gateway pod observation")
	}
	return list.Items, nil
}

func deploymentReplicas(dep kube.K8sObject) (desired int, available int, ready bool) {
	desired = 1
	if dep.Spec["replicas"] != nil {
		desired = int(number(dep.Spec["replicas"]))
	}
	available = int(number(dep.Status["availableReplicas"]))
	ready = available >= desired && desired > 0
	return desired, available, ready
}

func (d *deploymentReconciler) readDeploymentReplicasForNamespace(ctx context.Context, targetNS, name string) (desired int, available int, ready bool, ok bool, err error) {
	if d.cache != nil && d.cache.NamespaceName() == targetNS {
		desired, available, ready, ok = d.cache.ReadDeploymentReplicas(name)
		return desired, available, ready, ok, nil
	}
	if d.k8s == nil {
		return 0, 0, false, false, errors.New("deployment observation unavailable for namespace " + targetNS)
	}
	path, err := kube.ResourcePath("apps/v1", "Deployment", targetNS, name)
	if err != nil {
		return 0, 0, false, false, err
	}
	var dep kube.K8sObject
	found, err := d.k8s.Get(ctx, path, &dep)
	if err != nil || !found {
		return 0, 0, false, false, err
	}
	desired, available, ready = deploymentReplicas(dep)
	return desired, available, ready, true, nil
}

func (d *deploymentReconciler) reconcile(ctx context.Context, root platformstate.GatewayRoot, current map[string]helm.HelmInstance) error {
	id := root.GatewayID
	var observed *helm.HelmInstance
	installed := false
	if item, ok := current[id]; ok {
		observed = &item
		installed = true
	}
	targetNS := d.targetNamespaceFor(observed)
	pods, err := d.observeReconcilePods(ctx, targetNS, id)
	if err != nil {
		return err
	}
	rt, err := d.stampRuntime(ctx, root, installed || len(pods) > 0)
	if err != nil {
		return err
	}
	if rt == nil || rt.Runtime == nil {
		return errors.New("gateway runtime stamp lost")
	}
	if *rt.Runtime == "gce-vm" {
		return d.observeVM(ctx, root, rt)
	}
	ss, err := d.readSleepState(ctx, id)
	if err != nil {
		return err
	}
	sleepState := ""
	if ss != nil {
		sleepState = ss.SleepState
	}
	// Pause reconciliation must not remove the only home while a warm
	// preparation is waiting for archive verification or a live resume.
	if sleepState == platformstate.SleepStateSleepingPrep && ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS {
		return nil
	}
	if sleepState == platformstate.SleepStateSleeping || sleepState == platformstate.SleepStateWaking {
		// Invalidate stale snapshot defensively if desired_release rolled past snapshot_release,
		// except for warm-pool-gcs whose /home/node tar.zst archives are compatible across releases.
		isWarmPoolGCS := ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS
		if !isWarmPoolGCS && ss.SnapshotRelease != nil && int64(root.DesiredRelease) != *ss.SnapshotRelease && d.store != nil && d.store.SleepState != nil {
			_ = d.store.SleepState.InvalidateSnapshot(ctx, id, platformstate.WakeModeColdUpgrade, d.now().UnixMilli())
		}
		return nil
	}
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	if rel == nil {
		return convergence.ErrMissingReleasePayload
	}
	if err := d.recordClusterObservation(withGatewayNamespace(ctx, targetNS), rt, pods); err != nil {
		return err
	}
	if root.EphemeralWriter != nil && *rt.Runtime == "cluster" {
		gce, _ := d.vm.(writerCompute)
		nextRoot, proceed, observeErr := observeAndReloadWriter(ctx, root, pods, d.now().UnixMilli(), d.env["GATEWAY_COMPUTE_PROJECT_ID"], d.k8sForNamespace(targetNS), gce, d.store.Gateways, d.store.Gateways.GetRoot, sleepState)
		if observeErr != nil {
			if !proceed {
				return observeErr
			}
			if d.emit != nil {
				d.emit("[kubernetes-observation] unable to verify ephemeral writer for " + id)
			}
		}
		if !proceed {
			return nil
		}
		root = nextRoot
	}
	if held, err := d.holdDrainingRepair(ctx, root, rel); held || err != nil {
		return err
	}
	warmManaged := d.isWarmPoolManaged(root, ss)
	var desired, available int
	var ready, ok bool
	if !warmManaged {
		desired, available, ready, ok, err = d.readDeploymentReplicasForNamespace(ctx, targetNS, "octogee-gateway-"+id)
		if err != nil {
			return err
		}
	}
	if root.DesiredStatus == "paused" && warmManaged && len(pods) > 0 {
		if err := d.deletePausedWarmPods(ctx, targetNS, id, pods); err != nil {
			return err
		}
		return convergenceWait("waiting for paused warm-pool pod to drain")
	}
	if root.DesiredStatus == "paused" && observed != nil && observed.Replicas != nil && *observed.Replicas == 0 {
		if warmManaged {
			if len(pods) != 0 {
				return convergenceWait("waiting for paused warm-pool pod to drain")
			}
		} else if !ok || desired != 0 || available != 0 || len(pods) != 0 {
			return convergenceWait("waiting for paused deployment to drain")
		}
	}
	proof := rel.Payload
	if convergence.ResolveGatewayImageProfile(root) == "isolated" {
		if p, ok := proof["profileImages"].(map[string]any); ok {
			iso, ok := p["isolated"].(map[string]any)
			if !ok {
				iso, ok = p["builder"].(map[string]any)
			}
			if ok {
				proof = map[string]any{"imageRepository": iso["imageRepository"], "imageTag": iso["imageTag"], "gatewayEdgeImage": rel.Payload["gatewayEdgeImage"]}
			}
		}
	}
	if warmManaged {
		ready = len(pods) == 1 && podReady(id, pods[0], proof)
	} else {
		ready = ready && ok && len(pods) == 1 && podReady(id, pods[0], proof)
	}
	return d.reconcilePod(ctx, root, rel, observed, rt, ready, sleepState)
}

func (d *deploymentReconciler) recordClusterObservation(ctx context.Context, rt *platformstate.FleetRegistryRecord, pods []kube.K8sObject) error {
	if rt == nil || value(rt.Runtime) == "gce-vm" {
		return nil
	}
	status := "missing"
	ready := 0

	for _, pod := range pods {

		if podConditionReady(pod) {
			ready++
		}
	}
	if len(pods) > 0 {
		status = "not-ready"
	}
	if ready > 0 {
		status = "ready"
	}
	targetNS := d.effectiveGatewayNS(ctx)
	diag := kube.GatewayPodDiagnostics{}
	if d.cache != nil && d.cache.NamespaceName() == targetNS {
		snapshot, ok := d.cache.ReadGatewayPodDiagnostics(rt.GatewayID)
		if !ok {
			return nil
		}
		diag = *snapshot
	} else {
		diag = d.podDiagnosticsOutsideCache(ctx, targetNS, rt.GatewayID, pods)
	}
	return d.recordPodPlacements(ctx, rt, status, ready, diag)
}

func (d *deploymentReconciler) podDiagnosticsOutsideCache(ctx context.Context, ns, id string, pods []kube.K8sObject) kube.GatewayPodDiagnostics {
	var replicaSets []kube.K8sObject
	listed := false
	if d.k8s != nil {
		list, err := d.k8s.ListResources(ctx, "apps/v1", "ReplicaSet", ns, "app=octogee-gateway,gateway-id="+id)
		if err == nil && list != nil && list.Metadata.Continue == "" {
			replicaSets, listed = list.Items, true
		}
	}
	diag := kube.BuildGatewayPodDiagnostics(pods, replicaSets, nil, d.now().UnixMilli())
	if !listed {
		diag.ReplicaSets = nil
	}
	return diag
}

func (d *deploymentReconciler) recordPodPlacements(ctx context.Context, rt *platformstate.FleetRegistryRecord, status string, ready int, diag kube.GatewayPodDiagnostics) error {
	prev := rt.Kubernetes
	now := d.now().UnixMilli()
	at := number(prev["observedAt"])
	var previous []kube.GatewayPodPlacement
	var history *kube.GatewayPodReplacements
	if data, err := json.Marshal(prev["pods"]); err == nil && json.Unmarshal(data, &previous) != nil {
		previous = nil
	}
	if data, err := json.Marshal(rt.PodReplacements); err == nil && json.Unmarshal(data, &history) != nil {
		history = nil
	}
	placements, next, losses := kube.NewPodReplacementTracker(0).Reconcile(previous, history, diag, now)
	if reflect.DeepEqual(placements, previous) && reflect.DeepEqual(history, next) && prev["status"] == status && number(prev["readyPods"]) == int64(ready) && number(prev["totalPods"]) == int64(diag.TotalPods) && at <= now && now-at < 120000 {
		return nil
	}
	observation := map[string]any{"status": status, "readyPods": ready, "totalPods": diag.TotalPods, "observedAt": now}
	if placements != nil {
		observation["pods"] = placements
	}
	patch := map[string]any{"kubernetes": observation}
	if next != nil && !reflect.DeepEqual(history, next) {
		patch["podReplacements"] = next
	}
	if err := d.store.FleetRegistry.Patch(ctx, rt.GatewayID, patch, &platformstate.FleetRegistryFence{Revision: rt.Revision}); err != nil {
		return err
	}
	if d.emit != nil {
		eventNS := d.effectiveGatewayNS(ctx)
		for _, lost := range losses {
			raw, _ := json.Marshal(map[string]any{"schema": "octogee.gateway-pod-replacement.v1", "recordType": "gateway_pod_replacement", "gatewayId": rt.GatewayID, "observedAt": time.UnixMilli(now).UTC().Format(time.RFC3339Nano), "namespace": eventNS, "podName": lost.Name, "vacatedPodUid": lost.UID, "replicaSetUid": value(lost.ReplicaSetUID), "nodeName": valueOr(value(lost.NodeName), "unknown"), "instanceId": valueOr(value(lost.InstanceID), "unknown"), "nodePool": valueOr(value(lost.NodePool), "unknown"), "total": next.Total})
			d.emit(string(raw))
		}
	}
	return nil
}
