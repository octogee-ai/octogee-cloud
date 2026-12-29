package charts

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	clusterState = "gmp-kube-state-metrics"
	// The product that installs the platform adds the selectors for its own jobs.
	productJob = "octogee-product-controller"
)

var (
	monitoringChart = filepath.Join(charttest.Root(), "charts/monitoring")
	series          = regexp.MustCompile(`\b([a-zA-Z_:][\w:]*)(?:\{([^}]*)\})?`)
	jobSelector     = regexp.MustCompile(`\bjob(=~?)"([^"]*)"`)
	metricSelector  = regexp.MustCompile(`__name__=~"([^"]*)"`)
	namespaces      = regexp.MustCompile(`\bnamespace(=~?)"([^"]*)"`)
	dashboardLink   = regexp.MustCompile(`^/d/([^/?]+)`)
)

func monitoring(sets ...set) charttest.Render {
	return charttest.Render{Chart: monitoringChart, Release: "grafana", Namespace: "monitoring", Set: merge(sets...)}
}

func alerts(t *testing.T, objects charttest.Objects) map[string]charttest.Object {
	t.Helper()
	found := map[string]charttest.Object{}
	for _, rules := range objects.Kind("ClusterRules") {
		for _, group := range charttest.List(rules, "spec.groups") {
			for _, rule := range charttest.List(group, "rules") {
				name := charttest.Text(rule, "alert")
				if found[name] != nil {
					t.Errorf("two alerts are named %s", name)
				}
				found[name] = rule
			}
		}
	}
	return found
}

type panel struct {
	Title   string
	Targets []struct{ Expr string }
	Panels  []panel
	Field   struct {
		Defaults struct{ Links []struct{ URL string } }
	} `json:"fieldConfig"`
}

type dashboard struct {
	UID    string
	Panels []panel
}

func (d dashboard) all() []panel {
	panels := slices.Clone(d.Panels)
	for _, row := range d.Panels {
		panels = append(panels, row.Panels...)
	}
	return panels
}

func dashboards(t *testing.T, objects charttest.Objects) map[string]dashboard {
	t.Helper()
	found := map[string]dashboard{}
	for _, config := range objects.Kind("ConfigMap") {
		if charttest.Text(config, "metadata.labels.grafana_dashboard") != "1" {
			continue
		}
		data, _ := charttest.At(config, "data").(map[string]any)
		for file, content := range data {
			var parsed dashboard
			if err := json.Unmarshal([]byte(content.(string)), &parsed); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			found[file] = parsed
		}
	}
	return found
}

func TestAlertsReachAnOperatorAndWatchEveryEnvironment(t *testing.T) {
	t.Parallel()
	rules := alerts(t, monitoring(set{"environmentNamespaces": "{prod-ns,test-ns}"}).Objects(t))
	if len(rules) < 30 {
		t.Errorf("only %d alerts rendered", len(rules))
	}
	for name, rule := range rules {
		if severity := charttest.Text(rule, "labels.severity"); severity != "critical" && severity != "warning" {
			t.Errorf("%s has severity %q, which no notification policy selects", name, severity)
		}
		if charttest.Text(rule, "annotations.summary") == "" || charttest.Text(rule, "annotations.description") == "" {
			t.Errorf("%s does not say what is wrong", name)
		}
		for _, selector := range series.FindAllStringSubmatch(charttest.Text(rule, "expr"), -1) {
			metric, labels := selector[1], selector[2]
			watchGateways := strings.HasPrefix(metric, "kube_pod_") && name != "MattermostPodNotReady" ||
				strings.HasPrefix(metric, "octogee_runner_") || strings.HasPrefix(metric, "kubelet_volume_") ||
				metric == "container_cpu_usage_seconds_total" || strings.Contains(labels, `job="octogee-gateway"`)
			selected := namespaces.FindStringSubmatch(labels)
			if selected == nil {
				if watchGateways {
					t.Errorf("%s leaves %s unscoped", name, metric)
				}
				continue
			}
			match := regexp.MustCompile("^(?:" + selected[2] + ")$").MatchString
			for _, ns := range []string{"prod-ns", "test-ns"} {
				if selected[1] != "=~" || !match(ns) || match(ns+"-gateways") != watchGateways || match(ns+"-other") || match("other-gateways") {
					t.Errorf("%s: %s watches namespace%s%q", name, metric, selected[1], selected[2])
				}
			}
		}
	}
	for name, severity := range map[string]string{
		"GatewayDesiredRunningUnavailable": "critical", "GatewayInitialProvisioningStalled": "critical", "GatewayConvergenceFailed": "warning",
		"GlmControllerReconcileStalled": "critical", "FleetOperationStalled": "critical", "AccountClosingOverdue": "critical", "ErasedAccountAgentInDoubt": "warning",
		"LlmBrokerDown": "critical", "LlmBrokerMeteringErrors": "critical", "LlmBrokerHighErrorRate": "warning",
		"FirestoreReadRateHigh": "critical", "FirestoreWriteRateHigh": "warning", "GatewayHighCpuUsage": "warning",
	} {
		if rules[name] == nil || charttest.Text(rules[name], "labels.severity") != severity {
			t.Errorf("%s is not a %s alert", name, severity)
		}
	}
	monitoring(set{"environmentNamespaces": "null"}).Refused(t, "environmentNamespaces must list every environment namespace")
}

func TestOneFaultRaisesOneAlert(t *testing.T) {
	t.Parallel()
	rules := alerts(t, monitoring().Objects(t))
	for _, pair := range []struct{ metric, label, first, second string }{
		{"glm_operation_stalled", "state", "FleetOperationStalled", "AccountClosingOverdue"},
		{"provisioning_git_keys", "reason", "ProvisioningGitKeyNotOnHost", "ProvisioningGitKeyHeldElsewhere"},
	} {
		value := regexp.MustCompile(pair.metric + `\{[^}]*\b` + pair.label + `=~?"([^"]+)"`)
		first, second := value.FindStringSubmatch(charttest.Text(rules[pair.first], "expr")), value.FindStringSubmatch(charttest.Text(rules[pair.second], "expr"))
		if first == nil || second == nil {
			t.Errorf("%s and %s do not split %s by %s", pair.first, pair.second, pair.metric, pair.label)
			continue
		}
		for _, name := range strings.Split(first[1], "|") {
			if slices.Contains(strings.Split(second[1], "|"), name) {
				t.Errorf("%s and %s both fire for %s", pair.first, pair.second, name)
			}
		}
	}
	unavailable, provisioning := `(glm_gateway_desired_running_unavailable{namespace=~"octogee"} == 1)`, `(glm_gateway_initial_provisioning{namespace=~"octogee"} == 1)`
	for name, want := range map[string]string{
		"GatewayDesiredRunningUnavailable":  unavailable + " unless " + provisioning,
		"GatewayInitialProvisioningStalled": unavailable + " and " + provisioning,
	} {
		if got := charttest.Text(rules[name], "expr"); got != want {
			t.Errorf("%s = %s\nwant %s", name, got, want)
		}
	}
}

type collection struct {
	jobs    []string
	metrics []*regexp.Regexp
	state   *regexp.Regexp
	watched []string
}

func collected(t *testing.T, objects charttest.Objects) collection {
	t.Helper()
	printed := nodetest.Tool(t, "scripts/lib/monitoring-collection-filter.mjs", scripttest.Script{Args: []string{monitoringChart}}).Succeeded(t).Stdout
	config := nodetest.Decode[struct {
		Collection struct {
			Filter struct{ MatchOneOf []string }
		}
	}](t, printed)
	var found collection
	for _, selector := range config.Collection.Filter.MatchOneOf {
		if name := metricSelector.FindStringSubmatch(selector); name != nil {
			found.metrics = append(found.metrics, regexp.MustCompile("^(?:"+name[1]+")$"))
		} else if job := jobSelector.FindStringSubmatch(selector); job != nil {
			found.jobs = append(found.jobs, job[2])
		}
	}
	monitor := objects.Get(t, "ClusterPodMonitoring", clusterState)
	found.state = regexp.MustCompile("^(?:" + charttest.Text(monitor, "spec.endpoints.0.metricRelabeling.0.regex") + ")$")
	args, _ := charttest.At(charttest.Container(t, objects.Get(t, "Deployment", clusterState), "kube-state-metrics"), "args").([]any)
	for _, arg := range args {
		if resources, ok := strings.CutPrefix(arg.(string), "--resources="); ok {
			found.watched = strings.Split(resources, ",")
		}
	}
	return found
}

// missing explains why a query would find no data, or returns "".
func (c collection) missing(metric, labels string) string {
	job := jobSelector.FindStringSubmatch(labels)
	switch {
	case strings.HasPrefix(metric, "kube_"):
		if !c.state.MatchString(metric) {
			return "the monitor drops it"
		}
		if !slices.ContainsFunc(c.watched, func(resource string) bool {
			return strings.HasPrefix(metric, "kube_"+strings.TrimSuffix(resource, "s")+"_")
		}) {
			return "kube-state-metrics does not watch its resource"
		}
		if job == nil || job[1] != "=" || job[2] != clusterState {
			return "it also reads the cluster's own copy"
		}
	case strings.HasPrefix(metric, "container_"), strings.HasPrefix(metric, "kubelet_volume_"):
		if !slices.ContainsFunc(c.metrics, func(kept *regexp.Regexp) bool { return kept.MatchString(metric) }) {
			return "the collection filter drops it"
		}
	case job != nil && !strings.Contains(job[2], "$"):
		for _, name := range strings.Split(job[2], "|") {
			if name = strings.TrimSuffix(name, ".*"); name != productJob && !slices.Contains(c.jobs, name) {
				return "no selector collects job " + name
			}
		}
	}
	return ""
}

func TestAlertsAndDashboardsQueryCollectedSeries(t *testing.T) {
	t.Parallel()
	objects := monitoring().Objects(t)
	collection := collected(t, objects)
	for _, monitor := range append(objects.Kind("ClusterPodMonitoring"), objects.Kind("PodMonitoring")...) {
		if !slices.Contains(collection.jobs, monitor.Name()) {
			t.Errorf("the collection filter drops everything %s scrapes", monitor.Name())
		}
	}
	queries := map[string]string{}
	for name, rule := range alerts(t, objects) {
		queries[name] = charttest.Text(rule, "expr")
	}
	for file, dashboard := range dashboards(t, objects) {
		for _, panel := range dashboard.all() {
			for _, target := range panel.Targets {
				queries[file+" "+panel.Title] += "\n" + target.Expr
			}
		}
	}
	if len(queries) < 100 {
		t.Errorf("only %d alerts and panels query anything", len(queries))
	}
	quoted := regexp.MustCompile(`"[^"]*"`)
	for name, query := range queries {
		for _, found := range series.FindAllStringSubmatchIndex(query, -1) {
			metric, labels := query[found[2]:found[3]], ""
			if found[4] >= 0 {
				labels = query[found[4]:found[5]]
			} else if slices.ContainsFunc(quoted.FindAllStringIndex(query, -1), func(text []int) bool { return text[0] < found[0] && found[1] < text[1] }) {
				continue
			}
			if reason := collection.missing(metric, labels); reason != "" {
				t.Errorf("%s reads %s{%s}, but %s", name, metric, labels, reason)
			}
		}
	}
}

func TestClusterStateReaderIsReadOnlyAndOptional(t *testing.T) {
	t.Parallel()
	objects := monitoring().Objects(t)
	watched := collected(t, objects).watched
	var granted []string
	for _, rule := range charttest.List(objects.Get(t, "ClusterRole", clusterState), "rules") {
		charttest.Equal(t, "verbs", charttest.At(rule, "verbs"), "[list, watch]")
		for _, resource := range charttest.At(rule, "resources").([]any) {
			granted = append(granted, resource.(string))
		}
	}
	slices.Sort(granted)
	if slices.Sort(watched); !slices.Equal(granted, watched) {
		t.Errorf("may read %v but watches %v", granted, watched)
	}
	for _, object := range monitoring(set{"gmp.kubeStateMetrics.enabled": "false"}).Objects(t) {
		if object.Name() == clusterState {
			t.Errorf("a disabled %s still renders a %s", clusterState, object.Kind())
		}
	}
}

func TestScrapeInterval(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		values set
		want   string
	}{"default": {nil, "60s"}, "tuned": {set{"gmp.scrapeInterval": "30s"}, "30s"}} {
		for _, monitor := range monitoring(test.values).Objects(t).Kind("ClusterPodMonitoring") {
			want := test.want
			if monitor.Name() == "gitea" {
				want = "60s"
			}
			if got := charttest.Text(monitor, "spec.endpoints.0.interval"); got != want {
				t.Errorf("%s: %s is scraped every %s, want %s", name, monitor.Name(), got, want)
			}
		}
	}
}

func TestMonitoringMayReachGatewayEdgeMetricsOnly(t *testing.T) {
	t.Parallel()
	policies := monitoring(set{"monitoredNamespaces": "{octogee-local}"}).Objects(t).Kind("NetworkPolicy")
	if len(policies) != 1 || charttest.Text(policies[0], "metadata.namespace") != "octogee-local" {
		t.Fatalf("policies = %v", policies)
	}
	charttest.Equal(t, "policy", charttest.At(policies[0], "spec"), `{podSelector: {matchLabels: {app: octogee-gateway}}, policyTypes: [Ingress],
		ingress: [{from: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: gke-gmp-system}}}], ports: [{port: 3001, protocol: TCP}]}]}`)
	workload := deployment(t, gateway(), gatewayName)
	charttest.Equal(t, "gateway label", charttest.At(workload, "spec.template.metadata.labels.app"), "octogee-gateway")
	if edge := charttest.Container(t, workload, "gateway-edge"); charttest.Text(edge, "ports.0.containerPort") != "3001" {
		t.Errorf("the edge listens on %v", charttest.At(edge, "ports"))
	}
}

func TestGrafanaRunsWithoutRootOrClusterAccess(t *testing.T) {
	t.Parallel()
	objects := monitoring().Objects(t)
	grafana := objects.Get(t, "Deployment", "grafana")
	spec := charttest.PodSpec(grafana)
	if charttest.At(spec, "securityContext.runAsNonRoot") != true || len(charttest.List(spec, "initContainers")) != 0 {
		t.Errorf("Grafana needs root to start:\n%v", spec)
	}
	for _, container := range charttest.Containers(grafana) {
		charttest.Equal(t, "privileges", charttest.At(container, "securityContext.allowPrivilegeEscalation"), "false")
		charttest.Equal(t, "capabilities", charttest.At(container, "securityContext.capabilities"), "{drop: [ALL]}")
	}
	server := charttest.Container(t, grafana, "grafana")
	charttest.Equal(t, "root file system", charttest.At(server, "securityContext.readOnlyRootFilesystem"), "true")
	writable := map[string]string{}
	for _, mount := range charttest.List(server, "volumeMounts") {
		volume := charttest.Named(t, charttest.List(spec, "volumes"), charttest.Text(mount, "name"))
		if charttest.At(volume, "emptyDir") != nil || charttest.At(volume, "persistentVolumeClaim") != nil {
			writable[charttest.Text(mount, "mountPath")] = charttest.Text(volume, "persistentVolumeClaim.claimName")
		}
	}
	if claim, ok := writable["/tmp"]; !ok || claim != "" {
		t.Error("Grafana has no scratch directory")
	}
	if objects.Find("PersistentVolumeClaim", writable["/var/lib/grafana"]) == nil {
		t.Error("Grafana loses its data with the pod")
	}
	charttest.WantEnv(t, "grafana", server, map[string]string{"GF_SECURITY_ADMIN_USER": "secret:grafana-admin/admin-user", "GF_SECURITY_ADMIN_PASSWORD": "secret:grafana-admin/admin-password"})

	account := charttest.Text(spec, "serviceAccountName")
	for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
		for _, binding := range objects.Kind(kind) {
			if charttest.Text(binding, "subjects.0.name") != account {
				continue
			}
			if kind == "ClusterRoleBinding" {
				t.Errorf("Grafana holds the cluster role %s", charttest.Text(binding, "roleRef.name"))
				continue
			}
			role := objects.Get(t, "Role", charttest.Text(binding, "roleRef.name"))
			charttest.Equal(t, "role", charttest.At(role, "rules"), `[{apiGroups: [""], resources: [configmaps], verbs: [get, watch, list]}]`)
		}
	}
}

func TestMonitoringRunsOnPrivateNodes(t *testing.T) {
	t.Parallel()
	for _, workload := range monitoring().Objects(t).Kind("Deployment") {
		charttest.Equal(t, workload.Name(), charttest.At(charttest.PodSpec(workload), "nodeSelector"), `{kubernetes.io/os: linux, cloud.google.com/private-node: "true"}`)
	}
}

func TestGrafanaOpensOnAnOverviewWhoseLinksWork(t *testing.T) {
	t.Parallel()
	objects := monitoring().Objects(t)
	spec := charttest.PodSpec(objects.Get(t, "Deployment", "grafana"))
	ini := charttest.Text(objects.Get(t, "ConfigMap", "grafana"), "data[grafana.ini]")
	home := regexp.MustCompile(`(?m)^default_home_dashboard_path = (.+)$`).FindStringSubmatch(ini)
	if home == nil {
		t.Fatal("Grafana has no home dashboard")
	}
	opened := ""
	for _, mount := range charttest.List(charttest.Named(t, charttest.List(spec, "containers"), "grafana"), "volumeMounts") {
		if charttest.Text(mount, "mountPath") == home[1] {
			volume := charttest.Named(t, charttest.List(spec, "volumes"), charttest.Text(mount, "name"))
			opened = charttest.Text(mount, "subPath")
			if charttest.At(objects.Get(t, "ConfigMap", charttest.Text(volume, "configMap.name")), "data["+opened+"]") == nil {
				t.Errorf("the home dashboard mounts a missing file %s", opened)
			}
		}
	}
	all := dashboards(t, objects)
	uids := map[string]string{}
	for file, dashboard := range all {
		if other := uids[dashboard.UID]; other != "" || dashboard.UID == "" {
			t.Errorf("%s and %s share the id %q", file, other, dashboard.UID)
		}
		uids[dashboard.UID] = file
	}
	links := 0
	for _, panel := range all[opened].all() {
		for _, link := range panel.Field.Defaults.Links {
			links++
			if target := dashboardLink.FindStringSubmatch(link.URL); target != nil && uids[target[1]] == "" {
				t.Errorf("%s links to the missing dashboard %s", panel.Title, target[1])
			}
			for _, kept := range []string{"var-namespace=${namespace}", "from=${__from}", "to=${__to}"} {
				if !strings.Contains(link.URL, kept) {
					t.Errorf("%s loses %s when opened", panel.Title, kept)
				}
			}
		}
	}
	if links < 10 {
		t.Errorf("the home dashboard %q has only %d links", opened, links)
	}
}

func TestGrafanaIsPublishedOnlyBehindIAP(t *testing.T) {
	t.Parallel()
	backend := []string{"BackendConfig/grafana-iap", "Service/grafana-nodeport"}
	entrance := []string{"ManagedCertificate/grafana-cert", "FrontendConfig/grafana-https-redirect", "Ingress/grafana"}
	iap := set{"iap.enabled": "true", "iap.domain": "grafana.example.com"}
	for name, test := range map[string]struct {
		values          set
		present, absent []string
	}{
		"private":     {nil, nil, append(slices.Clone(backend), entrance...)},
		"standalone":  {iap, append(slices.Clone(backend), entrance...), nil},
		"shared edge": {merge(iap, set{"iap.ingress.enabled": "false"}), backend, entrance},
	} {
		objects := monitoring(test.values).Objects(t)
		has := func(resource string) bool {
			kind, object, _ := strings.Cut(resource, "/")
			return objects.Find(kind, object) != nil
		}
		for _, resource := range test.present {
			if !has(resource) {
				t.Errorf("%s: no %s", name, resource)
			}
		}
		for _, resource := range test.absent {
			if has(resource) {
				t.Errorf("%s: renders %s", name, resource)
			}
		}
		if len(test.present) == 0 {
			continue
		}
		service := objects.Get(t, "Service", "grafana-nodeport")
		config := objects.Get(t, "BackendConfig", "grafana-iap")
		charttest.Equal(t, name+" sign-in", charttest.At(config, "spec.iap.enabled"), "true")
		if !strings.Contains(charttest.Text(service, "metadata.annotations[cloud.google.com/backend-config]"), `"grafana-iap"`) {
			t.Errorf("%s: the service does not use the sign-in configuration", name)
		}
	}
}
