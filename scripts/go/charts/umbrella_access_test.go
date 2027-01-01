package charts

import (
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

func permits(role charttest.Object, group, resource string, verbs ...string) bool {
	for _, verb := range verbs {
		granted := false
		for _, rule := range charttest.List(role, "rules") {
			holds := func(field, value string) bool {
				values, _ := charttest.At(rule, field).([]any)
				return slices.Contains(values, any(value))
			}
			granted = granted || charttest.At(rule, "resourceNames") == nil && holds("apiGroups", group) && holds("resources", resource) && holds("verbs", verb)
		}
		if !granted {
			return false
		}
	}
	return true
}

func TestControllerPermissions(t *testing.T) {
	t.Parallel()
	control := umbrella().Objects(t).Get(t, "Role", "glm-controller")
	separate := umbrella(gatewayNamespace, defaultDeny).Objects(t)
	roles := []charttest.Object{control}
	for _, name := range []string{namespace + "/glm-controller", namespace + "-gateways/glm-controller-gateways"} {
		role := separate.Get(t, "Role", name)
		binding := separate.Get(t, "RoleBinding", name)
		charttest.Equal(t, name+" role", charttest.At(binding, "roleRef"), "{apiGroup: rbac.authorization.k8s.io, kind: Role, name: "+role.Name()+"}")
		charttest.Equal(t, name+" subjects", charttest.At(binding, "subjects"), "[{kind: ServiceAccount, name: glm-controller, namespace: "+namespace+"}]")
		roles = append(roles, role)
	}
	for _, role := range roles {
		if role.Name() == "glm-controller" {
			if permits(role, "", "secrets", "watch") {
				t.Error("controller can watch control-plane Secrets")
			}
			for _, rule := range charttest.List(role, "rules") {
				resources, _ := charttest.At(rule, "resources").([]any)
				for _, resource := range []string{"roles", "rolebindings", "pods/ephemeralcontainers", "pods/attach", "statefulsets", "controllerrevisions", "cronjobs", "jobs", "*"} {
					if slices.Contains(resources, any(resource)) {
						t.Errorf("unexpected control-plane permission for %s", resource)
					}
				}
			}
		}
		for _, need := range []struct {
			group, resource string
			verbs           []string
		}{
			{"apps", "deployments", []string{"get", "list", "watch", "create", "patch", "delete"}},
			{"apps", "deployments/scale", []string{"patch"}},
			{"", "pods", []string{"get", "list", "watch"}},
			{"", "pods/exec", []string{"create"}},
			{"", "services", []string{"create", "patch", "delete"}},
			{"", "secrets", []string{"get", "list", "create", "update", "patch", "delete"}},
			{"", "serviceaccounts", []string{"create", "patch", "delete"}},
			{"", "persistentvolumeclaims", []string{"create", "patch", "delete"}},
			{"policy", "poddisruptionbudgets", []string{"create", "patch", "delete"}},
			{"networking.k8s.io", "networkpolicies", []string{"create", "patch", "delete"}},
		} {
			if !permits(role, need.group, need.resource, need.verbs...) {
				t.Errorf("%s cannot %v %s", role.Name(), need.verbs, need.resource)
			}
		}
	}
	if !permits(control, "", "configmaps", "create", "patch", "delete") {
		t.Error("the controller cannot manage configmaps in a Helm release")
	}
	for resource, verb := range map[string]string{"pods/log": "get", "pods": "delete"} {
		if !permits(control, "", resource, verb) {
			t.Errorf("the controller cannot %s %s for Helm test hooks", verb, resource)
		}
	}
	if !permits(control, "coordination.k8s.io", "leases", "get", "create", "update", "patch") {
		t.Error("the controller cannot hold its leader lease")
	}
}

// A namespace's workloads must not gain rights over the cluster.
func TestClusterWideGrants(t *testing.T) {
	t.Parallel()
	objects := umbrella(everything, gatewayNamespace, defaultDeny).Objects(t)
	for _, role := range objects.Kind("ClusterRole") {
		for _, rule := range charttest.List(role, "rules") {
			for _, field := range []string{"apiGroups", "resources", "verbs"} {
				if values, _ := charttest.At(rule, field).([]any); slices.Contains(values, any("*")) {
					t.Errorf("ClusterRole %s grants every %s", role.Name(), field)
				}
			}
			if resources, _ := charttest.At(rule, "resources").([]any); slices.Contains(resources, any("secrets")) {
				t.Errorf("ClusterRole %s reads Secrets of every namespace", role.Name())
			}
		}
	}
	vmBindings := 0
	for _, binding := range objects.Kind("ClusterRoleBinding") {
		for _, subject := range charttest.List(binding, "subjects") {
			switch charttest.Text(subject, "name") {
			case "glm-controller":
				for _, rule := range charttest.List(objects.Get(t, "ClusterRole", charttest.Text(binding, "roleRef.name")), "rules") {
					verbs, _ := charttest.At(rule, "verbs").([]any)
					for _, verb := range verbs {
						if verb != "get" && verb != "list" && verb != "watch" {
							t.Errorf("%s lets the namespace controller %v %v in every namespace", binding.Name(), verb, charttest.At(rule, "resources"))
						}
					}
				}
			case "vm@example.iam.gserviceaccount.com":
				vmBindings++
				role := objects.Get(t, "ClusterRole", charttest.Text(binding, "roleRef.name"))
				charttest.Equal(t, "VM grant", charttest.At(role, "rules"), "[{apiGroups: [authentication.k8s.io], resources: [tokenreviews], verbs: [create]}]")
			}
		}
	}
	if vmBindings != 1 {
		t.Errorf("the VM account has %d cluster-wide grants, want 1", vmBindings)
	}
}

func TestSeparateGatewayNamespace(t *testing.T) {
	t.Parallel()
	const gateways = namespace + "-gateways"
	for _, object := range umbrella().Objects(t) {
		if object.Name() == gateways || charttest.Text(object, "metadata.namespace") == gateways {
			t.Errorf("%s %s renders without the separate namespace", object.Kind(), object.Name())
		}
	}
	objects := umbrella(gatewayNamespace, defaultDeny, set{"serviceAccount.gcpServiceAccount": "gateway@example.iam.gserviceaccount.com"}).Objects(t)
	labels := charttest.At(objects.Get(t, "Namespace", gateways), "metadata.labels")
	for label, want := range map[string]string{
		"octogee.io/gateway-fleet":           "true",
		"pod-security.kubernetes.io/enforce": "baseline",
		"pod-security.kubernetes.io/audit":   "restricted",
		"pod-security.kubernetes.io/warn":    "restricted",
	} {
		if got := charttest.Text(labels, "["+label+"]"); got != want {
			t.Errorf("%s = %q, want %q", label, got, want)
		}
	}
	const admission = "octogee-gateway-namespace-psa-" + namespace
	policy := objects.Get(t, "ValidatingAdmissionPolicy", admission)
	charttest.Equal(t, "admission failure", charttest.At(policy, "spec.failurePolicy"), "Fail")
	charttest.Equal(t, "admission scope", charttest.At(policy, "spec.matchConstraints.resourceRules"),
		"[{apiGroups: [''], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [pods, pods/ephemeralcontainers]}]")
	binding := objects.Get(t, "ValidatingAdmissionPolicyBinding", admission)
	charttest.Equal(t, "admission binding", charttest.At(binding, "spec"),
		"{policyName: "+admission+", validationActions: [Deny], matchResources: {namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: "+gateways+"}}}}")
	account := objects.Get(t, "ServiceAccount", gateways+"/octogee-gateway")
	charttest.Equal(t, "token automount", charttest.At(account, "automountServiceAccountToken"), "false")
	charttest.Equal(t, "controller binding", charttest.At(objects.Get(t, "RoleBinding", gateways+"/glm-controller-gateways"), "subjects"),
		"[{kind: ServiceAccount, name: glm-controller, namespace: "+namespace+"}]")
	for _, kept := range []charttest.Object{policy, binding, account, objects.Get(t, "Namespace", gateways), objects.Get(t, "Role", gateways+"/glm-controller-gateways")} {
		if charttest.Text(kept, "metadata.annotations[helm.sh/resource-policy]") != "keep" {
			t.Errorf("uninstalling the platform deletes %s %s under running gateways", kept.Kind(), kept.Name())
		}
	}
	charttest.Equal(t, "token reviewers", charttest.At(objects.Get(t, "ClusterRoleBinding", "octogee-gateway-tokenreview-"+namespace), "subjects"),
		"[{kind: Group, name: 'system:serviceaccounts:"+namespace+"', apiGroup: rbac.authorization.k8s.io}, {kind: Group, name: 'system:serviceaccounts:"+gateways+"', apiGroup: rbac.authorization.k8s.io}]")
	for _, client := range []string{"glm-controller", "octogee-api", "gateway-router", "mattermost-callback-router"} {
		charttest.WantEnv(t, client, mainContainer(t, objects.Get(t, "Deployment", client)), map[string]string{"GATEWAY_NAMESPACE": gateways})
	}

	local := set{"global.gatewayFleet.isolatedNamespace.enabled": "false", "gatewayFleet.isolatedNamespace.enabled": "true"}
	for _, tc := range []struct {
		name   string
		values set
		reason string
	}{
		{"same namespace", set{"gatewayFleet.isolatedNamespace.name": namespace}, "must be distinct from the control-plane namespace"},
		{"unexpected name", set{"gatewayFleet.isolatedNamespace.name": "elsewhere"}, "must match"},
		{"controller unaware", local, "requires glm-controller.gatewayNamespace"},
		{"router unaware", merge(local, set{"glm-controller.gatewayNamespace": gateways}), "requires gateway-edge.router.gatewayNamespace"},
		{"API unaware", merge(local, set{"glm-controller.gatewayNamespace": gateways, "gateway-edge.router.gatewayNamespace": gateways}), "requires octogee-api.gatewayNamespace"},
		{"wide API server range", set{"projectRunner.apiServerEgressCidrs[0]": "172.16.0.0/28"}, "/32 endpoint CIDRs only"},
		{"link-local API server", set{"projectRunner.apiServerEgressCidrs[0]": "169.254.169.254/32"}, "link-local"},
		{"no Service range", set{"networkPolicy.serviceCidr": ""}, "networkPolicy.serviceCidr is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			umbrella(gatewayNamespace, defaultDeny, tc.values).Refused(t, tc.reason)
		})
	}
	umbrella(defaultDeny, set{"global.gatewayFleet.isolatedNamespace.enabled": "true", "networkPolicy.serviceCidr": "10.96.0.0/12"}).Refused(t, "apiServerEgressCidrs")
}

func TestPodSnapshotsStayScopedToTheirPolicy(t *testing.T) {
	t.Parallel()
	const gateways = namespace + "-gateways"
	snapshots := set{
		"gatewayFleet.podSnapshots.enabled":           "true",
		"gatewayFleet.podSnapshots.gcsBucket":         "snapshots",
		"gatewayFleet.podSnapshots.policyName":        "local-policy",
		"gatewayFleet.podSnapshots.storageConfigName": "local-storage",
	}
	global := set{
		"gatewayFleet.podSnapshots.useGatewayNamespace":      "true",
		"global.gatewayFleet.podSnapshots.policyName":        "global-policy",
		"global.gatewayFleet.podSnapshots.storageConfigName": "global-storage",
	}
	for _, tc := range []struct {
		values                     set
		namespace, policy, storage string
	}{{snapshots, namespace, "local-policy", "local-storage"}, {merge(snapshots, global), gateways, "global-policy", "global-storage"}} {
		objects := umbrella(gatewayNamespace, defaultDeny, tc.values).Objects(t)
		objects.Get(t, "PodSnapshotPolicy", tc.namespace+"/"+tc.policy)
		objects.Get(t, "PodSnapshotStorageConfig", tc.namespace+"/"+tc.storage)
		if found := len(objects.Kind("PodSnapshotPolicy")) + len(objects.Kind("PodSnapshotStorageConfig")); found != 2 {
			t.Errorf("%d snapshot objects, want 2", found)
		}
		rules := charttest.At(objects.Get(t, "Role", gateways+"/glm-controller-gateways"), "rules")
		charttest.Includes(t, "snapshot permissions", rules,
			"{apiGroups: [podsnapshot.gke.io], resources: [podsnapshotpolicies], resourceNames: ["+tc.policy+"], verbs: [get, update, patch, delete]}",
			"{apiGroups: [podsnapshot.gke.io], resources: [podsnapshotstorageconfigs], resourceNames: ["+tc.storage+"], verbs: [get, update, patch, delete]}")
	}
}

func TestHostedAppsAreHardened(t *testing.T) {
	t.Parallel()
	objects := umbrella().Objects(t)
	gitea := objects.Get(t, "Secret", "octogee-gitea-inline-config")
	for _, feature := range []string{"actions", "metrics"} {
		if !strings.Contains(charttest.Text(gitea, "stringData."+feature), "ENABLED=false") {
			t.Errorf("Gitea %s are on", feature)
		}
	}
	mattermost := objects.Get(t, "Deployment", "mattermost")
	charttest.Equal(t, "Mattermost account", charttest.At(charttest.PodSpec(mattermost), "serviceAccountName"), "mattermost")
	charttest.Equal(t, "Mattermost token", charttest.At(objects.Get(t, "ServiceAccount", "mattermost"), "automountServiceAccountToken"), "false")
	charttest.WantEnv(t, "Mattermost", mainContainer(t, mattermost), map[string]string{
		"MM_PRIVACYSETTINGS_SHOWEMAILADDRESS":       "false",
		"MM_PRIVACYSETTINGS_SHOWFULLNAME":           "false",
		"MM_SERVICESETTINGS_RESTRICTDIRECTMESSAGE":  "team",
		"MM_SERVICESETTINGS_ENABLEINCOMINGWEBHOOKS": "false",
		"MM_SERVICESETTINGS_ENABLEOUTGOINGWEBHOOKS": "false",
		"MM_SERVICESETTINGS_ENABLELINKPREVIEWS":     "false",
		"MM_SERVICESETTINGS_ENABLEAPITEAMDELETION":  "true",
		"MM_SERVICESETTINGS_ENABLEAPIUSERDELETION":  "true",
	})
}

func TestTurnCapabilityKeysAreSplit(t *testing.T) {
	t.Parallel()
	for _, workload := range umbrella(everything).Objects(t) {
		for _, container := range charttest.Containers(workload) {
			for name, value := range charttest.Env(container) {
				if !strings.HasPrefix(value, "secret:gateway-turn-capability/") {
					continue
				}
				if workload.Name() != "octogee-api" || value != "secret:gateway-turn-capability/public-key" {
					t.Errorf("%s receives %s from %s", workload.Name(), name, value)
				}
			}
		}
	}
}

func TestPlatformChartHoldsNoProductWorkload(t *testing.T) {
	t.Parallel()
	manifests := umbrellaWith("octogee-ops-agent: {enabled: true}\nartifactWorker: {enabled: true}\nnativeContextWorker: {enabled: true}\n", everything).Text(t)
	for _, name := range []string{"octogee-ops-agent", "octogee-artifact-worker", "native-context-worker", "ops-agent-bearer", "OPS_AGENT_", "POSTHOG_"} {
		if strings.Contains(manifests, name) {
			t.Errorf("the platform chart renders %s", name)
		}
	}
}
