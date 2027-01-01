package operator

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

const (
	iapPrincipal  = "group:operators@example.test"
	grafanaDomain = "grafana.example.test"
	baseRules     = `apiVersion: monitoring.googleapis.com/v1
kind: ClusterRules
metadata:
  name: base-alerts
spec:
  groups:
    - name: gateway
      rules:
        - alert: GatewayDown
          expr: 'up{namespace=~"__ENVIRONMENT_NAMESPACES__"} < 1'
          for: 5m
        - alert: KeyHeldElsewhere
          expr: 'keys > 0'
`
	extraRules = `apiVersion: monitoring.googleapis.com/v1
kind: ClusterRules
metadata:
  name: extra-alerts
spec:
  groups:
    - name: extra
      rules:
        - alert: ExtraDown
          expr: 'absent(up)'
`
)

// monitoring is a cluster on which the monitoring release may be installed, and the project around it.
type monitoring struct {
	target                    deploymentTarget
	root                      string
	manager                   *secretManager
	cluster                   *cluster
	installed                 bool
	selectors                 []string
	version                   int
	race                      func()
	rules                     map[string]object
	unowned, absent           string
	provisioning              string // the app label of its pods
	up                        []string
	health, backends, iap     string
	principal, probe, address string
}

func newMonitoring(t *testing.T) *monitoring {
	t.Helper()
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	selected := target(t, "test-west")
	m := &monitoring{
		target: selected, manager: newSecretManager(nil), version: 1, address: "grafana-ip",
		cluster: &cluster{context: selected.context(), selected: "another-cluster", namespace: "monitoring", secrets: map[string]map[string]string{}, drifts: true},
		root: checkout(t, map[string]string{
			"deployment-targets.json":                  string(targets),
			"product/Chart.yaml":                       "name: monitoring\n",
			"product/dashboards/Fleet_Overview.json":   "{}\n",
			"product/files/gmp-rules.yaml":             baseRules,
			"product/extra/gmp-rules.yaml":             extraRules,
			"product/templates/gmp-rules.yaml":         "{{ not a rule file }}\n",
			"product/gmp-collection-filter.json":       `{"collection":{"filter":{"matchOneOf":["{job=\"platform\"}"]}}}`,
			"product/gmp-collection-filters/more.json": `["{job=\"product\"}"]`,
			"product/variables.tf":                     fmt.Sprintf("variable \"project_id\" {\n  default = \"example\"\n}\n\nvariable \"monitoring_iap_domain\" {\n  default = %q\n}\n\nvariable \"monitoring_iap_operator_principal\" {\n  default = %q\n}\n", grafanaDomain, iapPrincipal),
		}),
		provisioning: "provisioning-service", up: []string{"1", "1"}, health: `{"database":"ok"}`,
		backends: `{"k8s1-default-http-backend-80":"HEALTHY","k8s1-grafana":"HEALTHY"}`, iap: `{"iap":{"enabled":true}}`,
		principal: iapPrincipal, probe: "302 https://accounts.google.com/o/oauth2/v2/auth",
	}
	m.rules = map[string]object{"base-alerts": m.deployed(baseRules), "extra-alerts": m.deployed(extraRules), "someone-elses": {"metadata": object{"name": "someone-elses"}}}
	return m
}

// deployed renders a rule file the way the chart does and orders its keys differently.
func (m *monitoring) deployed(source string) object {
	field := func(line, name string) (string, bool) {
		value, found := strings.CutPrefix(strings.TrimPrefix(strings.TrimSpace(line), "- "), name+": ")
		return strings.Trim(value, "'"), found
	}
	var name, group string
	var rules []any
	for line := range strings.Lines(source) {
		if value, found := field(line, "name"); found && name == "" {
			name = value
		} else if found {
			group = value
		}
		if value, found := field(line, "alert"); found {
			rules = append(rules, object{"alert": value})
		}
		for _, key := range []string{"expr", "for"} {
			if value, found := field(line, key); found {
				rules[len(rules)-1].(object)[key] = strings.ReplaceAll(value, "__ENVIRONMENT_NAMESPACES__", m.namespaces("|"))
			}
		}
	}
	return object{"metadata": object{"name": name}, "spec": object{"groups": []any{object{"name": group, "rules": rules}}}}
}

func (m *monitoring) namespaces(separator string) string {
	return "octogee" + separator + m.target.Namespace
}

func (m *monitoring) kubectl(t *testing.T) func(call) reply {
	secrets := m.cluster.kubectl(t)
	return func(c call) reply {
		words := c.Operands("--context", "--namespace", "-n", "-o", "-f", "--patch")
		line, output := strings.Join(words, " "), c.Flag("-o")
		if words[0] != "config" && c.Flag("--context") != m.cluster.context {
			t.Errorf("reached another cluster: %s", c)
		}
		raw := func(value any) reply {
			text, err := json.Marshal(value)
			if err != nil {
				t.Error(err)
			}
			return scripttest.Out(string(text))
		}
		path := c.Flag("--raw")
		switch {
		case strings.HasPrefix(line, "create namespace "):
			return scripttest.Out("a namespace")
		case line == "apply" && c.Stdin == "a namespace", strings.HasPrefix(line, "wait "), strings.HasPrefix(line, "rollout status "):
			return reply{}
		case strings.HasSuffix(path, "/services/http:grafana:80/proxy/api/health"):
			if m.health == "" {
				return scripttest.Fail("service unavailable")
			}
			return scripttest.Out(m.health)
		case strings.Contains(path, "/services/http:gmp-frontend:9090/proxy/api/v1/query?query=up%7Bjob%3D%22provisioning-service%22%2Cnamespace%3D%22"+m.target.Namespace+"%22%7D"):
			var series []any
			for i, value := range m.up {
				series = append(series, object{"metric": object{"pod": fmt.Sprintf("provisioning-service-%d", i)}, "value": []any{0, value}})
			}
			return raw(object{"status": "success", "data": object{"result": series}})
		case line == "get operatorconfig config":
			answer := raw(object{"metadata": object{"resourceVersion": fmt.Sprint(m.version)}, "collection": object{"filter": object{"matchOneOf": m.selectors}}})
			if m.race != nil {
				m.race()
			}
			return answer
		case line == "patch operatorconfig config":
			var patch struct {
				Metadata   struct{ ResourceVersion string }
				Collection struct {
					Filter struct{ MatchOneOf []string }
				}
			}
			if err := json.Unmarshal([]byte(c.Flag("--patch")), &patch); err != nil {
				t.Error(err)
			}
			if patch.Metadata.ResourceVersion != fmt.Sprint(m.version) {
				return scripttest.Fail("the object has been modified")
			}
			m.selectors, m.version = patch.Collection.Filter.MatchOneOf, m.version+1
			return reply{}
		case line == "get clusterrules":
			return raw(object{"items": slices.Collect(maps.Values(m.rules))})
		case line == "get configmap":
			return scripttest.Out("grafana-dash-fleet-overview\nkube-root-ca.crt\ngrafana-dash-retired\n")
		case line == "get deployment provisioning-service":
			if m.provisioning == "" {
				return reply{}
			}
			if output == "name" {
				return scripttest.Out("deployment.apps/provisioning-service")
			}
			return scripttest.Out(m.provisioning)
		case strings.HasPrefix(line, "get secret "), words[0] != "get":
			return secrets(c)
		}
		name := words[2]
		if !m.installed || name == m.absent {
			return scripttest.Fail("NotFound: " + name)
		}
		switch {
		case strings.Contains(output, "release-name"):
			if name == m.unowned {
				return scripttest.Out("  ")
			}
			return scripttest.Out("grafana monitoring Helm")
		case strings.Contains(output, "matchLabels.app"):
			return scripttest.Out("provisioning-service")
		case strings.Contains(output, "managed-certificates"):
			return scripttest.Out("grafana-cert")
		case strings.Contains(output, "backends"):
			return scripttest.Out(m.backends)
		case strings.Contains(output, "host"):
			return scripttest.Out(grafanaDomain)
		}
		t.Errorf("unexpected kubectl call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

func (m *monitoring) run(t *testing.T, script string, args ...string) scripttest.Result {
	t.Helper()
	manager := m.manager.gcloud(t)
	return scripttest.Script{
		Path: filepath.Join(m.root, "scripts", script), Args: append([]string{"--target=test-west"}, args...), Dir: m.root,
		Env: map[string]string{
			"OCTOGEE_DEPLOYMENT_TARGETS": filepath.Join(m.root, "deployment-targets.json"), "OCTOGEE_MONITORING_CHART": filepath.Join(m.root, "product"),
			"OCTOGEE_CONTROL_PLANE_VARIABLES": filepath.Join(m.root, "product/variables.tf"),
		},
		Tools: tools{
			"go": targettest.Go(t), "kubectl": m.kubectl(t),
			"curl": func(c call) reply {
				if !c.Has("https://" + grafanaDomain + "/") {
					t.Errorf("unexpected probe: %s", c)
				}
				return scripttest.Out(m.probe)
			},
			"helm": func(c call) reply {
				switch c.Args[0] {
				case "upgrade":
					m.installed = true
				case "uninstall":
					m.installed = false
				case "status":
					if !m.installed {
						return scripttest.Fail("release: not found")
					}
				}
				return reply{}
			},
			"gcloud": func(c call) reply {
				line := strings.Join(c.Args, " ")
				switch {
				case strings.HasPrefix(line, "compute addresses describe "+m.address+" --global"):
					return reply{}
				case strings.HasPrefix(line, "compute addresses describe "):
					return scripttest.Fail("NOT_FOUND")
				case strings.HasPrefix(line, "compute backend-services describe k8s1-grafana "):
					return scripttest.Out(m.iap)
				case strings.HasPrefix(line, "projects get-iam-policy "+m.target.ClusterProjectID+" "):
					return scripttest.Out(fmt.Sprintf(`{"bindings":[{"role":"roles/viewer","members":[%q]},{"role":"roles/iap.httpsResourceAccessor","members":[%q]}]}`, iapPrincipal, m.principal))
				}
				return manager(c)
			},
		},
	}.Run(t)
}

func (m *monitoring) secret(kind string) string {
	return m.target.ClusterProjectID + "/" + kind + "-" + m.target.ClusterName + "-" + m.target.Region
}

func TestMonitoringSetup(t *testing.T) {
	t.Parallel()
	t.Run("installs behind IAP and keeps the credentials on a rerun", func(t *testing.T) {
		t.Parallel()
		m := newMonitoring(t)
		m.selectors = []string{`{job="another-target"}`, `{job="platform"}`}
		m.manager.secrets[m.secret("GRAFANA_IAP_CLIENT_ID")] = []secretVersion{{"ENABLED", "client"}}
		m.manager.secrets[m.secret("GRAFANA_IAP_CLIENT_SECRET")] = []secretVersion{{"ENABLED", "client value"}}
		result := m.run(t, "setup-monitoring-iap.sh", "--bootstrap-secret").Succeeded(t)
		result.Ordered(t, "create secret generic grafana-admin", "compute addresses describe grafana-ip", "helm upgrade", "patch operatorconfig", "helm status", "projects get-iam-policy")
		upgrade := result.Matching("helm upgrade")
		if len(upgrade) != 1 {
			t.Fatalf("%d upgrades", len(upgrade))
		}
		for _, want := range []string{
			filepath.Join(m.root, "product"), m.cluster.context, "--rollback-on-failure", "--wait",
			"monitoredNamespaces={" + m.target.Namespace + "}", "environmentNamespaces={" + m.namespaces(",") + "}",
			"gmp.projectId=" + m.target.ClusterProjectID, `grafana.serviceAccount.annotations.iam\.gke\.io/gcp-service-account=monitoring-grafana@example.iam.gserviceaccount.com`,
			"iap.enabled=true", "iap.domain=" + grafanaDomain, "iap.ingress.sslPolicy=octogee-edge-tls",
		} {
			if !upgrade[0].Has(want) {
				t.Errorf("the upgrade lacks %q: %s", want, upgrade[0])
			}
		}
		if want := []string{`{job="platform"}`, `{job="product"}`, `{job="another-target"}`}; !slices.Equal(m.selectors, want) {
			t.Errorf("collects %q, want %q", m.selectors, want)
		}
		password := m.manager.latest(m.secret("GRAFANA_ADMIN_PASSWORD"))
		want := map[string]map[string]string{"grafana-admin": {"admin-user": "admin", "admin-password": password}, "grafana-iap-oauth": {"client_id": "client", "client_secret": "client value"}}
		if len(password) != 32 || !reflect.DeepEqual(m.cluster.secrets, want) {
			t.Errorf("the namespace holds %v, want %v", m.cluster.secrets, want)
		}
		m.run(t, "setup-monitoring.sh").Succeeded(t)
		if !reflect.DeepEqual(m.cluster.secrets, want) || len(m.manager.secrets[m.secret("GRAFANA_ADMIN_PASSWORD")]) != 1 {
			t.Error("a rerun changed the credentials")
		}
	})
	t.Run("uninstalls only the release", func(t *testing.T) {
		t.Parallel()
		m := newMonitoring(t)
		m.installed = true
		m.run(t, "setup-monitoring.sh", "--uninstall").Succeeded(t).Never(t, "secret")
		if m.installed {
			t.Error("left the release")
		}
	})
	for name, tc := range map[string]struct {
		arrange func(*testing.T, *monitoring)
		script  string
		reason  string
		upgrade bool
	}{
		"no chart": {func(t *testing.T, m *monitoring) {
			if err := os.Remove(filepath.Join(m.root, "product/Chart.yaml")); err != nil {
				t.Fatal(err)
			}
		}, "setup-monitoring.sh", "set OCTOGEE_MONITORING_CHART", false},
		"invalid selectors": {func(t *testing.T, m *monitoring) {
			write(t, filepath.Join(m.root, "product/gmp-collection-filters/more.json"), `[""]`)
		}, "setup-monitoring.sh", "Expected an array of monitoring selectors", false},
		"no address": {func(_ *testing.T, m *monitoring) { m.address = "other" }, "setup-monitoring-iap.sh", "grafana-ip is absent", false},
		"another writer changed the filter": {func(_ *testing.T, m *monitoring) {
			m.race = func() { m.selectors, m.version = []string{"racing"}, m.version+1 }
		}, "setup-monitoring.sh", "the object has been modified", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMonitoring(t)
			for _, kind := range []string{"GRAFANA_ADMIN_PASSWORD", "GRAFANA_IAP_CLIENT_ID", "GRAFANA_IAP_CLIENT_SECRET"} {
				m.manager.secrets[m.secret(kind)] = []secretVersion{{"ENABLED", "stored"}}
			}
			tc.arrange(t, m)
			m.run(t, tc.script).Refused(t, tc.reason)
			if m.installed != tc.upgrade || m.race != nil && !slices.Equal(m.selectors, []string{"racing"}) {
				t.Errorf("installed %v, collects %q", m.installed, m.selectors)
			}
		})
	}
}

func TestMonitoringVerification(t *testing.T) {
	t.Parallel()
	alerts := func(m *monitoring, name string) []any {
		return m.rules[name]["spec"].(object)["groups"].([]any)[0].(object)["rules"].([]any)
	}
	for name, tc := range map[string]struct {
		arrange func(*monitoring)
		reasons []string
	}{
		"not installed":           {func(m *monitoring) { m.installed = false }, []string{"release: not found"}},
		"Grafana unhealthy":       {func(m *monitoring) { m.health = `{"database":"failing"}` }, []string{"Grafana health verification failed"}},
		"Grafana unreachable":     {func(m *monitoring) { m.health = "" }, []string{"Could not query Grafana health"}},
		"unowned rules":           {func(m *monitoring) { m.unowned = "extra-alerts" }, []string{"Unowned first-party monitoring resource: clusterrules/extra-alerts"}},
		"unowned dashboard":       {func(m *monitoring) { m.unowned = "grafana-dash-retired" }, []string{"configmap/grafana-dash-retired"}},
		"no scrape access":        {func(m *monitoring) { m.absent = "allow-gateway-edge-monitoring-scrape" }, []string{"NotFound"}},
		"no monitor":              {func(m *monitoring) { m.provisioning, m.absent = "", "provisioning-service" }, []string{"NotFound"}},
		"monitor selects nothing": {func(m *monitoring) { m.provisioning = "provisioning" }, []string{"selects app=provisioning-service but the deployment's pods are app=provisioning"}},
		"no targets":              {func(m *monitoring) { m.up = nil }, []string{"no scraped targets"}},
		"a target down":           {func(m *monitoring) { m.up = []string{"1", "0"} }, []string{"scrape is failing for provisioning-service-1"}},
		"rules drifted": {func(m *monitoring) {
			alerts(m, "base-alerts")[0].(object)["for"] = "10m"
			alerts(m, "base-alerts")[1].(object)["alert"] = "Retired"
			delete(m.rules, "extra-alerts")
		}, []string{"GatewayDown differs from the checkout", "KeyHeldElsewhere is not deployed", "Retired is deployed but not in the checkout", "clusterrules/extra-alerts is not deployed", "scripts/setup-monitoring.sh"}},
		"backend unhealthy":  {func(m *monitoring) { m.backends = `{"k8s1-grafana":"UNHEALTHY"}` }, []string{"exactly one healthy GKE backend"}},
		"several backends":   {func(m *monitoring) { m.backends = `{"k8s1-grafana":"HEALTHY","other":"HEALTHY"}` }, []string{"exactly one healthy GKE backend"}},
		"IAP off":            {func(m *monitoring) { m.iap = `{"iap":{"enabled":false}}` }, []string{"IAP is not enabled"}},
		"another principal":  {func(m *monitoring) { m.principal = "user:someone@example.test" }, []string{"missing roles/iap.httpsResourceAccessor"}},
		"open to everyone":   {func(m *monitoring) { m.probe = "200 " }, []string{"did not enforce the Google IAP login redirect"}},
		"another login page": {func(m *monitoring) { m.probe = "302 https://" + grafanaDomain + "/login" }, []string{"did not enforce the Google IAP login redirect"}},
		"selector missing":   {func(m *monitoring) { m.selectors = []string{`{job="platform"}`} }, []string{`collection filter is missing {job="product"}`}},
		"healthy":            {func(*monitoring) {}, nil},
		"no provisioning":    {func(m *monitoring) { m.provisioning, m.up = "", nil }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMonitoring(t)
			m.installed, m.selectors = true, []string{`{job="product"}`, `{job="another-target"}`, `{job="platform"}`}
			tc.arrange(m)
			result := m.run(t, "verify-monitoring.sh", "--iap")
			if tc.reasons == nil {
				result.Succeeded(t)
				return
			}
			result.Refused(t, tc.reasons...)
			if strings.Contains(result.Stdout, "are healthy") {
				t.Error("reported a healthy release")
			}
		})
	}
}

func TestMonitoringSecrets(t *testing.T) {
	t.Parallel()
	stored := func(m *monitoring, kind, value string) {
		m.manager.secrets[m.secret(kind)] = []secretVersion{{"ENABLED", value}}
	}
	for name, tc := range map[string]struct {
		args    string
		arrange func(*monitoring)
		want    string
		reason  string
	}{
		"stored":    {arrange: func(m *monitoring) { stored(m, "GRAFANA_ADMIN_PASSWORD", "stored") }, want: "stored"},
		"no mode":   {reason: "rerun with --adopt-existing-secret or --bootstrap-secret"},
		"two modes": {args: "--bootstrap-secret --adopt-existing-secret", reason: "Choose only one"},
		"adopted": {args: "--adopt-existing-secret", arrange: func(m *monitoring) {
			m.cluster.secrets["grafana-admin"] = map[string]string{"admin-password": "current"}
			m.cluster.secrets["grafana"] = map[string]string{"admin-password": "legacy"}
		}, want: "current"},
		"adopted from the chart": {args: "--adopt-existing-secret", arrange: func(m *monitoring) { m.cluster.secrets["grafana"] = map[string]string{"admin-password": "legacy"} }, want: "legacy"},
		"adopts an empty value":  {args: "--adopt-existing-secret", arrange: func(m *monitoring) { m.cluster.secrets["grafana"] = map[string]string{} }, reason: "Cannot adopt missing monitoring/grafana admin-password"},
		"nothing to adopt":       {args: "--adopt-existing-secret", reason: "Cannot adopt missing monitoring/grafana admin-password"},
		"current one unreadable": {args: "--adopt-existing-secret", arrange: func(m *monitoring) {
			m.cluster.sealed = "cluster grafana-admin"
			m.cluster.secrets["grafana"] = map[string]string{"admin-password": "legacy"}
		}, reason: "Could not read"},
		"state unreadable": {args: "--bootstrap-secret", arrange: func(m *monitoring) { m.manager.fail = "secrets list" }, reason: "Could not establish Secret Manager state"},
		"half an IAP client": {args: "--iap --adopt-existing-iap-secret", arrange: func(m *monitoring) {
			stored(m, "GRAFANA_ADMIN_PASSWORD", "stored")
			stored(m, "GRAFANA_IAP_CLIENT_ID", "client")
		}, want: "stored", reason: "IAP credentials are incomplete"},
		"no IAP client": {args: "--iap", arrange: func(m *monitoring) { stored(m, "GRAFANA_ADMIN_PASSWORD", "stored") }, want: "stored", reason: "IAP credentials are incomplete"},
		"adopted IAP client": {args: "--iap --adopt-existing-iap-secret", arrange: func(m *monitoring) {
			stored(m, "GRAFANA_ADMIN_PASSWORD", "stored")
			m.cluster.secrets["grafana-iap-oauth"] = map[string]string{"client_id": "client", "client_secret": "client value"}
		}, want: "stored"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMonitoring(t)
			if tc.arrange != nil {
				tc.arrange(m)
			}
			before := m.cluster.snapshot()
			result := m.run(t, "setup-monitoring-secrets.sh", strings.Fields(tc.args)...)
			if tc.reason == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			if tc.want == "" {
				if !reflect.DeepEqual(m.cluster.secrets, before) || len(m.manager.secrets) != 0 {
					t.Errorf("stored %v and %v before it refused", m.cluster.secrets, m.manager.secrets)
				}
				return
			}
			if got := m.cluster.secrets["grafana-admin"]; got["admin-password"] != tc.want || got["admin-user"] != "admin" || m.manager.latest(m.secret("GRAFANA_ADMIN_PASSWORD")) != tc.want {
				t.Errorf("the namespace holds %v and Secret Manager %v, want %s", got, m.manager.secrets, tc.want)
			}
			if name == "adopted IAP client" && (m.manager.latest(m.secret("GRAFANA_IAP_CLIENT_ID")) != "client" || m.manager.latest(m.secret("GRAFANA_IAP_CLIENT_SECRET")) != "client value") {
				t.Errorf("adopted %v", m.manager.secrets)
			}
		})
	}
}

// The library wraps gcloud in a function, and a caller may export one. Neither stands in for the command.
func TestMonitoringNeedsTheRealGcloud(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	for _, tool := range []string{"bash", "node", "openssl", "go", "dirname", "cat", "mktemp", "rm", "sed", "tr", "env", "uname", "grep", "head", "date", "id", "sh", "basename", "rmdir", "mkdir", "mv", "cp", "awk", "sleep", "readlink", "stat", "cksum", "shasum", "cut", "sort", "find", "wc", "chmod", "ln", "tail", "git"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	root := checkout(t, map[string]string{"deployment-targets.json": string(targets)})
	for _, script := range []string{"setup-monitoring.sh", "setup-monitoring-iap.sh", "setup-monitoring-secrets.sh", "verify-monitoring.sh"} {
		scripttest.Script{Path: filepath.Join(root, "scripts", script), Args: []string{"--target=test-west"},
			Env:   map[string]string{"PATH": bin, "OCTOGEE_DEPLOYMENT_TARGETS": filepath.Join(root, "deployment-targets.json"), "BASH_FUNC_gcloud%%": "() { return 0; }"},
			Tools: tools{"go": targettest.Go(t), "kubectl": func(call) reply { return reply{} }, "helm": func(call) reply { return reply{} }, "curl": func(call) reply { return reply{} }}}.Run(t).
			Refused(t, "gcloud is required").Never(t, "kubectl")
	}
}
