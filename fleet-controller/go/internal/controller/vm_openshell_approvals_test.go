package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestResolveBuilderOpenShellPerGatewayOptOutOverridesGlobalEnv(t *testing.T) {
	env := map[string]string{
		builderOpenShellEnabledEnv: "true",
		builderOpenShellImageEnv:   "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
	}
	registrySpec := map[string]any{
		"desktop": "omarchy",
		"openshell": map[string]any{
			"enabled": false,
		},
	}
	cfg, err := resolveBuilderOpenShellConfig(env, "gw-alice", "{}", registrySpec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg != nil {
		t.Fatalf("expected explicit enabled:false to disable OpenShell even when global env is true, got %#v", cfg)
	}
}

func TestCanConvergeOpenShellInPlaceWhenLiveEqualsDesired(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(ca, []byte("fixture-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	digest := "sha256:" + strings.Repeat("1", 64)
	tag := "aaaaaaa-oc2026.12.13@" + digest
	ownerUID, slug := "u-alice", "alice"
	profile, sizingTier := "isolated", "s"
	liveRel := 1
	root := platformstate.GatewayRoot{
		GatewayID:      "gw-alice",
		GatewayClass:   "isolated",
		Profile:        &profile,
		ImageProfile:   "isolated",
		SizingTier:     &sizingTier,
		DesiredStatus:  "running",
		DesiredRelease: liveRel,
		LiveRelease:    &liveRel,
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{LeaseID: "lease-1", Generation: 2},
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "gw-alice", VMSpec: map[string]any{"desktop": "omarchy"}, VMInstance: map[string]any{}}
	user := &platformstate.PlatformUserRecord{
		UID:  ownerUID,
		Home: platformstate.UserHomeState{HomeStorage: map[string]any{"disk": map[string]any{"id": "123"}}},
	}
	opts := helm.UpsertInstanceOpts{
		Namespace:                  "fixture",
		GatewayID:                  "gw-alice",
		ImageRepository:            "registry/octogee-gateway-builder",
		ImageTag:                   tag,
		GatewayEdgeImageRepository: "registry/gateway-edge",
		GatewayEdgeImageTag:        tag,
		ChartPath:                  "../../../../charts/octogee-gateway",
		ValuesFile:                 values,
		GatewayClass:               "isolated",
		Profile:                    "isolated",
		ImageProfile:               "isolated",
		SizingTier:                 "s",
	}
	payload := map[string]any{
		"imageRepository":  "registry/octogee-gateway",
		"imageTag":         tag,
		"profileImages":    map[string]any{"isolated": map[string]any{"imageRepository": "registry/octogee-gateway-builder", "imageTag": tag}},
		"gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": tag},
	}
	rel := &platformstate.GatewayRelease{
		GatewayID:   "gw-alice",
		Release:     liveRel,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}
	nowMs := int64(1700000000000)
	d := deploymentReconciler{
		k8s:       kube.NewClient("fixture", &vmChartTransport{}),
		namespace: "fixture",
		chart:     "../../../../charts/octogee-gateway",
		chartFP:   strings.Repeat("1", 64),
		now:       func() time.Time { return time.UnixMilli(nowMs) },
		env: map[string]string{
			"GATEWAY_VALUES_FILE":            values,
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`,
		},
	}

	baselineBundle, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil)
	if err != nil {
		t.Fatalf("render baseline failed: %v", err)
	}
	if canConvergeOpenShellInPlace(root, baselineBundle, rel, "10.0.0.4", nil, nowMs) {
		t.Fatal("unchanged non-OpenShell bundle must not trigger in-place convergence")
	}

	img := "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64)
	rt.VMSpec["openshell"] = map[string]any{"enabled": true, "image": img}
	optInOpts, optInCfg, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if !canConvergeOpenShellInPlace(root, baselineBundle, rel, "10.0.0.4", optInCfg, nowMs) {
		t.Fatal("expected OpenShell opt-in on live release to allow in-place convergence")
	}

	optInBundle, err := d.renderVMRelease(t.Context(), root, rt, user, optInOpts, "10.0.0.4", baselineBundle)
	if err != nil {
		t.Fatal(err)
	}
	if canConvergeOpenShellInPlace(root, optInBundle, rel, "10.0.0.4", optInCfg, nowMs) {
		t.Fatal("identical OpenShell bundle must not trigger in-place convergence")
	}

	// Approved rule update converges in place.
	rt.VMSpec["openshell"] = map[string]any{
		"enabled": true,
		"image":   img,
		"approvedRules": []map[string]any{
			{
				"id":       "aprv-1",
				"scope":    "gateway",
				"host":     "api.github.com",
				"port":     443,
				"protocol": "rest",
				"methods":  []string{"GET"},
				"path":     "/**",
				"binaries": []string{"/usr/local/bin/node"},
			},
		},
	}
	_, ruleCfg, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if !canConvergeOpenShellInPlace(root, optInBundle, rel, "10.0.0.4", ruleCfg, nowMs) {
		t.Fatal("expected approved rule update on live release to allow in-place convergence")
	}

	// Opt-out (enabled: false) converges in place.
	rt.VMSpec["openshell"] = map[string]any{"enabled": false}
	_, optOutCfg, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if optOutCfg != nil {
		t.Fatalf("expected nil config on opt-out, got %#v", optOutCfg)
	}
	if !canConvergeOpenShellInPlace(root, optInBundle, rel, "10.0.0.4", nil, nowMs) {
		t.Fatal("expected OpenShell opt-out on live release to allow in-place convergence")
	}
}
