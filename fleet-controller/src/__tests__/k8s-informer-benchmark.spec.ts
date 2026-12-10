import { gzipSync } from "node:zlib";
import { describe, expect, it, vi } from "vitest";
import {
  APPLY_PATCH_JSON,
  createFleetK8sInformerCache,
  createK8sApiClient,
  type K8sHttpRequest,
  type K8sTransport,
} from "../k8s-api-client.js";
import {
  mergeFleetRules,
  syncEdgeIngress,
  type IngressRule,
  type KubectlSubprocess,
} from "../fleet-ingress.js";
import { createHelmSubprocessRunner, type HelmSubprocess } from "../helm-runner.js";
import { createFleetInformer } from "../fleet-informer.js";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { createScriptedWatches, storeWithScriptedWatches } from "./fixtures/scripted-watches.js";

const NS = "octogee";
const API_HOST = "api.octogee.com";
const PREVIEW_HOST = "preview.octogee.com";
const FIELD_MANAGER = "octogee-fleet-controller";

const BASE_RULES: IngressRule[] = [
  {
    host: API_HOST,
    http: {
      paths: [
        { path: "/g/*", pathType: "ImplementationSpecific", backend: { service: { name: "gateway-router", port: { name: "http" } } } },
        { path: "/api/*", pathType: "ImplementationSpecific", backend: { service: { name: "octogee-api", port: { name: "http" } } } },
      ],
    },
  },
  {
    host: PREVIEW_HOST,
    http: {
      paths: [
        { path: "/g/*", pathType: "ImplementationSpecific", backend: { service: { name: "gateway-router", port: { name: "http" } } } },
      ],
    },
  },
];

function encodeHelmReleaseSecret(gatewayId: string, version = 1, status = "deployed") {
  const releaseName = `octogee-gw-${gatewayId}`;
  const release = {
    name: releaseName,
    version,
    info: { status },
    config: {
      gatewayId,
      gatewayClass: "shared",
      imageTag: "abc1234",
      image: { repository: "ghcr.io/octogee-ai/octogee-gateway", tag: "abc1234" },
      replicas: 1,
    },
    manifest: `kind: Deployment\nmetadata:\n  name: octogee-gateway-${gatewayId}\n`,
  };
  const encoded = Buffer.from(
    gzipSync(Buffer.from(JSON.stringify(release), "utf8")).toString("base64"),
    "utf8",
  ).toString("base64");
  return {
    apiVersion: "v1",
    kind: "Secret",
    metadata: {
      name: `sh.helm.release.v1.${releaseName}.v${version}`,
      namespace: NS,
      resourceVersion: String(version),
      labels: {
        owner: "helm",
        name: releaseName,
        version: String(version),
        status,
      },
    },
    data: { release: encoded },
  };
}

describe("500-gateway native K8s informer & ingress steady-state benchmark", () => {
  it("reconciles 500 gateways with zero kubectl and zero helm subprocess spawns on steady-state passes", async () => {
    const gatewayCount = 500;
    const gateways = Array.from({ length: gatewayCount }, (_, i) => ({
      gatewayId: `gw-${String(i).padStart(4, "0")}`,
    }));
    const helmSecrets = gateways.map((gw) => encodeHelmReleaseSecret(gw.gatewayId));
    const desiredRules = mergeFleetRules(BASE_RULES, {
      apiHost: API_HOST,
      previewHost: PREVIEW_HOST,
      gateways,
      gatewayEdgePort: 3001,
      previewPort: 9080,
    });

    const ssaPatches: K8sHttpRequest[] = [];
    let liveIngress = {
      apiVersion: "networking.k8s.io/v1",
      kind: "Ingress",
      metadata: {
        name: "octogee-edge-ingress",
        namespace: NS,
        resourceVersion: "1",
        managedFields: [] as Array<{ manager?: string; operation?: string }>,
      },
      spec: { rules: [] as IngressRule[] },
    };

    const transport: K8sTransport = {
      request: async (req) => {
        if (req.method === "GET" && req.path === `/api/v1/namespaces/${NS}/secrets`) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({ metadata: { resourceVersion: "100" }, items: helmSecrets }),
          };
        }
        if (req.method === "GET" && req.path === `/api/v1/namespaces/${NS}/configmaps`) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({
              metadata: { resourceVersion: "100" },
              items: [{
                apiVersion: "v1",
                kind: "ConfigMap",
                metadata: { name: "octogee-edge-routes", namespace: NS, resourceVersion: "1" },
                data: { "routes.json": JSON.stringify(BASE_RULES) },
              }],
            }),
          };
        }
        if (req.method === "GET" && req.path === `/apis/networking.k8s.io/v1/namespaces/${NS}/ingresses`) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({ metadata: { resourceVersion: "100" }, items: [liveIngress] }),
          };
        }
        if (req.method === "GET" && (req.path.endsWith("/pods") || req.path.endsWith("/deployments"))) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({ metadata: { resourceVersion: "100" }, items: [] }),
          };
        }
        if (req.method === "PATCH" && req.path === `/apis/networking.k8s.io/v1/namespaces/${NS}/ingresses/octogee-edge-ingress`) {
          ssaPatches.push(req);
          const body = JSON.parse(req.body ?? "{}") as { spec?: { rules?: IngressRule[] } };
          liveIngress = {
            ...liveIngress,
            metadata: {
              ...liveIngress.metadata,
              resourceVersion: "2",
              managedFields: [{ manager: FIELD_MANAGER, operation: "Apply" }],
            },
            spec: { rules: body.spec?.rules ?? desiredRules },
          };
          return { status: 200, headers: {}, body: JSON.stringify(liveIngress) };
        }
        return { status: 404, headers: {}, body: JSON.stringify({ reason: "NotFound" }) };
      },
      watch: async (req) => ({
        lines: {
          [Symbol.asyncIterator]: () => ({
            next: async () => {
              await new Promise<void>((resolve) => {
                req.signal?.addEventListener("abort", () => resolve(), { once: true });
              });
              return { done: true as const, value: undefined };
            },
          }),
        },
        close: () => {},
      }),
    };

    const k8sClient = createK8sApiClient(transport);
    const watches = createScriptedWatches();
    const store = storeWithScriptedWatches(createDocumentFixtureStore({}), watches);
    const k8sCache = createFleetK8sInformerCache({ client: k8sClient, namespace: NS, log: vi.fn() });
    const informer = createFleetInformer({ store, log: vi.fn(), k8sCache });
    await k8sCache.waitForSync();

    const runHelm = vi.fn<HelmSubprocess>(async () => {
      throw new Error("helm subprocess must not be spawned on steady-state read");
    });
    const runKubectl = vi.fn<KubectlSubprocess>(async () => {
      throw new Error("kubectl subprocess must not be spawned when native K8s client is active");
    });

    const helm = createHelmSubprocessRunner({
      runHelm,
      runKubectl,
      k8sClient,
      k8sCache,
      log: vi.fn(),
    });

    const firstSync = await syncEdgeIngress({
      k8sClient,
      k8sCache,
      runKubectl,
      ingressName: "octogee-edge-ingress",
      namespace: NS,
      baseRoutesConfigMap: "octogee-edge-routes",
      apiHost: API_HOST,
      previewHost: PREVIEW_HOST,
      gatewayEdgePort: 3001,
      previewPort: 9080,
      desiredGateways: gateways,
      fieldManager: FIELD_MANAGER,
      log: vi.fn(),
    });
    expect(firstSync.changed).toBe(true);
    expect(ssaPatches).toHaveLength(1);
    expect(ssaPatches[0]!.headers?.["content-type"]).toBe(APPLY_PATCH_JSON);
    expect(ssaPatches[0]!.query).toEqual({ fieldManager: FIELD_MANAGER, force: "true" });

    k8sCache.upsertCachedIngress(liveIngress);

    const startedAt = performance.now();
    const deployed = await helm.readDeployedInstances({ namespace: NS });
    const pending = await helm.listPendingReleases({ namespace: NS });
    const single = await helm.readDeployedInstance({ namespace: NS, gatewayId: "gw-0250" });
    const steadySync = await syncEdgeIngress({
      k8sClient,
      k8sCache,
      runKubectl,
      ingressName: "octogee-edge-ingress",
      namespace: NS,
      baseRoutesConfigMap: "octogee-edge-routes",
      apiHost: API_HOST,
      previewHost: PREVIEW_HOST,
      gatewayEdgePort: 3001,
      previewPort: 9080,
      desiredGateways: gateways,
      fieldManager: FIELD_MANAGER,
      log: vi.fn(),
    });
    const elapsedMs = performance.now() - startedAt;

    expect(Object.keys(deployed)).toHaveLength(500);
    expect(single?.gatewayId).toBe("gw-0250");
    expect(pending).toEqual([]);
    expect(steadySync.changed).toBe(false);
    expect(ssaPatches).toHaveLength(1);
    expect(runHelm).not.toHaveBeenCalled();
    expect(runKubectl).not.toHaveBeenCalled();
    expect(elapsedMs).toBeLessThan(250);

    informer.stop();
  });
});
