package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type observedInstallation struct {
	helm.Runner
	obs   *helm.SharedInstallationObservation
	reads int
}

func (r *observedInstallation) ReadSharedInstallation(context.Context, string, string, bool) (*helm.SharedInstallationObservation, error) {
	r.reads++
	return r.obs, nil
}
func (r *observedInstallation) MatchesDeployedManifest(_ context.Context, _ helm.UpsertInstanceOpts, revision int) (bool, error) {
	return revision == 2, nil
}

func TestInstalledSharedReleaseProof(t *testing.T) {
	const (
		id      = "shared-a"
		ns      = "test"
		gateway = "registry/octogee-gateway"
		edge    = "registry/gateway-edge"
		unknown = adminapi.SharedInstallationUnknown
		drift   = adminapi.SharedInstallationDrifted
		current = adminapi.SharedInstallationVerified
	)
	tag := "abcdef0-oc2026.12.13@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		want adminapi.SharedInstallationStatus
	}{
		{"match", current}, {"wrong live edge", drift}, {"wrong Helm edge", drift}, {"wrong live gateway", drift}, {"rendered mismatch", drift},
		{"duplicate", drift}, {"labels", drift}, {"unreadable", unknown}, {"missing observation", unknown}, {"new chart", unknown}, {"different intent", unknown},
		{"intentional previous release", unknown}, {"paused", unknown}, {"unavailable live read", unknown}, {"unpinned", unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running", LatestRelease: 1, LiveRelease: new(1), DesiredRelease: 1}
			payload := map[string]any{"imageTag": tag, "imageRepository": gateway, "gatewayEdgeImage": map[string]any{"imageTag": tag, "imageRepository": edge}, "openclawSourceSha": strings.Repeat("b", 40)}
			rel := platformstate.GatewayRelease{GatewayID: id, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
			runner := &observedInstallation{}
			cache := kube.NewFleetInformerCache(kube.NewClient(ns, nil), nil)
			d := deploymentReconciler{namespace: ns, runner: runner, cache: cache, chartFP: "deployed"}
			opts, _, err := d.releaseOptions(ctx, root, &rel)
			if err != nil {
				t.Fatal(err)
			}
			runner.obs = &helm.SharedInstallationObservation{SoftwareMatches: new(true), Instance: helm.HelmInstance{GatewayID: id, GatewayClass: "shared", ChartFingerprint: d.chartFP, DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint,
				SharedRuntimeIntent: &helm.SharedRuntimeIntentReceipt{HelmRevision: 2}, Image: helm.ImageSpec{Repository: gateway, Tag: tag}, GatewayEdgeImage: &helm.GatewayEdgeImageSpec{ImageRepository: edge, ImageTag: tag}}}
			liveGateway := map[string]any{"name": "gateway", "image": gateway + ":" + tag}
			liveEdge := map[string]any{"name": "gateway-edge", "image": edge + ":" + tag}
			containers := []any{liveGateway, liveEdge}
			labels := map[string]any{"gateway-id": id, "gateway-class": "shared"}
			switch tc.name {
			case "wrong live edge":
				liveEdge["image"] = "previous"
			case "wrong Helm edge":
				runner.obs.Instance.GatewayEdgeImage.ImageTag = "previous"
			case "wrong live gateway":
				liveGateway["image"] = "previous"
			case "rendered mismatch":
				runner.obs.SoftwareMatches = new(false)
			case "duplicate":
				containers = append(containers, liveEdge)
			case "labels":
				labels["gateway-id"] = "other"
			case "unreadable":
				runner.obs.SoftwareMatches = nil
			case "missing observation":
				runner.obs = nil
			case "new chart":
				d.chartFP = "new"
			case "different intent":
				runner.obs.Instance.DeploymentIntentFingerprint = "other"
			case "intentional previous release":
				root.LatestRelease = 2
			case "paused":
				root.DesiredStatus = "paused"
			case "unavailable live read":
				d.cache = nil
			case "unpinned":
				payload["imageTag"] = "abcdef0"
				rel.PayloadHash = helm.CanonicalFingerprint(payload)
				runner.obs.SoftwareMatches = new(false)
			}
			cache.ApplyWatchEvent("Deployment", kube.WatchEvent[kube.K8sObject]{Type: "ADDED", Object: kube.K8sObject{
				Metadata: kube.ObjectMeta{Name: "octogee-gateway-" + id, Namespace: ns, Labels: map[string]string{"app.kubernetes.io/instance": helm.ReleaseNameForGateway(id)}},
				Spec:     map[string]any{"template": map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{"containers": containers}}},
			}})
			if got := d.installedSharedRelease(ctx, root, rel); got != tc.want || runner.reads > 1 {
				t.Fatalf("status %v want %v, reads %d", got, tc.want, runner.reads)
			}
		})
	}
}
