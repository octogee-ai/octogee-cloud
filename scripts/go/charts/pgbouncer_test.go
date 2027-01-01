package charts

import (
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

func TestPgBouncerDisabledByDefault(t *testing.T) {
	t.Parallel()
	objects := umbrella(defaultDeny).Objects(t)
	for _, item := range [][2]string{
		{"ServiceAccount", "pgbouncer"},
		{"Deployment", "pgbouncer"},
		{"Service", "pgbouncer"},
		{"PodDisruptionBudget", "pgbouncer"},
		{"NetworkPolicy", "pgbouncer-network-policy"},
		{"NetworkPolicy", "pgbouncer-callers-egress"},
	} {
		if objects.Find(item[0], item[1]) != nil {
			t.Errorf("%s/%s rendered while pgbouncer is disabled", item[0], item[1])
		}
	}
	pgEgress := objects.Get(t, "NetworkPolicy", "platform-state-postgres-egress")
	selected, _ := charttest.At(pgEgress, "spec.podSelector.matchExpressions.0.values").([]any)
	if slices.Contains(selected, any("pgbouncer")) {
		t.Errorf("platform-state-postgres-egress selects pgbouncer when disabled: %v", selected)
	}
}

func TestPgBouncerLongCAName(t *testing.T) {
	t.Parallel()
	name := strings.Repeat("a", 64)
	dep := deployment(t, umbrella(set{"pgbouncer.enabled": "true", "pgbouncer.caConfigMapName": name}), "pgbouncer")
	ca := charttest.Named(t, charttest.List(mainContainer(t, dep), "env"), "PGBOUNCER_CA_CERT")
	charttest.Equal(t, "CA ConfigMap name", charttest.At(ca, "valueFrom.configMapKeyRef.name"), name)
}

func TestPgBouncerSeparateCA(t *testing.T) {
	t.Parallel()
	dep := deployment(t, umbrella(set{"pgbouncer.enabled": "true", "pgbouncer.caConfigMapName": "platform.test-ca"}), "pgbouncer")
	container := mainContainer(t, dep)
	ca := charttest.Named(t, charttest.List(container, "env"), "PGBOUNCER_CA_CERT")
	charttest.Equal(t, "dedicated CA", charttest.At(ca, "valueFrom"), "{configMapKeyRef: {name: platform.test-ca, key: ca-cert}}")
	if !strings.Contains(charttest.Text(container, "command"), "server_tls_sslmode = verify-ca") {
		t.Fatal("missing upstream CA verification")
	}
}

func TestPgBouncerHARenderingSecurityAndDisruptionBudget(t *testing.T) {
	t.Parallel()
	enabled := set{"pgbouncer.enabled": "true"}
	objects := umbrella(enabled).Objects(t)

	sa := objects.Get(t, "ServiceAccount", "pgbouncer")
	if charttest.At(sa, "automountServiceAccountToken") != false {
		t.Error("ServiceAccount/pgbouncer automounts tokens")
	}

	dep := objects.Get(t, "Deployment", "pgbouncer")
	if got := charttest.At(dep, "spec.replicas"); got != 2 {
		t.Errorf("replicas = %v, want 2", got)
	}
	charttest.Equal(t, "rolling update strategy", charttest.At(dep, "spec.strategy"),
		"{type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}")

	podSpec := charttest.PodSpec(dep)
	if charttest.At(podSpec, "automountServiceAccountToken") != false {
		t.Error("pgbouncer pod spec automounts service account token")
	}
	charttest.Equal(t, "serviceAccountName", charttest.At(podSpec, "serviceAccountName"), "pgbouncer")
	charttest.Equal(t, "pod securityContext", charttest.At(podSpec, "securityContext"),
		"{runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}")
	charttest.Equal(t, "zone spread", charttest.At(podSpec, "topologySpreadConstraints"),
		"[{maxSkew: 1, topologyKey: topology.kubernetes.io/zone, whenUnsatisfiable: ScheduleAnyway, labelSelector: {matchLabels: {app: pgbouncer}}}]")
	if len(charttest.List(podSpec, "affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution")) < 2 {
		t.Error("pgbouncer missing zone/host podAntiAffinity preferences")
	}
	charttest.Equal(t, "tmp memory volume", charttest.At(podSpec, "volumes"),
		"[{name: tmp, emptyDir: {medium: Memory, sizeLimit: 16Mi}}]")

	container := mainContainer(t, dep)
	if image := charttest.Text(container, "image"); !strings.Contains(image, "edoburu/pgbouncer:v1.24.1-p0@sha256:") {
		t.Errorf("unexpected pgbouncer image %q", image)
	}
	charttest.Equal(t, "container securityContext", charttest.At(container, "securityContext"),
		"{runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}")
	charttest.Equal(t, "resources", charttest.At(container, "resources"),
		"{requests: {cpu: 50m, memory: 64Mi, ephemeral-storage: 32Mi}, limits: {cpu: 250m, memory: 128Mi, ephemeral-storage: 64Mi}}")
	charttest.Equal(t, "readinessProbe port", charttest.At(container, "readinessProbe.tcpSocket.port"), "postgres")
	charttest.Equal(t, "livenessProbe port", charttest.At(container, "livenessProbe.tcpSocket.port"), "postgres")

	cmdText := charttest.Text(container, "command")
	for _, snippet := range []string{
		"pool_mode = transaction",
		"max_client_conn = 600",
		"default_pool_size = 25",
		"min_pool_size = 2",
		"reserve_pool_size = 5",
		"server_tls_sslmode = verify-ca",
		"server_tls_ca_file = /tmp/pgbouncer/ca.crt",
		"PGBOUNCER_CA_CERT is required when tlsMode=verify-ca",
		"auth_type = scram-sha-256",
		"ignore_startup_parameters = extra_float_digits\n",
	} {
		if !strings.Contains(cmdText, snippet) {
			t.Errorf("pgbouncer startup config lacks %q:\n%s", snippet, cmdText)
		}
	}
	if strings.Contains(cmdText, "search_path") {
		t.Errorf("pgbouncer ignore_startup_parameters must not silently discard search_path:\n%s", cmdText)
	}

	charttest.WantEnv(t, "pgbouncer env", container, map[string]string{
		"PGBOUNCER_UPSTREAM_HOST": "secret:platform-state-postgres/host",
		"PGBOUNCER_AUTH_USER":     "secret:platform-state-postgres/runtime-user",
		"PGBOUNCER_AUTH_PASSWORD": "secret:platform-state-postgres/runtime-password",
		"PGBOUNCER_CA_CERT":       "secret:platform-state-postgres/ca-cert",
	})
	caEnv := charttest.Named(t, charttest.List(container, "env"), "PGBOUNCER_CA_CERT")
	if got := charttest.At(caEnv, "valueFrom.secretKeyRef.optional"); got != nil {
		t.Errorf("PGBOUNCER_CA_CERT secretKeyRef.optional = %v under default verify-ca, want omitted/required", got)
	}

	baseChecksum := charttest.Text(dep, "spec.template.metadata.annotations[checksum/pgbouncer-config]")
	if len(baseChecksum) != 16 {
		t.Errorf("checksum/pgbouncer-config = %q, want 16-hex digest", baseChecksum)
	}
	rotated := deployment(t, umbrella(enabled, set{"pgbouncer.authSecretRevision": "2026-12-30-r2"}), "pgbouncer")
	if got := charttest.Text(rotated, "spec.template.metadata.annotations[checksum/pgbouncer-config]"); got == "" || got == baseChecksum {
		t.Errorf("changing pgbouncer.authSecretRevision did not roll checksum/pgbouncer-config (%q -> %q)", baseChecksum, got)
	}

	// Explicit numeric 0 for minPoolSize and reservePoolSize renders 0 rather than falling back to 2 and 5.
	zeroPools := deployment(t, umbrella(enabled, set{"pgbouncer.minPoolSize": "0", "pgbouncer.reservePoolSize": "0"}), "pgbouncer")
	zeroCmd := charttest.Text(mainContainer(t, zeroPools), "command")
	for _, snippet := range []string{"min_pool_size = 0", "reserve_pool_size = 0"} {
		if !strings.Contains(zeroCmd, snippet) {
			t.Errorf("zero pool override lacks %q:\n%s", snippet, zeroCmd)
		}
	}

	svc := objects.Get(t, "Service", "pgbouncer")
	charttest.Equal(t, "service type", charttest.At(svc, "spec.type"), "ClusterIP")
	charttest.Equal(t, "service selector", charttest.At(svc, "spec.selector"), "{app: pgbouncer}")
	charttest.Equal(t, "service ports", charttest.At(svc, "spec.ports"), "[{name: postgres, port: 5432, targetPort: postgres}]")

	pdb := objects.Get(t, "PodDisruptionBudget", "pgbouncer")
	charttest.Equal(t, "pdb minAvailable", charttest.At(pdb, "spec.minAvailable"), "1")
	charttest.Equal(t, "pdb eviction policy", charttest.At(pdb, "spec.unhealthyPodEvictionPolicy"), "AlwaysAllow")
	charttest.Equal(t, "pdb selector", charttest.At(pdb, "spec.selector"), "{matchLabels: {app: pgbouncer}}")

	// Single-replica override omits PDB and topology spread, and honors explicit upstreamHost.
	single := umbrella(enabled, set{"pgbouncer.replicas": "1", "pgbouncer.upstreamHost": "10.89.0.25"}).Objects(t)
	if single.Find("PodDisruptionBudget", "pgbouncer") != nil {
		t.Error("single-replica pgbouncer rendered a PodDisruptionBudget that would block drains")
	}
	singleDep := single.Get(t, "Deployment", "pgbouncer")
	if charttest.At(charttest.PodSpec(singleDep), "topologySpreadConstraints") != nil {
		t.Error("single-replica pgbouncer rendered topologySpreadConstraints")
	}
	charttest.WantEnv(t, "explicit upstreamHost", mainContainer(t, singleDep), map[string]string{
		"PGBOUNCER_UPSTREAM_HOST": "10.89.0.25",
	})

	for _, field := range []string{"repository", "tag", "digest"} {
		key := "pgbouncer.image." + field
		umbrella(enabled, set{key: ""}).Refused(t, key+" is required")
	}
}

func TestPgBouncerNetworkPolicies(t *testing.T) {
	t.Parallel()
	installed := umbrella(defaultDeny, cloudSQL, provisioning, set{
		"pgbouncer.enabled":                       "true",
		"global.platformState.expirySweepEnabled": "true",
		"networkPolicy.platformStatePostgresCidr": "10.89.0.11/32",
	}).Objects(t)

	pgEgress := installed.Get(t, "NetworkPolicy", "platform-state-postgres-egress")
	selected, _ := charttest.At(pgEgress, "spec.podSelector.matchExpressions.0.values").([]any)
	if !slices.Contains(selected, any("pgbouncer")) {
		t.Errorf("platform-state-postgres-egress lacks pgbouncer: %v", selected)
	}
	if installed.Find("NetworkPolicy", "pgbouncer-callers-egress") == nil {
		t.Error("pgbouncer-callers-egress missing under enforceDefaultDeny")
	}

	network := charttest.NewNetwork(namespace, installed)
	named := merge2(clusterServices, map[string]charttest.Endpoint{
		"platform postgres": outside("10.89.0.11"),
		"node-local DNS":    outside("169.254.20.10"),
	})
	checkConnections(t, network, named, []connection{
		{"octogee-api", "pgbouncer", 5432, true},
		{"llm-broker", "pgbouncer", 5432, true},
		{"glm-controller", "pgbouncer", 5432, true},
		{"provisioning-service", "pgbouncer", 5432, true},
		{"platform-state-expiry", "pgbouncer", 5432, true},
		{"gateway-router", "pgbouncer", 5432, false},
		{"mattermost", "pgbouncer", 5432, false},
		{"octogee-gitea", "pgbouncer", 5432, false},
		{"unlisted pod", "pgbouncer", 5432, false},
		{"stranger", "pgbouncer", 5432, false},

		{"pgbouncer", "platform postgres", 5432, true},
		{"pgbouncer", "cloud-sql-proxy", 5432, true},
		{"pgbouncer", "DNS", 53, true},
		{"pgbouncer", "node-local DNS", 53, true},
		{"pgbouncer", "database", 5432, false},
		{"pgbouncer", "public internet", 443, false},
		{"pgbouncer", "metadata", 80, false},
		{"pgbouncer", "Kubernetes API", 443, false},
		{"pgbouncer", "octogee-api", 3001, false},
	})
}

func TestPgBouncerSchemaValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values string
	}{
		{"empty CA name label", "pgbouncer:\n  enabled: true\n  caConfigMapName: a..b\n"},
		{"hyphen at label end", "pgbouncer:\n  enabled: true\n  caConfigMapName: a-.b\n"},
		{"overlong CA name", "pgbouncer:\n  enabled: true\n  caConfigMapName: " + strings.Repeat("abc.", 63) + "ab\n"},
		{"invalid poolMode", "pgbouncer:\n  enabled: true\n  poolMode: invalid_mode\n"},
		{"invalid tlsMode", "pgbouncer:\n  enabled: true\n  tlsMode: plaintext\n"},
		{"out-of-range port", "pgbouncer:\n  enabled: true\n  port: 70000\n"},
		{"unknown property", "pgbouncer:\n  enabled: true\n  unknownField: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			umbrellaWith(tc.values).Refused(t, "values don't meet the specifications of the schema")
		})
	}
}
