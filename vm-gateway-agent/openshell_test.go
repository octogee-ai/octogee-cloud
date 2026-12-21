package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func openshellBundleFixture() *GatewayVmRuntimeBundle {
	b := homeBundleFixture()
	b.OpenShell = &GatewayVmOpenShellConfig{
		Backend:   OpenShellBackend,
		Image:     "octogee-openshell-sandbox:local",
		Workspace: "builder-bob",
		Providers: []string{"staging-api"},
		ProviderProfiles: []OpenShellProviderProfile{
			{
				ID:          "staging-api",
				DisplayName: "Staging API",
				Category:    "other",
				EnvVar:      "STAGING_API_TOKEN",
				Host:        "host.openshell.internal",
				Port:        4040,
				AllowedIPs:  []string{"10.0.0.0/8"},
				Rules: []OpenShellHTTPRule{
					{Method: "POST", Path: "/v1/staging/verify"},
				},
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
		Policy: &OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:        "staging_verify",
					Name:       "staging-verify",
					Host:       "host.openshell.internal",
					Port:       4040,
					AllowedIPs: []string{"10.0.0.0/8"},
					Rules: []OpenShellHTTPRule{
						{Method: "GET", Path: "/healthz"},
						{Method: "POST", Path: "/v1/staging/verify"},
					},
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		},
	}
	return b
}

func TestValidateOpenShellWorkspace(t *testing.T) {
	for _, good := range []string{"octogee", "team-orders-1", "a", "a123456789012345678"} {
		got, err := ValidateOpenShellWorkspace(good)
		if err != nil || got != good {
			t.Fatalf("ValidateOpenShellWorkspace(%q) = (%q, %v), want (%q, nil)", good, got, err, good)
		}
	}
	for _, bad := range []string{"", "-bad", "bad-", "bad--name", "UPPERCASE", strings.Repeat("a", 20), "bad_name", "bad space"} {
		if _, err := ValidateOpenShellWorkspace(bad); err == nil {
			t.Fatalf("expected error for invalid workspace %q", bad)
		}
	}
}

func TestValidateOpenShellPolicyPath(t *testing.T) {
	for _, good := range []string{
		"/etc/octogee/openshell/policy.yaml",
		"/srv/octogee/openshell/policy.yaml",
		"/home/octo/octogee-cloud-home/policy.yaml",
	} {
		got, err := ValidateOpenShellPolicyPath(good)
		if err != nil || got != good {
			t.Fatalf("ValidateOpenShellPolicyPath(%q) = (%q, %v), want (%q, nil)", good, got, err, good)
		}
	}
	for _, bad := range []string{
		"",
		"relative/policy.yaml",
		"/",
		"/home/octo/.octogee-cloud/policy.yaml",
		"/home/node/.openclaw/policy.yaml",
		"/srv/octogee/.hidden/policy.yaml",
		"/srv/octogee/openshell/.policy.yaml",
		"/srv/octogee/openshell/../policy.yaml",
		"/etc/octogee/policy.yaml\nmalicious",
	} {
		if _, err := ValidateOpenShellPolicyPath(bad); err == nil {
			t.Fatalf("expected error for invalid/hidden policy path %q", bad)
		}
	}
}

func TestRenderOpenShellPolicy(t *testing.T) {
	t.Run("strict deny-all defaults", func(t *testing.T) {
		yaml, err := RenderOpenShellPolicy(nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"version: 1",
			"include_workdir: true",
			"compatibility: hard_requirement",
			"run_as_user: sandbox",
			"run_as_group: sandbox",
			`    - "/sandbox"`,
			`    - "/tmp"`,
			`    - "/usr"`,
		} {
			if !strings.Contains(yaml, want) {
				t.Fatalf("default policy missing %q:\n%s", want, yaml)
			}
		}
		if strings.Contains(yaml, "network_policies:") {
			t.Fatalf("default policy should omit network_policies:\n%s", yaml)
		}
	})

	t.Run("binary-scoped L7 egress", func(t *testing.T) {
		yaml, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:        "staging_verify",
					Name:       "staging-verify",
					Host:       "host.openshell.internal",
					Port:       4040,
					AllowedIPs: []string{"10.0.0.0/8"},
					Rules: []OpenShellHTTPRule{
						{Method: "GET", Path: "/healthz"},
						{Method: "POST", Path: "/v1/staging/verify"},
					},
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"network_policies:",
			"  staging_verify:",
			`    name: "staging-verify"`,
			"      - host: host.openshell.internal",
			"        port: 4040",
			"        protocol: rest",
			"        enforcement: enforce",
			`        allowed_ips: ["10.0.0.0/8"]`,
			`          - allow: { method: GET, path: "/healthz" }`,
			`          - allow: { method: POST, path: "/v1/staging/verify" }`,
			`      - path: "/usr/local/bin/node"`,
		} {
			if !strings.Contains(yaml, want) {
				t.Fatalf("scoped policy missing %q:\n%s", want, yaml)
			}
		}
	})

	t.Run("enforces hard_requirement landlock and rejects injection or unsafe paths", func(t *testing.T) {
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{LandlockMode: "best_effort"}); err == nil {
			t.Fatal("expected best_effort landlockMode to be rejected on dedicated VMs")
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			ReadWritePaths: []string{"/sandbox", "/work/.git"},
		}); err == nil || !strings.Contains(err.Error(), ".git") {
			t.Fatalf("expected .git path rejection, got %v", err)
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			ReadOnlyPaths: []string{"/usr", "/var/run/secrets/octogee-gateway-broker"},
		}); err == nil {
			t.Fatal("expected /var/run/secrets path rejection")
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			ReadOnlyPaths: []string{"/usr", "/var/run/docker.sock"},
		}); err == nil {
			t.Fatal("expected docker.sock path rejection")
		}
		for _, ancestor := range []string{"/", "/run", "/var", "/var/run", "/srv", "/srv/octogee"} {
			if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
				ReadOnlyPaths: []string{"/usr", ancestor},
			}); err == nil {
				t.Fatalf("expected forbidden host-path ancestor %q to be rejected in readOnlyPaths", ancestor)
			}
			if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
				ReadWritePaths: []string{"/sandbox", ancestor},
			}); err == nil {
				t.Fatalf("expected forbidden host-path ancestor %q to be rejected in readWritePaths", ancestor)
			}
		}
		for _, rwForbidden := range []string{"/etc", "/etc/octogee", "/etc/octogee-registry-credentials"} {
			if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
				ReadWritePaths: []string{"/sandbox", rwForbidden},
			}); err == nil {
				t.Fatalf("expected %q to be rejected in readWritePaths", rwForbidden)
			}
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			ReadOnlyPaths: []string{"/usr", "/etc/octogee-registry-credentials"},
		}); err == nil {
			t.Fatal("expected /etc/octogee-registry-credentials to be rejected in readOnlyPaths")
		}
		for _, commentSmuggle := range []string{"/etc #", "/var/run/secrets #", "/sandbox/ok #comment", "/etc ", " /sandbox"} {
			if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
				ReadWritePaths: []string{"/sandbox", commentSmuggle},
			}); err == nil {
				t.Fatalf("expected YAML comment/whitespace smuggling path %q to be rejected in readWritePaths", commentSmuggle)
			}
			if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
				ReadOnlyPaths: []string{"/usr", commentSmuggle},
			}); err == nil {
				t.Fatalf("expected YAML comment/whitespace smuggling path %q to be rejected in readOnlyPaths", commentSmuggle)
			}
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{Key: "bad", Host: "example.com", Port: 443, Binaries: nil},
			},
		}); err == nil || !strings.Contains(err.Error(), "at least one allowed binary") {
			t.Fatalf("expected missing binaries error, got %v", err)
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "inject",
					Name:     "safe\n    endpoints:\n      - host: evil.example",
					Host:     "host.openshell.internal",
					Port:     4040,
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		}); err == nil || !strings.Contains(err.Error(), "single-line text") {
			t.Fatalf("expected YAML injection rejection for name, got %v", err)
		}
		if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "bad_proto",
					Host:     "host.openshell.internal",
					Port:     4040,
					Protocol: "rest\n        access: full",
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		}); err == nil || !strings.Contains(err.Error(), "unsupported protocol") {
			t.Fatalf("expected protocol injection rejection, got %v", err)
		}
	})
}

func TestOpenShellBlocksMetadataAccess(t *testing.T) {
	forbiddenHosts := []string{
		"169.254.169.254",
		"169.254.0.1",
		"::ffff:169.254.169.254",
		"metadata.google.internal",
		"metadata.google.internal.",
		"sub.metadata.google.internal",
		"metadata.goog",
		"metadata",
		"0.0.0.0",
		"::",
		"fe80::1",
		"*",
		"*.example.com",
		"2852039166",
		"0xa9fea9fe",
		"0251.0376.0251.0376",
		"[2001:db8::1]",
		"[::ffff:169.254.169.254]",
		"fe80::1%eth0",
	}
	for _, host := range forbiddenHosts {
		_, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "meta",
					Host:     host,
					Port:     80,
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		})
		if err == nil {
			t.Fatalf("expected metadata/unsafe host %q to be rejected in network policy", host)
		}
		_, err = RenderOpenShellProviderProfile(OpenShellProviderProfile{
			ID:       "meta-prov",
			EnvVar:   "META_TOK",
			Host:     host,
			Port:     80,
			Binaries: []string{"/usr/local/bin/node"},
		})
		if err == nil {
			t.Fatalf("expected metadata/unsafe host %q to be rejected in provider profile", host)
		}
	}

	forbiddenCIDRs := []string{
		"169.254.169.254",
		"169.254.169.254/32",
		"169.254.0.0/16",
		"169.0.0.0/8",
		"0.0.0.0/0",
		"128.0.0.0/1",
		"::ffff:169.254.169.254/128",
		"fe80::/10",
		"::/0",
	}
	for _, cidr := range forbiddenCIDRs {
		_, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:        "meta_cidr",
					Host:       "api.example.com",
					Port:       443,
					AllowedIPs: []string{cidr},
					Binaries:   []string{"/usr/local/bin/node"},
				},
			},
		})
		if err == nil {
			t.Fatalf("expected metadata-overlapping allowedIps %q to be rejected", cidr)
		}
	}
}

func TestRenderOpenShellProviderProfile(t *testing.T) {
	yaml, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:          "staging-api",
		DisplayName: "Staging API",
		Category:    "other",
		EnvVar:      "STAGING_API_TOKEN",
		Host:        "host.openshell.internal",
		Port:        4040,
		AllowedIPs:  []string{"10.0.0.0/8"},
		Rules:       []OpenShellHTTPRule{{Method: "POST", Path: "/v1/staging/verify"}},
		Binaries:    []string{"/usr/local/bin/node"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"id: staging-api\n",
		"display_name: \"Staging API\"\n",
		"category: other\n",
		"inference_capable: false\n",
		"env_vars: [STAGING_API_TOKEN]\n",
		"binaries: [\"/usr/local/bin/node\"]\n",
	} {
		if !strings.Contains(yaml, want) {
			t.Fatalf("provider profile missing %q:\n%s", want, yaml)
		}
	}

	multiBin, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:       "multi-bin",
		EnvVar:   "MULTI_TOKEN",
		Host:     "host.openshell.internal",
		Port:     4040,
		Binaries: []string{"/usr/local/bin/node", "/usr/bin/python3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(multiBin, `binaries: ["/usr/local/bin/node","/usr/bin/python3"]`+"\n") {
		t.Fatalf("expected quoted binaries list, got:\n%s", multiBin)
	}

	if _, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:       "bad-cat",
		Category: "custom",
		EnvVar:   "TOK",
		Host:     "example.com",
		Binaries: []string{"/usr/local/bin/node"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported provider profile category") {
		t.Fatalf("expected category error, got %v", err)
	}
	if _, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:          "inject-desc",
		Description: "ok\nendpoints:\n  - host: evil.example",
		EnvVar:      "TOK",
		Host:        "host.openshell.internal",
		Port:        4040,
		Binaries:    []string{"/usr/local/bin/node"},
	}); err == nil || !strings.Contains(err.Error(), "single-line text") {
		t.Fatalf("expected description injection error, got %v", err)
	}
	if _, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:             "bad-cred",
		CredentialName: "api_token\n  - name: extra",
		EnvVar:         "TOK",
		Host:           "host.openshell.internal",
		Port:           4040,
		Binaries:       []string{"/usr/local/bin/node"},
	}); err == nil || !strings.Contains(err.Error(), "invalid provider credentialName") {
		t.Fatalf("expected credentialName error, got %v", err)
	}
	if _, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:       "inject-bin",
		EnvVar:   "TOK",
		Host:     "host.openshell.internal",
		Port:     4040,
		Binaries: []string{"/usr/local/bin/node, /usr/bin/curl]"},
	}); err == nil {
		t.Fatal("expected binary YAML flow injection error")
	}
}

func TestBuildOpenShellOpenClawFragmentInvariants(t *testing.T) {
	cfg := &GatewayVmOpenShellConfig{
		Backend:   OpenShellBackend,
		Image:     "octogee-openshell-sandbox:local",
		Workspace: "workshop",
		Providers: []string{"staging-api", "staging-api"},
		Gateway:   "openshell",
	}
	frag, err := BuildOpenShellOpenClawFragment(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if frag.Agents.Defaults.Sandbox.Backend != "openshell" || frag.Agents.Defaults.Sandbox.Mode != "all" {
		t.Fatalf("unexpected sandbox config: %+v", frag.Agents.Defaults.Sandbox)
	}
	if frag.Agents.Defaults.Sandbox.Scope != "session" || frag.Agents.Defaults.Sandbox.WorkspaceAccess != "rw" {
		t.Fatalf("unexpected sandbox defaults: %+v", frag.Agents.Defaults.Sandbox)
	}
	if frag.Tools.Elevated.Enabled {
		t.Fatal("tools.elevated.enabled must always be false")
	}
	entry := frag.Plugins.Entries["openshell"]
	if !entry.Enabled || entry.Config.AutoProviders {
		t.Fatalf("expected openshell plugin enabled with autoProviders=false, got %+v", entry)
	}
	if entry.Config.Mode != "mirror" || entry.Config.Policy != "/etc/octogee/openshell/policy.yaml" {
		t.Fatalf("unexpected plugin config: %+v", entry.Config)
	}
	if !reflect.DeepEqual(entry.Config.Providers, []string{"staging-api"}) {
		t.Fatalf("providers = %v, want [staging-api]", entry.Config.Providers)
	}
	if entry.Config.Gateway != "openshell" || entry.Config.TimeoutSeconds != 180 {
		t.Fatalf("unexpected gateway/timeout: %+v", entry.Config)
	}

	// Verify explicit non-hidden policyPath conflicts with inline policy
	if _, err := BuildOpenShellOpenClawFragment(&GatewayVmOpenShellConfig{
		Backend:    OpenShellBackend,
		Image:      "octogee-openshell-sandbox:local",
		PolicyPath: "/etc/octogee/custom-policy.yaml",
		Policy:     &OpenShellPolicyConfig{},
	}); err == nil {
		t.Fatal("expected error when both policyPath and inline policy are set")
	}
}

func TestEvaluateSandboxEnvHygiene(t *testing.T) {
	clean := EvaluateSandboxEnvHygiene(
		"USER=sandbox\nSTAGING_API_TOKEN=openshell:resolve:env:v123_STAGING_API_TOKEN\n",
		[]string{"STAGING_API_TOKEN"},
	)
	if !clean.OK || len(clean.Findings) != 0 {
		t.Fatalf("expected clean hygiene, got %+v", clean)
	}

	leaked := EvaluateSandboxEnvHygiene(
		"GITHUB_TOKEN=ghp_example\nOPENCLAW_AGENT_STORE_DSN=postgres://secret\nSTAGING_API_TOKEN=raw-secret\n",
		[]string{"STAGING_API_TOKEN"},
	)
	if leaked.OK || len(leaked.Findings) != 3 {
		t.Fatalf("expected 3 findings, got %+v", leaked)
	}
}

func TestPlanBundleWithOpenShell(t *testing.T) {
	ctx := PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242", DesktopAuth: true}

	t.Run("non-OpenShell bundle plan is 100% unchanged", func(t *testing.T) {
		b := homeBundleFixture()
		plan, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		gw := plan.Services[0]
		if _, hasLabel := gw.Config.Labels[OpenShellPolicyLabel]; hasLabel {
			t.Fatal("non-OpenShell gateway must not carry openshell policy label")
		}
		for _, bind := range *gw.Config.HostConfig.Binds {
			if strings.Contains(bind, "openshell") {
				t.Fatalf("non-OpenShell gateway must not bind openshell dir: %s", bind)
			}
		}
		for _, env := range *gw.Config.Env {
			if strings.HasPrefix(env, "OCTOGEE_SANDBOX_BACKEND=") || strings.HasPrefix(env, "OCTOGEE_OPENSHELL_") {
				t.Fatalf("non-OpenShell gateway must not have openshell env: %s", env)
			}
		}
	})

	t.Run("only the local OpenShell client receives the read-only mTLS directory", func(t *testing.T) {
		b := openshellBundleFixture()
		b.OpenShell.Gateway = "openshell"
		for _, endpoint := range []string{"https://127.0.0.1:17670", "https://remote.example:17670"} {
			b.OpenShell.GatewayEndpoint = endpoint
			plan, err := PlanBundle(b, ctx)
			if err != nil {
				t.Fatal(err)
			}
			for i, service := range plan.Services {
				binds := strings.Join(*service.Config.HostConfig.Binds, "\n")
				want := i == 0 && endpoint == "https://127.0.0.1:17670"
				if strings.Contains(binds, "/var/lib/octogee/openshell/known_hosts:/home/node/.config/openshell/known_hosts:rw") != want {
					t.Fatalf("unexpected SSH state mount for %s service %d: %s", endpoint, i, binds)
				}
				if strings.Contains(binds, "/var/lib/octogee/openshell/client:/home/node/.config/openshell/gateways/openshell/mtls:ro") != want {
					t.Fatalf("unexpected mounts for %s service %d: %s", endpoint, i, binds)
				}
			}
		}
	})

	t.Run("opt-in OpenShell wires gateway only and reacts to policy changes", func(t *testing.T) {
		b := openshellBundleFixture()
		plan, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		gw := plan.Services[0]
		edge := plan.Services[1]

		if gw.Config.Labels[OpenShellPolicyLabel] == "" {
			t.Fatal("expected openshell policy label on gateway")
		}
		if _, ok := edge.Config.Labels[OpenShellPolicyLabel]; ok {
			t.Fatal("gateway-edge must not carry openshell policy label")
		}
		if _, ok := plan.Init.Config.Labels[OpenShellPolicyLabel]; ok {
			t.Fatal("init container must not carry openshell policy label")
		}

		wantBind := "/srv/octogee/openshell:/etc/octogee/openshell:ro"
		hasBind := false
		for _, bind := range *gw.Config.HostConfig.Binds {
			if bind == wantBind {
				hasBind = true
			}
		}
		if !hasBind {
			t.Fatalf("gateway binds missing %q: %v", wantBind, *gw.Config.HostConfig.Binds)
		}
		for _, bind := range *edge.Config.HostConfig.Binds {
			if strings.Contains(bind, "openshell") {
				t.Fatalf("gateway-edge must not mount openshell dir: %s", bind)
			}
		}

		gwEnv := strings.Join(*gw.Config.Env, "\n")
		for _, want := range []string{
			"OCTOGEE_SANDBOX_BACKEND=openshell",
			"OCTOGEE_OPENSHELL_POLICY_PATH=/etc/octogee/openshell/policy.yaml",
			"OCTOGEE_OPENSHELL_CONFIG_PATH=/etc/octogee/openshell/openclaw-sandbox.json",
			"OCTOGEE_OPENSHELL_WORKSPACE=builder-bob",
			"OCTOGEE_OPENSHELL_IMAGE=octogee-openshell-sandbox:local",
			"OCTOGEE_OPENSHELL_PROVIDERS=staging-api",
		} {
			if !strings.Contains(gwEnv, want) {
				t.Fatalf("gateway env missing %q:\n%s", want, gwEnv)
			}
		}
		for _, env := range *edge.Config.Env {
			if strings.Contains(env, "OPENSHELL") || strings.HasPrefix(env, "OCTOGEE_SANDBOX_BACKEND=") {
				t.Fatalf("gateway-edge must not inherit openshell env: %s", env)
			}
		}

		// Policy-only edit keeps both gateway and gateway-edge SpecVersions stable for zero-restart hot-reload
		b2 := openshellBundleFixture()
		b2.OpenShell.Policy.NetworkPolicies[0].Rules = append(
			b2.OpenShell.Policy.NetworkPolicies[0].Rules,
			OpenShellHTTPRule{Method: "GET", Path: "/v1/status"},
		)
		plan2, err := PlanBundle(b2, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if SpecVersion(plan.Services[0]) != SpecVersion(plan2.Services[0]) {
			t.Fatal("expected gateway SpecVersion to remain stable when only OpenShell policy rules change")
		}
		if SpecVersion(plan.Services[1]) != SpecVersion(plan2.Services[1]) {
			t.Fatal("expected gateway-edge SpecVersion to remain stable when OpenShell policy changes")
		}
	})

	t.Run("rejects hidden StateRoot for snap confinement", func(t *testing.T) {
		b := openshellBundleFixture()
		if _, err := PlanBundle(b, PlanContext{StateRoot: "/home/octo/.octogee", InstanceID: "4242"}); err == nil || !strings.Contains(err.Error(), "hidden dot-directory") {
			t.Fatalf("expected hidden StateRoot error, got %v", err)
		}
	})

	t.Run("rejects conflicting OCTOGEE_SANDBOX_BACKEND env var", func(t *testing.T) {
		b := openshellBundleFixture()
		b.Containers[0].Env["OCTOGEE_SANDBOX_BACKEND"] = "docker"
		if _, err := PlanBundle(b, ctx); err == nil || !strings.Contains(err.Error(), "conflicting OCTOGEE_SANDBOX_BACKEND") {
			t.Fatalf("expected conflicting backend error, got %v", err)
		}
	})

	t.Run("explicit non-hidden policyPath skips host policy.yaml write and propagates path", func(t *testing.T) {
		b := homeBundleFixture()
		b.OpenShell = &GatewayVmOpenShellConfig{
			Backend:         OpenShellBackend,
			Image:           "octogee-openshell-sandbox:local",
			PolicyPath:      "/etc/octogee/custom-policy.yaml",
			GatewayEndpoint: "https://127.0.0.1:8443",
			Command:         "/snap/bin/openshell",
		}
		plan, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		gwEnv := strings.Join(*plan.Services[0].Config.Env, "\n")
		for _, want := range []string{
			"OCTOGEE_OPENSHELL_POLICY_PATH=/etc/octogee/custom-policy.yaml",
			"OCTOGEE_OPENSHELL_GATEWAY_ENDPOINT=https://127.0.0.1:8443",
			"OCTOGEE_OPENSHELL_COMMAND=/snap/bin/openshell",
		} {
			if !strings.Contains(gwEnv, want) {
				t.Fatalf("gateway env missing %q:\n%s", want, gwEnv)
			}
		}
		afs := newFakeAgentFs(nil)
		res, err := MaterializeOpenShellState(afs, "/srv/octogee", b.OpenShell)
		if err != nil {
			t.Fatal(err)
		}
		if res.PolicyHostPath != "" {
			t.Fatalf("expected empty PolicyHostPath for external policyPath, got %q", res.PolicyHostPath)
		}
		if _, exists := afs.files["/srv/octogee/openshell/policy.yaml"]; exists {
			t.Fatal("should not write managed policy.yaml when external policyPath is configured")
		}
		if _, exists := afs.files["/srv/octogee/openshell/openclaw-sandbox.json"]; !exists {
			t.Fatal("expected openclaw-sandbox.json to be materialized")
		}
	})

	t.Run("ImagesToPull skips local sandbox tags and includes pinned remote registry images", func(t *testing.T) {
		localBundle := openshellBundleFixture()
		imgs := ImagesToPull(localBundle)
		if len(imgs) != 2 {
			t.Fatalf("local openshell image should not be added to ImagesToPull, got %v", imgs)
		}

		pinned := "us-central1-docker.pkg.dev/octogee/octogee/openshell-sandbox:main.abc@sha256:" + strings.Repeat("a", 64)
		remoteBundle := openshellBundleFixture()
		remoteBundle.OpenShell.Image = pinned
		imgs2 := ImagesToPull(remoteBundle)
		if len(imgs2) != 3 || imgs2[2] != pinned {
			t.Fatalf("expected pinned remote sandbox image in ImagesToPull, got %v", imgs2)
		}
	})
}

func TestAgentConvergeOnceWithOpenShell(t *testing.T) {
	t.Run("rejects unsafe OpenShell bundle during FetchRuntimeBundle", func(t *testing.T) {
		bad := openshellBundleFixture()
		bad.OpenShell.Policy.NetworkPolicies[0].Host = "169.254.169.254"
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bad, nil) }, nil, nil, nil, nil, "")
		if _, err := FetchRuntimeBundle(context.Background(), h.d, false); err == nil {
			t.Fatal("expected FetchRuntimeBundle to reject OpenShell bundle allowing metadata host 169.254.169.254")
		}
	})

	t.Run("materializes policy/config/profiles and replaces only gateway on policy update", func(t *testing.T) {
		bundle := openshellBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundle, nil) }, nil, nil, nil, nil, "")

		state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		policyFile, ok := h.afs.files["/srv/octogee/openshell/policy.yaml"]
		if !ok {
			t.Fatal("expected /srv/octogee/openshell/policy.yaml to be materialized")
		}
		if policyFile.mode != 0o644 || !strings.Contains(policyFile.content, "compatibility: hard_requirement") {
			t.Fatalf("unexpected policy file: mode=%o content=%s", policyFile.mode, policyFile.content)
		}
		if !strings.Contains(policyFile.content, "host: host.openshell.internal") {
			t.Fatalf("policy file missing expected endpoint:\n%s", policyFile.content)
		}

		cfgFile, ok := h.afs.files["/srv/octogee/openshell/openclaw-sandbox.json"]
		if !ok {
			t.Fatal("expected /srv/octogee/openshell/openclaw-sandbox.json to be materialized")
		}
		var frag OpenShellOpenClawFragment
		if err := json.Unmarshal([]byte(cfgFile.content), &frag); err != nil {
			t.Fatalf("invalid materialized openclaw-sandbox.json: %v", err)
		}
		if frag.Agents.Defaults.Sandbox.Backend != "openshell" || frag.Plugins.Entries["openshell"].Config.AutoProviders || frag.Tools.Elevated.Enabled {
			t.Fatalf("materialized config violated safety invariants: %+v", frag)
		}

		provFile, ok := h.afs.files["/srv/octogee/openshell/providers/staging-api.yaml"]
		if !ok || !strings.Contains(provFile.content, "id: staging-api") {
			t.Fatalf("expected materialized provider profile, got ok=%v content=%q", ok, provFile.content)
		}

		// Verify root ownership (0:0) so uid 1000 gateway cannot tamper with policy
		rootOwnedPolicy := false
		for _, ch := range h.afs.chownCalls {
			if ch.path == "/srv/octogee/openshell/policy.yaml" && ch.uid == 0 && ch.gid == 0 {
				rootOwnedPolicy = true
			}
		}
		if !rootOwnedPolicy {
			t.Fatalf("expected policy.yaml to be chowned 0:0, calls=%+v", h.afs.chownCalls)
		}

		// Second steady tick is idempotent and does not recreate containers
		h.docker.mu.Lock()
		h.docker.log = nil
		h.docker.mu.Unlock()
		state, err = ConvergeOnce(context.Background(), h.d, state, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.docker.mu.Lock()
		steadyLog := append([]string{}, h.docker.log...)
		h.docker.mu.Unlock()
		for _, entry := range steadyLog {
			if strings.HasPrefix(entry, "POST /containers/create") {
				t.Fatalf("unexpected container recreation on steady tick: %v", steadyLog)
			}
		}

		// Update policy rules -> should recreate ONLY octogee-gateway, not octogee-gateway-edge
		updated := openshellBundleFixture()
		updated.Version = "v2"
		updated.OpenShell.Policy.NetworkPolicies[0].Rules = append(
			updated.OpenShell.Policy.NetworkPolicies[0].Rules,
			OpenShellHTTPRule{Method: "GET", Path: "/v1/ping"},
		)
		bundle = updated
		h.docker.mu.Lock()
		h.docker.log = nil
		h.docker.mu.Unlock()

		if _, err := ConvergeOnce(context.Background(), h.d, state, nil, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h.afs.files["/srv/octogee/openshell/policy.yaml"].content, `path: "/v1/ping"`) {
			t.Fatal("expected policy.yaml to be updated on disk")
		}
		h.docker.mu.Lock()
		updateLog := append([]string{}, h.docker.log...)
		h.docker.mu.Unlock()
		replacedGateway := false
		replacedEdge := false
		execReload := false
		for _, entry := range updateLog {
			if entry == "POST /containers/octogee-gateway/start" {
				replacedGateway = true
			}
			if entry == "POST /containers/octogee-gateway-edge/start" {
				replacedEdge = true
			}
			if entry == "POST /containers/octogee-gateway/exec" {
				execReload = true
			}
		}
		if replacedGateway || replacedEdge || !execReload {
			t.Fatalf("expected zero-restart exec hot-reload without replacing containers, log=%v", updateLog)
		}
	})

	t.Run("targeted gateway replacement pulls updated pinned remote OpenShell sandbox image", func(t *testing.T) {
		img1 := "us-central1-docker.pkg.dev/octogee/octogee/openshell-sandbox:v1@sha256:" + strings.Repeat("1", 64)
		img2 := "us-central1-docker.pkg.dev/octogee/octogee/openshell-sandbox:v2@sha256:" + strings.Repeat("2", 64)
		bundle := openshellBundleFixture()
		bundle.OpenShell.Image = img1
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundle, nil) }, nil, nil, nil, nil, "")
		var pulledMu sync.Mutex
		var pulled []string
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == "GET" && strings.HasPrefix(reqPath, "/images/") {
				return &DockerResponse{Status: 404, Body: map[string]any{}}, true, nil
			}
			if method == "POST" && strings.HasPrefix(reqPath, "/images/create") {
				pulledMu.Lock()
				pulled = append(pulled, reqPath)
				pulledMu.Unlock()
				return &DockerResponse{Status: 200, Body: `{"status":"ok"}`}, true, nil
			}
			return nil, false, nil
		}
		state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		pulledMu.Lock()
		pulled = nil
		pulledMu.Unlock()
		updated := openshellBundleFixture()
		updated.Version = "v2"
		updated.OpenShell.Image = img2
		bundle = updated
		if _, err := ConvergeOnce(context.Background(), h.d, state, nil, nil); err != nil {
			t.Fatal(err)
		}
		pulledMu.Lock()
		pullsSnapshot := append([]string{}, pulled...)
		pulledMu.Unlock()
		foundNewSandboxPull := false
		for _, p := range pullsSnapshot {
			if strings.Contains(p, "openshell-sandbox") && strings.Contains(p, strings.Repeat("2", 64)) {
				foundNewSandboxPull = true
			}
		}
		if !foundNewSandboxPull {
			t.Fatalf("expected ApplyServices to pull updated pinned OpenShell sandbox image, pulls=%v", pullsSnapshot)
		}
	})

	t.Run("non-OpenShell VM writes nothing under openshell/", func(t *testing.T) {
		bundle := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundle, nil) }, nil, nil, nil, nil, "")
		if _, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatal(err)
		}
		for p := range h.afs.files {
			if strings.Contains(p, "openshell") {
				t.Fatalf("non-OpenShell VM should not write %s", p)
			}
		}
	})
}

func TestOpenShellIPv6HostYAMLQuoting(t *testing.T) {
	policyYAML, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
		NetworkPolicies: []OpenShellNetworkPolicy{
			{
				Key:      "ipv6_api",
				Host:     "2001:db8::1",
				Port:     443,
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
	})
	if err != nil {
		t.Fatalf("expected bare IPv6 host to be accepted, got %v", err)
	}
	if !strings.Contains(policyYAML, `      - host: "2001:db8::1"`) {
		t.Fatalf("expected bare IPv6 host to be YAML-quoted, got:\n%s", policyYAML)
	}

	providerYAML, err := RenderOpenShellProviderProfile(OpenShellProviderProfile{
		ID:       "ipv6-prov",
		EnvVar:   "IPV6_API_TOKEN",
		Host:     "2001:db8::1",
		Port:     443,
		Binaries: []string{"/usr/local/bin/node"},
	})
	if err != nil {
		t.Fatalf("expected bare IPv6 provider host to be accepted, got %v", err)
	}
	if !strings.Contains(providerYAML, `  - host: "2001:db8::1"`) {
		t.Fatalf("expected bare IPv6 provider host to be YAML-quoted, got:\n%s", providerYAML)
	}

	if _, err := RenderOpenShellPolicy(&OpenShellPolicyConfig{
		NetworkPolicies: []OpenShellNetworkPolicy{
			{Key: "bad_v6", Host: "[2001:db8::1]", Port: 443, Binaries: []string{"/usr/local/bin/node"}},
		},
	}); err == nil {
		t.Fatal("expected bracketed IPv6 host to be rejected")
	}
}

func TestMaterializeOpenShellStatePrunesStalePolicyAndProviders(t *testing.T) {
	afs := newFakeAgentFs(nil)

	initial := &GatewayVmOpenShellConfig{
		Backend:   OpenShellBackend,
		Image:     "octogee-openshell-sandbox:local",
		Workspace: "builder-bob",
		Providers: []string{"staging-api", "billing-api"},
		ProviderProfiles: []OpenShellProviderProfile{
			{
				ID:       "staging-api",
				EnvVar:   "STAGING_API_TOKEN",
				Host:     "host.openshell.internal",
				Port:     4040,
				Binaries: []string{"/usr/local/bin/node"},
			},
			{
				ID:       "billing-api",
				EnvVar:   "BILLING_API_TOKEN",
				Host:     "billing.example.com",
				Port:     443,
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
		Policy: &OpenShellPolicyConfig{},
	}

	res1, err := MaterializeOpenShellState(afs, "/srv/octogee", initial)
	if err != nil {
		t.Fatal(err)
	}
	if !res1.Changed {
		t.Fatal("expected initial materialization to report Changed=true")
	}
	for _, want := range []string{
		"/srv/octogee/openshell/policy.yaml",
		"/srv/octogee/openshell/openclaw-sandbox.json",
		"/srv/octogee/openshell/providers/staging-api.yaml",
		"/srv/octogee/openshell/providers/billing-api.yaml",
	} {
		if _, ok := afs.files[want]; !ok {
			t.Fatalf("expected %s to exist after initial materialization", want)
		}
	}

	// Revoke billing-api and switch from managed policy.yaml to external policyPath
	updated := &GatewayVmOpenShellConfig{
		Backend:    OpenShellBackend,
		Image:      "octogee-openshell-sandbox:local",
		Workspace:  "builder-bob",
		PolicyPath: "/etc/octogee/custom-policy.yaml",
		Providers:  []string{"staging-api"},
		ProviderProfiles: []OpenShellProviderProfile{
			initial.ProviderProfiles[0],
		},
	}

	res2, err := MaterializeOpenShellState(afs, "/srv/octogee", updated)
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Changed {
		t.Fatal("expected stale file pruning to report Changed=true")
	}
	if _, exists := afs.files["/srv/octogee/openshell/policy.yaml"]; exists {
		t.Fatal("expected stale managed policy.yaml to be deleted when switching to external policyPath")
	}
	if _, exists := afs.files["/srv/octogee/openshell/providers/billing-api.yaml"]; exists {
		t.Fatal("expected revoked provider billing-api.yaml to be deleted")
	}
	if _, exists := afs.files["/srv/octogee/openshell/providers/staging-api.yaml"]; !exists {
		t.Fatal("expected active provider staging-api.yaml to remain")
	}

	// Revoke all remaining providers -> last provider file and empty providers dir pruned
	noProviders := &GatewayVmOpenShellConfig{
		Backend:    OpenShellBackend,
		Image:      "octogee-openshell-sandbox:local",
		Workspace:  "builder-bob",
		PolicyPath: "/etc/octogee/custom-policy.yaml",
	}
	res3, err := MaterializeOpenShellState(afs, "/srv/octogee", noProviders)
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Changed {
		t.Fatal("expected removing last provider profile to report Changed=true")
	}
	if _, exists := afs.files["/srv/octogee/openshell/providers/staging-api.yaml"]; exists {
		t.Fatal("expected revoked staging-api.yaml to be deleted")
	}

	// Idempotent re-run reports Changed=false
	res4, err := MaterializeOpenShellState(afs, "/srv/octogee", noProviders)
	if err != nil {
		t.Fatal(err)
	}
	if res4.Changed {
		t.Fatal("expected steady re-materialization to report Changed=false")
	}
}

func TestOsAgentFsReadDirAndRemove(t *testing.T) {
	dir := t.TempDir()
	fs := osAgentFs{}

	missing, err := fs.ReadDir(filepath.Join(dir, "does-not-exist"))
	if err != nil || missing != nil {
		t.Fatalf("ReadDir(missing) = (%v, %v), want (nil, nil)", missing, err)
	}
	if err := fs.Remove(filepath.Join(dir, "does-not-exist")); err != nil {
		t.Fatalf("Remove(missing) = %v, want nil", err)
	}

	sub := filepath.Join(dir, "providers")
	if err := fs.Mkdir(sub); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(sub, "a.yaml")
	f2 := filepath.Join(sub, "b.yaml")
	if err := fs.WriteFile(f1, "id: a\n", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFile(f2, "id: b\n", 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(entries, []string{"a.yaml", "b.yaml"}) {
		t.Fatalf("ReadDir = %v, want [a.yaml b.yaml]", entries)
	}
	if err := fs.Remove(f1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, stat err=%v", f1, err)
	}
}

func TestWithdrawOpenShellState(t *testing.T) {
	t.Run("zero docker calls when openshell state dir is absent", func(t *testing.T) {
		afs := newFakeAgentFs(nil)
		docker := newFakeDocker()
		logs := &logCapture{}
		deps := &VmAgentDeps{
			StateRoot: "/srv/octogee",
			Fs:        afs,
			Engine:    docker,
			Log:       logs.fn(),
		}
		bundle := homeBundleFixture()
		if err := WithdrawOpenShellState(context.Background(), deps, bundle); err != nil {
			t.Fatalf("WithdrawOpenShellState: %v", err)
		}
		if len(docker.log) != 0 {
			t.Fatalf("expected zero docker calls, got %v", docker.log)
		}
	})

	t.Run("no-op when bundle.OpenShell is still configured", func(t *testing.T) {
		afs := newFakeAgentFs(nil)
		docker := newFakeDocker()
		logs := &logCapture{}
		bundle := openshellBundleFixture()
		if _, err := MaterializeOpenShellState(afs, "/srv/octogee", bundle.OpenShell); err != nil {
			t.Fatal(err)
		}
		deps := &VmAgentDeps{
			StateRoot: "/srv/octogee",
			Fs:        afs,
			Engine:    docker,
			Log:       logs.fn(),
		}
		if err := WithdrawOpenShellState(context.Background(), deps, bundle); err != nil {
			t.Fatalf("WithdrawOpenShellState: %v", err)
		}
		if len(docker.log) != 0 {
			t.Fatalf("expected zero docker calls when OpenShell is enabled, got %v", docker.log)
		}
		if _, exists := afs.files["/srv/octogee/openshell/policy.yaml"]; !exists {
			t.Fatal("expected policy.yaml to remain intact when OpenShell is enabled")
		}
	})

	t.Run("evicts octosandboxes.slice containers with v=true and preserves platform and host TLS state", func(t *testing.T) {
		afs := newFakeAgentFs(nil)
		docker := newFakeDocker()
		logs := &logCapture{}
		withOpenShell := openshellBundleFixture()
		if _, err := MaterializeOpenShellState(afs, "/srv/octogee", withOpenShell.OpenShell); err != nil {
			t.Fatal(err)
		}
		// Sentinel host mTLS file outside <StateRoot>/openshell must remain untouched.
		afs.files["/var/lib/octogee/openshell/tls/key.pem"] = fakeAgentFile{content: "keep-me", mode: 0o600}

		var deletePaths []string
		var mu sync.Mutex
		docker.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
			if method == "DELETE" {
				mu.Lock()
				deletePaths = append(deletePaths, reqPath)
				mu.Unlock()
			}
			return nil, false, nil
		}
		docker.containers["octogee-gateway"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "gw", "HostConfig": map[string]any{}},
			Running: true,
		}
		docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "edge", "HostConfig": map[string]any{}},
			Running: true,
		}
		docker.containers["octo-gateway-agent"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "agent", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
			Running: true,
		}
		docker.containers["unrelated"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "other", "HostConfig": map[string]any{"CgroupParent": "system.slice"}},
			Running: true,
		}
		docker.containers["sandbox-running"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
			Running: true,
		}
		docker.containers["sandbox-stopped"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
			Running: false,
		}

		withoutOpenShell := homeBundleFixture()
		deps := &VmAgentDeps{
			StateRoot: "/srv/octogee",
			Fs:        afs,
			Engine:    docker,
			Log:       logs.fn(),
		}
		if err := WithdrawOpenShellState(context.Background(), deps, withoutOpenShell); err != nil {
			t.Fatalf("WithdrawOpenShellState: %v", err)
		}

		for _, evicted := range []string{"sandbox-running", "sandbox-stopped"} {
			if _, exists := docker.containers[evicted]; exists {
				t.Fatalf("expected sandbox container %s to be evicted", evicted)
			}
		}
		for _, kept := range []string{"octogee-gateway", "octogee-gateway-edge", "octo-gateway-agent", "unrelated"} {
			if _, exists := docker.containers[kept]; !exists {
				t.Fatalf("expected non-sandbox/platform container %s to remain", kept)
			}
		}
		if len(deletePaths) != 2 {
			t.Fatalf("expected 2 DELETE calls, got %v", deletePaths)
		}
		for _, p := range deletePaths {
			if !strings.Contains(p, "force=true&v=true") {
				t.Fatalf("expected force=true&v=true on sandbox delete, got %s", p)
			}
		}
		for filePath := range afs.files {
			if strings.HasPrefix(filePath, "/srv/octogee/openshell") {
				t.Fatalf("expected materialized OpenShell file %s to be removed", filePath)
			}
		}
		if afs.files["/var/lib/octogee/openshell/tls/key.pem"].content != "keep-me" {
			t.Fatal("expected /var/lib/octogee/openshell/tls/key.pem to remain untouched")
		}
	})

	t.Run("retains openshell dir as retry marker on transient docker failure", func(t *testing.T) {
		afs := newFakeAgentFs(nil)
		docker := newFakeDocker()
		logs := &logCapture{}
		withOpenShell := openshellBundleFixture()
		if _, err := MaterializeOpenShellState(afs, "/srv/octogee", withOpenShell.OpenShell); err != nil {
			t.Fatal(err)
		}
		docker.containers["sandbox-1"] = &fakeContainerEntry{
			Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
			Running: true,
		}
		failDelete := true
		docker.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
			if method == "DELETE" && strings.Contains(reqPath, "sandbox-1") && failDelete {
				return nil, true, errors.New("docker timeout")
			}
			return nil, false, nil
		}

		deps := &VmAgentDeps{
			StateRoot: "/srv/octogee",
			Fs:        afs,
			Engine:    docker,
			Log:       logs.fn(),
		}
		withoutOpenShell := homeBundleFixture()
		if err := WithdrawOpenShellState(context.Background(), deps, withoutOpenShell); err == nil {
			t.Fatal("expected error when docker eviction fails")
		}
		if _, exists := afs.files["/srv/octogee/openshell/policy.yaml"]; !exists {
			t.Fatal("expected /srv/octogee/openshell/policy.yaml to remain as retry marker after failed eviction")
		}
		if _, exists := docker.containers["sandbox-1"]; !exists {
			t.Fatal("expected sandbox-1 to still exist after failed delete")
		}

		failDelete = false
		if err := WithdrawOpenShellState(context.Background(), deps, withoutOpenShell); err != nil {
			t.Fatalf("retry WithdrawOpenShellState failed: %v", err)
		}
		if _, exists := afs.files["/srv/octogee/openshell/policy.yaml"]; exists {
			t.Fatal("expected /srv/octogee/openshell/policy.yaml to be removed after retry succeeded")
		}
		if _, exists := docker.containers["sandbox-1"]; exists {
			t.Fatal("expected sandbox-1 to be removed after retry succeeded")
		}
	})
}

func TestConvergeOnceWithdrawsOpenShellAfterGatewayReplacementAndOnSteady(t *testing.T) {
	stateRoot := t.TempDir()
	enabledBundle := openshellBundleFixture()
	disabledBundle := homeBundleFixture()
	active := enabledBundle

	h := newAgentHarness(
		func() (int, any) {
			return runtimeReplyBody(active, &HomeCheckpointSignal{DeferScheduled: true})
		},
		newAtomicClock(1_000),
		map[string]func() (int, any){
			"/internal/fleet/configured-builder-bootstrap": func() (int, any) {
				return 404, map[string]any{"error": "configured_builder_bootstrap_unavailable"}
			},
		},
		nil, nil, "",
	)
	h.d.StateRoot = stateRoot
	h.d.Home.Fs = CreateHomeFs(stateRoot)

	// 1. Converge with OpenShell enabled.
	state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatalf("ConvergeOnce (enabled): %v", err)
	}
	policyPath := stateRoot + "/openshell/policy.yaml"
	if _, err := h.d.Fs.ReadFile(policyPath); err != nil {
		t.Fatal(err)
	}
	if p, _ := h.d.Fs.ReadFile(policyPath); p == nil {
		t.Fatal("expected materialized OpenShell policy.yaml")
	}

	// Add an active sandbox container in octosandboxes.slice.
	h.docker.containers["sbx-live"] = &fakeContainerEntry{
		Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
		Running: true,
	}

	// 2. Withdraw OpenShell -> gateway must be replaced BEFORE sandbox eviction.
	active = disabledBundle
	h.docker.mu.Lock()
	h.docker.log = nil
	h.docker.mu.Unlock()

	state, err = ConvergeOnce(context.Background(), h.d, state, nil, nil)
	if err != nil {
		t.Fatalf("ConvergeOnce (withdraw): %v", err)
	}
	gwStartIdx := -1
	sbxDeleteIdx := -1
	h.docker.mu.Lock()
	logCopy := append([]string(nil), h.docker.log...)
	h.docker.mu.Unlock()
	for i, entry := range logCopy {
		if entry == "POST /containers/octogee-gateway/start" {
			gwStartIdx = i
		}
		if entry == "DELETE /containers/sbx-live" && sbxDeleteIdx == -1 {
			sbxDeleteIdx = i
		}
	}
	if gwStartIdx == -1 || sbxDeleteIdx == -1 || gwStartIdx >= sbxDeleteIdx {
		t.Fatalf("expected octogee-gateway start (%d) before sbx-live delete (%d); log=%v", gwStartIdx, sbxDeleteIdx, logCopy)
	}
	if p, _ := h.d.Fs.ReadFile(policyPath); p != nil {
		t.Fatal("expected OpenShell policy.yaml to be removed after withdrawal")
	}
	if _, exists := h.docker.containers["sbx-live"]; exists {
		t.Fatal("expected sbx-live to be evicted after withdrawal")
	}

	// 3. Verify steady-state retry cleans up leftover state/container if withdrawal had failed previously.
	if _, err := MaterializeOpenShellState(h.d.Fs, stateRoot, enabledBundle.OpenShell); err != nil {
		t.Fatal(err)
	}
	h.docker.containers["sbx-leftover"] = &fakeContainerEntry{
		Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
		Running: true,
	}
	if _, err := ConvergeOnce(context.Background(), h.d, state, nil, nil); err != nil {
		t.Fatalf("ConvergeOnce (steady withdrawal retry): %v", err)
	}
	if p, _ := h.d.Fs.ReadFile(policyPath); p != nil {
		t.Fatal("expected leftover OpenShell policy.yaml to be removed on steady convergence")
	}
	if _, exists := h.docker.containers["sbx-leftover"]; exists {
		t.Fatal("expected sbx-leftover to be evicted on steady convergence")
	}

	// 4. Transient withdrawal error logs a warning and advances state without wedging ConvergeOnce.
	if _, err := MaterializeOpenShellState(h.d.Fs, stateRoot, enabledBundle.OpenShell); err != nil {
		t.Fatal(err)
	}
	h.docker.containers["sbx-retry"] = &fakeContainerEntry{
		Config:  map[string]any{"Image": "sbx", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}},
		Running: true,
	}
	failRetry := true
	h.docker.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
		if method == "DELETE" && strings.Contains(reqPath, "sbx-retry") && failRetry {
			return nil, true, errors.New("transient docker 500")
		}
		return nil, false, nil
	}
	bumped := homeBundleFixture()
	bumped.Version = "v-withdraw-warn"
	active = bumped
	logs := &logCapture{}
	h.d.Log = logs.fn()

	state, err = ConvergeOnce(context.Background(), h.d, state, nil, nil)
	if err != nil {
		t.Fatalf("expected ConvergeOnce not to wedge on withdrawal error, got: %v", err)
	}
	if state.AppliedVersion == nil || *state.AppliedVersion != "v-withdraw-warn" {
		t.Fatalf("expected AppliedVersion to advance despite withdrawal error, got %v", state.AppliedVersion)
	}
	if p, _ := h.d.Fs.ReadFile(policyPath); p == nil {
		t.Fatal("expected OpenShell policy.yaml preserved as retry marker after failed withdrawal")
	}
	logs.mu.Lock()
	sawWarn := false
	for _, entry := range logs.entries {
		if strings.Contains(entry.msg, "[vm-gateway-agent] openshell withdrawal warning:") {
			sawWarn = true
			break
		}
	}
	logs.mu.Unlock()
	if !sawWarn {
		t.Fatalf("expected withdrawal warning log, got %+v", logs.entries)
	}

	failRetry = false
	if _, err := ConvergeOnce(context.Background(), h.d, state, nil, nil); err != nil {
		t.Fatalf("ConvergeOnce (retry after transient withdrawal error): %v", err)
	}
	if p, _ := h.d.Fs.ReadFile(policyPath); p != nil {
		t.Fatal("expected OpenShell policy.yaml removed once transient withdrawal error cleared")
	}
	if _, exists := h.docker.containers["sbx-retry"]; exists {
		t.Fatal("expected sbx-retry evicted on retry")
	}
}
