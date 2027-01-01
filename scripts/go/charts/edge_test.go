package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

func routes(t *testing.T, render charttest.Render) map[string][]charttest.Object {
	t.Helper()
	text := charttest.Text(render.Objects(t).Get(t, "ConfigMap", "octogee-edge-routes"), "data[routes.json]")
	rules, _ := charttest.YAML(t, text).([]any)
	hosts := map[string][]charttest.Object{}
	for _, rule := range rules {
		host := charttest.Text(rule, "host")
		hosts[host] = append(hosts[host], charttest.List(rule, "http.paths")...)
	}
	return hosts
}

func TestEdgeRoutesReachTheirServiceBeforeTheCatchAll(t *testing.T) {
	t.Parallel()
	const extra = `edgeIngress: {extraApiRoutes: [{path: /api/link-preview, serviceName: external, servicePort: 3002}, {path: "/api/webhooks/*", serviceName: external, servicePort: http}, {path: /api/custom, pathType: Prefix, serviceName: external, servicePort: 3002}]}`
	for class, want := range map[string][]string{
		"gce": {
			`{path: /api/link-preview, pathType: ImplementationSpecific, backend: {service: {name: external, port: {number: 3002}}}}`,
			`{path: "/api/webhooks/*", pathType: ImplementationSpecific, backend: {service: {name: external, port: {name: http}}}}`,
			`{path: "/api/admin/gateways/*", pathType: ImplementationSpecific, backend: {service: {name: glm-controller, port: {name: http}}}}`,
			`{path: "/api/admin/users", pathType: ImplementationSpecific, backend: {service: {name: glm-controller, port: {name: http}}}}`,
		},
		"traefik": {
			`{path: /api/link-preview, pathType: Exact, backend: {service: {name: external, port: {number: 3002}}}}`,
			`{path: /api/webhooks, pathType: Prefix, backend: {service: {name: external, port: {name: http}}}}`,
			`{path: /api/custom, pathType: Prefix, backend: {service: {name: external, port: {number: 3002}}}}`,
			`{path: /api/admin/gateways, pathType: Prefix, backend: {service: {name: glm-controller, port: {name: http}}}}`,
			`{path: /api/admin/fleet/state, pathType: Exact, backend: {service: {name: glm-controller, port: {name: http}}}}`,
		},
	} {
		hosts := routes(t, umbrellaWith(extra, edgeIngress, set{"global.ingressClassName": class}))
		paths := hosts["api.example.com"]
		catchAll := slices.IndexFunc(paths, func(path charttest.Object) bool {
			return strings.TrimSuffix(charttest.Text(path, "path"), "/*") == "/api"
		})
		if catchAll < 0 {
			t.Fatalf("%s has no /api route", class)
		}
		var specific []any
		for _, path := range paths[:catchAll] {
			specific = append(specific, path)
		}
		charttest.Includes(t, class+" routes before /api", specific, want...)

		for host, paths := range hosts {
			for _, path := range paths {
				if git := charttest.Text(path, "backend.service.name") == "octogee-gitea-http"; git != (host == "git.example.com") {
					t.Errorf("%s: %s%s goes to %s", class, host, charttest.Text(path, "path"), charttest.Text(path, "backend.service.name"))
				}
			}
		}
	}
}

func TestEdgeSendsUnknownHostsToAnEmptyBackend(t *testing.T) {
	t.Parallel()
	objects := umbrella(edgeIngress, previewGateway, set{"global.ingressClassName": "gce", "gitea.webIngress.enabled": "true", "gitea.webIngress.host": "git.example.com"}).Objects(t)
	charttest.Equal(t, "default backend", charttest.At(objects.Get(t, "Ingress", "octogee-edge-ingress"), "spec.defaultBackend.service.name"), "octogee-edge-default-backend")
	if objects.Find("Ingress", "gitea-ingress") != nil {
		t.Error("two Ingresses claim the git host")
	}
	backend := objects.Get(t, "Deployment", "octogee-edge-default-backend")
	charttest.Equal(t, "token", charttest.At(charttest.PodSpec(backend), "automountServiceAccountToken"), "false")
	charttest.Equal(t, "command", charttest.At(mainContainer(t, backend), "command"), "[/usr/local/bin/octogee-fleet-controller, edge-default-backend]")
}

func TestTLSPolicies(t *testing.T) {
	t.Parallel()
	monitoring := func(values ...set) charttest.Render {
		return charttest.Render{Chart: charttest.Root() + "/charts/monitoring", Release: "grafana", Namespace: "monitoring", Set: merge(append([]set{{
			"iap.enabled": "true", "iap.domain": "grafana.example.com", "iap.ingress.enabled": "true",
		}}, values...)...)}
	}
	gce := merge(edgeIngress, previewGateway, set{"global.ingressClassName": "gce"})
	const redirect = "redirectToHttps: {enabled: true, responseCodeName: MOVED_PERMANENTLY_DEFAULT}"
	for _, tc := range []struct {
		name                  string
		render                func(...set) charttest.Render
		kind, object, setting string
		unset                 string
	}{
		{"edge", func(values ...set) charttest.Render { return umbrella(append([]set{gce}, values...)...) }, "FrontendConfig", "octogee-https-redirect", "edgeIngress.sslPolicy", "{" + redirect + "}"},
		{"monitoring", monitoring, "FrontendConfig", "grafana-https-redirect", "iap.ingress.sslPolicy", "{" + redirect + ", sslPolicy: octogee-edge-tls}"},
	} {
		spec := func(values ...set) any {
			return charttest.At(tc.render(values...).Objects(t).Get(t, tc.kind, tc.object), "spec")
		}
		charttest.Equal(t, tc.name+" unset", spec(), tc.unset)
		charttest.Equal(t, tc.name+" null", spec(set{tc.setting: "null"}), "{"+redirect+"}")
		charttest.Equal(t, tc.name+" set", spec(set{tc.setting: "custom-tls"}), "{"+redirect+", sslPolicy: custom-tls}")
		charttest.Equal(t, tc.name+" detached", spec(set{tc.setting: ""}), "{"+redirect+", sslPolicy: ''}")
		for _, invalid := range []string{"123", "Invalid_Policy"} {
			tc.render(set{tc.setting: invalid}).Refused(t, "sslPolicy")
		}
	}
	if umbrella(gce).Objects(t).Find("GCPGatewayPolicy", "preview-gateway") != nil {
		t.Error("the preview gateway has a TLS policy nobody chose")
	}
	policy := umbrella(gce, set{"previewGateway.sslPolicy": "custom-tls"}).Objects(t).Get(t, "GCPGatewayPolicy", "preview-gateway")
	charttest.Equal(t, "preview", charttest.At(policy, "spec"), "{default: {sslPolicy: custom-tls}, targetRef: {group: gateway.networking.k8s.io, kind: Gateway, name: preview-gateway}}")
	umbrella(gce, set{"previewGateway.sslPolicy": "Invalid_Policy"}).Refused(t, "sslPolicy")
}

func TestPreviewGatewayServesOnlyItsWildcardHost(t *testing.T) {
	t.Parallel()
	if umbrella(previewGateway, set{"previewGateway.enabled": "false"}).Text(t) != umbrella().Text(t) {
		t.Error("a disabled preview gateway changes the chart")
	}
	objects := umbrella(previewGateway).Objects(t)
	gateway := objects.Get(t, "Gateway", "preview-gateway")
	charttest.Equal(t, "certificate", charttest.At(gateway, "metadata.annotations"), "{networking.gke.io/certmap: previews-example-map}")
	charttest.Equal(t, "listeners", charttest.At(gateway, "spec.listeners"),
		"[{name: https, protocol: HTTPS, port: 443, hostname: '*.previews.example.com', allowedRoutes: {namespaces: {from: Same}}}]")
	route := objects.Get(t, "HTTPRoute", "preview-gateway")
	charttest.Equal(t, "hosts", charttest.At(route, "spec.hostnames"), "['*.previews.example.com']")
	charttest.Equal(t, "backends", charttest.At(route, "spec.rules"), "[{backendRefs: [{name: preview-gateway-backend, port: 80}]}]")
	charttest.Equal(t, "service", charttest.At(objects.Get(t, "Service", "preview-gateway-backend"), "spec"), "{type: ClusterIP, selector: {app: octogee-api}, ports: [{name: http, port: 80, targetPort: http}]}")
	charttest.Equal(t, "Cloud Armor", charttest.At(objects.Get(t, "GCPBackendPolicy", "preview-gateway-backend"), "spec.default"),
		"{securityPolicy: previews-example-policy, logging: {enabled: true, sampleRate: 1000000}, timeoutSec: 120}")
	charttest.Equal(t, "health check", charttest.At(objects.Get(t, "HealthCheckPolicy", "preview-gateway-backend"), "spec.default.config"),
		"{type: HTTP, httpHealthCheck: {portSpecification: USE_SERVING_PORT, requestPath: /health}}")
	for _, field := range []string{"domain", "certificateMapName", "staticIpName", "securityPolicyName"} {
		t.Run("no "+field, func(t *testing.T) {
			t.Parallel()
			umbrella(previewGateway, set{"previewGateway." + field: ""}).Refused(t, field)
		})
	}
	for _, domain := range []string{"*.previews.example.com", "https://previews.example.com", "Previews.Example.com", "previews.example.com."} {
		t.Run(domain, func(t *testing.T) {
			t.Parallel()
			umbrella(previewGateway, set{"previewGateway.domain": domain}).Refused(t, "domain")
		})
	}
}

var warmRoot = regexp.MustCompile(`([ "])(/(?:usr|opt|octogee)\b)`)

func TestBalloonWarmsTheRuntimeItsImageHas(t *testing.T) {
	t.Parallel()
	if umbrella().Objects(t).Find("Deployment", "octogee-builder-balloon") != nil {
		t.Error("the balloon runs without replicas")
	}
	script := charttest.Text(mainContainer(t, deployment(t, umbrella(set{"builderBalloon.replicas": "1"}), "octogee-builder-balloon")), "command.2")
	for name, tc := range map[string]struct {
		runtimes []string
		ok       bool
		output   string
	}{
		"compiled": {[]string{"/opt/openclaw-aot"}, true, "warmed 12 roots"},
		"node":     {[]string{"/usr/local/lib/node_modules/openclaw"}, false, "is missing from the image"},
		"both":     {[]string{"/opt/openclaw-aot", "/usr/local/lib/node_modules/openclaw"}, true, "warmed 12 roots"},
		"none":     {nil, false, "is missing from the image"},
	} {
		root := t.TempDir()
		start := strings.Index(script, `roots="`) + len(`roots="`)
		for _, path := range strings.Fields(script[start : start+strings.Index(script[start:], `"`)]) {
			writeFile(t, filepath.Join(root, path, "file"), "x")
		}
		for _, path := range tc.runtimes {
			writeFile(t, filepath.Join(root, path, "file"), "x")
		}
		local := warmRoot.ReplaceAllString(script, "${1}"+root+"${2}")
		cmd := exec.Command("sh", "-c", strings.ReplaceAll(local, "exec sleep infinity", "exit 0"))
		output, err := cmd.CombinedOutput()
		if (err == nil) != tc.ok || !strings.Contains(string(output), tc.output) {
			t.Errorf("%s: %v\n%s", name, err, output)
		}
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}
