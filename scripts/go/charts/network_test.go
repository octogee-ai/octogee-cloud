package charts

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

type connection struct {
	from, to string
	port     int
	allowed  bool
}

func outside(address string) charttest.Endpoint { return charttest.Endpoint{Address: address} }

func pod(namespace string, labels map[string]string) charttest.Endpoint {
	return charttest.Endpoint{Namespace: namespace, Labels: labels}
}

func checkConnections(t *testing.T, network charttest.Network, named map[string]charttest.Endpoint, connections []connection) {
	t.Helper()
	endpoint := func(name string) charttest.Endpoint {
		if found, ok := named[name]; ok {
			return found
		}
		return network.Pod(t, name)
	}
	for _, c := range connections {
		if got := network.Allows(endpoint(c.from), endpoint(c.to), c.port); got != c.allowed {
			t.Errorf("%s -> %s:%d allowed = %v, want %v", c.from, c.to, c.port, got, c.allowed)
		}
	}
}

var clusterServices = map[string]charttest.Endpoint{
	"metadata":           outside("169.254.169.254"),
	"metadata proxy":     outside("169.254.169.252"),
	"public internet":    outside("93.184.216.34"),
	"private network":    outside("10.20.0.5"),
	"carrier NAT":        outside("100.64.1.1"),
	"database":           outside("10.10.0.7"),
	"Kubernetes API":     outside("172.16.0.2"),
	"Kubernetes service": outside("10.96.0.1"),
	"load balancer":      outside("35.191.0.9"),
	"gateway VM":         outside("10.8.0.4"),
	"DNS":                pod("kube-system", map[string]string{"k8s-app": "kube-dns"}),
	"other system pod":   pod("kube-system", map[string]string{"k8s-app": "other"}),
	"metadata server":    pod("kube-system", map[string]string{"k8s-app": "gke-metadata-server"}),
	"metrics collector":  pod("gke-gmp-system", map[string]string{"app": "collector"}),
	"monitoring pod":     pod("monitoring", map[string]string{"app": "grafana"}),
	"stranger":           pod("default", map[string]string{"app": "octogee-api"}),
	"unlisted pod":       pod(namespace, map[string]string{"app": "unlisted"}),
}

func TestDefaultDenyConnections(t *testing.T) {
	t.Parallel()
	installed := umbrella(vms, provisioning, npmCache, defaultDeny, edgeIngress, previewGateway, set{
		"networkPolicy.serviceCidr": "10.96.0.0/12", "global.ingressClassName": "gce", "global.sleepWake.enabled": "true",
		"gatewayFleet.networkPolicy.enabled": "true", "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
	}).Objects(t)
	network := charttest.NewNetwork(namespace, installed, gateway().Objects(t))
	checkConnections(t, network, clusterServices, []connection{
		{"metrics collector", "octogee-api", 3001, true},
		{"metrics collector", "glm-controller", 8080, true},
		{"metrics collector", "llm-broker", 3010, true},
		{"metrics collector", "provisioning-service", 8080, true},
		{"metrics collector", "octogee-gitea", 3000, true},
		{"monitoring pod", "octogee-gitea", 3000, false},
		{"metrics collector", "octogee-gateway-gw-a", 9092, true},
		{"stranger", "octogee-api", 3001, false},
		{"stranger", "llm-broker", 3010, false},
		{"unlisted pod", "glm-controller", 8080, false},
		{"unlisted pod", "provisioning-service", 8080, false},

		{"octogee-api", "llm-broker", 3010, true},
		{"octogee-api", "octogee-gateway-gw-a", 3001, true},
		{"octogee-api", "glm-controller", 8080, true},
		{"gateway-router", "glm-controller", 8080, true},
		{"mattermost-callback-router", "glm-controller", 8080, true},
		{"octogee-api", "provisioning-service", 8080, true},
		{"glm-controller", "provisioning-service", 8080, true},
		{"gateway-router", "provisioning-service", 8080, false},
		{"provisioning-service", "octogee-gitea", 3000, true},
		{"provisioning-service", "mattermost", 8065, true},
		{"provisioning-service", "public internet", 443, true},
		{"provisioning-service", "Kubernetes service", 443, true},
		{"provisioning-service", "metadata", 80, false},

		{"octogee-api", "database", 5432, true},
		{"octogee-api", "Kubernetes API", 443, true},
		{"llm-broker", "Kubernetes API", 443, true},
		{"octogee-api", "carrier NAT", 5432, true},
		{"octogee-api", "metadata server", 988, true},
		{"octogee-npm-cache-proxy", "metadata server", 988, true},
		{"octogee-npm-cache-proxy", "metadata", 80, true},
		{"octogee-npm-cache-proxy", "metadata proxy", 988, true},

		{"load balancer", "octogee-api", 3001, true},
		{"load balancer", "octogee-edge-default-backend", 8080, true},
		{"unlisted pod", "octogee-edge-default-backend", 8080, false},
		{"octogee-edge-default-backend", "octogee-api", 3001, false},
		{"octogee-edge-default-backend", "public internet", 443, false},

		{"octogee-gateway-gw-a", "DNS", 53, true},
		{"octogee-gateway-gw-a", "other system pod", 53, false},
		{"octogee-gateway-gw-a", "octogee-api", 3001, true},
		{"octogee-gateway-gw-a", "llm-broker", 3010, true},
		{"octogee-gateway-gw-a", "public internet", 443, true},
		{"octogee-gateway-gw-a", "metadata", 80, false},
		{"octogee-gateway-gw-a", "metadata", 443, false},
		{"octogee-gateway-gw-a", "private network", 443, false},
		{"octogee-gateway-gw-a", "carrier NAT", 443, false},
		{"octogee-gateway-gw-a", "Kubernetes service", 443, false},
		{"octogee-gateway-gw-a", "octogee-gateway-gw-a", 30873, true},
		{"octogee-gateway-gw-a", "octogee-gateway-gw-a", 3003, false},
		{"octogee-gateway-gw-a", "gateway VM", 3003, false},
		{"gateway-router", "octogee-gateway-gw-a", 3001, true},
		{"mattermost-callback-router", "octogee-gateway-gw-a", 3001, true},
		{"glm-controller", "octogee-gateway-gw-a", 3003, true},
		{"octogee-api", "octogee-gateway-gw-a", 3003, false},
		{"glm-controller", "octogee-gateway-gw-a", 18789, false},
	})
}

func TestDefaultDenyIsOptInAndNeedsItsNetworks(t *testing.T) {
	t.Parallel()
	objects := umbrella(provisioning).Objects(t)
	if objects.Find("NetworkPolicy", "namespace-default-deny") != nil {
		t.Error("default deny is on without being chosen")
	}
	network := charttest.NewNetwork(namespace, objects)
	for _, name := range []string{"glm-controller", "octogee-api"} {
		for _, direction := range []string{"Ingress", "Egress"} {
			if network.Isolates(direction, network.Pod(t, name)) {
				t.Errorf("a policy governs %s of %s without default deny", direction, name)
			}
		}
	}
	checkConnections(t, network, clusterServices, []connection{
		{"provisioning-service", "octogee-gitea", 3000, true},
		{"provisioning-service", "mattermost", 8065, true},
	})
	upgrade := umbrella()
	upgrade.Upgrade = true
	if upgrade.Objects(t).Find("NetworkPolicy", "namespace-default-deny") != nil {
		t.Error("an upgrade turns default deny on")
	}
	umbrella(set{"networkPolicy.enforceDefaultDeny": "true"}).Refused(t, "networkPolicy.", "Cidr is required")
}

// Selecting a pod with a new policy cuts every connection that policy does not list.
func TestProvisioningServicePoliciesCutNoOtherTraffic(t *testing.T) {
	t.Parallel()
	hostPoliciesOff := set{"gitea.networkPolicy.enabled": "false", "mattermost.networkPolicy.enabled": "false"}
	for name, posture := range map[string]set{
		"default": nil, "no host policies": hostPoliciesOff, "default deny": defaultDeny, "default deny, no host policies": merge(defaultDeny, hostPoliciesOff),
	} {
		before := umbrella(posture).Objects(t)
		oldNetwork := charttest.NewNetwork(namespace, before)
		newNetwork := charttest.NewNetwork(namespace, umbrella(posture, provisioning).Objects(t))
		var peers []charttest.Endpoint
		var names []string
		for _, workload := range before {
			if charttest.PodTemplate(workload) != nil {
				peers = append(peers, oldNetwork.Pod(t, workload.Name()))
				names = append(names, workload.Name())
			}
		}
		for service, endpoint := range clusterServices {
			peers = append(peers, endpoint)
			names = append(names, service)
		}
		for i, from := range peers {
			for j, to := range peers {
				for _, port := range []int{53, 443, 988, 3000, 3001, 3010, 5432, 8065, 8080} {
					if oldNetwork.Allows(from, to, port) && !newNetwork.Allows(from, to, port) {
						t.Errorf("%s: enabling the service cuts %s -> %s:%d", name, names[i], names[j], port)
					}
				}
			}
		}
	}
}

func TestFleetWakePermissionFollowsTheClientSetting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values set
		active bool
	}{
		{"unset", nil, false},
		{"disabled", set{"global.sleepWake.enabled": "false"}, false},
		{"enabled", set{"global.sleepWake.enabled": "true"}, true},
		{"explicit URL", set{"global.sleepWake.controllerUrl": "http://glm-controller-leader:8080"}, true},
	} {
		objects := umbrella(defaultDeny, tc.values).Objects(t)
		network := charttest.NewNetwork(namespace, objects)
		for _, client := range []string{"gateway-router", "mattermost-callback-router", "octogee-api"} {
			_, configured := charttest.Env(mainContainer(t, objects.Get(t, "Deployment", client)))["SLEEP_WAKE_CONTROLLER_URL"]
			reaches := network.Allows(network.Pod(t, client), network.Pod(t, "glm-controller"), 8080)
			if configured != tc.active || reaches != tc.active {
				t.Errorf("%s: %s configured = %v, reaches the controller = %v, want %v", tc.name, client, configured, reaches, tc.active)
			}
		}
		open := charttest.NewNetwork(namespace, umbrella(tc.values).Objects(t))
		if got := open.Allows(open.Pod(t, "mattermost-callback-router"), open.Pod(t, "glm-controller"), 8080); got != tc.active {
			t.Errorf("%s: callback router reaches the controller without default deny = %v", tc.name, got)
		}
	}
}

func TestSeparateGatewayNamespaceConnections(t *testing.T) {
	t.Parallel()
	const gateways = namespace + "-gateways"
	fleet := gateway(set{"controlPlaneNamespace": namespace})
	fleet.Namespace = gateways
	inNamespace := func(objects charttest.Objects) charttest.Objects {
		for _, object := range objects {
			object["metadata"].(map[string]any)["namespace"] = gateways
		}
		return objects
	}
	installed := umbrella(gatewayNamespace, defaultDeny, vms, cloudSQL, set{
		"gatewayFleet.isolatedNamespace.extraIngressPeerApps[0]": "extension-api",
		"networkPolicy.agentStorePostgresCidr":                   "10.10.0.7/32",
	}).Objects(t)
	network := charttest.NewNetwork(namespace, installed, inNamespace(fleet.Objects(t)))
	named := merge2(clusterServices, map[string]charttest.Endpoint{
		"extension":      pod(namespace, map[string]string{"app": "extension-api"}),
		"other database": outside("10.10.0.8"),
	})
	checkConnections(t, network, named, []connection{
		{"octogee-gateway-gw-a", "octogee-api", 3001, true},
		{"octogee-gateway-gw-a", "llm-broker", 3010, true},
		{"octogee-gateway-gw-a", "mattermost", 8065, true},
		{"octogee-gateway-gw-a", "octogee-gitea", 3000, true},
		{"octogee-gateway-gw-a", "octogee-gitea", 2222, true},
		{"octogee-gateway-gw-a", "cloud-sql-proxy", 5432, false},
		{"octogee-gateway-gw-a", "unlisted pod", 3001, false},
		{"octogee-gateway-gw-a", "metadata", 80, false},
		{"octogee-gateway-gw-a", "metadata proxy", 988, false},
		{"octogee-gateway-gw-a", "metadata server", 988, false},
		{"octogee-gateway-gw-a", "database", 5432, true},
		{"octogee-gateway-gw-a", "other database", 5432, false},
		{"octogee-gateway-gw-a", "DNS", 53, true},
		{"octogee-gateway-gw-a", "public internet", 443, true},
		{"octogee-gateway-gw-a", "Kubernetes service", 443, false},
		{"gateway-router", "octogee-gateway-gw-a", 3001, true},
		{"mattermost-callback-router", "octogee-gateway-gw-a", 3001, true},
		{"octogee-api", "octogee-gateway-gw-a", 3001, true},
		{"extension", "octogee-gateway-gw-a", 3001, true},
		{"unlisted pod", "octogee-gateway-gw-a", 3001, false},
		{"glm-controller", "octogee-gateway-gw-a", 3003, true},
		{"gateway-router", "octogee-gateway-gw-a", 3003, false},
		{"gateway VM", "octogee-gateway-gw-a", 30873, true},
	})
	for _, object := range installed.Kind("NetworkPolicy") {
		separate := charttest.Text(object, "metadata.namespace") == gateways
		if kept := charttest.Text(object, "metadata.annotations[helm.sh/resource-policy]") == "keep"; kept != separate {
			t.Errorf("%s kept on uninstall = %v, want %v", object.Name(), kept, separate)
		}
	}
	custom := umbrella(gatewayNamespace, defaultDeny, set{"gateway-edge.port": "3099"}).Objects(t)
	moved := charttest.NewNetwork(namespace, custom, inNamespace(gateway(set{"controlPlaneNamespace": namespace, "gatewayEdge.port": "3099"}).Objects(t)))
	checkConnections(t, moved, named, []connection{
		{"gateway-router", "octogee-gateway-gw-a", 3099, true},
		{"glm-controller", "octogee-gateway-gw-a", 3099, true},
		{"gateway-router", "octogee-gateway-gw-a", 3001, false},
	})
}

func merge2(maps ...map[string]charttest.Endpoint) map[string]charttest.Endpoint {
	out := map[string]charttest.Endpoint{}
	for _, values := range maps {
		for name, endpoint := range values {
			out[name] = endpoint
		}
	}
	return out
}

func TestAgentStoreEgressCoversEveryCell(t *testing.T) {
	t.Parallel()
	cells := set{
		"networkPolicy.agentStorePostgresCidr":             "10.10.0.1/32",
		"global.agentStoreCells.cells.agent_store_01.cidr": "10.10.0.1/32",
		"global.agentStoreCells.cells.agent_store_02.cidr": "10.10.0.2/32",
	}
	policy := umbrella(cells).Objects(t).Get(t, "NetworkPolicy", "agent-store-postgres-egress")
	charttest.Equal(t, "cell addresses", charttest.At(policy, "spec.egress.0.to"), "[{ipBlock: {cidr: 10.10.0.1/32}}, {ipBlock: {cidr: 10.10.0.2/32}}]")
	open := umbrella(set{"networkPolicy.agentStorePostgresCidr": "", "global.agentStoreCells.cells.agent_store_02.cidr": "10.10.0.2/32"}).Objects(t)
	if open.Find("NetworkPolicy", "agent-store-postgres-egress") != nil {
		t.Error("an egress policy without a primary store address would cut all other gateway traffic")
	}
}
