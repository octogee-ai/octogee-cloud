package charts

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

const provisioningURL = "http://provisioning-service.octogee-local.svc.cluster.local:8080"

func TestSleepSettingsRenderedOnce(t *testing.T) {
	t.Parallel()
	umbrellaWith("glm-controller: {sleep: {idleAllVMGateways: true}}", vms).Refused(t, "idleSleepVMGateways")
	chart := umbrellaWith(`glm-controller:
  sleep:
    driver: warm-pool-gcs
    idleMs: "900000"
    warmPoolSReplicas: 3
    warmPoolHomeGcsBucket: homes
    snapshotStorageConfig: snapshots
    snapshotGcsBucket: archives
`, vms)
	c := mainContainer(t, deployment(t, chart, "glm-controller"))
	want := map[string]string{"SLEEP_DRIVER": "warm-pool-gcs", "SLEEP_IDLE_MS": "900000", "WARM_POOL_S_REPLICAS": "3", "WARM_POOL_HOME_GCS_BUCKET": "homes", "SLEEP_SNAPSHOT_STORAGE_CONFIG": "snapshots", "POD_SNAPSHOT_GCS_BUCKET": "archives"}
	charttest.WantEnv(t, "sleep", c, want)
	seen := map[string]bool{}
	for _, v := range charttest.List(c, "env") {
		name := charttest.Text(v, "name")
		if _, ok := want[name]; ok && seen[name] {
			t.Errorf("duplicate %s", name)
		}
		seen[name] = true
	}
}

func TestBrokerRejectsInvalidWriters(t *testing.T) {
	t.Parallel()
	for _, accounts := range []string{`[""]`, `[billing-api, " "]`, `["billing-api,reports"]`, `[null]`, `billing-api`} {
		umbrellaWith("llmBroker: {controlFinancialServiceAccounts: "+accounts+"}", vms).Refused(t, "controlFinancialServiceAccounts")
	}
}

func TestOptionalSettingsAppearOnlyWhenSet(t *testing.T) {
	t.Parallel()
	sandbox := "registry.example/sandbox@" + digest
	defaults := umbrella(vms).Objects(t)
	for _, tc := range []struct {
		name, workload, values string
		want                   map[string]string
	}{
		{"API product settings", "octogee-api", `octogee-api:
  placeholderEmailDomain: users.example
  productApiServiceAccount: custom-product-api
  internalProxySigningKeySecretName: proxy-key
  internalProxySigningKeySecretKey: custom
  productEventsWebhookUrl: http://product-api:3002/internal/events
  internalUpstreamRoutes: '[{"prefix":"/internal/x"}]'
  featureFlags: {enabled: [release-a, release-b]}
  env: {PLATFORM_CREDIT_MARKUP_MULTIPLIER: "1.25", PLATFORM_WEB_MARKUP_MULTIPLIER: "1.5"}
`, map[string]string{
			"PLATFORM_CREDIT_MARKUP_MULTIPLIER": "1.25",
			"PLATFORM_WEB_MARKUP_MULTIPLIER":    "1.5",
			"OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN":  "users.example",
			"PRODUCT_API_SERVICE_ACCOUNT":       "custom-product-api",
			"INTERNAL_PROXY_SIGNING_KEY":        "secret:proxy-key/custom",
			"PRODUCT_EVENTS_WEBHOOK_URL":        "http://product-api:3002/internal/events",
			"INTERNAL_UPSTREAM_ROUTES":          `[{"prefix":"/internal/x"}]`,
			"ENABLED_FEATURE_FLAGS":             "release-a,release-b",
		}},
		{"broker settings", "llm-broker", `global: {requireOwnerGrants: true}
llmBroker:
  platformDatabaseCAConfigMap: instance-ca
  prepaidCreditMarkupMultiplier: 1.25
  budgetInterruptionWebhookUrl: http://product-api:3002/internal/budget
  controlAllowedServiceAccounts: [octogee-api, octogee-product-api]
  controlTokenAudience: broker-control
`, map[string]string{
			"LLM_BROKER_PLATFORM_DB_CA_FILE":             "/etc/octogee/platform-db/ca.crt",
			"PLATFORM_CREDIT_MARKUP_MULTIPLIER":          "1.25",
			"LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL": "http://product-api:3002/internal/budget",
			"LLM_BROKER_CONTROL_ALLOWED_SAS":             "octogee-api,octogee-product-api",
			"LLM_BROKER_CONTROL_TOKEN_AUDIENCE":          "broker-control",
		}},
		{"controller identity", "glm-controller", `glm-controller:
  fleetIdentity: {googleClientId: client, operatorEmails: [ada@example.com, grace@example.com]}
  oidc: {issuer: https://idp.example/tenant, audience: fleet-admin, jwksUri: https://idp.example/jwks.json}
  placeholderEmailDomain: users.example
`, map[string]string{
			"FLEET_GOOGLE_CLIENT_ID":           "client",
			"FLEET_OPERATOR_EMAILS":            "ada@example.com,grace@example.com",
			"FLEET_OIDC_ISSUER":                "https://idp.example/tenant",
			"FLEET_OIDC_AUDIENCE":              "fleet-admin",
			"FLEET_OIDC_JWKS_URI":              "https://idp.example/jwks.json",
			"OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN": "users.example",
		}},
		{"broker writers are a subset of readers", "llm-broker", `llmBroker:
  controlAllowedServiceAccounts: [billing-api, billing-worker, reports]
  controlFinancialServiceAccounts: [billing-api, billing-worker]
`, map[string]string{
			"LLM_BROKER_CONTROL_ALLOWED_SAS":   "billing-api,billing-worker,reports",
			"LLM_BROKER_CONTROL_FINANCIAL_SAS": "billing-api,billing-worker",
		}},
		{"Builder sandbox default", "glm-controller", "global: {computer: {vmSpec: {desktop: omarchy}}}\nglm-controller: {builderOpenShell: {defaultImage: '" + sandbox + "'}}\n", map[string]string{
			"OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE": sandbox,
		}},
		{"agent store withhold create", "glm-controller", "glm-controller:\n  agentStore: {withholdCreate: true}\n", map[string]string{
			"OCTOGEE_WITHHOLD_AGENT_STORE_CREATE":        "true",
			"OCTOGEE_WITHHOLD_SHARED_AGENT_STORE_CREATE": "-",
		}},
		{"agent store withhold shared create", "glm-controller", "glm-controller:\n  agentStore: {withholdSharedCreate: true}\n", map[string]string{
			"OCTOGEE_WITHHOLD_AGENT_STORE_CREATE":        "-",
			"OCTOGEE_WITHHOLD_SHARED_AGENT_STORE_CREATE": "true",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			absent := map[string]string{}
			for name := range tc.want {
				absent[name] = "-"
			}
			charttest.WantEnv(t, "default", mainContainer(t, defaults.Get(t, "Deployment", tc.workload)), absent)
			configured := umbrellaWith(tc.values, vms)
			charttest.WantEnv(t, "configured", mainContainer(t, deployment(t, configured, tc.workload)), tc.want)
		})
	}
}

// Each caller proves who it is with a short-lived token made for one receiver.
func TestCallersHoldATokenForOneReceiver(t *testing.T) {
	t.Parallel()
	const productURL = "http://product-api:3002/internal/callback"
	for _, tc := range []struct{ workload, value, url, variable, volume, audience string }{
		{"octogee-api", "octogee-api.provisioningService.url", provisioningURL, "PROVISIONING_SERVICE_URL", "provisioning-service-token", "provisioning-service"},
		{"glm-controller", "glm-controller.provisioningService.url", provisioningURL, "PROVISIONING_SERVICE_URL", "provisioning-service-token", "provisioning-service"},
		{"octogee-api", "octogee-api.productFeatureFlagsUrl", productURL, "PRODUCT_FEATURE_FLAGS_URL", "product-model-access-token", "octogee-product-model-access"},
		{"octogee-api", "octogee-api.productSizingKeysUrl", productURL, "PRODUCT_SIZING_KEYS_URL", "product-model-access-token", "octogee-product-model-access"},
		{"glm-controller", "glm-controller.productSizingKeysUrl", productURL, "PRODUCT_SIZING_KEYS_URL", "product-model-access-token", "octogee-product-model-access"},
	} {
		off := deployment(t, umbrella(), tc.workload)
		charttest.WantEnv(t, tc.workload, mainContainer(t, off), map[string]string{tc.variable: "-"})
		if charttest.Lookup(charttest.List(charttest.PodSpec(off), "volumes"), tc.volume) != nil {
			t.Errorf("%s holds a %s token without %s", tc.workload, tc.audience, tc.value)
		}
		on := deployment(t, umbrella(set{tc.value: tc.url}), tc.workload)
		charttest.WantEnv(t, tc.workload, mainContainer(t, on), map[string]string{tc.variable: tc.url})
		volume := charttest.Named(t, charttest.List(charttest.PodSpec(on), "volumes"), tc.volume)
		charttest.Equal(t, tc.value, charttest.At(volume, "projected.sources"), "[{serviceAccountToken: {path: token, audience: "+tc.audience+", expirationSeconds: 3600}}]")
		mount := charttest.Named(t, charttest.List(mainContainer(t, on), "volumeMounts"), tc.volume)
		if charttest.At(mount, "readOnly") != true {
			t.Errorf("%s can write its %s token", tc.workload, tc.audience)
		}
	}
}

func TestBrokerCredentials(t *testing.T) {
	t.Parallel()
	objects := umbrella(set{"llmBroker.platformDatabaseCAConfigMap": "instance-ca"}).Objects(t)
	broker := objects.Get(t, "Deployment", "llm-broker")
	for variable, secret := range map[string]string{"ANTHROPIC_API_KEY": "octogee-anthropic", "OPENROUTER_API_KEY": "octogee-openrouter", "OPENAI_API_KEY": "octogee-openai", "META_MODEL_API_KEY": "octogee-meta"} {
		charttest.Includes(t, variable, charttest.At(mainContainer(t, broker), "env"),
			"{name: "+variable+", valueFrom: {secretKeyRef: {name: "+secret+", key: api_key, optional: true}}}")
		for _, workload := range objects {
			for _, container := range charttest.Containers(workload) {
				if _, found := charttest.Env(container)[variable]; found && workload.Name() != "llm-broker" {
					t.Errorf("%s receives %s", workload.Name(), variable)
				}
			}
		}
	}
	charttest.Includes(t, "broker volumes", charttest.At(charttest.PodSpec(broker), "volumes"), "{name: platform-db-ca, configMap: {name: instance-ca, items: [{key: ca.crt, path: ca.crt}]}}")
	if charttest.Lookup(charttest.List(charttest.PodSpec(objects.Get(t, "Deployment", "octogee-api")), "volumes"), "platform-db-ca") != nil {
		t.Error("the API mounts the broker's database CA")
	}
	for _, enabled := range []string{"false", "true"} {
		granted := umbrella(set{"global.requireOwnerGrants": enabled}).Objects(t)
		charttest.WantEnv(t, "broker", mainContainer(t, granted.Get(t, "Deployment", "llm-broker")), map[string]string{"LLM_BROKER_REQUIRE_OWNER_GRANTS": enabled})
		want := map[string]string{"false": "-", "true": "true"}[enabled]
		charttest.WantEnv(t, "API", mainContainer(t, granted.Get(t, "Deployment", "octogee-api")), map[string]string{"LLM_BROKER_REQUIRE_OWNER_GRANTS": want})
	}
	var prices map[string]map[string]any
	if err := json.Unmarshal([]byte(charttest.Env(mainContainer(t, broker))["PLATFORM_VERTEX_MODEL_PRICES"]), &prices); err != nil {
		t.Fatal(err)
	}
	house := "google/" + charttest.Env(mainContainer(t, broker))["LLM_BROKER_VERTEX_GEMINI_HOUSE_MODEL"]
	for _, rate := range []string{"inputPerMTok", "outputPerMTok"} {
		if price, _ := prices[house][rate].(float64); price <= 0 {
			t.Errorf("the house model %s has no %s price", house, rate)
		}
	}
}

func TestRoutersDrainAndRunTheirOwnImage(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{true, false} {
		objects := umbrella(vms, map[bool]set{false: {"global.computer.enabled": "false"}}[enabled]).Objects(t)
		for _, name := range []string{"gateway-router", "mattermost-callback-router"} {
			router := objects.Get(t, "Deployment", name)
			container := mainContainer(t, router)
			if charttest.At(container, "command") != nil || charttest.Env(container)["GATEWAY_EDGE_MODE"] != "" {
				t.Errorf("%s overrides its image's entry point", name)
			}
			label, file := "", "-"
			if enabled {
				label, file = "true", "/etc/octogee/vm-routes/routes.json"
			}
			if got := charttest.Text(router, "spec.template.metadata.labels[octogee.ai/vm-route-consumer]"); got != label {
				t.Errorf("%s with VMs %v is labeled %q as a VM route consumer", name, enabled, got)
			}
			if charttest.At(router, "spec.selector.matchLabels[octogee.ai/vm-route-consumer]") != nil {
				t.Errorf("%s selects on a label that changes", name)
			}
			charttest.WantEnv(t, name, container, map[string]string{"GATEWAY_VM_ROUTES_FILE": file})
		}
		for _, name := range []string{"gateway-router", "llm-broker"} {
			charttest.Equal(t, name+" drain", charttest.At(mainContainer(t, objects.Get(t, "Deployment", name)), "lifecycle.preStop"), "{sleep: {seconds: 15}}")
		}
	}
	callback := mainContainer(t, deployment(t, umbrella(), "mattermost-callback-router"))
	charttest.WantEnv(t, "callback router", callback, map[string]string{"AGENT_CONTROL_ROUTER_KEY": "secret:agent-control-router/secret"})
	if umbrella(set{"gateway-edge.router.enabled": "false"}).Objects(t).Find("Deployment", "gateway-router") != nil {
		t.Error("the disabled router renders")
	}
}

func TestControllerIdentityAndLeadership(t *testing.T) {
	t.Parallel()
	controller := func(values ...set) charttest.Object { return deployment(t, umbrella(values...), "glm-controller") }
	base := controller()
	charttest.Equal(t, "strategy", charttest.At(base, "spec.strategy"), "{type: RollingUpdate, rollingUpdate: {maxUnavailable: 0, maxSurge: 1}}")
	charttest.WantEnv(t, "controller", mainContainer(t, base), map[string]string{
		"LEADER_ELECTION_ENABLED":                "true",
		"LEADER_ELECTION_LEASE_NAME":             "glm-controller-leader",
		"LEADER_ELECTION_LEASE_DURATION_SECONDS": "15",
		"LEADER_ELECTION_RENEW_DEADLINE_SECONDS": "10",
		"LEADER_ELECTION_RETRY_PERIOD_MS":        "2000",
		"K8S_NAMESPACE":                          "field:metadata.namespace",
		"FLEET_CONTROLLER_PRIVATE_KEY":           "secret:octogee-fleet-controller/private-key",
		"FLEET_CONTROLLER_PUBLIC_KEY":            "-",
		"INTERNAL_SERVICE_KEY":                   "-",
		"GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN":  "secret:gateway-model-key-issuer/bearer_token",
		"GATEWAY_MODEL_KEY_ISSUER_URL":           "http://octogee-api.octogee-local.svc.cluster.local:3001/internal/model-keys/issue",
		"GATEWAY_MODEL_KEY_REVOKE_URL":           "http://octogee-api.octogee-local.svc.cluster.local:3001/internal/model-keys/revoke",
		"BUILD_SHA":                              strings.Repeat("a", 40),
	})
	for _, probe := range []string{"livenessProbe", "readinessProbe"} {
		if timeout, _ := charttest.At(mainContainer(t, base), probe+".timeoutSeconds").(int); timeout < 2 {
			t.Errorf("%s times out after %d seconds", probe, timeout)
		}
	}
	liveness := charttest.At(mainContainer(t, base), "livenessProbe")
	period, _ := charttest.At(liveness, "periodSeconds").(int)
	failures, _ := charttest.At(liveness, "failureThreshold").(int)
	if period*failures <= 12 {
		t.Errorf("liveness kills the controller after %d seconds, before a lease changes hands", period*failures)
	}

	for _, key := range []struct{ kms, secret, wantKMS, wantRoot string }{
		{"projects/p/locations/l/keyRings/r/cryptoKeys/k", "", "projects/p/locations/l/keyRings/r/cryptoKeys/k", "-"},
		{"", "root-key", "-", "secret:root-key/root-key"},
	} {
		values := set{"glm-controller.kmsKeyName": key.kms, "global.encryptionRootKeySecretName": key.secret}
		charttest.WantEnv(t, "encryption", mainContainer(t, controller(values)), map[string]string{"OCTOGEE_KMS_KEY_NAME": key.wantKMS, "ENCRYPTION_ROOT_KEY": key.wantRoot})
	}
	for _, sha := range []string{"", "abc1234", strings.Repeat("g", 40)} {
		umbrella(set{"glm-controller.platformRelease.sourceSha": sha}).Refused(t, "full 40-character immutable build SHA")
	}

	targets := set{"glm-controller.deploymentTargets.activeTargets.kind": "kind"}
	checksum := func(values ...set) string {
		return charttest.Text(controller(values...), "spec.template.metadata.annotations[checksum/configuration]")
	}
	first := checksum(targets)
	if first == "" || first == checksum(set{"glm-controller.deploymentTargets.activeTargets.kind": "other"}) || first == checksum(targets, set{"glm-controller.gatewayValues.runtimeClassName": "runc"}) {
		t.Error("changed deployment targets or gateway values do not restart the controller")
	}
	configuration := umbrella(targets).Objects(t).Get(t, "ConfigMap", "glm-controller-configuration")
	charttest.Equal(t, "targets", charttest.At(charttest.YAML(t, charttest.Text(configuration, "data[deployment-targets.json]")), "activeTargets"), "{kind: kind}")

	const targetsFile, keySecret = "glm-controller.deploymentTargetsPath", "glm-controller.fleetIdentity.operatorKeySecretName"
	none := map[string]string{"FLEET_OPERATOR_PUBLIC_KEY": "-", "FLEET_OPERATOR_TOKEN_AUDIENCE": "-"}
	charttest.WantEnv(t, "no operator key", mainContainer(t, controller(set{keySecret: ""})), none)
	charttest.WantEnv(t, "operator key", mainContainer(t, controller(set{keySecret: "operator-key"})),
		map[string]string{"FLEET_OPERATOR_PUBLIC_KEY": "secret:operator-key/public-key", "FLEET_OPERATOR_TOKEN_AUDIENCE": "kind"})
	bundled := controller(set{targetsFile: "/etc/custom/targets.json", "glm-controller.deploymentTargets": "null"})
	charttest.WantEnv(t, "targets path", mainContainer(t, bundled), map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": "/etc/custom/targets.json"})
}

func TestDatabaseRolesAreSplit(t *testing.T) {
	t.Parallel()
	objects := umbrella(set{"global.platformState.expirySweepEnabled": "true"}).Objects(t)
	uses := func(kind, name string) string {
		return strings.Join(func() (values []string) {
			for _, value := range charttest.Env(mainContainer(t, objects.Get(t, kind, name))) {
				values = append(values, value)
			}
			return
		}(), " ")
	}
	if serving := uses("Deployment", "glm-controller"); !strings.Contains(serving, "/runtime-user") || strings.Contains(serving, "/migration-") {
		t.Error("the serving controller must use only the runtime database role")
	}
	if migration := uses("Job", "platform-state-migrate"); !strings.Contains(migration, "/migration-user") || !strings.Contains(migration, "/migration-password") {
		t.Error("the migration job does not use the migration role")
	}
	const binary = "/usr/local/bin/octogee-fleet-controller"
	charttest.Equal(t, "migration", charttest.At(mainContainer(t, objects.Get(t, "Job", "platform-state-migrate")), "command"), "["+binary+", migrate-platform-state]")
	charttest.Equal(t, "expiry", charttest.At(mainContainer(t, objects.Get(t, "CronJob", "platform-state-expiry")), "command"), "["+binary+", sweep-expired]")
}

func TestBuilderDisposalIsOffUntilVerified(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		values         set
		park, contract string
	}{
		{nil, "false", "unverified"},
		{set{"glm-controller.computerParking.disposable": "true", "glm-controller.computerParking.stateContract": "checkpointed-home-only-v2"}, "true", "checkpointed-home-only-v2"},
	} {
		charttest.WantEnv(t, "parking", mainContainer(t, deployment(t, umbrella(vms, tc.values), "glm-controller")),
			map[string]string{"GATEWAY_BUILDER_DISPOSABLE_PARKING": tc.park, "GATEWAY_BUILDER_DISPOSABLE_STATE_CONTRACT": tc.contract})
	}
}

func TestSandboxQualificationSettings(t *testing.T) {
	t.Parallel()
	sandbox := "registry.example/sandbox@" + digest
	const builder, shared, cleanup = "glm-controller.openShellCanary.builder.", "glm-controller.openShellCanary.shared.", "glm-controller.openShellCleanup."
	canary := merge(vms, set{
		"global.computer.vmSpec.desktop":        "omarchy",
		builder + "gatewayId":                   "gw-test",
		builder + "image":                       sandbox,
		builder + "qualificationReceiptSha256":  strings.Repeat("b", 64),
		builder + "qualifiedDesktopImage":       "octogee-computer-" + strings.Repeat("c", 24),
		shared + "gatewayId":                    "shared-test",
		shared + "image":                        sandbox,
		shared + "gatewayEndpoint":              "https://workers.example:8080",
		shared + "networkPolicy.port":           "8080",
		shared + "networkPolicy.egressCidrs[0]": "10.42.0.10/32",
	})
	env := charttest.Env(mainContainer(t, deployment(t, umbrella(canary), "glm-controller")))
	for name, want := range map[string]string{
		"OCTOGEE_BUILDER_OPENSHELL_GATEWAYS": "gw-test", "OCTOGEE_BUILDER_OPENSHELL_IMAGE": sandbox, "OCTOGEE_SHARED_OPENSHELL_CANARY_ID": "shared-test",
		"OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256": strings.Repeat("b", 64), "OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE": "octogee-computer-" + strings.Repeat("c", 24),
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	settings := charttest.YAML(t, env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"])
	if charttest.At(settings, "mountClientTLS") != true || charttest.At(settings, "enabled") != true {
		t.Errorf("the shared canary runs without its client certificate: %v", settings)
	}
	clean := set{cleanup + "gatewayEndpoint": "https://workers.example:8443", cleanup + "clientTlsSecretName": "cleanup-tls"}
	spec := charttest.PodSpec(deployment(t, umbrella(clean), "glm-controller"))
	charttest.Equal(t, "cleanup certificate mode", charttest.At(charttest.Named(t, charttest.List(spec, "volumes"), "openshell-cleanup-tls"), "secret.defaultMode"), "288")
	charttest.Equal(t, "cleanup file group", charttest.At(spec, "securityContext.fsGroup"), "1000")
	for _, tc := range []struct {
		name   string
		values set
		reason string
	}{
		{"every Builder", merge(canary, set{builder + "gatewayId": ""}), "exact gatewayId"},
		{"mutable image", merge(canary, set{shared + "image": "sandbox:latest"}), "digest-pinned"},
		{"mutable default image", merge(canary, set{"glm-controller.builderOpenShell.defaultImage": "sandbox:latest"}), "digest-pinned"},
		{"port mismatch", merge(canary, set{shared + "networkPolicy.port": "443"}), "must match"},
		{"receipt", merge(canary, set{builder + "qualificationReceiptSha256": strings.Repeat("A", 64)}), "64-character lowercase hex"},
		{"desktop image", merge(canary, set{builder + "qualifiedDesktopImage": "octogee-computer-short"}), "octogee-computer-<24hex>"},
		{"cleanup over HTTP", merge(clean, set{cleanup + "gatewayEndpoint": "http://workers.example:8443"}), "HTTPS endpoint"},
		{"cleanup without a certificate", merge(clean, set{cleanup + "clientTlsSecretName": ""}), "clientTlsSecretName"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			umbrella(tc.values).Refused(t, tc.reason)
		})
	}
}

func TestProvisioningService(t *testing.T) {
	t.Parallel()
	if objects := umbrella(everything, set{"provisioningService.enabled": "false"}).Objects(t); objects.Find("Deployment", "provisioning-service") != nil {
		t.Error("the disabled service renders")
	}
	objects := umbrella(provisioning).Objects(t)
	service := objects.Get(t, "Deployment", "provisioning-service")
	container := mainContainer(t, service)
	charttest.WantEnv(t, "provisioning service", container, map[string]string{
		"PROVISIONING_HOST_ADAPTERS":         "real",
		"PROVISIONING_DB_PASSWORD":           "secret:provisioning-service-postgres/password",
		"PROVISIONING_CREDENTIAL_KEY":        "secret:provisioning-service-credential-key/key",
		"PROVISIONING_CHAT_HOST_ADMIN_TOKEN": "secret:mattermost-gateway/admin_token",
		"PROVISIONING_GIT_HOST_ADMIN_TOKEN":  "secret:gitea-token/token",
	})
	charttest.Equal(t, "readiness", charttest.At(container, "readinessProbe.httpGet.path"), "/readyz")
	charttest.Equal(t, "liveness", charttest.At(container, "livenessProbe.httpGet.path"), "/healthz")
	charttest.Equal(t, "service type", charttest.At(objects.Get(t, "Service", "provisioning-service"), "spec.type"), "ClusterIP")
	charttest.Equal(t, "account", charttest.At(charttest.PodSpec(service), "serviceAccountName"), objects.Get(t, "ServiceAccount", "provisioning-service").Name())
	env := charttest.Env(container)
	var callers []string
	for name, value := range env {
		if strings.Contains(name, "SERVICE_ACCOUNT") || strings.Contains(name, "CALLER") {
			callers = append(callers, value)
		}
	}
	allowed := strings.Join(callers, " ")
	for _, caller := range []string{"octogee-api", "glm-controller"} {
		account := charttest.Text(charttest.PodSpec(objects.Get(t, "Deployment", caller)), "serviceAccountName")
		if !strings.Contains(allowed, account) {
			t.Errorf("%s calls as %s, which the service does not accept: %s", caller, account, allowed)
		}
	}
	umbrella(provisioning, set{"gatewayFleet.tokenReviewRbac.enabled": "false"}).Refused(t, "authenticates every caller with TokenReview")
}

func TestBlobStoreNamesItsBucket(t *testing.T) {
	t.Parallel()
	gcs := set{"global.blobStoreBackend": "gcs"}
	umbrella(gcs).Refused(t, "global.blobStore.gcsBucket is required")
	for _, name := range []string{"glm-controller", "octogee-api"} {
		charttest.WantEnv(t, name, mainContainer(t, deployment(t, umbrella(gcs, set{"global.blobStore.gcsBucket": "blobs.example"}), name)), map[string]string{"BLOB_GCS_BUCKET": "blobs.example"})
	}
}

func TestMetricsPortsMatchTheirMonitors(t *testing.T) {
	t.Parallel()
	monitoring := charttest.Render{Chart: charttest.Root() + "/charts/monitoring", Release: "grafana", Namespace: "monitoring"}.Objects(t)
	platform := umbrella(everything).Objects(t)
	checked := 0
	for _, monitor := range append(monitoring.Kind("ClusterPodMonitoring"), monitoring.Kind("PodMonitoring")...) {
		selector, _ := charttest.At(monitor, "spec.selector.matchLabels").(map[string]any)
		for _, workload := range platform.Kind("Deployment") {
			labels, _ := charttest.At(workload, "spec.template.metadata.labels").(map[string]any)
			if len(selector) == 0 || !contains(labels, selector) {
				continue
			}
			for _, endpoint := range charttest.List(monitor, "spec.endpoints") {
				checked++
				port := charttest.Text(endpoint, "port")
				found := false
				for _, container := range charttest.Containers(workload) {
					for _, exposed := range charttest.List(container, "ports") {
						found = found || charttest.Text(exposed, "name") == port || charttest.Text(exposed, "containerPort") == port
					}
				}
				if !found {
					t.Errorf("%s scrapes port %s, which %s does not expose", monitor.Name(), port, workload.Name())
				}
			}
		}
	}
	if checked < 4 {
		t.Errorf("only %d monitors match a platform workload", checked)
	}
}

func contains(labels, selector map[string]any) bool {
	for key, value := range selector {
		if !reflect.DeepEqual(labels[key], value) {
			return false
		}
	}
	return true
}

// A default would let a browser on one environment's site call another environment.
func TestBrowserOriginsHaveNoDefault(t *testing.T) {
	t.Parallel()
	platform := umbrella(set{"global.deploymentTargetId": "test-central"})
	platform.Values = nil
	platform.Refused(t, "global.publicAppOrigins is required")
	fleet := gateway()
	delete(fleet.Set, "gatewayEdge.publicAppOrigins[0]")
	fleet.Refused(t, "gatewayEdge.publicAppOrigins is required")
}

func TestTurnCapabilityEnforcementOptIn(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"false", "true"} {
		api, gw := set{}, set{"turnCapability.secretName": "signing-gw-a"}
		if want == "true" {
			api["octogee-api.turnCapability.enforce"] = want
			gw["env.turnCapabilityEnforce"] = want
		}
		env := set{"TURN_CAPABILITY_ENFORCE": want}
		charttest.WantEnv(t, "API", mainContainer(t, deployment(t, umbrella(api), "octogee-api")), env)
		pod := deployment(t, gateway(gw), gatewayName)
		charttest.WantEnv(t, "gateway", charttest.Container(t, pod, "gateway"), env)
		charttest.WantEnv(t, "edge", charttest.Container(t, pod, "gateway-edge"), merge(env, set{
			"TURN_CAPABILITY_SIGNING_KEY": "secret:signing-gw-a/private-key",
		}))
	}
}

func TestBrokerReadinessProbe(t *testing.T) {
	t.Parallel()
	broker := mainContainer(t, deployment(t, umbrella(), "llm-broker"))
	for probe, path := range map[string]string{"readinessProbe": "/readyz", "livenessProbe": "/healthz", "startupProbe": "/healthz"} {
		if got := charttest.Text(broker, probe+".httpGet.path"); got != path {
			t.Errorf("%s = %s, want %s", probe, got, path)
		}
	}
}
