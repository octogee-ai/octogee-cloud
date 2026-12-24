package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func (d *deploymentReconciler) readSharedInstallationAcrossNamespaces(ctx context.Context, gatewayID string) (*helm.SharedInstallationObservation, error) {
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		namespaces = []string{d.gatewayNS()}
	}
	var found *helm.SharedInstallationObservation
	foundNS := ""
	for _, ns := range namespaces {
		obs, err := d.runner.ReadSharedInstallation(ctx, ns, gatewayID, true)
		if err != nil {
			return nil, err
		}
		if obs == nil {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("shared gateway %s installed in multiple namespaces (%s and %s)", gatewayID, foundNS, ns)
		}
		if obs.Instance.Namespace == "" {
			obs.Instance.Namespace = ns
		}
		found = obs
		foundNS = ns
	}
	return found, nil
}

func (d *deploymentReconciler) installedSharedRelease(ctx context.Context, root platformstate.GatewayRoot, release platformstate.GatewayRelease) adminapi.SharedInstallationStatus {
	if d.runner == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != release.Release || root.LatestRelease != release.Release {
		return adminapi.SharedInstallationUnknown
	}
	obs, err := d.readSharedInstallationAcrossNamespaces(ctx, root.GatewayID)
	if err != nil || obs == nil || obs.SoftwareMatches == nil {
		return adminapi.SharedInstallationUnknown
	}
	inst := obs.Instance
	targetNS := d.targetNamespaceFor(&inst)
	opts, _, err := d.releaseOptionsInNamespace(ctx, root, &release, targetNS)
	if err != nil {
		return adminapi.SharedInstallationUnknown
	}
	// The platform default can intentionally differ. Only compare an immutable
	// gateway and edge pair to this gateway's own live release.
	if convergence.ResolveGatewayImageProfile(root) == "standard" && strings.Contains(opts.ImageTag, "@sha256:") && strings.Contains(opts.GatewayEdgeImageTag, "@sha256:") && hashPattern.MatchString(textField(release.Payload, "openclawSourceSha")) {
		if inst.GatewayID != root.GatewayID || inst.GatewayClass != "shared" || inst.SharedRuntimeIntent == nil {
			return adminapi.SharedInstallationUnknown
		}
		edge := inst.GatewayEdgeImage
		if !*obs.SoftwareMatches || edge == nil || inst.Image.Repository != opts.ImageRepository || inst.Image.Tag != opts.ImageTag || edge.ImageRepository != opts.GatewayEdgeImageRepository || edge.ImageTag != opts.GatewayEdgeImageTag {
			return adminapi.SharedInstallationDrifted
		}
		if status := d.liveSharedSoftware(ctx, inst); status != adminapi.SharedInstallationVerified {
			return status
		}
		if confirmedSharedChartChange(opts, obs) {
			return adminapi.SharedInstallationChartDrifted
		}
	}
	// An unavailable verification or different chart is not evidence of software drift.
	selection, matched, err := convergence.VerifyObservedSharedRelease(ctx, d.runner, root.GatewayID, opts, true, obs)
	if err == nil && matched && selection != nil && selection.Payload.ImageRepository == opts.ImageRepository && selection.Payload.ImageTag == opts.ImageTag {
		return adminapi.SharedInstallationVerified
	}
	return adminapi.SharedInstallationUnknown
}

// Only called after both the rendered and live Deployments match the pinned
// release. Reconstruct the old receipts with just the chart hash substituted.
// A changed values overlay or any other intent difference stays unknown.
func confirmedSharedChartChange(opts helm.UpsertInstanceOpts, obs *helm.SharedInstallationObservation) bool {
	if obs == nil || obs.SoftwareMatches == nil || !*obs.SoftwareMatches || opts.Replicas == nil {
		return false
	}
	inst := obs.Instance
	if inst.ChartFingerprint == opts.ChartFingerprint || !runtimeProof.MatchString(inst.ChartFingerprint) ||
		!runtimeProof.MatchString(opts.ChartFingerprint) || !runtimeProof.MatchString(obs.ManifestDigest) ||
		inst.SharedRuntimeIntent == nil || inst.SharedRuntimeIntent.HelmRevision < 1 ||
		inst.Replicas == nil || *inst.Replicas != *opts.Replicas ||
		inst.ServiceAccountName != opts.ServiceAccountName || inst.ImageProfile != opts.ImageProfile ||
		inst.Profile != opts.Profile || inst.SizingTier != opts.SizingTier {
		return false
	}
	opts.ChartFingerprint = inst.ChartFingerprint
	if convergence.GatewayDeploymentIntentFingerprint(opts) != inst.DeploymentIntentFingerprint {
		return false
	}
	var values []byte
	if opts.ValuesFile != "" {
		var err error
		values, err = os.ReadFile(opts.ValuesFile)
		if err != nil {
			return false
		}
	}
	intent := helm.SharedRuntimeIntentForValues(helm.SharedRuntimeInputs{
		GatewayClass: opts.GatewayClass, ImageTag: opts.ImageTag, GatewayEdgeImageTag: opts.GatewayEdgeImageTag,
		ChartFingerprint: inst.ChartFingerprint, DeploymentIntentFingerprint: inst.DeploymentIntentFingerprint,
		ValuesFile: opts.ValuesFile,
	}, values, opts.ValuesFile != "")
	return intent != "" && intent == inst.SharedRuntimeIntent.Fingerprint
}

func (d *deploymentReconciler) liveSharedSoftware(ctx context.Context, inst helm.HelmInstance) adminapi.SharedInstallationStatus {
	targetNS := d.targetNamespaceFor(&inst)
	name := "octogee-gateway-" + inst.GatewayID
	var live kube.K8sObject
	if d.cache != nil && d.cache.NamespaceName() == targetNS && d.cache.HasSynced() {
		for _, obj := range d.cache.ListGatewayDeployments(helm.ReleaseNameForGateway(inst.GatewayID)) {
			if obj.Metadata.Name == name && obj.Metadata.Namespace == targetNS {
				// DeploymentList items can omit TypeMeta. The informer's collection is
				// already scoped to apps/v1 Deployments in this namespace.
				live = obj
				if live.Kind == "" {
					live.Kind = "Deployment"
				}
				if live.APIVersion == "" {
					live.APIVersion = "apps/v1"
				}
				break
			}
		}
	} else if d.k8s != nil {
		path, err := kube.ResourcePath("apps/v1", "Deployment", targetNS, name)
		if err != nil {
			return adminapi.SharedInstallationUnknown
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err = d.k8s.Get(ctx, path, &live); err != nil {
			return adminapi.SharedInstallationUnknown
		}
	} else {
		return adminapi.SharedInstallationUnknown
	}
	if live.APIVersion != "apps/v1" || live.Kind != "Deployment" || live.Metadata.Name != name || live.Metadata.Namespace != targetNS || live.Metadata.DeletionTimestamp != "" {
		return adminapi.SharedInstallationUnknown
	}
	if !helm.SharedDeploymentImagesMatch(live.Spec, inst) {
		return adminapi.SharedInstallationDrifted
	}
	return adminapi.SharedInstallationVerified
}
