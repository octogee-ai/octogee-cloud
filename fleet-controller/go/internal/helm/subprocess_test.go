package helm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Exercise the same constructor as the controller. Only the executable is
// substituted, so missing process wiring fails before an install is recorded.
func TestDefaultRunnerInstallsNewSharedGateway(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "helm")
	trace := filepath.Join(dir, "calls")
	const cli = `#!/bin/sh
printf '%s\n' "$*" >> "$TRACE"
case "$1" in
 status) echo 'Error: release: not found' >&2; exit 1 ;;
 upgrade)
   [ "$2" = "--install" ] && [ "$3" = "octogee-gw-shared-a" ] && [ "$4" = "$CHART" ] || exit 2
   if [ "$FAIL" = "yes" ]; then echo 'synthetic failure' >&2; exit 9; fi ;;
 list) printf '[]' ;;
 wait) exec sleep 5 ;;
 *) exit 3 ;;
esac
`
	if err := os.WriteFile(bin, []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(dir, "gateway chart")
	t.Setenv("HELM_BIN", bin)
	t.Setenv("TRACE", trace)
	t.Setenv("CHART", chart)
	t.Setenv("FAIL", "no")
	runner := NewSubprocessRunner(RunnerDeps{})
	ctx := t.Context()
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	opts := UpsertInstanceOpts{Namespace: "octogee-local", GatewayClass: "shared", GatewayID: "shared-a", ChartPath: chart, ImageRepository: "registry/octogee-gateway", ImageTag: tag, GatewayEdgeImageRepository: "registry/gateway-edge", GatewayEdgeImageTag: tag}
	if err := runner.UpsertInstance(ctx, opts); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.HasPrefix(got, "status octogee-gw-shared-a -n octogee-local -o json\nupgrade --install octogee-gw-shared-a ") || !strings.Contains(got, "--set-string gatewayEdge.image.tag="+tag) {
		t.Fatalf("unexpected install: %s", got)
	}
	if installed, err := runner.ReadDeployedInstances(ctx, opts.Namespace); err != nil || len(installed) != 0 {
		t.Fatalf("list: %v %v", installed, err)
	}
	t.Setenv("FAIL", "yes")
	if err := runner.UpsertInstance(ctx, opts); err == nil || !strings.Contains(err.Error(), "code=9") || !strings.Contains(err.Error(), "synthetic failure") {
		t.Fatalf("lost Helm failure: %v", err)
	}
	if _, err := runner.deps.RunHelm(ctx, []string{"wait"}, 10); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost deadline: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := runner.UpsertInstance(cancelCtx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

// Render the same mounted Kind overrides without reading a kubeconfig or
// connecting to a cluster. CI also runs the process fixture without Helm.
func TestKindSharedChartWithDefaultRunner(t *testing.T) {
	bin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	dir := t.TempDir()
	t.Setenv("HELM_BIN", bin)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "offline"))
	const root = "../../../.."
	raw, err := os.ReadFile(filepath.Join(root, "scripts/ops/kind/values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Controller struct {
			Gateway map[string]any `yaml:"gatewayValues"`
		} `yaml:"glm-controller"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	mounted, err := yaml.Marshal(values.Controller.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gateway-values.yaml")
	if err := os.WriteFile(path, mounted, 0600); err != nil {
		t.Fatal(err)
	}
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	opts := UpsertInstanceOpts{GatewayID: "shared-a", Namespace: "octogee-local", GatewayClass: "shared", ImageProfile: "standard", ImageRepository: "registry/octogee-gateway", ImageTag: tag, GatewayEdgeImageRepository: "registry/gateway-edge", GatewayEdgeImageTag: tag, ChartPath: filepath.Join(root, "charts/octogee-gateway"), ValuesFile: path, RollStrategy: "surge"}
	args, err := BuildTemplateArgs(opts, ReleaseNameForGateway(opts.GatewayID), "v1:"+strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	r := NewSubprocessRunner(RunnerDeps{})
	result, err := r.deps.RunHelm(t.Context(), args, 10000)
	if err != nil || result.Code != 0 {
		t.Fatalf("Helm template: %v %s", err, result.Stderr)
	}
	inst := HelmInstance{GatewayID: opts.GatewayID, Image: ImageSpec{Repository: opts.ImageRepository, Tag: tag}, GatewayEdgeImage: &GatewayEdgeImageSpec{ImageRepository: opts.GatewayEdgeImageRepository, ImageTag: tag}}
	if !verifySharedRenderedManifest(result.Stdout, opts.Namespace, inst) {
		t.Fatal("rendered Kind deployment lost its installed image identity")
	}
	for _, want := range []string{"name: octogee-gateway-shared-a", opts.ImageRepository + ":" + tag, opts.GatewayEdgeImageRepository + ":" + tag} {
		if !strings.Contains(result.Stdout, want) {
			t.Errorf("missing %q from rendered shared gateway", want)
		}
	}
}
