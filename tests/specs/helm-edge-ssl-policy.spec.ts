import { spawnSync } from "node:child_process";
import * as path from "node:path";
import { describe, expect, it } from "vitest";
import { parseAllDocuments } from "yaml";

import { useUmbrellaChart } from "./helpers/umbrella-chart";

const REPO_ROOT = path.resolve(__dirname, "../..");
const MONITORING_CHART = path.join(REPO_ROOT, "charts/monitoring");
const chart = useUmbrellaChart("octogee-edge-ssl-policy-");

interface Resource {
  apiVersion: string;
  kind: string;
  metadata: { name: string; labels?: Record<string, string> };
  spec: Record<string, unknown>;
}

const EDGE_INGRESS_BASE = [
  "global:",
  "  ingressClassName: gce",
  "edgeIngress:",
  "  enabled: true",
  "  staticIpName: edge-example-ip",
  "  managedCertificates: [api-cert]",
  "  hosts:",
  "    api: api.example.com",
  "    git: git.example.com",
  "    mattermost: chat.example.com",
  "    preview: preview.example.com",
].join("\n");

const PREVIEW_GATEWAY_BASE = [
  "previewGateway:",
  "  enabled: true",
  "  domain: previews.example.com",
  "  certificateMapName: previews-example-map",
  "  staticIpName: previews-example-ip",
  "  securityPolicyName: previews-example-policy",
].join("\n");

function parseResources(rendered: string): Resource[] {
  return parseAllDocuments(rendered)
    .map((doc) => doc.toJS() as Resource | null)
    .filter((doc): doc is Resource => doc !== null);
}

function findResource(rendered: string, kind: string, name: string): Resource | undefined {
  return parseResources(rendered).find((doc) => doc.kind === kind && doc.metadata.name === name);
}

function renderMonitoringChart(valuesYaml: string): string {
  const result = spawnSync(
    "helm",
    ["template", "grafana", MONITORING_CHART, "--namespace", "monitoring", "-f", "-"],
    { input: valuesYaml, encoding: "utf-8" },
  );
  if (result.status !== 0) {
    throw new Error(`helm template failed (status=${result.status}):\n${result.stderr}`);
  }
  return result.stdout;
}

describe("optional GCP SSL Policy wiring across edge charts", () => {
  describe("charts/octogee edgeIngress FrontendConfig", () => {
    it("omits spec.sslPolicy when unset or null", () => {
      for (const extraValues of [EDGE_INGRESS_BASE, `${EDGE_INGRESS_BASE}\n  sslPolicy: null`]) {
        const frontend = findResource(
          chart.helmTemplate({ extraValues }),
          "FrontendConfig",
          "octogee-https-redirect",
        );
        expect(frontend).toBeDefined();
        expect(frontend!.apiVersion).toBe("networking.gke.io/v1beta1");
        expect(frontend!.spec).toEqual({
          redirectToHttps: {
            enabled: true,
            responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
          },
        });
      }
    });

    it("renders spec.sslPolicy on FrontendConfig/octogee-https-redirect when configured", () => {
      const frontend = findResource(
        chart.helmTemplate({ extraValues: `${EDGE_INGRESS_BASE}\n  sslPolicy: octogee-edge-tls` }),
        "FrontendConfig",
        "octogee-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
        sslPolicy: "octogee-edge-tls",
      });
    });

    it("renders explicit empty spec.sslPolicy to detach a previously attached policy", () => {
      const frontend = findResource(
        chart.helmTemplate({ extraValues: `${EDGE_INGRESS_BASE}\n  sslPolicy: ""` }),
        "FrontendConfig",
        "octogee-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
        sslPolicy: "",
      });
    });

    it.each(["123", '"Invalid_Policy"'])(
      "rejects invalid edgeIngress.sslPolicy value %s via values schema",
      (invalid) => {
        expect(() =>
          chart.helmTemplate({ extraValues: `${EDGE_INGRESS_BASE}\n  sslPolicy: ${invalid}` }),
        ).toThrow(/sslPolicy|schema|values don't meet/i);
      },
    );
  });

  describe("charts/octogee previewGateway GCPGatewayPolicy", () => {
    it("omits GCPGatewayPolicy when previewGateway.sslPolicy is unset, null, or empty", () => {
      for (const extraValues of [
        PREVIEW_GATEWAY_BASE,
        `${PREVIEW_GATEWAY_BASE}\n  sslPolicy: null`,
        `${PREVIEW_GATEWAY_BASE}\n  sslPolicy: ""`,
      ]) {
        const policies = parseResources(chart.helmTemplate({ extraValues })).filter(
          (doc) => doc.kind === "GCPGatewayPolicy",
        );
        expect(policies).toEqual([]);
      }
    });

    it("renders GCPGatewayPolicy targeting the Gateway when previewGateway.sslPolicy is set", () => {
      const out = chart.helmTemplate({
        extraValues: `${PREVIEW_GATEWAY_BASE}\n  sslPolicy: octogee-edge-tls`,
      });
      const policy = findResource(out, "GCPGatewayPolicy", "preview-gateway");
      expect(policy).toBeDefined();
      expect(policy!.apiVersion).toBe("networking.gke.io/v1");
      expect(policy!.spec).toEqual({
        default: {
          sslPolicy: "octogee-edge-tls",
        },
        targetRef: {
          group: "gateway.networking.k8s.io",
          kind: "Gateway",
          name: "preview-gateway",
        },
      });
    });

    it("omits GCPGatewayPolicy when previewGateway is disabled even if sslPolicy is set", () => {
      const disabled = `${PREVIEW_GATEWAY_BASE.replace("enabled: true", "enabled: false")}\n  sslPolicy: octogee-edge-tls`;
      const policies = parseResources(chart.helmTemplate({ extraValues: disabled })).filter(
        (doc) => doc.kind === "GCPGatewayPolicy",
      );
      expect(policies).toEqual([]);
    });

    it.each(["123", '"Invalid_Policy"'])(
      "rejects invalid previewGateway.sslPolicy value %s via values schema",
      (invalid) => {
        expect(() =>
          chart.helmTemplate({ extraValues: `${PREVIEW_GATEWAY_BASE}\n  sslPolicy: ${invalid}` }),
        ).toThrow(/sslPolicy|schema|values don't meet/i);
      },
    );
  });

  describe("charts/monitoring Grafana IAP FrontendConfig", () => {
    const monitoringBase = [
      "iap:",
      "  enabled: true",
      "  domain: grafana.example.com",
      "  ingress:",
      "    enabled: true",
    ].join("\n");

    it("defaults spec.sslPolicy to octogee-edge-tls when unset", () => {
      const frontend = findResource(
        renderMonitoringChart(monitoringBase),
        "FrontendConfig",
        "grafana-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.apiVersion).toBe("networking.gke.io/v1beta1");
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
        sslPolicy: "octogee-edge-tls",
      });
    });

    it("omits spec.sslPolicy when explicitly null", () => {
      const frontend = findResource(
        renderMonitoringChart(`${monitoringBase}\n    sslPolicy: null`),
        "FrontendConfig",
        "grafana-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.apiVersion).toBe("networking.gke.io/v1beta1");
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
      });
    });

    it("renders spec.sslPolicy on FrontendConfig/grafana-https-redirect when configured", () => {
      const frontend = findResource(
        renderMonitoringChart(`${monitoringBase}\n    sslPolicy: octogee-custom-tls-policy`),
        "FrontendConfig",
        "grafana-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
        sslPolicy: "octogee-custom-tls-policy",
      });
    });

    it("renders explicit empty spec.sslPolicy to detach a previously attached policy", () => {
      const frontend = findResource(
        renderMonitoringChart(`${monitoringBase}\n    sslPolicy: ""`),
        "FrontendConfig",
        "grafana-https-redirect",
      );
      expect(frontend).toBeDefined();
      expect(frontend!.spec).toEqual({
        redirectToHttps: {
          enabled: true,
          responseCodeName: "MOVED_PERMANENTLY_DEFAULT",
        },
        sslPolicy: "",
      });
    });

    it.each(["123", '"Invalid_Policy"'])(
      "rejects invalid iap.ingress.sslPolicy value %s via values schema",
      (invalid) => {
        expect(() =>
          renderMonitoringChart(`${monitoringBase}\n    sslPolicy: ${invalid}`),
        ).toThrow(/sslPolicy|schema|values don't meet/i);
      },
    );
  });

  describe("charts/octogee git.octogee.com edge routing", () => {
    it("routes edgeIngress.hosts.git exclusively to octogee-gitea-http:3000 and defers gitea-ingress when edgeIngress is enabled", () => {
      const rendered = chart.helmTemplate({
        extraValues: [
          EDGE_INGRESS_BASE,
          PREVIEW_GATEWAY_BASE,
          "gitea:",
          "  webIngress:",
          "    enabled: true",
          "    host: git.octogee.com",
          "    certName: gitea-cert",
          "    staticIpName: gitea-ip",
        ].join("\n"),
      });
      const resources = parseResources(rendered);
      const routesCm = resources.find(
        (doc) => doc.kind === "ConfigMap" && doc.metadata.name === "octogee-edge-routes",
      ) as (Resource & { data?: Record<string, string> }) | undefined;
      expect(routesCm).toBeDefined();

      const rules = JSON.parse(routesCm!.data!["routes.json"]!) as Array<{
        host: string;
        http: { paths: Array<{ path: string; pathType: string; backend: { service: { name: string; port: { name?: string; number?: number } } } }> };
      }>;
      const gitRules = rules.filter((r) => r.host === "git.example.com");
      expect(gitRules).toHaveLength(1);
      expect(gitRules[0]).toEqual({
        host: "git.example.com",
        http: {
          paths: [
            {
              path: "/*",
              pathType: "ImplementationSpecific",
              backend: { service: { name: "octogee-gitea-http", port: { number: 3000 } } },
            },
          ],
        },
      });
      const nonGitRules = rules.filter((r) => r.host !== "git.example.com");
      expect(nonGitRules.length).toBeGreaterThan(0);
      expect(nonGitRules.some((r) => r.host === "api.example.com")).toBe(true);
      expect(
        nonGitRules.filter((r) => r.http.paths.some((p) => p.backend.service.name === "octogee-gitea-http")),
      ).toEqual([]);
      const httpRoutes = resources.filter((doc) => doc.kind === "HTTPRoute");
      expect(httpRoutes.length).toBeGreaterThan(0);
      for (const route of httpRoutes) {
        const hostnames = (route.spec.hostnames as string[] | undefined) ?? [];
        const routeRules =
          (route.spec.rules as Array<{ backendRefs?: Array<{ name?: string; port?: number }> }> | undefined) ?? [];
        const backendRefs = routeRules.flatMap((rule) => rule.backendRefs ?? []);
        const giteaBackendRefs = backendRefs.filter((ref) => ref.name === "octogee-gitea-http");
        const refsGitea =
          giteaBackendRefs.length > 0 || JSON.stringify(route.spec.rules ?? []).includes("octogee-gitea-http");
        if (refsGitea) {
          expect(hostnames, `HTTPRoute/${route.metadata.name} must bind gitea only to git.example.com`).toEqual([
            "git.example.com",
          ]);
        }
        if (hostnames.some((hostname) => hostname === "git.example.com")) {
          expect(
            giteaBackendRefs.length,
            `HTTPRoute/${route.metadata.name} must route git.example.com to octogee-gitea-http:3000`,
          ).toBeGreaterThan(0);
          for (const ref of backendRefs) {
            expect(
              ref,
              `HTTPRoute/${route.metadata.name} must route git.example.com exclusively to octogee-gitea-http:3000`,
            ).toMatchObject({
              name: "octogee-gitea-http",
              port: 3000,
            });
          }
        }
      }
      const ingresses = resources.filter((doc) => doc.kind === "Ingress");
      expect(ingresses.length).toBeGreaterThan(0);
      for (const ingress of ingresses) {
        const defaultBackendService = (
          ingress.spec.defaultBackend as { service?: { name?: string } } | undefined
        )?.service?.name;
        expect(
          defaultBackendService,
          `Ingress/${ingress.metadata.name} must not expose octogee-gitea-http via spec.defaultBackend`,
        ).not.toBe("octogee-gitea-http");
        const ingressRules =
          (ingress.spec.rules as
            | Array<{
                host?: string;
                http?: { paths?: Array<{ backend?: { service?: { name?: string } } }> };
              }>
            | undefined) ?? [];
        const giteaRules = ingressRules.filter((rule) =>
          (rule.http?.paths ?? []).some((p) => p.backend?.service?.name === "octogee-gitea-http"),
        );
        expect(giteaRules, `Ingress/${ingress.metadata.name} must not expose octogee-gitea-http directly`).toEqual([]);
      }

      expect(findResource(rendered, "Ingress", "gitea-ingress")).toBeUndefined();
      expect(findResource(rendered, "Ingress", "octogee-edge-ingress")).toBeDefined();
      expect(findResource(rendered, "BackendConfig", "gitea-backend")).toBeDefined();
      expect(findResource(rendered, "ManagedCertificate", "gitea-cert")).toBeDefined();
    });
  });
});
