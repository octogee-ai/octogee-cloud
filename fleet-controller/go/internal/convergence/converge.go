package convergence

import (
	"errors"
	"fmt"
	"sort"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type GatewayImage struct {
	ImageRepository string `json:"imageRepository"`
	ImageTag        string `json:"imageTag"`
}

type ReleasePayload struct {
	ImageRepository string                  `json:"imageRepository"`
	ImageTag        string                  `json:"imageTag"`
	ProfileImages   map[string]GatewayImage `json:"profileImages,omitempty"`
}

type ObservedHelmInstance struct {
	ImageRepository             string `json:"imageRepository,omitempty"`
	ImageTag                    string `json:"imageTag,omitempty"`
	Replicas                    *int   `json:"replicas,omitempty"`
	ChartFingerprint            string `json:"chartFingerprint,omitempty"`
	DeploymentIntentFingerprint string `json:"deploymentIntentFingerprint,omitempty"`
}

type RetirementUninstallPolicy interface {
	RequiresWorker(gw platformstate.GatewayRoot) bool
}

type ConvergenceActionKind string

const (
	ActionUninstall            ConvergenceActionKind = "uninstall"
	ActionHoldMissingRelease   ConvergenceActionKind = "hold-missing-release"
	ActionHoldUnreleasedChart  ConvergenceActionKind = "hold-unreleased-chart"
	ActionUpsert               ConvergenceActionKind = "upsert"
	ActionMarkRebuildInstalled ConvergenceActionKind = "mark-rebuild-installed"
	ActionMarkLive             ConvergenceActionKind = "mark-live"
	ActionSteady               ConvergenceActionKind = "steady"
)

type ConvergenceAction struct {
	Kind     ConvergenceActionKind `json:"kind"`
	Replicas int                   `json:"replicas,omitempty"`
	Error    string                `json:"error,omitempty"`
}

type GatewayConvergencePlanInput struct {
	Gateway                            platformstate.GatewayRoot
	SleepState                         string
	Artifact                           *ReleasePayload
	Helm                               *ObservedHelmInstance
	DesiredChartFingerprint            string
	DesiredDeploymentIntentFingerprint string
	NonReplicaIntentMatches            bool
	DeploymentReady                    bool
	RetirementPolicy                   RetirementUninstallPolicy
}

func FleetControllerMayMarkGatewayLive(gw *platformstate.GatewayRoot, desiredRelease int) bool {
	return gw != nil && gw.DesiredRelease == desiredRelease
}

func RequiresSurgeUserMigration(gw platformstate.GatewayRoot) bool {
	return (gw.DesiredStatus == "running" || gw.DesiredStatus == "draining") &&
		gw.LiveRelease != nil &&
		*gw.LiveRelease != gw.DesiredRelease
}

func GatewayReleaseAuthorizesChartDrift(gw platformstate.GatewayRoot) bool {
	return gw.LiveRelease == nil || *gw.LiveRelease != gw.DesiredRelease
}

func OrderGatewaysForConvergence(gateways []platformstate.GatewayRoot) []platformstate.GatewayRoot {
	out := make([]platformstate.GatewayRoot, len(gateways))
	copy(out, gateways)
	sort.Slice(out, func(i, j int) bool {
		return out[i].GatewayID < out[j].GatewayID
	})
	return out
}

func ResolveGatewayImageProfile(gw platformstate.GatewayRoot) string {
	if gw.ImageProfile != "" {
		return gw.ImageProfile
	}
	if gw.Profile != nil && *gw.Profile == "isolated" {
		return "isolated"
	}
	if gw.GatewayClass == "isolated" {
		return "isolated"
	}
	return "standard"
}

func GatewayImageIn(gw platformstate.GatewayRoot, artifact ReleasePayload) *GatewayImage {
	if ResolveGatewayImageProfile(gw) == "standard" {
		if artifact.ImageRepository == "" || artifact.ImageTag == "" {
			return nil
		}
		return &GatewayImage{
			ImageRepository: artifact.ImageRepository,
			ImageTag:        artifact.ImageTag,
		}
	}
	if len(artifact.ProfileImages) == 0 {
		return nil
	}
	if iso, ok := artifact.ProfileImages["isolated"]; ok && iso.ImageRepository != "" && iso.ImageTag != "" {
		return &iso
	}
	return nil
}

func GatewayImageFor(gw platformstate.GatewayRoot, artifact ReleasePayload) (GatewayImage, error) {
	img := GatewayImageIn(gw, artifact)
	if img == nil {
		return GatewayImage{}, fmt.Errorf("gateway %s release is missing immutable image reference", gw.GatewayID)
	}
	return *img, nil
}

func SupersedingGatewayImageTag(gw platformstate.GatewayRoot, desiredImage GatewayImage, pendingArtifact *ReleasePayload, observedImage *GatewayImage) string {
	if pendingArtifact == nil || gw.LatestRelease <= gw.DesiredRelease {
		return ""
	}
	pendingImg := GatewayImageIn(gw, *pendingArtifact)
	if pendingImg == nil {
		return ""
	}
	if pendingImg.ImageTag == desiredImage.ImageTag && pendingImg.ImageRepository == desiredImage.ImageRepository {
		return ""
	}
	if observedImage != nil && pendingImg.ImageTag == observedImage.ImageTag && pendingImg.ImageRepository == observedImage.ImageRepository {
		return ""
	}
	return pendingImg.ImageTag
}

func DesiredReplicas(gw platformstate.GatewayRoot, sleepState ...string) int {
	if gw.DesiredStatus == "paused" {
		return 0
	}
	if len(sleepState) > 0 && (sleepState[0] == platformstate.SleepStateSleeping || sleepState[0] == platformstate.SleepStateWaking) {
		return 0
	}
	return 1
}

func PlanGatewayConvergence(input GatewayConvergencePlanInput) (ConvergenceAction, error) {
	gw := input.Gateway
	if gw.DesiredStatus == "retired" {
		if input.Helm != nil && (input.RetirementPolicy == nil || !input.RetirementPolicy.RequiresWorker(gw)) {
			return ConvergenceAction{Kind: ActionUninstall}, nil
		}
		return ConvergenceAction{Kind: ActionSteady}, nil
	}
	// While a gateway is sleeping or waking, compute lifecycle is owned by the
	// sleep driver; never issue a Helm upsert that would fight scale-to-0 or restore.
	if input.SleepState == platformstate.SleepStateSleeping || input.SleepState == platformstate.SleepStateWaking {
		return ConvergenceAction{Kind: ActionSteady}, nil
	}
	if input.Artifact == nil {
		return ConvergenceAction{
			Kind:  ActionHoldMissingRelease,
			Error: fmt.Sprintf("gateway %s desired release %d has no readable payload", gw.GatewayID, gw.DesiredRelease),
		}, nil
	}
	replicas := DesiredReplicas(gw, input.SleepState)
	img, err := GatewayImageFor(gw, *input.Artifact)
	if err != nil {
		return ConvergenceAction{}, err
	}
	drifted := input.Helm == nil ||
		input.Helm.ImageTag != img.ImageTag ||
		input.Helm.ImageRepository != img.ImageRepository ||
		input.Helm.Replicas == nil ||
		*input.Helm.Replicas != replicas ||
		(input.DesiredDeploymentIntentFingerprint != "" && input.Helm.DeploymentIntentFingerprint != input.DesiredDeploymentIntentFingerprint)

	replicasOnlyIsolated := gw.GatewayClass == "isolated" &&
		input.Helm != nil &&
		input.Helm.ImageRepository == img.ImageRepository &&
		input.Helm.ImageTag == img.ImageTag &&
		input.Helm.Replicas != nil &&
		*input.Helm.Replicas != replicas &&
		input.NonReplicaIntentMatches
	if drifted {
		if !GatewayReleaseAuthorizesChartDrift(gw) &&
			!replicasOnlyIsolated &&
			input.Helm != nil &&
			input.Helm.ChartFingerprint != "" &&
			input.DesiredChartFingerprint != "" &&
			input.Helm.ChartFingerprint != input.DesiredChartFingerprint {
			return ConvergenceAction{
				Kind:  ActionHoldUnreleasedChart,
				Error: fmt.Sprintf("gateway %s deployment mutation waits for a journaled release before applying chart drift", gw.GatewayID),
			}, nil
		}
		return ConvergenceAction{Kind: ActionUpsert, Replicas: replicas}, nil
	}
	if (gw.LiveRelease == nil || *gw.LiveRelease != gw.DesiredRelease) && (gw.DesiredStatus == "paused" || input.DeploymentReady) {
		return ConvergenceAction{Kind: ActionMarkLive}, nil
	}
	return ConvergenceAction{Kind: ActionSteady}, nil
}

func GatewayDeploymentIntentFingerprint(opts helm.UpsertInstanceOpts) string {
	sa := opts.ServiceAccount
	if sa != nil {
		sa = kube.WithoutGatewayWorkloadIdentity(sa)
	}
	payload := map[string]any{
		"namespace":                  opts.Namespace,
		"gatewayId":                  opts.GatewayID,
		"imageRepository":            opts.ImageRepository,
		"imageTag":                   opts.ImageTag,
		"gatewayEdgeImageRepository": opts.GatewayEdgeImageRepository,
		"gatewayEdgeImageTag":        opts.GatewayEdgeImageTag,
		"serviceAccountName":         opts.ServiceAccountName,
		"chartPath":                  opts.ChartPath,
		"valuesFile":                 opts.ValuesFile,
		"chartFingerprint":           opts.ChartFingerprint,
		"profile":                    opts.Profile,
		"gatewayClass":               opts.GatewayClass,
		"imageProfile":               opts.ImageProfile,
		"sizingTier":                 opts.SizingTier,
		"replicas":                   opts.Replicas,
		"gcpProject":                 opts.GCPProject,
		"kmsKeyName":                 opts.KMSKeyName,
		"deploymentTargetId":         opts.DeploymentTargetID,
		"deploymentProjectId":        opts.DeploymentProjectID,
		"gatewayServiceAccount":      opts.GatewayServiceAccount,
		"rollStrategy":               opts.RollStrategy,
	}
	if opts.ControlPlaneNamespace != "" && opts.ControlPlaneNamespace != opts.Namespace {
		payload["controlPlaneNamespace"] = opts.ControlPlaneNamespace
	}
	for k, v := range payload {
		if v == "" {
			delete(payload, k)
		}
	}
	if sa != nil {
		payload["serviceAccount"] = sa
	}
	if opts.GatewayContainerSecurityContext != nil {
		payload["gatewayContainerSecurityContext"] = opts.GatewayContainerSecurityContext
	}
	if opts.UserAccess != nil {
		payload["builderAccess"] = opts.UserAccess
	}
	if opts.EphemeralHomeGiB != nil {
		payload["ephemeralHomeGiB"] = *opts.EphemeralHomeGiB
	}
	if opts.WarmPoolManaged {
		payload["warmPoolManaged"] = true
	}
	if opts.SharedOpenShell != nil {
		payload["sharedOpenShell"] = opts.SharedOpenShell
	}
	if opts.OpenShell != nil {
		payload["openshell"] = opts.OpenShell
	}
	return helm.CanonicalFingerprint(payload)
}

func DeploymentIntentFingerprintForComparison(desired helm.UpsertInstanceOpts, observedFingerprint string) string {
	if observedFingerprint == "" {
		return desired.DeploymentIntentFingerprint
	}
	if desired.DeploymentIntentFingerprint != "" && desired.DeploymentIntentFingerprint == GatewayDeploymentIntentFingerprint(desired) {
		return desired.DeploymentIntentFingerprint
	}
	return GatewayDeploymentIntentFingerprint(desired)
}

type InstanceDiff struct {
	Upserts []string
	Deletes []string
}

func DiffInstancesMap(desired, current map[string]helm.HelmInstance) InstanceDiff {
	var diff InstanceDiff
	for id, d := range desired {
		c, ok := current[id]
		if !ok || helm.CanonicalFingerprint(d) != helm.CanonicalFingerprint(c) {
			diff.Upserts = append(diff.Upserts, id)
		}
	}
	for id := range current {
		if _, ok := desired[id]; !ok {
			diff.Deletes = append(diff.Deletes, id)
		}
	}
	sort.Strings(diff.Upserts)
	sort.Strings(diff.Deletes)
	return diff
}

func IsImageRoll(desired, current helm.HelmInstance) bool {
	return desired.Image.Repository != current.Image.Repository || desired.Image.Tag != current.Image.Tag
}

func IsReplicasOnlyUpdate(desired, current helm.HelmInstance) bool {
	if IsImageRoll(desired, current) {
		return false
	}
	dCopy := desired
	cCopy := current
	dCopy.Replicas = nil
	cCopy.Replicas = nil
	if helm.CanonicalFingerprint(dCopy) != helm.CanonicalFingerprint(cCopy) {
		return false
	}
	dRep := 1
	if desired.Replicas != nil {
		dRep = *desired.Replicas
	}
	cRep := 1
	if current.Replicas != nil {
		cRep = *current.Replicas
	}
	return dRep != cRep
}

var ErrMissingReleasePayload = errors.New("gateway release payload is missing")
