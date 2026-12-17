package helm

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// vmAgentRuntimeBundle mirrors vm-gateway-agent/types.go's GatewayVmRuntimeBundle
// and vm-gateway-agent/openshell.go's GatewayVmOpenShellConfig wire schema exactly
// so strict JSON decoding (DisallowUnknownFields) verifies full cross-component compatibility.
type vmAgentRuntimeMount struct {
	Volume    string  `json:"volume"`
	MountPath string  `json:"mountPath"`
	ReadOnly  bool    `json:"readOnly"`
	SubPath   *string `json:"subPath"`
}

type vmAgentRuntimeContainer struct {
	Name    string                `json:"name"`
	Image   string                `json:"image"`
	Env     map[string]string     `json:"env"`
	Command *[]string             `json:"command"`
	Args    *[]string             `json:"args"`
	Mounts  []vmAgentRuntimeMount `json:"mounts"`
}

type vmAgentRuntimeVolume struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Audience string `json:"audience,omitempty"`
}

type vmAgentUserIdentity struct {
	OwnerUID    string `json:"ownerUid"`
	BuilderSlug string `json:"builderSlug"`
	LeaseID     string `json:"leaseId,omitempty"`
	Generation  *int64 `json:"generation,omitempty"`
}

type vmAgentKubernetes struct {
	APIHost string `json:"apiHost"`
	APIPort string `json:"apiPort"`
	CACert  string `json:"caCert"`
}

type vmAgentRuntimeBundle struct {
	Version         string                    `json:"version"`
	GatewayID       string                    `json:"gatewayId"`
	BuilderIdentity *vmAgentUserIdentity      `json:"builderIdentity,omitempty"`
	Namespace       *string                   `json:"namespace,omitempty"`
	ImageRepository string                    `json:"imageRepository"`
	ImageTag        string                    `json:"imageTag"`
	Desktop         *string                   `json:"desktop,omitempty"`
	Init            *vmAgentRuntimeContainer  `json:"init"`
	Containers      []vmAgentRuntimeContainer `json:"containers"`
	Volumes         []vmAgentRuntimeVolume    `json:"volumes"`
	HostAliases     map[string]string         `json:"hostAliases"`
	Kubernetes      *vmAgentKubernetes        `json:"kubernetes"`
	RenderedAt      int64                     `json:"renderedAt"`
	OpenShell       *OpenShellConfig          `json:"openshell,omitempty"`
}

func decodeStrictVMAgentBundle(t *testing.T, bundle map[string]any) (vmAgentRuntimeBundle, []byte) {
	t.Helper()
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var parsed vmAgentRuntimeBundle
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("strict decode into vm-gateway-agent bundle schema failed: %v\njson: %s", err, string(raw))
	}
	return parsed, raw
}

func TestRuntimeBundleDefaultOmitsOpenShellByteIdentical(t *testing.T) {
	in := bundleFixture(t)
	manifest := fixtureManifest(in)

	bundleA, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("render default bundle: %v", err)
	}
	if _, exists := bundleA["openshell"]; exists {
		t.Fatalf("default non-OpenShell bundle must omit openshell key, got %#v", bundleA["openshell"])
	}

	parsedA, rawA := decodeStrictVMAgentBundle(t, bundleA)
	if parsedA.OpenShell != nil {
		t.Fatalf("expected nil OpenShell in decoded default bundle, got %#v", parsedA.OpenShell)
	}
	if bytes.Contains(rawA, []byte(`"openshell"`)) {
		t.Fatalf("serialized default bundle JSON must not contain openshell key: %s", string(rawA))
	}

	// Verify re-rendering the same non-OpenShell input produces byte-for-byte identical JSON and hashes.
	bundleB, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("re-render default bundle: %v", err)
	}
	rawB, err := json.Marshal(bundleB)
	if err != nil {
		t.Fatalf("marshal bundleB: %v", err)
	}
	if !bytes.Equal(rawA, rawB) {
		t.Fatalf("non-OpenShell bundle JSON not deterministic:\nA=%s\nB=%s", rawA, rawB)
	}
	if bundleA["version"] != bundleB["version"] {
		t.Fatalf("version mismatch: %v != %v", bundleA["version"], bundleB["version"])
	}

	// Verify enabling and then disabling OpenShell restores the exact original JSON bytes and hash.
	withOS := in
	withOS.OpenShell = &OpenShellConfig{
		Image:      "registry.example.com/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
		PolicyPath: "/etc/octogee/openshell/policy.yaml",
	}
	enabledBundle, err := RenderRuntimeBundle(t.Context(), withOS, manifest)
	if err != nil {
		t.Fatalf("render openshell bundle: %v", err)
	}
	if enabledBundle["version"] == bundleA["version"] {
		t.Fatal("enabling OpenShell must change bundle version hash")
	}

	disabledAgain := withOS
	disabledAgain.OpenShell = nil
	restoredBundle, err := RenderRuntimeBundle(t.Context(), disabledAgain, manifest)
	if err != nil {
		t.Fatalf("render restored default bundle: %v", err)
	}
	rawRestored, err := json.Marshal(restoredBundle)
	if err != nil {
		t.Fatalf("marshal restored bundle: %v", err)
	}
	if !bytes.Equal(rawA, rawRestored) {
		t.Fatalf("disabling OpenShell did not restore byte-for-byte identical default JSON:\nwant=%s\ngot =%s", rawA, rawRestored)
	}
}

func TestRuntimeBundleOpenShellRoundTripAndHashing(t *testing.T) {
	in := bundleFixture(t)
	manifest := fixtureManifest(in)
	baseline, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("baseline render: %v", err)
	}
	baselineStamp := baseline["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]

	imageRef := "us-central1-docker.pkg.dev/project/repo/octogee-openshell-sandbox:v1@sha256:" + strings.Repeat("a", 64)
	in.OpenShell = &OpenShellConfig{
		Image:                   imageRef,
		Workspace:               "builder-dev",
		Mode:                    "mirror",
		Scope:                   "session",
		WorkspaceAccess:         "rw",
		Gateway:                 "local-gw",
		GatewayEndpoint:         "https://127.0.0.1:8443",
		Command:                 "/snap/bin/openshell",
		PolicyPath:              "/etc/octogee/openshell/policy.yaml",
		Providers:               []string{"model-broker", "github-ro", "model-broker"},
		RemoteWorkspaceDir:      "/sandbox/workspace",
		RemoteAgentWorkspaceDir: "/sandbox/agent",
		TimeoutSeconds:          300,
		GPU:                     true,
		ProviderProfiles: []OpenShellProviderProfile{
			{
				ID:             "model-broker",
				DisplayName:    "Model Broker",
				Description:    "Scoped inference provider",
				Category:       "inference",
				CredentialName: "broker_token",
				EnvVar:         "MODEL_BROKER_TOKEN",
				Host:           "broker.example.com",
				Port:           443,
				AllowedIPs:     []string{"203.0.113.10/32"},
				Rules: []OpenShellHTTPRule{
					{Method: "post", Path: "/v1/responses"},
				},
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
	}

	rendered, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("render openshell bundle: %v", err)
	}

	parsed, _ := decodeStrictVMAgentBundle(t, rendered)
	if parsed.OpenShell == nil {
		t.Fatal("expected openshell block in decoded bundle")
	}
	want := &OpenShellConfig{
		Backend:                 "openshell",
		Image:                   imageRef,
		Workspace:               "builder-dev",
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
		TimeoutSeconds:          300,
		GPU:                     true,
		ProviderProfiles: []OpenShellProviderProfile{
			{
				ID:             "model-broker",
				DisplayName:    "Model Broker",
				Description:    "Scoped inference provider",
				Category:       "inference",
				CredentialName: "broker_token",
				EnvVar:         "MODEL_BROKER_TOKEN",
				Host:           "broker.example.com",
				Port:           443,
				AllowedIPs:     []string{"203.0.113.10/32"},
				Rules: []OpenShellHTTPRule{
					{Method: "POST", Path: "/v1/responses"},
				},
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
	}
	if !reflect.DeepEqual(parsed.OpenShell, want) {
		t.Fatalf("round-tripped OpenShell mismatch:\ngot:  %#v\nwant: %#v", parsed.OpenShell, want)
	}

	renderedStamp := rendered["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]
	if rendered["version"] == baseline["version"] || renderedStamp == baselineStamp {
		t.Fatalf("openshell config must affect bundle version and boot fingerprint")
	}

	// Re-rendering with the same OpenShell config (even at a newer timestamp) keeps version and stamp stable.
	in.Previous = rendered
	in.RenderedAt++
	again, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("re-render openshell bundle: %v", err)
	}
	if again["version"] != rendered["version"] {
		t.Fatalf("openshell bundle version drifted on no-op rerender: %v != %v", again["version"], rendered["version"])
	}

	// Mutating any OpenShell field must change both the version and boot fingerprint.
	mutations := []struct {
		name   string
		mutate func(c *OpenShellConfig)
	}{
		{"image", func(c *OpenShellConfig) {
			c.Image = "us-central1-docker.pkg.dev/project/repo/octogee-openshell-sandbox:v2@sha256:" + strings.Repeat("b", 64)
		}},
		{"workspace", func(c *OpenShellConfig) { c.Workspace = "builder-prod" }},
		{"policyPath", func(c *OpenShellConfig) { c.PolicyPath = "/etc/octogee/openshell/policy-v2.yaml" }},
		{"gatewayEndpoint", func(c *OpenShellConfig) { c.GatewayEndpoint = "https://127.0.0.1:9443" }},
		{"providers", func(c *OpenShellConfig) { c.Providers = []string{"model-broker"} }},
		{"mode", func(c *OpenShellConfig) { c.Mode = "remote" }},
		{"scope", func(c *OpenShellConfig) { c.Scope = "agent" }},
		{"workspaceAccess", func(c *OpenShellConfig) { c.WorkspaceAccess = "ro" }},
		{"timeoutSeconds", func(c *OpenShellConfig) { c.TimeoutSeconds = 600 }},
		{"gpu", func(c *OpenShellConfig) { c.GPU = false }},
	}
	for _, tc := range mutations {
		t.Run("hash_changes_on_"+tc.name, func(t *testing.T) {
			cloned := *in.OpenShell
			cloned.Providers = append([]string(nil), in.OpenShell.Providers...)
			tc.mutate(&cloned)
			mutIn := in
			mutIn.OpenShell = &cloned
			mutIn.Serving = true
			mutIn.Previous = rendered
			mutIn.RenderedAt++
			next, err := RenderRuntimeBundle(t.Context(), mutIn, manifest)
			if err != nil {
				t.Fatalf("render mutated openshell bundle (%s): %v", tc.name, err)
			}
			nextStamp := next["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]
			if next["version"] == rendered["version"] || nextStamp == renderedStamp {
				t.Fatalf("mutating %s did not update bundle version/boot fingerprint", tc.name)
			}
		})
	}
}

func TestRuntimeBundleOpenShellDefaultsAndInlinePolicy(t *testing.T) {
	in := bundleFixture(t)
	in.OpenShell = &OpenShellConfig{
		Image: "octogee-openshell-sandbox:local",
		Policy: &OpenShellPolicyConfig{
			LandlockMode:   OpenShellHardRequirementLandlock,
			ReadOnlyPaths:  []string{"/usr", "/lib", "/etc"},
			ReadWritePaths: []string{"/sandbox", "/tmp"},
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "npm_registry",
					Name:     "NPM Registry",
					Host:     "registry.npmjs.org",
					Port:     443,
					Protocol: "rest",
					Rules:    []OpenShellHTTPRule{{Method: "get", Path: "/**"}},
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		},
	}

	rendered, err := RenderRuntimeBundle(t.Context(), in, fixtureManifest(in))
	if err != nil {
		t.Fatalf("render inline policy bundle: %v", err)
	}
	parsed, raw := decodeStrictVMAgentBundle(t, rendered)
	if parsed.OpenShell == nil {
		t.Fatal("missing openshell block")
	}
	if parsed.OpenShell.Backend != "openshell" ||
		parsed.OpenShell.Workspace != "octogee" ||
		parsed.OpenShell.Mode != "mirror" ||
		parsed.OpenShell.Scope != "session" ||
		parsed.OpenShell.WorkspaceAccess != "rw" {
		t.Fatalf("unexpected OpenShell defaults: %#v", parsed.OpenShell)
	}
	if parsed.OpenShell.Policy == nil || len(parsed.OpenShell.Policy.NetworkPolicies) != 1 || parsed.OpenShell.Policy.NetworkPolicies[0].Rules[0].Method != "GET" {
		t.Fatalf("unexpected inline policy: %#v", parsed.OpenShell.Policy)
	}
	if bytes.Contains(raw, []byte(`"policyPath"`)) {
		t.Fatalf("empty policyPath should be omitted via omitempty: %s", string(raw))
	}
}

func TestRuntimeBundleOpenShellValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *OpenShellConfig
		wantErr string
	}{
		{
			name:    "missing_image",
			cfg:     &OpenShellConfig{Workspace: "octogee"},
			wantErr: "openshell image must be a non-empty",
		},
		{
			name:    "whitespace_in_image",
			cfg:     &OpenShellConfig{Image: "registry/image:v1 extra"},
			wantErr: "openshell image must be a non-empty",
		},
		{
			name:    "unsupported_backend",
			cfg:     &OpenShellConfig{Backend: "docker", Image: "img:v1"},
			wantErr: "unsupported openshell backend",
		},
		{
			name:    "invalid_workspace_uppercase",
			cfg:     &OpenShellConfig{Image: "img:v1", Workspace: "Builder"},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name:    "invalid_workspace_double_hyphen",
			cfg:     &OpenShellConfig{Image: "img:v1", Workspace: "a--b"},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name:    "invalid_workspace_too_long",
			cfg:     &OpenShellConfig{Image: "img:v1", Workspace: "abcdefghijklmnopqrst"},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name:    "invalid_workspace_leading_hyphen",
			cfg:     &OpenShellConfig{Image: "img:v1", Workspace: "-bad"},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name:    "invalid_workspace_underscore",
			cfg:     &OpenShellConfig{Image: "img:v1", Workspace: "bad_name"},
			wantErr: "invalid OpenShell workspace",
		},
		{
			name:    "hidden_dot_dir_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "/home/octo/.octogee/policy.yaml"},
			wantErr: "hidden dot-directory segment",
		},
		{
			name:    "hidden_dot_config_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "/home/octo/.config/openshell/policy.yaml"},
			wantErr: "hidden dot-directory segment",
		},
		{
			name:    "hidden_dot_file_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "/etc/octogee/openshell/.policy.yaml"},
			wantErr: "hidden dot-directory segment",
		},
		{
			name:    "relative_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "etc/octogee/policy.yaml"},
			wantErr: "single-line absolute path",
		},
		{
			name:    "traversal_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "/etc/octogee/../policy.yaml"},
			wantErr: "parent directory traversal",
		},
		{
			name:    "root_policy_path",
			cfg:     &OpenShellConfig{Image: "img:v1", PolicyPath: "/"},
			wantErr: "must reference a file",
		},
		{
			name: "both_policy_path_and_inline_policy",
			cfg: &OpenShellConfig{
				Image:      "img:v1",
				PolicyPath: "/etc/octogee/openshell/policy.yaml",
				Policy:     &OpenShellPolicyConfig{LandlockMode: OpenShellHardRequirementLandlock},
			},
			wantErr: "cannot set both policyPath and inline policy",
		},
		{
			name:    "unsupported_mode",
			cfg:     &OpenShellConfig{Image: "img:v1", Mode: "local"},
			wantErr: "unsupported openshell mode",
		},
		{
			name:    "unsupported_scope",
			cfg:     &OpenShellConfig{Image: "img:v1", Scope: "global"},
			wantErr: "unsupported openshell scope",
		},
		{
			name:    "unsupported_workspace_access",
			cfg:     &OpenShellConfig{Image: "img:v1", WorkspaceAccess: "write"},
			wantErr: "unsupported openshell workspaceAccess",
		},
		{
			name:    "invalid_gateway_endpoint_whitespace",
			cfg:     &OpenShellConfig{Image: "img:v1", GatewayEndpoint: "https://127.0.0.1:8443 --flag"},
			wantErr: "invalid openshell gatewayEndpoint",
		},
		{
			name:    "invalid_provider_name",
			cfg:     &OpenShellConfig{Image: "img:v1", Providers: []string{"BAD_PROVIDER"}},
			wantErr: "invalid OpenShell provider name",
		},
		{
			name:    "invalid_remote_workspace_dir",
			cfg:     &OpenShellConfig{Image: "img:v1", RemoteWorkspaceDir: "/etc/workspace"},
			wantErr: "must be under /sandbox or /agent",
		},
		{
			name:    "negative_timeout",
			cfg:     &OpenShellConfig{Image: "img:v1", TimeoutSeconds: -5},
			wantErr: "invalid openshell timeoutSeconds",
		},
		{
			name: "weak_landlock_mode",
			cfg: &OpenShellConfig{
				Image:  "img:v1",
				Policy: &OpenShellPolicyConfig{LandlockMode: "best_effort"},
			},
			wantErr: "unsupported landlockMode",
		},
		{
			name: "forbidden_metadata_host",
			cfg: &OpenShellConfig{
				Image: "img:v1",
				Policy: &OpenShellPolicyConfig{
					NetworkPolicies: []OpenShellNetworkPolicy{
						{Key: "meta", Host: "169.254.169.254", Port: 80, Binaries: []string{"/usr/bin/curl"}},
					},
				},
			},
			wantErr: "link-local/metadata range",
		},
		{
			name: "forbidden_writable_etc",
			cfg: &OpenShellConfig{
				Image: "img:v1",
				Policy: &OpenShellPolicyConfig{
					ReadWritePaths: []string{"/etc/octogee"},
				},
			},
			wantErr: "/etc must not be writable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := bundleFixture(t)
			in.OpenShell = tc.cfg
			_, err := RenderRuntimeBundle(t.Context(), in, fixtureManifest(in))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestRuntimeBundleOpenShellRejectsConflictingSandboxBackendEnv(t *testing.T) {
	in := bundleFixture(t)
	in.OpenShell = &OpenShellConfig{Image: "octogee-openshell-sandbox:local"}
	manifest := "kind: Deployment\nspec:\n  template:\n    spec:\n      initContainers:\n      - name: fix-perms\n        image: registry/octogee-gateway:" + in.Options.ImageTag + "\n      containers:\n      - name: gateway\n        image: registry/octogee-gateway:" + in.Options.ImageTag + "\n        env:\n        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n        - name: OCTOGEE_SANDBOX_BACKEND\n          value: docker\n      - name: gateway-edge\n        image: registry/gateway-edge:" + in.Options.GatewayEdgeImageTag + "\n"
	_, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err == nil || !strings.Contains(err.Error(), "conflicting OCTOGEE_SANDBOX_BACKEND") {
		t.Fatalf("expected conflicting OCTOGEE_SANDBOX_BACKEND error, got %v", err)
	}
}

func TestVMRuntimeBundleOpenShellFromGatewayChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	in := bundleFixture(t)
	args, err := BuildTemplateArgs(in.Options, ReleaseNameForGateway(in.Options.GatewayID), "")
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, "--set", "runtimeKind=gce-vm,computerDesktop=omarchy,gatewayEdge.enabled=true,gatewayEdge.publicAppOrigins[0]=https://app.example.com")
	renderedYAML, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, renderedYAML)
	}

	defaultBundle, err := RenderRuntimeBundle(t.Context(), in, string(renderedYAML))
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := defaultBundle["openshell"]; exists {
		t.Fatal("default chart render must not include openshell")
	}

	in.OpenShell = &OpenShellConfig{
		Image:           "registry/octogee-openshell-sandbox:v1@sha256:" + strings.Repeat("c", 64),
		Workspace:       "octogee",
		GatewayEndpoint: "https://127.0.0.1:8443",
		PolicyPath:      "/etc/octogee/openshell/policy.yaml",
		Providers:       []string{"model-broker"},
	}
	osBundle, err := RenderRuntimeBundle(t.Context(), in, string(renderedYAML))
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := decodeStrictVMAgentBundle(t, osBundle)
	if parsed.OpenShell == nil || parsed.OpenShell.Backend != "openshell" || parsed.OpenShell.PolicyPath != "/etc/octogee/openshell/policy.yaml" {
		t.Fatalf("unexpected OpenShell block from gateway chart: %#v", parsed.OpenShell)
	}
	if osBundle["version"] == defaultBundle["version"] {
		t.Fatal("OpenShell chart bundle must have a distinct version hash from non-OpenShell bundle")
	}
}
