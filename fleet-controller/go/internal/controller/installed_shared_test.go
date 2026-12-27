package controller

import (
	"context"
	"os"
	"path/filepath"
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
		{"duplicate", drift}, {"labels", drift}, {"unreadable", unknown}, {"missing observation", unknown}, {"new chart", adminapi.SharedInstallationChartDrifted},
		{"new chart with values", adminapi.SharedInstallationChartDrifted},
		{"new chart changed values", unknown}, {"new chart unreadable values", unknown},
		{"new chart invalid target", unknown}, {"new chart missing digest", unknown},
		{"new chart missing revision", unknown}, {"new chart mismatched profile", unknown},
		{"new chart missing replicas", unknown}, {"new chart changed intent", unknown},
		{"new chart missing receipt", unknown}, {"new chart different runtime intent", unknown},
		{"new chart missing installed hash", unknown}, {"new chart malformed installed hash", unknown}, {"new chart unpinned edge", unknown},
		{"new chart no source", unknown}, {"new chart no live observation", unknown},
		{"new chart no rendered observation", unknown}, {"new chart invalid release hash", unknown},
		{"new chart live software mismatch", drift}, {"different intent", unknown},
		{"intentional previous release", unknown}, {"paused", unknown}, {"unavailable live read", unknown}, {"unpinned", unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running", LatestRelease: 1, LiveRelease: new(1), DesiredRelease: 1}
			payload := map[string]any{"imageTag": tag, "imageRepository": gateway, "gatewayEdgeImage": map[string]any{"imageTag": tag, "imageRepository": edge}, "openclawSourceSha": strings.Repeat("b", 40)}
			rel := platformstate.GatewayRelease{GatewayID: id, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
			runner := &observedInstallation{}
			cache := kube.NewFleetInformerCache(kube.NewClient(ns, nil), nil)
			d := deploymentReconciler{namespace: ns, runner: runner, cache: cache, chartFP: strings.Repeat("c", 64)}
			var values []byte
			if strings.HasSuffix(tc.name, " values") {
				file := filepath.Join(t.TempDir(), "values.yaml")
				d.env = map[string]string{"GATEWAY_VALUES_FILE": file}
				values = []byte("profile: shared")
				if tc.name != "new chart unreadable values" {
					data := values
					if tc.name == "new chart changed values" {
						data = []byte("profile: changed")
					}
					if err := os.WriteFile(file, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			opts, _, err := d.releaseOptions(ctx, root, &rel)
			if err != nil {
				t.Fatal(err)
			}
			intent := helm.SharedRuntimeIntentForValues(helm.SharedRuntimeInputs{
				GatewayClass: opts.GatewayClass, ImageTag: opts.ImageTag, GatewayEdgeImageTag: opts.GatewayEdgeImageTag,
				ChartFingerprint: opts.ChartFingerprint, DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint, ValuesFile: opts.ValuesFile,
			}, values, values != nil)
			runner.obs = &helm.SharedInstallationObservation{SoftwareMatches: new(true), ManifestDigest: strings.Repeat("f", 64), Instance: helm.HelmInstance{
				Replicas: opts.Replicas, ServiceAccountName: opts.ServiceAccountName, ImageProfile: opts.ImageProfile,
				GatewayID: id, GatewayClass: "shared", ChartFingerprint: d.chartFP, DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint,
				SharedRuntimeIntent: &helm.SharedRuntimeIntentReceipt{HelmRevision: 2, Fingerprint: intent}, Image: helm.ImageSpec{Repository: gateway, Tag: tag}, GatewayEdgeImage: &helm.GatewayEdgeImageSpec{ImageRepository: edge, ImageTag: tag}}}
			liveGateway := map[string]any{"name": "gateway", "image": gateway + ":" + tag}
			liveEdge := map[string]any{"name": "gateway-edge", "image": edge + ":" + tag}
			containers := []any{liveGateway, liveEdge}
			labels := map[string]any{"gateway-id": id, "gateway-class": "shared"}
			if strings.HasPrefix(tc.name, "new chart") {
				d.chartFP = strings.Repeat("d", 64)
			}
			switch tc.name {
			case "wrong live edge", "new chart live software mismatch":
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
			case "unreadable", "new chart no rendered observation":
				runner.obs.SoftwareMatches = nil
			case "missing observation":
				runner.obs = nil
			case "new chart":
				if confirmedSharedChartChange(opts, runner.obs) {
					t.Fatal("identical chart was classified as drift")
				}
				opts.ChartFingerprint = d.chartFP
				opts.Replicas = nil
				if confirmedSharedChartChange(opts, runner.obs) {
					t.Fatal("missing desired replicas were classified as drift")
				}
			case "new chart invalid target":
				d.chartFP = "unknown"
			case "new chart missing digest":
				runner.obs.ManifestDigest = ""
			case "new chart missing revision":
				runner.obs.Instance.SharedRuntimeIntent.HelmRevision = 0
			case "new chart mismatched profile":
				runner.obs.Instance.ImageProfile = "isolated"
			case "new chart missing replicas":
				runner.obs.Instance.Replicas = nil
			case "new chart missing receipt":
				runner.obs.Instance.SharedRuntimeIntent = nil
			case "new chart different runtime intent":
				runner.obs.Instance.SharedRuntimeIntent.Fingerprint = "v1:" + strings.Repeat("a", 64)
			case "new chart missing installed hash":
				runner.obs.Instance.ChartFingerprint = ""
			case "new chart malformed installed hash":
				runner.obs.Instance.ChartFingerprint = strings.Repeat("g", 64)
			case "new chart invalid release hash":
				rel.PayloadHash = "invalid"
			case "new chart unpinned edge":
				payload["gatewayEdgeImage"].(map[string]any)["imageTag"] = "abcdef0"
				rel.PayloadHash = helm.CanonicalFingerprint(payload)
			case "new chart no source":
				delete(payload, "openclawSourceSha")
				rel.PayloadHash = helm.CanonicalFingerprint(payload)
			case "different intent", "new chart changed intent":
				runner.obs.Instance.DeploymentIntentFingerprint = "other"
			case "intentional previous release":
				root.LatestRelease = 2
			case "paused":
				root.DesiredStatus = "paused"
			case "unavailable live read", "new chart no live observation":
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

func TestSharedOpenShellCanary(t *testing.T) {
	const id = "shared-a"
	tag := "abcdef0-oc2026.12.13@sha256:" + strings.Repeat("a", 64)
	root := platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", DesiredStatus: "running", DesiredRelease: 1}
	payload := map[string]any{"imageTag": tag, "imageRepository": "registry/octogee-gateway", "gatewayEdgeImage": map[string]any{"imageTag": tag, "imageRepository": "registry/gateway-edge"}}
	rel := platformstate.GatewayRelease{GatewayID: id, Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	d := deploymentReconciler{namespace: "test", env: map[string]string{}}
	options := func() helm.UpsertInstanceOpts {
		t.Helper()
		opts, _, err := d.releaseOptions(t.Context(), root, &rel)
		if err != nil {
			t.Fatal(err)
		}
		return opts
	}
	before := options()
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_ID"] = "shared-b"
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{"enabled":true,"gatewayEndpoint":"https://test.example:8080","image":"registry/sandbox","networkPolicy":{"port":8080,"egressCidrs":["10.0.0.1/32"]}}`
	if other := options(); other.SharedOpenShell != nil || other.DeploymentIntentFingerprint != before.DeploymentIntentFingerprint {
		t.Fatal("unselected gateway changed")
	}
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_ID"] = id
	selected := options()
	if selected.DeploymentIntentFingerprint == before.DeploymentIntentFingerprint {
		t.Fatal("staging must trigger convergence")
	}
	for _, command := range []string{"template", "upgrade"} {
		args, err := helm.BuildChartArgs(selected, "release", "5m", "", command)
		if err != nil || !strings.Contains(strings.Join(args, " "), "--set-json openshell.shared=") {
			t.Fatalf("missing %s settings: %v %v", command, args, err)
		}
	}
	delete(d.env, "OCTOGEE_SHARED_OPENSHELL_CANARY_JSON")
	if _, _, err := d.releaseOptions(t.Context(), root, &rel); err == nil {
		t.Fatal("missing canary configuration accepted")
	}
	delete(d.env, "OCTOGEE_SHARED_OPENSHELL_CANARY_ID")
	if options().DeploymentIntentFingerprint != before.DeploymentIntentFingerprint {
		t.Fatal("rollback did not restore intent")
	}
}
