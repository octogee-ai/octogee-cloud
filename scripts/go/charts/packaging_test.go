package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
	"gopkg.in/yaml.v3"
)

// helm dependency commands leave archives next to the source subcharts, and Helm would render either copy.
func TestPackagingIgnoresStaleSubchartArchives(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	script := filepath.Join(repository, "scripts/package-umbrella-chart.sh")
	writeFile(t, script, read(t, "scripts/package-umbrella-chart.sh"))
	chart := filepath.Join(repository, "charts/octogee")
	if err := os.CopyFS(chart, os.DirFS(filepath.Join(charttest.Root(), "charts/octogee"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cloud-sql-proxy", "gateway-edge", "glm-controller", "mattermost", "octogee-api"} {
		stale := filepath.Join(repository, "stale", name)
		writeFile(t, filepath.Join(stale, "Chart.yaml"), "apiVersion: v2\nname: "+name+"\nversion: 0.0.9\n")
		writeFile(t, filepath.Join(stale, "templates/stale.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: stale-"+name+"}\n")
		if out, err := exec.CommandContext(t.Context(), "helm", "package", stale, "--destination", filepath.Join(chart, "charts")).CombinedOutput(); err != nil {
			t.Fatalf("package a stale subchart: %v\n%s", err, out)
		}
	}
	archive, err := exec.CommandContext(t.Context(), "bash", script, "--output-dir", filepath.Join(repository, "out")).Output()
	if err != nil {
		t.Fatal(err)
	}
	render := umbrella(cloudSQL)
	want := render.Text(t)
	render.Chart = strings.TrimSpace(string(archive))
	if render.Text(t) != want {
		t.Error("a stale subchart archive changed the packaged platform chart")
	}
}

// kind installs no allow-list for gateway egress, so any policy that selected the pod would cut DNS and the platform API.
func TestKindLeavesIsolatedGatewayEgressOpen(t *testing.T) {
	t.Parallel()
	values, err := yaml.Marshal(charttest.At(charttest.YAML(t, kindValues), "glm-controller.gatewayValues"))
	if err != nil {
		t.Fatal(err)
	}
	pod := gatewayWith(string(values), isolatedPod, set{"builderAccess.kubeApiServerEgressCidrs[0]": "172.18.0.2/32"}).Objects(t)
	network := charttest.NewNetwork(namespace, umbrella().Objects(t), pod)
	if network.Isolates("Egress", network.Pod(t, gatewayName)) {
		t.Error("a policy governs gateway egress on kind")
	}
}
