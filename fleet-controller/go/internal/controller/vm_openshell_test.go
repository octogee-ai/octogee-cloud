package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestResolveBuilderOpenShellConfigDisabledByDefault(t *testing.T) {
	vmSpecRaw := `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["us-central1-a"],"imageFamily":"family","subnetwork":"sub"}`

	cases := []struct {
		name string
		env  map[string]string
	}{
		{"nil_env", nil},
		{"empty_env", map[string]string{}},
		{"explicit_false", map[string]string{
			builderOpenShellEnabledEnv: "false",
			builderOpenShellImageEnv:   "registry/openshell:v1",
		}},
		{"explicit_zero", map[string]string{
			builderOpenShellEnabledEnv: "0",
			builderOpenShellImageEnv:   "registry/openshell:v1",
		}},
		{"unset_enabled_ignores_stray_vars", map[string]string{
			builderOpenShellWorkspaceEnv: "octogee",
			builderOpenShellImageEnv:     "registry/openshell:v1",
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := resolveBuilderOpenShellConfig(tc.env, "gw-alice", vmSpecRaw, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg != nil {
				t.Fatalf("expected nil OpenShellConfig when disabled, got %#v", cfg)
			}
		})
	}
}

func TestResolveBuilderOpenShellConfigFromEnv(t *testing.T) {
	vmSpecRaw := `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`
	env := map[string]string{
		builderOpenShellEnabledEnv:                 "true",
		builderOpenShellImageEnv:                   "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
		builderOpenShellWorkspaceEnv:               "builder-team",
		builderOpenShellModeEnv:                    "mirror",
		builderOpenShellScopeEnv:                   "session",
		builderOpenShellWorkspaceAccessEnv:         "rw",
		builderOpenShellGatewayEnv:                 "local-gw",
		builderOpenShellGatewayEndpointEnv:         "https://127.0.0.1:8443",
		builderOpenShellCommandEnv:                 "/snap/bin/openshell",
		builderOpenShellPolicyPathEnv:              "/etc/octogee/openshell/policy.yaml",
		builderOpenShellProvidersEnv:               "model-broker, github-ro , model-broker",
		builderOpenShellRemoteWorkspaceDirEnv:      "/sandbox/workspace",
		builderOpenShellRemoteAgentWorkspaceDirEnv: "/sandbox/agent",
		builderOpenShellTimeoutSecondsEnv:          "240",
		builderOpenShellGPUEnv:                     "true",
	}

	cfg, err := resolveBuilderOpenShellConfig(env, "gw-alice", vmSpecRaw, nil)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	want := &helm.OpenShellConfig{
		Backend:                 helm.OpenShellBackend,
		Image:                   env[builderOpenShellImageEnv],
		Workspace:               "builder-team",
		Mode:                    "mirror",
		Scope:                   "session",
		WorkspaceAccess:         "rw",
		Gateway:                 "local-gw",
		GatewayEndpoint:         "https://127.0.0.1:8443",
		Command:                 "/snap/bin/openshell",
		PolicyPath:              "/etc/octogee/openshell/policy.yaml",
		Providers:               []string{"model-broker", "github-ro"},
		RemoteWorkspaceDir:      "/sandbox/workspace",
		RemoteAgentWorkspaceDir: "/sandbox/agent",
		TimeoutSeconds:          240,
		GPU:                     true,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("resolved config mismatch:\ngot:  %#v\nwant: %#v", cfg, want)
	}
}

func TestResolveBuilderOpenShellConfigGatewayAllowlist(t *testing.T) {
	env := map[string]string{
		builderOpenShellEnabledEnv:  "true",
		builderOpenShellGatewaysEnv: "gw-alice, gw-bob",
		builderOpenShellImageEnv:    "octogee-openshell:local",
	}

	included, err := resolveBuilderOpenShellConfig(env, "gw-bob", "{}", nil)
	if err != nil || included == nil || included.Image != "octogee-openshell:local" {
		t.Fatalf("expected gw-bob to be opted in, got cfg=%#v err=%v", included, err)
	}

	excluded, err := resolveBuilderOpenShellConfig(env, "gw-carol", "{}", nil)
	if err != nil || excluded != nil {
		t.Fatalf("expected gw-carol to remain opted out, got cfg=%#v err=%v", excluded, err)
	}
}

func TestResolveBuilderOpenShellConfigJSONAndPerGatewayPrecedence(t *testing.T) {
	env := map[string]string{
		builderOpenShellEnabledEnv:    "true",
		builderOpenShellConfigJSONEnv: `{"image":"registry/base:v1","workspace":"base-ws","policy":{"landlockMode":"hard_requirement","readWritePaths":["/sandbox","/tmp"]}}`,
		builderOpenShellWorkspaceEnv:  "override-ws",
	}

	cfg, err := resolveBuilderOpenShellConfig(env, "gw-alice", "{}", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Workspace != "override-ws" || cfg.Image != "registry/base:v1" || cfg.Policy == nil {
		t.Fatalf("unexpected merged config: %#v", cfg)
	}

	// Per-gateway registry vmSpec["openshell"] overrides controller defaults when allowed.
	registrySpec := map[string]any{
		"desktop": "omarchy",
		"openshell": map[string]any{
			"image":      "registry/per-gateway:v2",
			"workspace":  "gw-special",
			"policyPath": "/etc/octogee/openshell/custom.yaml",
		},
	}
	perGW, err := resolveBuilderOpenShellConfig(map[string]string{}, "gw-alice", "{}", registrySpec)
	if err != nil {
		t.Fatalf("per-gateway resolve failed: %v", err)
	}
	if perGW == nil || perGW.Image != "registry/per-gateway:v2" || perGW.Workspace != "gw-special" || perGW.PolicyPath != "/etc/octogee/openshell/custom.yaml" {
		t.Fatalf("unexpected per-gateway config: %#v", perGW)
	}

	// Operator scalar OCTOGEE_BUILDER_OPENSHELL_* overrides must layer on top of stored rt.VMSpec["openshell"]
	// so rollouts (image/policyPath updates) apply cleanly to existing gateways without losing per-gateway settings.
	rolledOut, err := resolveBuilderOpenShellConfig(map[string]string{
		builderOpenShellEnabledEnv:    "true",
		builderOpenShellImageEnv:      "registry/rolled-out:v3",
		builderOpenShellPolicyPathEnv: "/etc/octogee/openshell/rolled-out.yaml",
	}, "gw-alice", "{}", registrySpec)
	if err != nil {
		t.Fatalf("env override over rt.VMSpec failed: %v", err)
	}
	if rolledOut == nil || rolledOut.Image != "registry/rolled-out:v3" || rolledOut.PolicyPath != "/etc/octogee/openshell/rolled-out.yaml" || rolledOut.Workspace != "gw-special" {
		t.Fatalf("expected scalar env overrides layered over rt.VMSpec[openshell], got %#v", rolledOut)
	}

	// Kill switch (OCTOGEE_BUILDER_OPENSHELL_ENABLED=false/0) must override per-gateway rt.VMSpec["openshell"].
	for _, flag := range []string{"false", "0"} {
		killed, err := resolveBuilderOpenShellConfig(map[string]string{builderOpenShellEnabledEnv: flag}, "gw-alice", "{}", registrySpec)
		if err != nil || killed != nil {
			t.Fatalf("explicit %s kill switch must suppress rt.VMSpec[openshell], got cfg=%#v err=%v", flag, killed, err)
		}
	}

	// Allowlist (OCTOGEE_BUILDER_OPENSHELL_GATEWAYS) must also gate per-gateway rt.VMSpec["openshell"].
	excludedPerGW, err := resolveBuilderOpenShellConfig(map[string]string{builderOpenShellGatewaysEnv: "gw-bob"}, "gw-alice", "{}", registrySpec)
	if err != nil || excludedPerGW != nil {
		t.Fatalf("allowlist excluding gw-alice must suppress rt.VMSpec[openshell], got cfg=%#v err=%v", excludedPerGW, err)
	}
	includedPerGW, err := resolveBuilderOpenShellConfig(map[string]string{builderOpenShellGatewaysEnv: "gw-alice,gw-bob"}, "gw-alice", "{}", registrySpec)
	if err != nil || includedPerGW == nil || includedPerGW.Workspace != "gw-special" {
		t.Fatalf("allowlist including gw-alice should keep rt.VMSpec[openshell], got cfg=%#v err=%v", includedPerGW, err)
	}

	// GATEWAY_VM_SPEC_JSON openshell works when enabled env is unset, and is disabled by explicit false.
	vmSpecWithOS := `{"desktop":"omarchy","openshell":{"image":"registry/vmspec:v1","workspace":"vm-ws"}}`
	fromSpec, err := resolveBuilderOpenShellConfig(map[string]string{}, "gw-alice", vmSpecWithOS, nil)
	if err != nil || fromSpec == nil || fromSpec.Workspace != "vm-ws" {
		t.Fatalf("expected vmSpec openshell config, got cfg=%#v err=%v", fromSpec, err)
	}
	disabledSpec, err := resolveBuilderOpenShellConfig(map[string]string{builderOpenShellEnabledEnv: "false"}, "gw-alice", vmSpecWithOS, nil)
	if err != nil || disabledSpec != nil {
		t.Fatalf("explicit false must suppress GATEWAY_VM_SPEC_JSON openshell, got cfg=%#v err=%v", disabledSpec, err)
	}
}

func TestResolveBuilderOpenShellConfigErrors(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		vmSpecRaw string
		regSpec   map[string]any
		wantErr   string
	}{
		{
			name:    "invalid_enabled_bool",
			env:     map[string]string{builderOpenShellEnabledEnv: "maybe"},
			wantErr: "invalid OCTOGEE_BUILDER_OPENSHELL_ENABLED",
		},
		{
			name:    "enabled_missing_image",
			env:     map[string]string{builderOpenShellEnabledEnv: "true"},
			wantErr: "openshell image must be a non-empty",
		},
		{
			name: "invalid_workspace",
			env: map[string]string{
				builderOpenShellEnabledEnv:   "true",
				builderOpenShellImageEnv:     "octogee-openshell:local",
				builderOpenShellWorkspaceEnv: "Invalid_WS",
			},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name: "hidden_dot_dir_policy_path",
			env: map[string]string{
				builderOpenShellEnabledEnv:    "true",
				builderOpenShellImageEnv:      "octogee-openshell:local",
				builderOpenShellPolicyPathEnv: "/home/octo/.octogee/policy.yaml",
			},
			wantErr: "hidden dot-directory segment",
		},
		{
			name: "invalid_timeout_seconds",
			env: map[string]string{
				builderOpenShellEnabledEnv:        "true",
				builderOpenShellImageEnv:          "octogee-openshell:local",
				builderOpenShellTimeoutSecondsEnv: "not-a-number",
			},
			wantErr: "invalid OCTOGEE_BUILDER_OPENSHELL_TIMEOUT_SECONDS",
		},
		{
			name: "invalid_gpu_bool",
			env: map[string]string{
				builderOpenShellEnabledEnv: "true",
				builderOpenShellImageEnv:   "octogee-openshell:local",
				builderOpenShellGPUEnv:     "yep",
			},
			wantErr: "invalid OCTOGEE_BUILDER_OPENSHELL_GPU",
		},
		{
			name: "unknown_json_field",
			env: map[string]string{
				builderOpenShellEnabledEnv:    "true",
				builderOpenShellConfigJSONEnv: `{"image":"img:v1","policy_path":"/etc/octogee/policy.yaml"}`,
			},
			wantErr: "unknown field",
		},
		{
			name: "invalid_per_gateway_vm_spec",
			regSpec: map[string]any{
				"openshell": map[string]any{
					"image":      "img:v1",
					"policyPath": "/home/octo/.hidden/policy.yaml",
				},
			},
			wantErr: "hidden dot-directory segment",
		},
		{
			name:      "malformed_gateway_vm_spec_json_default_env",
			vmSpecRaw: "{broken-json",
			wantErr:   "invalid GATEWAY_VM_SPEC_JSON",
		},
		{
			name:      "malformed_gateway_vm_spec_json_non_object",
			vmSpecRaw: "[]",
			wantErr:   "invalid GATEWAY_VM_SPEC_JSON",
		},
		{
			name:      "malformed_gateway_vm_spec_json_even_with_enabled_false",
			env:       map[string]string{builderOpenShellEnabledEnv: "false"},
			vmSpecRaw: "{broken-json",
			wantErr:   "invalid GATEWAY_VM_SPEC_JSON",
		},
		{
			name:      "malformed_gateway_vm_spec_json_with_enabled_true",
			env:       map[string]string{builderOpenShellEnabledEnv: "true", builderOpenShellImageEnv: "img:v1"},
			vmSpecRaw: "not-json",
			wantErr:   "invalid GATEWAY_VM_SPEC_JSON",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveBuilderOpenShellConfig(tc.env, "gw-alice", tc.vmSpecRaw, tc.regSpec)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestVMSpecRejectsInvalidOpenShell(t *testing.T) {
	computer := map[string]any{
		"machineType":       "e2-standard-4",
		"desktop":           "omarchy",
		"provisioningModel": "STANDARD",
		"homeSizeGiB":       30,
		"bootDisk":          map[string]any{"sizeGb": 40, "type": "pd-balanced"},
	}
	baseRaw := `{"zones":["us-central1-a"],"imageFamily":"family","serviceAccountEmail":"fixture","subnetwork":"sub"}`
	if _, err := vmSpec(baseRaw, nil, computer); err != nil {
		t.Fatalf("baseline vmSpec failed: %v", err)
	}

	badRaw := `{"zones":["us-central1-a"],"imageFamily":"family","serviceAccountEmail":"fixture","subnetwork":"sub","openshell":{"image":"img:v1","policyPath":"/home/octo/.hidden/policy.yaml"}}`
	if _, err := vmSpec(badRaw, nil, computer); err == nil || !strings.Contains(err.Error(), "hidden dot-directory segment") {
		t.Fatalf("expected hidden dot-directory error from vmSpec, got %v", err)
	}
}

func TestRenderVMReleaseOptInOpenShellAndVerifyPinnedBundle(t *testing.T) {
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
	root := platformstate.GatewayRoot{
		GatewayID:      "gw-alice",
		GatewayClass:   "isolated",
		DesiredRelease: 1,
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{LeaseID: "lease-1", Generation: 2},
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "gw-alice", VMSpec: map[string]any{"desktop": "omarchy"}}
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
		Release:     1,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}

	d := deploymentReconciler{
		k8s:       kube.NewClient("fixture", &vmChartTransport{}),
		namespace: "fixture",
		now:       func() time.Time { return time.UnixMilli(1700000000000) },
		env: map[string]string{
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`,
		},
	}

	defaultBundle, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil)
	if err != nil {
		t.Fatalf("default renderVMRelease failed: %v", err)
	}
	if _, exists := defaultBundle["openshell"]; exists {
		t.Fatal("default renderVMRelease must omit openshell")
	}
	if err := verifyPinnedBundle(root, defaultBundle, rel, "10.0.0.4"); err != nil {
		t.Fatalf("verifyPinnedBundle rejected default bundle: %v", err)
	}
	defaultJSON, err := json.Marshal(defaultBundle)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(defaultJSON, []byte(`"openshell"`)) {
		t.Fatalf("default bundle JSON unexpectedly contained openshell: %s", defaultJSON)
	}

	// Opt in via controller environment variables.
	d.env[builderOpenShellEnabledEnv] = "true"
	d.env[builderOpenShellImageEnv] = "registry/octogee-openshell-sandbox:v1@sha256:" + strings.Repeat("a", 64)
	d.env[builderOpenShellWorkspaceEnv] = "builder-alice"
	d.env[builderOpenShellGatewayEndpointEnv] = "https://127.0.0.1:8443"
	d.env[builderOpenShellPolicyPathEnv] = "/etc/octogee/openshell/policy.yaml"
	d.env[builderOpenShellProvidersEnv] = "model-broker"

	if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); err == nil {
		t.Fatal("published an endpoint without managed client material")
	}
	delete(d.env, builderOpenShellGatewayEndpointEnv)
	osBundle, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil)
	if err != nil {
		t.Fatalf("opt-in renderVMRelease failed: %v", err)
	}
	if err := verifyPinnedBundle(root, osBundle, rel, "10.0.0.4"); err != nil {
		t.Fatalf("verifyPinnedBundle rejected valid openshell bundle: %v", err)
	}
	if osBundle["version"] == defaultBundle["version"] {
		t.Fatal("opt-in openshell bundle must produce a distinct bundle version")
	}
	osBlock, ok := osBundle["openshell"].(map[string]any)
	if !ok {
		t.Fatalf("expected openshell object in bundle, got %#v", osBundle["openshell"])
	}
	if osBlock["backend"] != "openshell" || osBlock["workspace"] != "builder-alice" || osBlock["policyPath"] != "/etc/octogee/openshell/policy.yaml" || osBlock["gatewayEndpoint"] != "https://127.0.0.1:17670" || osBlock["gateway"] != "openshell" {
		t.Fatalf("unexpected openshell block: %#v", osBlock)
	}

	// Mutating bundle["openshell"] to an invalid dot-dir policy path must fail verifyPinnedBundle.
	osBlock["policyPath"] = "/home/octo/.octogee/policy.yaml"
	if err := verifyPinnedBundle(root, osBundle, rel, "10.0.0.4"); err == nil || !strings.Contains(err.Error(), "hidden dot-directory segment") {
		t.Fatalf("expected verifyPinnedBundle to reject hidden dot-dir policyPath, got %v", err)
	}

	// Invalid env policyPath fails renderVMRelease cleanly.
	d.env[builderOpenShellPolicyPathEnv] = "/home/octo/.config/openshell/policy.yaml"
	if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); err == nil || !strings.Contains(err.Error(), "hidden dot-directory segment") {
		t.Fatalf("expected renderVMRelease to fail on hidden dot-dir policyPath, got %v", err)
	}
}

func TestVMReleaseOptionsIntentFingerprintAndStagedBundleMatch(t *testing.T) {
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
	root := platformstate.GatewayRoot{
		GatewayID:      "gw-alice",
		GatewayClass:   "isolated",
		Profile:        &profile,
		ImageProfile:   "isolated",
		SizingTier:     &sizingTier,
		DesiredStatus:  "running",
		DesiredRelease: 1,
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{LeaseID: "lease-1", Generation: 2},
	}
	payload := map[string]any{
		"imageRepository":  "registry/octogee-gateway",
		"imageTag":         tag,
		"profileImages":    map[string]any{"isolated": map[string]any{"imageRepository": "registry/octogee-gateway-builder", "imageTag": tag}},
		"gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": tag},
	}
	rel := &platformstate.GatewayRelease{
		GatewayID:   "gw-alice",
		Release:     1,
		Payload:     payload,
		PayloadHash: helm.CanonicalFingerprint(payload),
	}
	rt := &platformstate.FleetRegistryRecord{
		GatewayID:  "gw-alice",
		VMSpec:     map[string]any{"desktop": "omarchy"},
		VMInstance: map[string]any{},
	}
	user := &platformstate.PlatformUserRecord{
		UID:  ownerUID,
		Home: platformstate.UserHomeState{HomeStorage: map[string]any{"disk": map[string]any{"id": "123"}}},
	}
	d := deploymentReconciler{
		k8s:       kube.NewClient("fixture", &vmChartTransport{}),
		namespace: "fixture",
		chart:     "../../../../charts/octogee-gateway",
		chartFP:   strings.Repeat("1", 64),
		now:       func() time.Time { return time.UnixMilli(1700000000000) },
		env: map[string]string{
			"GATEWAY_VALUES_FILE":            values,
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`,
		},
	}

	// 1. Default non-OpenShell intent fingerprint must match base releaseOptions identically.
	baseOpts, _, err := d.releaseOptions(t.Context(), root, rel)
	if err != nil {
		t.Fatal(err)
	}
	defaultOpts, defaultOS, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if defaultOS != nil || defaultOpts.OpenShell != nil {
		t.Fatalf("expected nil OpenShell by default, got %#v / %#v", defaultOS, defaultOpts.OpenShell)
	}
	if defaultOpts.DeploymentIntentFingerprint != baseOpts.DeploymentIntentFingerprint {
		t.Fatalf("default non-OpenShell intent fingerprint drifted: %s != %s", defaultOpts.DeploymentIntentFingerprint, baseOpts.DeploymentIntentFingerprint)
	}
	defaultBundle, err := d.renderVMRelease(t.Context(), root, rt, user, defaultOpts, "10.0.0.4", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt.VMInstance = deploymentInstance(defaultOpts, root)
	if !vmBundleStaged(rt, defaultOpts, root, defaultBundle, rel, "10.0.0.4", nil) {
		t.Fatal("expected identical default bundle to be recognized as staged")
	}

	// 2. Enabling OpenShell changes intent fingerprint and invalidates staged non-OpenShell bundle.
	d.env[builderOpenShellEnabledEnv] = "true"
	d.env[builderOpenShellImageEnv] = "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64)
	d.env[builderOpenShellWorkspaceEnv] = "builder-alice"
	d.env[builderOpenShellPolicyPathEnv] = "/etc/octogee/openshell/policy-v1.yaml"

	osOpts, osCfg, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if osCfg == nil || osOpts.OpenShell == nil {
		t.Fatal("expected resolved OpenShell config on opts")
	}
	if osOpts.DeploymentIntentFingerprint == defaultOpts.DeploymentIntentFingerprint {
		t.Fatal("enabling OpenShell must change VM deploymentIntentFingerprint")
	}
	if vmBundleStaged(rt, osOpts, root, defaultBundle, rel, "10.0.0.4", osCfg) {
		t.Fatal("enabling OpenShell must NOT reuse a staged non-OpenShell bundle")
	}
	// Even if vmInstance already carried the new fingerprint, a stale bundle lacking openshell must not match.
	staleRT := *rt
	staleRT.VMInstance = deploymentInstance(osOpts, root)
	if vmBundleStaged(&staleRT, osOpts, root, defaultBundle, rel, "10.0.0.4", osCfg) {
		t.Fatal("stale bundle missing openshell block must not match desired OpenShell config")
	}

	osBundle, err := d.renderVMRelease(t.Context(), root, rt, user, osOpts, "10.0.0.4", defaultBundle)
	if err != nil {
		t.Fatal(err)
	}
	rt.VMInstance = deploymentInstance(osOpts, root)
	if !vmBundleStaged(rt, osOpts, root, osBundle, rel, "10.0.0.4", osCfg) {
		t.Fatal("expected newly rendered OpenShell bundle to match staged check")
	}

	// 3. Updating an OpenShell field changes intent fingerprint and invalidates prior staged OpenShell bundle.
	d.env[builderOpenShellPolicyPathEnv] = "/etc/octogee/openshell/policy-v2.yaml"
	updatedOpts, updatedOS, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if updatedOpts.DeploymentIntentFingerprint == osOpts.DeploymentIntentFingerprint {
		t.Fatal("updating OpenShell policyPath must change VM deploymentIntentFingerprint")
	}
	if vmBundleStaged(rt, updatedOpts, root, osBundle, rel, "10.0.0.4", updatedOS) {
		t.Fatal("updating OpenShell policyPath must NOT reuse prior staged OpenShell bundle")
	}

	// 4. Disabling OpenShell restores exact baseline fingerprint and invalidates prior staged OpenShell bundle.
	d.env[builderOpenShellEnabledEnv] = "false"
	disabledOpts, disabledOS, err := d.vmReleaseOptions(t.Context(), root, rt, rel)
	if err != nil {
		t.Fatal(err)
	}
	if disabledOS != nil || disabledOpts.DeploymentIntentFingerprint != defaultOpts.DeploymentIntentFingerprint {
		t.Fatalf("disabling OpenShell must restore exact default fingerprint: got %s want %s", disabledOpts.DeploymentIntentFingerprint, defaultOpts.DeploymentIntentFingerprint)
	}
	if vmBundleStaged(rt, disabledOpts, root, osBundle, rel, "10.0.0.4", nil) {
		t.Fatal("disabling OpenShell must NOT reuse prior staged OpenShell bundle")
	}
	// Even if vmInstance already reverted to the baseline fingerprint, a stale bundle still containing openshell must not match.
	revertedRT := *rt
	revertedRT.VMInstance = deploymentInstance(disabledOpts, root)
	if vmBundleStaged(&revertedRT, disabledOpts, root, osBundle, rel, "10.0.0.4", nil) {
		t.Fatal("stale bundle still containing openshell block must not match nil OpenShell config")
	}
}

func TestHostedOpenShellNeedsSelectedGateway(t *testing.T) {
	const id = "gw-alice"
	image := "registry/sandbox@sha256:" + strings.Repeat("a", 64)
	env := map[string]string{"OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE": image}
	spec := map[string]any{"openshell": map[string]any{"enabled": true, "image": image}}
	check := func(want bool) {
		t.Helper()
		cfg, err := resolveBuilderOpenShellConfig(env, id, "{}", spec)
		if err != nil || (cfg != nil) != want || ownerOpenShellAllowed(env, id) != want {
			t.Fatalf("hosted rollout eligibility mismatch: cfg=%v err=%v", cfg, err)
		}
	}
	check(false)
	env[builderOpenShellGatewaysEnv] = "gw-bob"
	check(false)
	env[builderOpenShellGatewaysEnv] = id
	check(true)
	env[builderOpenShellEnabledEnv] = "false"
	check(false)
}

func TestResolveBuilderOpenShellConfigPairedQualification(t *testing.T) {
	validReceipt := strings.Repeat("a", 64)
	validDesktop := "octogee-computer-" + strings.Repeat("b", 24)
	base := func(extra map[string]string) map[string]string {
		env := map[string]string{
			builderOpenShellEnabledEnv: "true",
			builderOpenShellImageEnv:   "registry/sandbox@sha256:" + strings.Repeat("c", 64),
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}

	// Both unset passes.
	if cfg, err := resolveBuilderOpenShellConfig(base(nil), "gw-alice", "{}", nil); err != nil || cfg == nil {
		t.Fatalf("expected valid config with neither qualification var set, got cfg=%v err=%v", cfg, err)
	}
	// Both valid passes.
	if cfg, err := resolveBuilderOpenShellConfig(base(map[string]string{
		builderOpenShellReceiptEnv: validReceipt,
		builderOpenShellDesktopEnv: validDesktop,
	}), "gw-alice", "{}", nil); err != nil || cfg == nil {
		t.Fatalf("expected valid config with both qualification vars set, got cfg=%v err=%v", cfg, err)
	}
	// All asymmetric or invalid pairs must fail closed.
	for name, extra := range map[string]map[string]string{
		"receipt_without_desktop": {builderOpenShellReceiptEnv: validReceipt},
		"desktop_without_receipt": {builderOpenShellDesktopEnv: validDesktop},
		"invalid_receipt":         {builderOpenShellReceiptEnv: "not-a-sha", builderOpenShellDesktopEnv: validDesktop},
		"invalid_desktop":         {builderOpenShellReceiptEnv: validReceipt, builderOpenShellDesktopEnv: "bad-image"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := resolveBuilderOpenShellConfig(base(extra), "gw-alice", "{}", nil); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}
