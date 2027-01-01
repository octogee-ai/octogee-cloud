package charts

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const gatewayName = "octogee-gateway-gw-a"

func gatewayWith(values string, sets ...set) charttest.Render {
	render := gateway(sets...)
	render.Values = append(render.Values, values)
	return render
}

func TestGatewayPodPrivileges(t *testing.T) {
	t.Parallel()
	for _, variant := range gatewayVariants {
		objects := gateway(variant.values).Objects(t)
		for _, kind := range []string{"ServiceAccount", "PersistentVolumeClaim", "ClusterRoleBinding", "RoleBinding", "Secret", "Ingress"} {
			if found := objects.Kind(kind); len(found) != 0 {
				t.Errorf("%s: the chart owns %s %s, which must outlive or precede it", variant.name, kind, found[0].Name())
			}
		}
		workload := objects.Get(t, "Deployment", gatewayName)
		spec := charttest.PodSpec(workload)
		if charttest.At(spec, "automountServiceAccountToken") != false {
			t.Errorf("%s: every container receives a Kubernetes API token", variant.name)
		}
		charttest.Equal(t, variant.name+" pod security", charttest.At(spec, "securityContext"),
			"{runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000, fsGroupChangePolicy: OnRootMismatch, seccompProfile: {type: RuntimeDefault}}")
		charttest.Equal(t, variant.name+" sandbox", charttest.At(spec, "runtimeClassName"), "gvisor")
		for _, container := range charttest.Containers(workload) {
			name := charttest.Text(container, "name")
			security := charttest.At(container, "securityContext")
			switch name {
			case "fix-perms":
				charttest.Equal(t, variant.name+" "+name, security,
					"{runAsUser: 0, runAsNonRoot: false, allowPrivilegeEscalation: false, capabilities: {drop: [ALL], add: [CHOWN, FOWNER, SETUID, SETGID]}}")
			case "gateway", "gateway-edge":
				charttest.Equal(t, variant.name+" "+name, security,
					fmt.Sprintf("{allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}, readOnlyRootFilesystem: %v}", name == "gateway-edge"))
			default:
				t.Errorf("%s: unexpected container %s", variant.name, name)
			}
		}
	}
	charttest.Equal(t, "runtime class turned off", charttest.At(charttest.PodSpec(deployment(t, gateway(set{"runtimeClassName": ""}), gatewayName)), "runtimeClassName"), "")
}

func TestGatewayHomeSetupUsesRuntimeOwner(t *testing.T) {
	t.Parallel()
	for _, variant := range gatewayVariants {
		init := charttest.Container(t, deployment(t, gateway(variant.values), gatewayName), "fix-perms")
		script := charttest.Text(init, "command.2")
		if output, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: invalid setup script: %v %s", variant.name, err, output)
		}
		steps := []string{"set -eu"}
		if variant.values["runtimeKind"] == "gce-vm" {
			// The VM agent prepares the mounts and runs init as the gateway user.
			for _, privileged := range []string{"chown ", "chmod ", "setpriv "} {
				if strings.Contains(script, privileged) {
					t.Errorf("%s: unprivileged VM init runs %q", variant.name, privileged)
				}
			}
		} else {
			steps = append(steps, "chown 1000:1000 /home/node\n", "chmod 0755 /home/node\n", "exec setpriv --reuid=1000 --regid=1000")
		}
		last := -1
		for _, step := range append(steps, "cp -rn /etc/skel/. /home/node/", "mkdir -p /home/node/.npm-cache", "install -m 0500") {
			at := strings.Index(script, step)
			if at <= last {
				t.Errorf("%s: %q is missing or out of order in:\n%s", variant.name, step, script)
			}
			last = at
		}
		if strings.Contains(script, "|| true") {
			t.Errorf("%s: the home setup hides a failure:\n%s", variant.name, script)
		}
		prepares := strings.Contains(script, "/octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/prepare-project-storage.ts\n")
		if vm := variant.values["runtimeKind"] == "gce-vm"; prepares != vm {
			t.Errorf("%s: prepares project storage: %v, want %v", variant.name, prepares, vm)
		}
	}
}

func TestGatewayCredentialsReachOnlyTheirContainer(t *testing.T) {
	t.Parallel()
	platformSecret := regexp.MustCompile(`^(INTERNAL_SERVICE_KEY|SECRET_STORE_.*|OCTOGEE_KMS_.*|MM_ADMIN_.*|GITEA_TOKEN|GIT_API_TOKEN|FLEET_CONTROLLER_PRIVATE_KEY|.*(ANTHROPIC|OPENAI|OPENROUTER|BRAVE|ELEVENLABS|DEEPGRAM).*(KEY|SECRET|TOKEN)|.*OAUTH.*SECRET|OWNER_.*)$`)
	secrets := map[string]map[string]string{
		"fix-perms": {},
		"gateway":   {"FLEET_CONTROLLER_PUBLIC_KEY": "secret:octogee-fleet-controller/public-key"},
		"gateway-edge": {
			"AGENT_CONTROL_ROUTER_PUBLIC_KEY": "secret:agent-control-router/public-key",
			"BYOT_SYNC_INTERNAL_PUBLIC_KEY":   "secret:byot-sync-internal/public-key",
			"TURN_CAPABILITY_SIGNING_KEY":     "secret:gateway-turn-capability/private-key",
		},
	}
	tokens := map[string]string{
		"gateway-broker-sa-token":     "octogee-api",
		"octogee-api-sa-token":        "octogee-api",
		"gateway-credential-sa-token": "octogee-api-gateway-credentials",
		"sidecar-broker-sa-token":     "octogee-api-sidecar-broker",
		"k8s-api-token":               "",
	}
	mounts := map[string][]string{
		"fix-perms":    nil,
		"gateway":      {"gateway-broker-sa-token", "gateway-credential-sa-token"},
		"gateway-edge": {"octogee-api-sa-token", "gateway-credential-sa-token", "sidecar-broker-sa-token", "k8s-api-token"},
	}
	for _, variant := range gatewayVariants {
		workload := deployment(t, gateway(variant.values), gatewayName)
		volumes := charttest.List(charttest.PodSpec(workload), "volumes")
		vm := variant.values["runtimeKind"] == "gce-vm"
		if (charttest.Lookup(volumes, "vm-user-identity-token") != nil) != vm {
			t.Errorf("%s: unexpected VM identity projection", variant.name)
		}
		for name, audience := range tokens {
			volume := charttest.Named(t, volumes, name)
			if got := charttest.Text(volume, "projected.sources.0.serviceAccountToken.audience"); got != audience {
				t.Errorf("%s: %s audience = %q, want %q", variant.name, name, got, audience)
			}
			if got := charttest.At(volume, "projected.sources.0.serviceAccountToken.expirationSeconds"); got != 3600 {
				t.Errorf("%s: %s lives %v seconds", variant.name, name, got)
			}
		}
		for _, container := range charttest.Containers(workload) {
			name := charttest.Text(container, "name")
			label := variant.name + " " + name
			want := merge(secrets[name], set{
				"OPENCLAW_GATEWAY_TOKEN":   "secret:gateway-auth-token-gw-a/token",
				"OPENCLAW_AGENT_STORE_DSN": "secret:gateway-auth-token-gw-a/agent-store-dsn",
			})
			for variable, value := range charttest.Env(container) {
				if platformSecret.MatchString(variable) {
					t.Errorf("%s receives %s", label, variable)
				}
				if strings.HasPrefix(value, "secret:") && want[variable] != value {
					t.Errorf("%s reads %s from %s", label, variable, value)
				}
			}
			charttest.WantEnv(t, label, container, want)
			if (charttest.Lookup(charttest.List(container, "volumeMounts"), "vm-user-identity-token") != nil) != (vm && name == "gateway-edge") {
				t.Errorf("%s: unexpected VM identity mount", label)
			}
			var mounted []string
			for _, mount := range charttest.List(container, "volumeMounts") {
				volume := charttest.Text(mount, "name")
				if _, token := tokens[volume]; token {
					mounted = append(mounted, volume)
					if charttest.At(mount, "readOnly") != true {
						t.Errorf("%s can write %s", label, volume)
					}
				}
				if volume == "openclaw-device-auth" && name != "gateway-edge" {
					t.Errorf("%s reads the device token of the edge", label)
				}
			}
			slices.Sort(mounted)
			expected := slices.Sorted(slices.Values(mounts[name]))
			if !slices.Equal(mounted, expected) {
				t.Errorf("%s mounts tokens %v, want %v", label, mounted, expected)
			}
		}
		charttest.Includes(t, variant.name+" resolver", charttest.At(charttest.Container(t, workload, "gateway"), "volumeMounts"),
			"{name: secret-resolver, mountPath: /octogee/scripts/secret-resolver.mjs, subPath: secret-resolver.mjs, readOnly: true}")
	}
}

func TestGatewayNamesFollowTheRevisionAndIdentityTheGateway(t *testing.T) {
	t.Parallel()
	render := gateway(set{"revisionId": "gw-a-r2", "nameOverride": "x"})
	objects := render.Objects(t)
	workload := objects.Get(t, "Deployment", "octogee-gateway-gw-a-r2")
	for kind, name := range map[string]string{"PodDisruptionBudget": "octogee-gateway-gw-a-r2", "NetworkPolicy": "octogee-gateway-ingress-gw-a-r2"} {
		objects.Get(t, kind, name)
	}
	selector := "{app: octogee-gateway, gateway-instance: gw-a-r2}"
	charttest.Equal(t, "deployment selector", charttest.At(workload, "spec.selector.matchLabels"), selector)
	for _, service := range []string{"octogee-gateway-gw-a-r2", "gateway-edge-gw-a-r2"} {
		charttest.Equal(t, service, charttest.At(objects.Get(t, "Service", service), "spec.selector"), selector)
	}
	charttest.Equal(t, "service account", charttest.At(charttest.PodSpec(workload), "serviceAccountName"), "octogee-gw-gw-a")
	charttest.WantEnv(t, "revision", charttest.Container(t, workload, "gateway"), map[string]string{
		"GATEWAY_ID": "gw-a", "GATEWAY_REVISION_ID": "gw-a-r2", "OPENCLAW_GATEWAY_TOKEN": "secret:gateway-auth-token-gw-a/token",
	})
}

func TestGatewayRefusesUnsafeValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values set
		reason string
	}{
		{"no gateway id", set{"gatewayId": ""}, "gatewayId"},
		{"no image", set{"image.repository": ""}, "image/repository"},
		{"no edge image", set{"gatewayEdge.image.repository": ""}, "gatewayEdge/image/repository"},
		{"no Mattermost URL", set{"env.mmInternalUrl": ""}, "mmInternalUrl"},
		{"unknown class", set{"gatewayClass": "premium"}, "gatewayClass"},
		{"unknown profile", set{"profile": "premium"}, "profile"},
		{"unknown tier", set{"sizingTier": "xxl"}, "sizingTier"},
		{"unknown roll strategy", set{"rollStrategy": "canary"}, "rollStrategy"},
		{"unknown anti-affinity", set{"podAntiAffinity": "sometimes"}, "podAntiAffinity"},
		{"two writers", set{"replicas": "2"}, "replicas"},
		{"unknown reply mode", set{"env.mmReplyToMode": "loud"}, "mmReplyToMode"},
		{"unknown streaming mode", set{"env.mmStreamingMode": "loud"}, "mmStreamingMode"},
		{"direct metadata access", merge(isolated, set{"builderAccess.platformMetadataEgress": "true"}), "platformMetadataEgress"},
		{"wide API server range", merge(isolated, set{"builderAccess.kubeApiServerEgressCidrs[0]": "172.16.0.0/28"}), "kubeApiServerEgressCidrs"},
		{"link-local API server", merge(isolated, set{"builderAccess.kubeApiServerEgressCidrs[0]": "169.254.169.254/32"}), "link-local"},
		{"desktop without a VM", merge(isolatedPod, set{"computerDesktop": "omarchy"}), "has no desktop"},
		{"two pods on one home", merge(isolatedPod, set{"rollStrategy": "surge"}), "must be recreate"},
		{"arm64 isolated image", merge(isolatedPod, set{`nodeSelector.kubernetes\.io/arch`: "arm64"}), "linux/amd64 only"},
		{"home over the Autopilot ceiling", merge(isolatedPod, set{"ephemeralHomeGiB": "7"}), "10Gi pod ephemeral storage ceiling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gateway(tc.values).Refused(t, tc.reason)
		})
	}
}

func TestGatewayRendersWithTheOwnersSudoChoice(t *testing.T) {
	t.Parallel()
	for _, allow := range []string{"true", "false"} {
		t.Run(allow, func(t *testing.T) {
			gateway(isolated, set{"builderAccess.allowPasswordlessSudo": allow}).Objects(t)
		})
	}
}

func TestGatewayAPIServerAccessIsForIsolatedGateways(t *testing.T) {
	t.Parallel()
	endpoint := set{"builderAccess.kubeApiServerEgressCidrs[0]": "172.16.0.2/32"}
	const policy = "octogee-gateway-apiserver-egress-gw-a"
	if gateway(endpoint).Objects(t).Find("NetworkPolicy", policy) != nil {
		t.Error("a shared gateway can reach the Kubernetes API")
	}
	found := gateway(isolated, endpoint).Objects(t).Get(t, "NetworkPolicy", policy)
	charttest.Equal(t, "egress", charttest.At(found, "spec.egress"), "[{to: [{ipBlock: {cidr: 172.16.0.2/32}}], ports: [{protocol: TCP, port: 443}]}]")
}

func TestGatewayRollsWithoutLosingWork(t *testing.T) {
	t.Parallel()
	budget := gateway().Objects(t).Get(t, "PodDisruptionBudget", gatewayName)
	charttest.Equal(t, "budget", charttest.At(budget, "spec"),
		"{minAvailable: 1, unhealthyPodEvictionPolicy: AlwaysAllow, selector: {matchLabels: {app: octogee-gateway, gateway-instance: gw-a}}}")
	if gateway(set{"pdb.enabled": "false"}).Objects(t).Find("PodDisruptionBudget", gatewayName) != nil {
		t.Error("pdb.enabled=false keeps the budget")
	}
	if got := charttest.At(deployment(t, gateway(set{"replicas": "0"}), gatewayName), "spec.replicas"); got != 0 {
		t.Errorf("a paused gateway has replicas = %v", got)
	}
	for strategy, want := range map[string]string{"recreate": "{type: Recreate}", "surge": "{type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}"} {
		charttest.Equal(t, strategy, charttest.At(deployment(t, gateway(set{"rollStrategy": strategy}), gatewayName), "spec.strategy"), want)
	}
	for _, variant := range gatewayVariants {
		spec := charttest.PodSpec(deployment(t, gateway(variant.values), gatewayName))
		main := charttest.Named(t, charttest.List(spec, "containers"), "gateway")
		charttest.Equal(t, variant.name+" readiness", charttest.At(main, "readinessProbe.httpGet"), "{path: /surge-ready, port: 3003}")
		if grace, _ := charttest.At(spec, "terminationGracePeriodSeconds").(int); grace < 30 {
			t.Errorf("%s: %d seconds to stop", variant.name, grace)
		}
	}
	sleep := charttest.Text(charttest.Container(t, deployment(t, gateway(), gatewayName), "gateway-edge"), "lifecycle.preStop.exec.command.2")
	if sleep != "sleep 12" {
		t.Errorf("the edge drains with %q, want the 10 second flush plus 2", sleep)
	}
	isolatedMain := charttest.Container(t, deployment(t, gateway(isolatedPod), gatewayName), "gateway")
	charttest.Equal(t, "isolated startup", charttest.At(isolatedMain, "startupProbe.httpGet"), "{path: /startup-ready, port: 3003}")
	charttest.Equal(t, "isolated liveness", charttest.At(isolatedMain, "livenessProbe.httpGet"), "{path: /health, port: 3003}")
	sharedMain := charttest.Container(t, deployment(t, gateway(), gatewayName), "gateway")
	charttest.Equal(t, "shared liveness", charttest.At(sharedMain, "livenessProbe.tcpSocket"), "{port: 18789}")
}

func TestGatewayFlushesBeforeItStops(t *testing.T) {
	t.Parallel()
	const flush = "timeout 10s /octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/prestop-flush.ts"
	variants := append(slices.Clone(gatewayVariants), struct {
		name   string
		values set
	}{"ephemeral home", merge(isolatedPod, set{"ephemeralHomeGiB": "4"})})
	for _, variant := range variants {
		main := charttest.Container(t, deployment(t, gateway(variant.values), gatewayName), "gateway")
		for _, status := range []int{0, 3} {
			dir := t.TempDir()
			hook := strings.NewReplacer("/proc/1/fd/1", dir+"/out", "/proc/1/fd/2", dir+"/err", "/home/node/.openclaw/", dir+"/").
				Replace(charttest.Text(main, "lifecycle.preStop.exec.command.2"))
			if err := os.WriteFile(dir+"/hook.sh", []byte(hook), 0o600); err != nil {
				t.Fatal(err)
			}
			result := scripttest.Script{Path: dir + "/hook.sh", Tools: map[string]func(scripttest.Call) scripttest.Reply{
				"timeout": func(scripttest.Call) scripttest.Reply {
					return scripttest.Reply{Stdout: "flushing\n", Stderr: "detail\n", Exit: status}
				},
			}}.Run(t)
			if result.Exit != status || len(result.Calls) != 1 || result.Calls[0].String() != flush {
				t.Errorf("%s: exit %d after %v, want exit %d after %s", variant.name, result.Exit, result.Calls, status, flush)
			}
			out, _ := os.ReadFile(dir + "/out")
			failure := "detail\n"
			if status != 0 {
				failure += "🔴 [prestop-flush] failed exitCode=3\n"
			}
			if logged, _ := os.ReadFile(dir + "/err"); string(out) != "flushing\n" || string(logged) != failure {
				t.Errorf("%s: the pod log has %q and %q, want %q", variant.name, out, logged, failure)
			}
			_, err := os.Stat(dir + "/prestop-finished")
			if finished := err == nil; finished != (variant.name == "ephemeral home") {
				t.Errorf("%s: exit %d tells the edge the flush finished: %v", variant.name, status, finished)
			}
		}
	}
}

func TestGatewayContainersShareTheControlIdentity(t *testing.T) {
	t.Parallel()
	for identity, values := range map[string]set{"per-user": isolatedPod, "shared-operator": nil} {
		workload := deployment(t, gateway(values), gatewayName)
		for _, name := range []string{"gateway", "gateway-edge"} {
			charttest.WantEnv(t, name, charttest.Container(t, workload, name), map[string]string{"OPENCLAW_CONTROL_IDENTITY": identity})
		}
	}
}

func TestGatewaySpreadsAcrossNodesAndZones(t *testing.T) {
	t.Parallel()
	spec := func(values set) charttest.Object {
		return charttest.PodSpec(deployment(t, gateway(values), gatewayName))
	}
	charttest.Equal(t, "zone spread", charttest.At(spec(nil), "topologySpreadConstraints"),
		"[{maxSkew: 1, topologyKey: topology.kubernetes.io/zone, whenUnsatisfiable: DoNotSchedule, labelSelector: {matchLabels: {app: octogee-gateway, gateway-class: shared}}}]")
	for mode, path := range map[string]string{
		"required":  "affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution.0",
		"preferred": "affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution.0.podAffinityTerm",
	} {
		term := charttest.At(spec(set{"podAntiAffinity": mode}), path)
		charttest.Equal(t, mode, term, "{labelSelector: {matchLabels: {app: octogee-gateway}}, namespaceSelector: {}, topologyKey: kubernetes.io/hostname}")
	}
}

func TestIsolatedPodMountsItsClaimedHome(t *testing.T) {
	t.Parallel()
	workload := deployment(t, gateway(isolatedPod), gatewayName)
	spec := charttest.PodSpec(workload)
	data := charttest.Named(t, charttest.List(spec, "volumes"), "data")
	charttest.Equal(t, "home", charttest.At(data, "persistentVolumeClaim"), "{claimName: octogee-gateway-gw-a-data}")
	charttest.Equal(t, "node", charttest.At(spec, "nodeSelector"), `{kubernetes.io/arch: amd64}`)
	for _, container := range charttest.Containers(workload) {
		charttest.Includes(t, charttest.Text(container, "name"), charttest.At(container, "volumeMounts"), "{name: data, mountPath: /home/node, subPath: home}")
	}
	for _, values := range []set{nil, omarchyVM, x11VM} {
		volumes := charttest.List(charttest.PodSpec(deployment(t, gateway(values), gatewayName)), "volumes")
		if claim := charttest.At(charttest.Named(t, volumes, "data"), "persistentVolumeClaim"); claim != nil {
			t.Errorf("only an isolated pod has a claimed home, got %v", claim)
		}
	}
}

func TestGatewayURLsPointAtTheControlPlaneNamespace(t *testing.T) {
	t.Parallel()
	local := regexp.MustCompile(`\.([a-z-]+)\.svc\.cluster\.local`)
	render := gateway(isolatedPod, set{"controlPlaneNamespace": "platform", "env.mmInternalUrl": "http://mattermost.platform.svc.cluster.local:8065"})
	render.Namespace = "platform-gateways"
	objects := render.Objects(t)
	seen := 0
	for _, container := range charttest.Containers(objects.Get(t, "Deployment", gatewayName)) {
		for name, value := range charttest.Env(container) {
			for _, match := range local.FindAllStringSubmatch(value, -1) {
				seen++
				if match[1] != "platform" {
					t.Errorf("%s = %s", name, value)
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no in-cluster URL was checked")
	}
	for _, rule := range charttest.List(objects.Get(t, "NetworkPolicy", "octogee-gateway-ingress-gw-a"), "spec.ingress") {
		for _, peer := range charttest.List(rule, "from") {
			app := charttest.Text(peer, "podSelector.matchLabels.app")
			if app != "" && app != "octogee-gateway" && charttest.Text(peer, "namespaceSelector.matchLabels[kubernetes.io/metadata.name]") != "platform" {
				t.Errorf("%s is admitted from the wrong namespace: %v", app, peer)
			}
		}
	}
}

const openShell = `
openshell:
  shared:
    enabled: true
    gatewayEndpoint: https://openshell.openshell-system.svc.cluster.local:8080
    image: registry.example/openshell:v1
    networkPolicy: {port: 8443, egressCidrs: [10.42.0.10/32]}
`

func TestSharedOpenShellPolicy(t *testing.T) {
	t.Parallel()
	if gatewayWith(openShell, set{"openshell.shared.enabled": "false"}).Text(t) != gateway().Text(t) {
		t.Error("OpenShell values change a gateway that has it turned off")
	}
	rule := set{
		"openshell.shared.mountClientTLS":                               "true",
		"openshell.shared.gateway":                                      "openshell",
		"openshell.shared.policy.networkPolicies[0].key":                "npm_registry",
		"openshell.shared.policy.networkPolicies[0].name":               "npm registry",
		"openshell.shared.policy.networkPolicies[0].host":               "registry.npmjs.org",
		"openshell.shared.policy.networkPolicies[0].port":               "443",
		"openshell.shared.policy.networkPolicies[0].protocol":           "rest",
		"openshell.shared.policy.networkPolicies[0].allowedIps[0]":      "2606:4700:4700::/48",
		"openshell.shared.policy.networkPolicies[0].allowedIps[1]":      "104.16.0.0/13",
		"openshell.shared.policy.networkPolicies[0].rules[0].method":    "GET",
		"openshell.shared.policy.networkPolicies[0].rules[0].path":      "/**",
		"openshell.shared.policy.networkPolicies[0].binaries[0]":        "/usr/local/bin/node",
		"openshell.shared.networkPolicy.egressPodSelector.app":          "openshell",
		"openshell.shared.networkPolicy.egressNamespaceSelector.system": "openshell",
	}
	objects := gatewayWith(openShell, rule).Objects(t)
	text := charttest.Text(objects.Get(t, "ConfigMap", gatewayName+"-openshell-policy"), "data[policy.yaml]")
	policy := charttest.YAML(t, text)
	charttest.Equal(t, "process", charttest.At(policy, "process"), "{run_as_user: sandbox, run_as_group: sandbox}")
	charttest.Equal(t, "landlock", charttest.At(policy, "landlock"), "{compatibility: hard_requirement}")
	charttest.Equal(t, "writable paths", charttest.At(policy, "filesystem_policy.read_write"), "[/sandbox, /tmp, /dev/null]")
	charttest.Equal(t, "network", charttest.At(policy, "network_policies.npm_registry"),
		"{name: npm registry, endpoints: [{host: registry.npmjs.org, port: 443, protocol: rest, enforcement: enforce, allowed_ips: ['2606:4700:4700::/48', 104.16.0.0/13], rules: [{allow: {method: GET, path: '/**'}}]}], binaries: [{path: /usr/local/bin/node}]}")
	egress := objects.Get(t, "NetworkPolicy", "octogee-gateway-openshell-egress-gw-a")
	charttest.Equal(t, "egress", charttest.At(egress, "spec.egress"),
		"[{to: [{ipBlock: {cidr: 10.42.0.10/32}}, {namespaceSelector: {matchLabels: {system: openshell}}, podSelector: {matchLabels: {app: openshell}}}], ports: [{protocol: TCP, port: 8443}]}]")

	workload := objects.Get(t, "Deployment", gatewayName)
	charttest.Equal(t, "client certificate", charttest.At(charttest.Named(t, charttest.List(charttest.PodSpec(workload), "volumes"), "openshell-client"), "secret"),
		"{secretName: openshell-client-gw-a, defaultMode: 288, items: [{key: ca.crt, path: ca.crt}, {key: tls.crt, path: tls.crt}, {key: tls.key, path: tls.key}]}")
	for _, container := range charttest.Containers(workload) {
		name := charttest.Text(container, "name")
		mounts := charttest.List(container, "volumeMounts")
		for _, volume := range []string{"openshell-policy", "openshell-client"} {
			mount := charttest.Lookup(mounts, volume)
			if (mount != nil) != (name == "gateway") || mount != nil && charttest.At(mount, "readOnly") != true {
				t.Errorf("%s mounts %s as %v", name, volume, mount)
			}
		}
	}
	checksum := func(values ...set) string {
		return charttest.Text(charttest.PodTemplate(deployment(t, gatewayWith(openShell, values...), gatewayName)), "metadata.annotations[checksum/openshell-policy]")
	}
	if plain := checksum(); len(plain) != 64 || plain == checksum(rule) {
		t.Errorf("a policy change does not roll the gateway: checksum %q", plain)
	}
}

func TestSharedOpenShellRefusesUnsafeValues(t *testing.T) {
	t.Parallel()
	const shared = "openshell.shared."
	refused := func(name string, values set, reason string) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gatewayWith(openShell, values).Refused(t, reason)
		})
	}
	refused("isolated gateway", isolated, "allowed on shared gateways only")
	refused("no network policy", set{"networkPolicy.enabled": "false"}, "requires networkPolicy.enabled")
	refused("no endpoint", set{shared + "gatewayEndpoint": ""}, "gatewayEndpoint")
	refused("no image", set{shared + "image": ""}, "image")
	refused("no destination", set{shared + "networkPolicy.egressCidrs": "null"}, "egressCidrs or egressNamespaceSelector")
	refused("pods of every namespace", set{shared + "networkPolicy.egressPodSelector.app": "x"}, "requires networkPolicy.egressNamespaceSelector")
	refused("client certificate over HTTP", set{shared + "mountClientTLS": "true", shared + "gateway": "openshell", shared + "gatewayEndpoint": "http://openshell:8080"}, "HTTPS endpoint")
	refused("image outside the allowlist", set{shared + "imageAllowlist[0]": "registry.example/other:v1"}, "not present in imageAllowlist")
	refused("token directory", set{shared + "policy.readOnlyPaths[0]": "/var/run/secrets"}, "restricted host path")
	refused("registry credentials", set{shared + "policy.readOnlyPaths[0]": "/etc/octogee-registry-credentials"}, "restricted host secret path")
	refused("extra writable paths", set{shared + "policy.readWritePaths[0]": "/etc"}, "readWritePaths")
	refused("workspace override", set{shared + "workspace": "x"}, "workspace")
	for _, path := range []string{"policy.yaml", "/home/node/.openclaw/policy.yaml", "/etc/octogee/.policy.yaml", "/etc/../etc/policy.yaml", "/"} {
		refused("policy path "+path, set{shared + "policyPath": path}, "policyPath")
	}
	for _, cidr := range []string{"169.254.169.254/32", "169.0.0.0/8", "0.0.0.0/0"} {
		refused("gateway egress "+cidr, set{shared + "networkPolicy.egressCidrs[0]": cidr}, "egressCidrs")
	}
	const rule = shared + "policy.networkPolicies[0]."
	target := func(host, address string) {
		values := set{rule + "key": "bad", rule + "host": host, rule + "port": "443", rule + "binaries[0]": "/usr/local/bin/node"}
		if address != "" {
			values[rule+"allowedIps[0]"] = address
		}
		refused("sandbox egress "+host+" "+address, values, "openshell.shared")
	}
	for _, host := range []string{
		"metadata.google.internal", "localhost", "*.npmjs.org", "127.0.0.1", "169.254.169.254", "10.0.0.5", "172.16.0.1", "192.168.1.1", "100.64.0.1",
		"::169.254.169.254", "::ffff:169.254.169.254", "64:ff9b::169.254.169.254", "2002:a9fe:a9fe::1", "2001:db8::1", "2606:4700:4700::/48",
	} {
		target(host, "")
	}
	for _, address := range []string{
		"169.254.0.0/16", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "::/0", "2000::/2", "8000::/1", "fc00::/7", "fe80::/10", "ff00::/8",
		"2002::/16", "2001:db8::/32", "64:ff9b:1::/48", "::ffff:169.254.169.254",
	} {
		target("registry.npmjs.org", address)
	}
}
