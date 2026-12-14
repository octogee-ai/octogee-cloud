package controller

import (
	"context"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func (d *deploymentReconciler) installedSharedRelease(ctx context.Context, root platformstate.GatewayRoot, release platformstate.GatewayRelease) adminapi.SharedInstallationStatus {
	if d.runner == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != release.Release || root.LatestRelease != release.Release {
		return adminapi.SharedInstallationUnknown
	}
	opts, _, err := d.releaseOptions(ctx, root, &release)
	if err != nil {
		return adminapi.SharedInstallationUnknown
	}
	obs, err := d.runner.ReadSharedInstallation(ctx, d.namespace, root.GatewayID, true)
	if err != nil || obs == nil || obs.SoftwareMatches == nil {
		return adminapi.SharedInstallationUnknown
	}
	// The platform default can intentionally differ. Only compare an immutable
	// gateway and edge pair to this gateway's own live release.
	inst := obs.Instance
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
	}
	// An unavailable verification or different chart is not evidence of software drift.
	selection, matched, err := convergence.VerifyObservedSharedRelease(ctx, d.runner, root.GatewayID, opts, true, obs)
	if err == nil && matched && selection != nil && selection.Payload.ImageRepository == opts.ImageRepository && selection.Payload.ImageTag == opts.ImageTag {
		return adminapi.SharedInstallationVerified
	}
	return adminapi.SharedInstallationUnknown
}

func (d *deploymentReconciler) liveSharedSoftware(ctx context.Context, inst helm.HelmInstance) adminapi.SharedInstallationStatus {
	name := "octogee-gateway-" + inst.GatewayID
	var live kube.K8sObject
	if d.cache != nil && d.cache.NamespaceName() == d.namespace && d.cache.HasSynced() {
		for _, obj := range d.cache.ListGatewayDeployments(helm.ReleaseNameForGateway(inst.GatewayID)) {
			if obj.Metadata.Name == name && obj.Metadata.Namespace == d.namespace {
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
		path, err := kube.ResourcePath("apps/v1", "Deployment", d.namespace, name)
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
	if live.APIVersion != "apps/v1" || live.Kind != "Deployment" || live.Metadata.Name != name || live.Metadata.Namespace != d.namespace || live.Metadata.DeletionTimestamp != "" {
		return adminapi.SharedInstallationUnknown
	}
	if !helm.SharedDeploymentImagesMatch(live.Spec, inst) {
		return adminapi.SharedInstallationDrifted
	}
	return adminapi.SharedInstallationVerified
}
