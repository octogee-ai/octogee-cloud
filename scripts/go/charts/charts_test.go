package charts

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

const namespace = "octogee-local"

var (
	digest        = "sha256:" + strings.Repeat("0", 64)
	umbrellaChart string
	kindValues    string
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "umbrella-chart-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	pack := exec.Command(filepath.Join(charttest.Root(), "scripts/package-umbrella-chart.sh"), "--output-dir", dir)
	pack.Stderr = os.Stderr
	archive, err := pack.Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "package the umbrella chart:", err)
		return 1
	}
	umbrellaChart = strings.TrimSpace(string(archive))
	values, err := os.ReadFile(filepath.Join(charttest.Root(), "scripts/ops/kind/values.yaml"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	kindValues = string(values)
	return m.Run()
}

type set = map[string]string

func merge(sets ...set) set {
	out := set{}
	for _, values := range sets {
		for key, value := range values {
			out[key] = value
		}
	}
	return out
}

func image(path string) set {
	name := path[strings.LastIndex(path, ".")+1:]
	return set{path + ".image.repository": "registry.example/" + name, path + ".image.tag": "aaaaaaa", path + ".image.digest": digest}
}

var installation = merge(
	image("octogee-api"), image("glm-controller"), image("gateway-edge.router"), image("mattermostCallbackRouter"), image("llmBroker"),
	set{
		"glm-controller.platformRelease.sourceSha":                  strings.Repeat("a", 40),
		"glm-controller.platformRelease.gatewayImageRepository":     "registry.example/octogee-gateway",
		"glm-controller.platformRelease.gatewayImageTag":            "aaaaaaa@" + digest,
		"glm-controller.platformRelease.gatewayEdgeImageRepository": "registry.example/gateway-edge",
		"glm-controller.platformRelease.gatewayEdgeImageTag":        "aaaaaaa@" + digest,
		"glm-controller.platformRelease.builderImageTag":            "aaaaaaa-oc2026.7.2@" + digest,
	},
)

var (
	vms = set{
		"global.computer.enabled":             "true",
		"global.computer.cidr":                "10.8.0.0/16",
		"global.computer.projectId":           "example",
		"global.computer.serviceAccountEmail": "vm@example.iam.gserviceaccount.com",
		"global.computer.kubernetesApiHost":   "10.0.0.1",
		"global.computer.vmSpec.machineType":  "n2-standard-2",
		"global.computer.bridge.image.tag":    "aaaaaaa",
		"global.computer.bridge.image.digest": digest,
	}
	provisioning = merge(image("provisioningService"), set{"provisioningService.enabled": "true"})
	npmCache     = merge(image("npmCacheProxy"), set{
		"npmCacheProxy.enabled":             "true",
		"npmCacheProxy.gcpServiceAccount":   "npm-cache@example.iam.gserviceaccount.com",
		"npmCacheProxy.upstreamRegistryUrl": "https://us-npm.pkg.dev/example-project/npm/",
	})
	cloudSQL = set{
		"cloud-sql-proxy.enabled":        "true",
		"cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
		"cloud-sql-proxy.replicas":       "2",
	}
	edgeIngress = set{
		"edgeIngress.enabled":          "true",
		"edgeIngress.hosts.api":        "api.example.com",
		"edgeIngress.hosts.git":        "git.example.com",
		"edgeIngress.hosts.mattermost": "chat.example.com",
		"edgeIngress.hosts.preview":    "preview.example.com",
	}
	previewGateway = set{
		"previewGateway.enabled":            "true",
		"previewGateway.domain":             "previews.example.com",
		"previewGateway.certificateMapName": "previews-example-map",
		"previewGateway.staticIpName":       "previews-example-ip",
		"previewGateway.securityPolicyName": "previews-example-policy",
	}
	defaultDeny = set{
		"networkPolicy.enforceDefaultDeny":  "true",
		"networkPolicy.controlPlaneCidr":    "172.16.0.0/28",
		"networkPolicy.privateServicesCidr": "10.10.0.0/16",
	}
	gatewayNamespace = set{
		"global.gatewayFleet.isolatedNamespace.enabled": "true",
		"projectRunner.apiServerEgressCidrs[0]":         "172.16.0.1/32",
		"networkPolicy.serviceCidr":                     "10.96.0.0/12",
	}
)

func umbrella(sets ...set) charttest.Render {
	return charttest.Render{
		Chart: umbrellaChart, Release: "octogee", Namespace: namespace,
		Values: []string{kindValues}, Set: merge(append([]set{installation}, sets...)...),
	}
}

func umbrellaWith(values string, sets ...set) charttest.Render {
	render := umbrella(sets...)
	render.Values = append(render.Values, values)
	return render
}

func gateway(sets ...set) charttest.Render {
	values := merge(append([]set{{
		"gatewayId":                            "gw-a",
		"imageTag":                             "abc1234",
		"image.repository":                     "registry.example/octogee-gateway",
		"gatewayEdge.image.repository":         "registry.example/gateway-edge",
		"env.mmInternalUrl":                    "http://mattermost.octogee-local.svc.cluster.local:8065",
		"gatewayEdge.publicAppOrigins[0]":      "https://app.example.com",
		"gatewayEdge.env.APP_URL":              "https://app.example.com",
		"gatewayEdge.env.GCP_PROJECT_ID":       "example-project",
		"env.gcloudProject":                    "example-project",
		"env.isolatedNpmFallbackRegistry":      "https://registry.npmjs.org/",
		"gatewayEdge.env.OCTOGEE_KMS_KEY_NAME": "projects/example/locations/us/keyRings/r/cryptoKeys/k",
	}}, sets...)...)
	return charttest.Render{Chart: filepath.Join(charttest.Root(), "charts/octogee-gateway"), Release: "octogee-gw-a", Namespace: namespace, Set: values}
}

var (
	isolated    = set{"gatewayClass": "isolated", "imageProfile": "isolated", "profile": "isolated", "builderAccess.controlUiEnabled": "true", "builderAccess.controlIdentity": "per-user"}
	isolatedPod = merge(isolated, set{"runtimeKind": "cluster"})
	omarchyVM   = merge(isolated, set{"runtimeKind": "gce-vm", "computerDesktop": "omarchy"})
	x11VM       = merge(isolated, set{"runtimeKind": "gce-vm", "computerDesktop": "x11"})
)

var gatewayVariants = []struct {
	name   string
	values set
}{{"shared", nil}, {"isolated pod", isolatedPod}, {"Omarchy VM", omarchyVM}, {"X11 VM", x11VM}}

func deployment(t *testing.T, render charttest.Render, name string) charttest.Object {
	t.Helper()
	return render.Objects(t).Get(t, "Deployment", name)
}

func mainContainer(t *testing.T, workload charttest.Object) charttest.Object {
	t.Helper()
	containers := charttest.List(charttest.PodSpec(workload), "containers")
	if len(containers) == 0 {
		t.Fatalf("%s %s has no container", workload.Kind(), workload.Name())
	}
	return containers[0]
}

func read(t *testing.T, path string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(charttest.Root(), path))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}
