import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-edge-extra-api-routes-");

interface IngressPath {
  path: string;
  pathType: string;
  backend: {
    service: {
      name: string;
      port: { number?: number; name?: string };
    };
  };
}

interface IngressRule {
  host: string;
  http: { paths: IngressPath[] };
}

function edgeRoutes(extraValues: string): IngressRule[] {
  const cm = findDoc(chart.helmTemplate({ extraValues }), "ConfigMap", "octogee-edge-routes");
  expect(cm, "edgeIngress.enabled renders octogee-edge-routes ConfigMap").not.toBeNull();
  const parsed = parse(cm!) as { data: { "routes.json": string } };
  return JSON.parse(parsed.data["routes.json"]) as IngressRule[];
}

const BASE_EDGE_VALUES = [
  "edgeIngress:",
  "  enabled: true",
  "  hosts:",
  "    api: api.example.com",
  "    git: git.example.com",
  "    mattermost: mattermost.example.com",
  "    preview: preview.example.com",
];

function assertFleetPaths(paths: IngressPath[], gke: boolean) {
  const catchAll = paths.findIndex((entry) => entry.path === (gke ? "/api/*" : "/api"));
  expect(catchAll).toBeGreaterThan(0);
  for (const suffix of [
    "users", "users/*", "gateways", "gateways/*", "sizing-profiles/*",
    "fleet/state", "placement-automation", "placement-automation/owner",
    "shared-gateways", "shared-gateways/*", "gateway-releases/*",
  ]) {
    const path = "/api/admin/" + (gke ? suffix : suffix.replace(/\/\*$/, ""));
    const pathType = gke ? "ImplementationSpecific" : suffix.endsWith("/*") ? "Prefix" : "Exact";
    expect(paths.slice(0, catchAll)).toContainEqual({
      path, pathType, backend: { service: { name: "glm-controller", port: { name: "http" } } },
    });
  }
}

describe("octogee edgeIngress.extraApiRoutes", () => {
  it("renders identical base routes when extraApiRoutes is empty or omitted", () => {
    const omitted = edgeRoutes(BASE_EDGE_VALUES.join("\n"));
    const empty = edgeRoutes([...BASE_EDGE_VALUES, "  extraApiRoutes: []"].join("\n"));
    expect(empty).toEqual(omitted);
  });

  it("places extraApiRoutes before the /api/* catch-all on GKE and supports numeric and named ports", () => {
    const rules = edgeRoutes([
      "global:",
      "  ingressClassName: gce",
      ...BASE_EDGE_VALUES,
      "  extraApiRoutes:",
      "    - path: /api/link-preview",
      "      serviceName: external-api",
      "      servicePort: 3002",
      "    - path: /api/webhooks/*",
      "      serviceName: external-api",
      "      servicePort: http",
    ].join("\n"));

    const apiRule = rules.find((rule) => rule.host === "api.example.com");
    expect(apiRule).toBeDefined();
    const paths = apiRule!.http.paths;
    assertFleetPaths(paths, true);
    const linkPreviewIdx = paths.findIndex((entry) => entry.path === "/api/link-preview");
    const webhooksIdx = paths.findIndex((entry) => entry.path === "/api/webhooks/*");
    const apiCatchAllIdx = paths.findIndex((entry) => entry.path === "/api/*");

    expect(linkPreviewIdx).toBeGreaterThan(-1);
    expect(webhooksIdx).toBe(linkPreviewIdx + 1);
    expect(webhooksIdx).toBeLessThan(apiCatchAllIdx);

    expect(paths[linkPreviewIdx]).toEqual({
      path: "/api/link-preview",
      pathType: "ImplementationSpecific",
      backend: { service: { name: "external-api", port: { number: 3002 } } },
    });
    expect(paths[webhooksIdx]).toEqual({
      path: "/api/webhooks/*",
      pathType: "ImplementationSpecific",
      backend: { service: { name: "external-api", port: { name: "http" } } },
    });
  });

  it("normalizes wildcard paths for non-GKE ingresses and honors explicit pathType", () => {
    const rules = edgeRoutes([
      "global:",
      "  ingressClassName: traefik",
      ...BASE_EDGE_VALUES,
      "  extraApiRoutes:",
      "    - path: /api/link-preview",
      "      serviceName: external-api",
      "      servicePort: 3002",
      "    - path: /api/webhooks/*",
      "      serviceName: external-api",
      "      servicePort: 3002",
      "    - path: /api/custom",
      "      pathType: Prefix",
      "      serviceName: external-api",
      "      servicePort: 3002",
    ].join("\n"));

    const apiRule = rules.find((rule) => rule.host === "api.example.com");
    const paths = apiRule!.http.paths;
    const apiCatchAllIdx = paths.findIndex((entry) => entry.path === "/api");
    assertFleetPaths(paths, false);
    const extraSlice = paths.slice(apiCatchAllIdx - 3, apiCatchAllIdx);

    expect(extraSlice).toEqual([
      {
        path: "/api/link-preview",
        pathType: "Exact",
        backend: { service: { name: "external-api", port: { number: 3002 } } },
      },
      {
        path: "/api/webhooks",
        pathType: "Prefix",
        backend: { service: { name: "external-api", port: { number: 3002 } } },
      },
      {
        path: "/api/custom",
        pathType: "Prefix",
        backend: { service: { name: "external-api", port: { number: 3002 } } },
      },
    ]);
  });
});
