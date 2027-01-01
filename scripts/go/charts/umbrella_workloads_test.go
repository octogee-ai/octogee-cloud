package charts

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

var everything = merge(vms, provisioning, npmCache, cloudSQL, edgeIngress, set{
	"global.ingressClassName":                 "gce",
	"global.platformState.expirySweepEnabled": "true",
	"builderBalloon.replicas":                 "1",
})

func ownWorkload(name string) bool { return !strings.Contains(name, "gitea") && name != "mattermost" }

func TestPlatformWorkloadsRunRestricted(t *testing.T) {
	t.Parallel()
	seen := 0
	for _, workload := range umbrella(everything).Objects(t) {
		spec := charttest.PodSpec(workload)
		if spec == nil || !ownWorkload(workload.Name()) {
			continue
		}
		seen++
		if charttest.At(spec, "hostNetwork") == true || charttest.At(spec, "hostPID") == true {
			t.Errorf("%s shares a host namespace", workload.Name())
		}
		for _, container := range charttest.Containers(workload) {
			label := workload.Kind() + "/" + workload.Name() + "/" + charttest.Text(container, "name")
			if got := charttest.At(container, "securityContext.allowPrivilegeEscalation"); got != false {
				t.Errorf("%s allowPrivilegeEscalation = %v", label, got)
			}
			charttest.Equal(t, label+" dropped capabilities", charttest.At(container, "securityContext.capabilities.drop"), "[ALL]")
			nonRoot := charttest.At(container, "securityContext.runAsNonRoot")
			if nonRoot == nil {
				nonRoot = charttest.At(spec, "securityContext.runAsNonRoot")
			}
			if nonRoot != true {
				t.Errorf("%s may run as root", label)
			}
			for _, entry := range charttest.List(container, "env") {
				if charttest.Text(entry, "name") == "" || charttest.At(entry, "value") != nil && charttest.At(entry, "valueFrom") != nil {
					t.Errorf("%s has an env entry Kubernetes rejects: %v", label, entry)
				}
			}
		}
	}
	if seen < 12 {
		t.Fatalf("checked %d workloads, want every platform workload", seen)
	}
}

func TestServersHaveReadOnlyRootsAndScratch(t *testing.T) {
	t.Parallel()
	objects := umbrella(everything).Objects(t)
	for _, name := range []string{"octogee-api", "llm-broker", "glm-controller", "gateway-router"} {
		workload := objects.Get(t, "Deployment", name)
		container := mainContainer(t, workload)
		if charttest.At(container, "securityContext.readOnlyRootFilesystem") != true {
			t.Errorf("%s has a writable root filesystem", name)
		}
		charttest.Includes(t, name+" mounts", charttest.At(container, "volumeMounts"), "{name: tmp, mountPath: /tmp}")
		charttest.Includes(t, name+" volumes", charttest.At(charttest.PodSpec(workload), "volumes"), "{name: tmp, emptyDir: {}}")
	}
}

func TestReplicasDrainAndDisruptionBudgets(t *testing.T) {
	t.Parallel()
	installed := merge(vms, provisioning, cloudSQL)
	workloads := []struct {
		name, replicas, autoscaling string
		minGraceSeconds             int
		counts                      [4]int // differs from every other workload's, so that a count read from another workload shows
	}{
		{"octogee-api", "octogee-api.replicas", "octogee-api.autoscaling", 45, [4]int{0, 1, 2, 3}},
		{"gateway-router", "gateway-edge.router.replicas", "gateway-edge.router.autoscaling", 45, [4]int{1, 2, 3, 0}},
		{"llm-broker", "llmBroker.replicas", "llmBroker.autoscaling", 60, [4]int{2, 3, 0, 1}},
		{"octogee-vm-bridge", "vmBridge.replicas", "vmBridge.autoscaling", 45, [4]int{3, 0, 1, 2}},
		{"glm-controller", "glm-controller.replicaCount", "", 30, [4]int{0, 2, 1, 3}},
		{"mattermost-callback-router", "mattermostCallbackRouter.replicas", "", 0, [4]int{1, 3, 2, 0}},
		{"provisioning-service", "provisioningService.replicas", "", 0, [4]int{2, 0, 3, 1}},
		{"cloud-sql-proxy", "cloud-sql-proxy.replicas", "", 0, [4]int{3, 1, 0, 2}},
	}
	var counted [4]charttest.Render
	for i := range counted {
		replicas := set{}
		for _, workload := range workloads {
			replicas[workload.replicas] = strconv.Itoa(workload.counts[i])
		}
		counted[i] = umbrella(installed, replicas)
	}
	for _, workload := range workloads {
		t.Run(workload.name, func(t *testing.T) {
			t.Parallel()
			for at, replicas := range workload.counts {
				objects := counted[at].Objects(t)
				running := objects.Get(t, "Deployment", workload.name)
				if got := charttest.At(running, "spec.replicas"); got != replicas {
					t.Errorf("replicas = %v, want %d", got, replicas)
				}
				budget := objects.Find("PodDisruptionBudget", workload.name)
				if replicas < 2 {
					if budget != nil {
						t.Errorf("%d replicas have a disruption budget that would block every drain", replicas)
					}
					continue
				}
				if got := charttest.At(budget, "spec.minAvailable"); got != 1 {
					t.Errorf("%d replicas: minAvailable = %v, want 1", replicas, got)
				}
				charttest.Includes(t, "budget selector", []any{charttest.At(budget, "spec.selector")}, "matchLabels: "+flow(charttest.At(running, "spec.selector.matchLabels")))
			}
			defaults := umbrella(installed).Objects(t)
			spec := charttest.PodSpec(defaults.Get(t, "Deployment", workload.name))
			if grace, _ := charttest.At(spec, "terminationGracePeriodSeconds").(int); grace < workload.minGraceSeconds {
				t.Errorf("terminationGracePeriodSeconds = %d, want at least %d", grace, workload.minGraceSeconds)
			}
			if workload.minGraceSeconds > 0 {
				charttest.Equal(t, "zone spread", charttest.At(spec, "topologySpreadConstraints"),
					"[{maxSkew: 1, topologyKey: topology.kubernetes.io/zone, whenUnsatisfiable: ScheduleAnyway, labelSelector: {matchLabels: {app: "+workload.name+"}}}]")
			}
			if workload.autoscaling == "" {
				return
			}
			if defaults.Find("HorizontalPodAutoscaler", workload.name) != nil {
				t.Error("autoscaling is on by default")
			}
			scaled := umbrella(installed, set{workload.autoscaling + ".enabled": "true", workload.autoscaling + ".minReplicas": "3", workload.autoscaling + ".maxReplicas": "7"}).Objects(t)
			scaler := scaled.Get(t, "HorizontalPodAutoscaler", workload.name)
			charttest.Equal(t, "scale target", charttest.At(scaler, "spec.scaleTargetRef"), "{apiVersion: apps/v1, kind: Deployment, name: "+workload.name+"}")
			if charttest.At(scaler, "spec.minReplicas") != 3 || charttest.At(scaler, "spec.maxReplicas") != 7 {
				t.Errorf("autoscaler bounds = %v", charttest.At(scaler, "spec"))
			}
			if got := charttest.At(scaled.Get(t, "Deployment", workload.name), "spec.replicas"); got != nil {
				t.Errorf("replicas = %v would undo the autoscaler on every upgrade", got)
			}
			if scaled.Find("PodDisruptionBudget", workload.name) == nil {
				t.Error("autoscaled workload has no disruption budget")
			}
			for _, other := range workloads {
				if other.name != workload.name && (scaled.Find("HorizontalPodAutoscaler", other.name) != nil || charttest.At(scaled.Get(t, "Deployment", other.name), "spec.replicas") == nil) {
					t.Errorf("autoscaling %s also changes %s", workload.name, other.name)
				}
			}
		})
	}
	bridge := umbrella(vms).Objects(t).Get(t, "Deployment", "octogee-vm-bridge")
	charttest.Equal(t, "VM bridge strategy", charttest.At(bridge, "spec.strategy"), "{type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}")
	if charttest.At(mainContainer(t, bridge), "lifecycle.preStop") == nil {
		t.Error("the VM bridge stops without draining tunnels")
	}
}

func flow(value any) string {
	var fields []string
	for key, item := range value.(map[string]any) {
		fields = append(fields, strconv.Quote(key)+": "+strconv.Quote(item.(string)))
	}
	return "{" + strings.Join(fields, ", ") + "}"
}

func TestCloudSQLProxyAvailability(t *testing.T) {
	t.Parallel()
	umbrella(cloudSQL, set{"cloud-sql-proxy.minAvailable": "2"}).Refused(t, "minAvailable (2) must be less than cloud-sql-proxy.replicas (2)")
	relaxed := umbrella(cloudSQL, set{"cloud-sql-proxy.minAvailable": "0"}).Objects(t).Get(t, "PodDisruptionBudget", "cloud-sql-proxy")
	charttest.Equal(t, "budget", charttest.At(relaxed, "spec.minAvailable"), "0")
	charttest.Equal(t, "eviction policy", charttest.At(relaxed, "spec.unhealthyPodEvictionPolicy"), "AlwaysAllow")

	flags := func(container charttest.Object) string {
		return " " + strings.Join(strings.Fields(strings.Trim(charttest.Text(container, "args"), "[]")), " ") + " "
	}
	nulls := `
octogee-api: {cloudSqlProxySidecar: {enabled: true, connectionName: "example:us-central1:platform-db", usePrivateIp: null, autoIamAuthn: null}}
cloud-sql-proxy: {enabled: true, connectionName: "example:us-central1:shared-db", usePrivateIp: null, autoIamAuthn: null}`
	objects := umbrellaWith(nulls).Objects(t)
	shared := flags(mainContainer(t, objects.Get(t, "Deployment", "cloud-sql-proxy")))
	if !strings.Contains(shared, " --private-ip ") || strings.Contains(shared, "--auto-iam-authn") {
		t.Errorf("shared proxy defaults = %s", shared)
	}
	for _, workload := range []string{"octogee-api", "glm-controller"} {
		if sidecar := charttest.List(charttest.PodSpec(umbrella().Objects(t).Get(t, "Deployment", workload)), "initContainers"); len(sidecar) != 0 {
			t.Errorf("%s has a proxy sidecar by default", workload)
		}
		running := umbrella(set{workload + ".cloudSqlProxySidecar.enabled": "true", workload + ".cloudSqlProxySidecar.connectionName": "example:us-central1:platform-db"}).Objects(t).Get(t, "Deployment", workload)
		sidecar := charttest.Container(t, running, "cloud-sql-proxy")
		charttest.Equal(t, "native sidecar", charttest.At(sidecar, "restartPolicy"), "Always")
		for _, flag := range []string{"--address=127.0.0.1", "--private-ip", "--auto-iam-authn", "--max-sigterm-delay=25s", "example:us-central1:platform-db"} {
			if !strings.Contains(flags(sidecar), " "+flag+" ") {
				t.Errorf("%s sidecar lacks %s: %s", workload, flag, flags(sidecar))
			}
		}
		for probe, path := range map[string]string{"startupProbe": "/startup", "readinessProbe": "/readiness", "livenessProbe": "/liveness"} {
			charttest.Equal(t, probe, charttest.At(sidecar, probe+".httpGet"), "{path: "+path+", port: sql-health}")
		}
	}
}

func TestImagesArePinned(t *testing.T) {
	t.Parallel()
	pinned := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	numeric := set{"octogee-api.image.tag": "5796059", "glm-controller.image.tag": "5796059", "llmBroker.image.tag": "5796059"}
	objects := umbrella(everything, numeric).Objects(t)
	for _, workload := range objects {
		if charttest.PodSpec(workload) == nil || strings.Contains(workload.Name(), "gitea") || strings.Contains(workload.Name(), "balloon") {
			continue
		}
		for _, container := range charttest.Containers(workload) {
			if image := charttest.Text(container, "image"); !pinned.MatchString(image) || strings.Contains(image, "%!") {
				t.Errorf("%s runs %s, which is not pinned by digest", workload.Name(), image)
			}
		}
	}
	for name, want := range map[string]string{
		"octogee-api":                "registry.example/octogee-api:5796059@",
		"glm-controller":             "registry.example/glm-controller:5796059@",
		"gateway-router":             "registry.example/router:aaaaaaa@",
		"mattermost-callback-router": "registry.example/mattermostCallbackRouter:aaaaaaa@",
		"provisioning-service":       "registry.example/provisioningService:aaaaaaa@",
		"octogee-npm-cache-proxy":    "registry.example/npmCacheProxy:aaaaaaa@",
		"octogee-vm-bridge":          "ghcr.io/octogee-ai/octogee-cloud/vm-bridge:aaaaaaa@",
	} {
		container := mainContainer(t, objects.Get(t, "Deployment", name))
		if image := charttest.Text(container, "image"); image != want+digest {
			t.Errorf("%s image = %s", name, image)
		}
	}
	for _, release := range []struct {
		image  string
		fields []string
		values set
	}{
		{"octogee-api", []string{"tag", "digest"}, nil},
		{"llmBroker", []string{"tag", "digest"}, nil},
		{"glm-controller", []string{"tag", "digest"}, nil},
		{"mattermost", []string{"tag", "digest"}, nil},
		{"mattermostCallbackRouter", []string{"repository", "tag", "digest"}, nil},
		{"gateway-edge.router", []string{"repository", "tag", "digest"}, nil},
		{"npmCacheProxy", []string{"repository", "tag", "digest"}, npmCache},
		{"global.computer.bridge", []string{"tag", "digest"}, vms},
	} {
		for _, field := range release.fields {
			key := release.image + ".image." + field
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				umbrella(release.values, set{key: ""}).Refused(t, key+" is required")
			})
		}
	}
}

func TestMattermostMatchesTheStockInstall(t *testing.T) {
	t.Parallel()
	chart := charttest.Text(mainContainer(t, deployment(t, umbrella(), "mattermost")), "image")
	manifest := charttest.Parse(t, read(t, "deploy/manifests/mattermost.yaml")).Get(t, "Deployment", "mattermost")
	stock := charttest.Text(charttest.Container(t, manifest, "mattermost"), "image")
	repository, digest, _ := strings.Cut(stock, "@")
	if !strings.HasPrefix(chart, repository+":") || !strings.HasSuffix(chart, "@"+digest) {
		t.Errorf("chart runs %s, the stock install runs %s", chart, stock)
	}
	custom := charttest.Text(mainContainer(t, deployment(t, umbrella(image("mattermost")), "mattermost")), "image")
	if !strings.HasPrefix(custom, "registry.example/mattermost:aaaaaaa@") {
		t.Errorf("an installation's own image became %s", custom)
	}
}

func TestStockGatewayIsLockedDown(t *testing.T) {
	t.Parallel()
	objects := charttest.Parse(t, read(t, "deploy/manifests/gateway.yaml"))
	config := charttest.YAML(t, charttest.Text(objects.Get(t, "ConfigMap", "gateway-config"), "data[openclaw.json]"))
	charttest.Equal(t, "direct messages", charttest.At(config, "channels.mattermost.dmPolicy"), "pairing")
	charttest.Equal(t, "senders without pairing", charttest.At(config, "channels.mattermost.allowFrom"), "")
	gateway := objects.Get(t, "Deployment", "gateway")
	pod := charttest.PodSpec(gateway)
	charttest.Equal(t, "service account token", pod["automountServiceAccountToken"], "false")
	charttest.Equal(t, "pod user", charttest.At(pod, "securityContext.runAsNonRoot"), "true")
	containers := charttest.Containers(gateway)
	if len(containers) != 2 {
		t.Errorf("%d containers, want the plugin installer and the gateway", len(containers))
	}
	for _, container := range containers {
		charttest.Equal(t, "container privileges", container["securityContext"], "{allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}")
	}
}

func TestGoMemoryLimitFollowsTheContainerLimit(t *testing.T) {
	t.Parallel()
	check := func(objects charttest.Objects, kind, name, container string) {
		t.Helper()
		found := charttest.Container(t, objects.Get(t, kind, name), container)
		limit := regexp.MustCompile(`^(\d+)(Mi|Gi)$`).FindStringSubmatch(charttest.Text(found, "resources.limits.memory"))
		if limit == nil {
			t.Errorf("%s has no memory limit", name)
			return
		}
		mib, _ := strconv.Atoi(limit[1])
		if limit[2] == "Gi" {
			mib *= 1024
		}
		charttest.WantEnv(t, name, found, map[string]string{"GOMEMLIMIT": strconv.Itoa(int(math.Floor(float64(mib)*.9))) + "MiB"})
	}
	platform := umbrella(everything, set{"octogee-api.resources.limits.memory": "2Gi", "llmBroker.resources.limits.memory": "300Mi"}).Objects(t)
	for _, workload := range [][3]string{
		{"Deployment", "octogee-api", "octogee-api"}, {"Deployment", "glm-controller", "glm-controller"},
		{"Deployment", "llm-broker", "llm-broker"}, {"Deployment", "provisioning-service", "provisioning-service"},
		{"Deployment", "gateway-router", "gateway-router"}, {"Deployment", "mattermost-callback-router", "router"},
		{"Deployment", "octogee-npm-cache-proxy", "npm-cache-proxy"}, {"Deployment", "octogee-edge-default-backend", "default-backend"},
		{"CronJob", "platform-state-expiry", "platform-state-expiry"}, {"Job", "platform-state-migrate", "platform-state-migrate"},
	} {
		check(platform, workload[0], workload[1], workload[2])
	}
	for _, variant := range gatewayVariants {
		objects := gateway(variant.values).Objects(t)
		check(objects, "Deployment", "octogee-gateway-gw-a", "gateway-edge")
		charttest.WantEnv(t, variant.name, charttest.Container(t, objects.Get(t, "Deployment", "octogee-gateway-gw-a"), "gateway"), map[string]string{"GOMEMLIMIT": "-"})
	}
	unlimited := deployment(t, umbrella(set{"octogee-api.resources.limits": "null"}), "octogee-api")
	charttest.WantEnv(t, "no limit", mainContainer(t, unlimited), map[string]string{"GOMEMLIMIT": "-"})
	umbrella(set{"octogee-api.resources.limits.memory": "512M"}).Refused(t, `GOMEMLIMIT needs a memory limit in Mi or Gi, got "512M"`)
}
