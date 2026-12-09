import { gzipSync } from "node:zlib";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it, vi } from "vitest";
import {
  APPLY_PATCH_JSON,
  DEFAULT_SSA_FIELD_MANAGER,
  K8sApiError,
  applyManifestsServerSide,
  createK8sApiClient,
  createK8sResourceInformer,
  decodeHelmReleaseSecret,
  k8sResourcePath,
  loadInClusterK8sConfig,
  parseRenderedManifests,
  type K8sHttpRequest,
  type K8sHttpResponse,
  type K8sObject,
  type K8sTransport,
} from "../k8s-api-client.js";

function encodeHelmRelease(release: {
  name: string;
  version: number;
  info: { status: string };
  config: Record<string, unknown>;
  manifest: string;
}): string {
  const gzipped = gzipSync(Buffer.from(JSON.stringify(release), "utf8"));
  const innerBase64 = gzipped.toString("base64");
  return Buffer.from(innerBase64, "utf8").toString("base64");
}

function makeFakeTransport(handler: {
  request: (req: K8sHttpRequest) => Promise<K8sHttpResponse>;
  watch?: (req: Omit<K8sHttpRequest, "method" | "body">) => Promise<{ lines: AsyncIterable<string>; close: () => void }>;
}): K8sTransport {
  return {
    request: handler.request,
    watch: handler.watch ?? (async () => ({
      lines: (async function* () {})(),
      close: () => {},
    })),
  };
}

describe("loadInClusterK8sConfig", () => {
  it("loads in-cluster host, port, bearer token, and CA cert from serviceaccount files", async () => {
    const dir = await mkdtemp(join(tmpdir(), "k8s-sa-"));
    try {
      const tokenPath = join(dir, "token");
      const caPath = join(dir, "ca.crt");
      await writeFile(tokenPath, "sa-jwt-token-123\n");
      await writeFile(caPath, "-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----\n");

      const config = loadInClusterK8sConfig({
        env: { KUBERNETES_SERVICE_HOST: "10.96.0.1", KUBERNETES_SERVICE_PORT: "443" },
        tokenPath,
        caPath,
      });

      expect(config).not.toBeNull();
      expect(config!.baseUrl).toBe("https://10.96.0.1:443");
      expect(config!.readToken()).toBe("sa-jwt-token-123");
      expect(config!.caCert).toContain("BEGIN CERTIFICATE");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("returns null outside a Kubernetes cluster", () => {
    expect(loadInClusterK8sConfig({ env: {} })).toBeNull();
  });
});

describe("K8sApiClient Server-Side Apply and REST operations", () => {
  it("sends PATCH with application/apply-patch+json, fieldManager, and force=true", async () => {
    const requests: K8sHttpRequest[] = [];
    const transport = makeFakeTransport({
      request: async (req) => {
        requests.push(req);
        return {
          status: 200,
          headers: {},
          body: req.body ?? "{}",
        };
      },
    });
    const client = createK8sApiClient(transport);
    const manifest = {
      apiVersion: "networking.k8s.io/v1",
      kind: "Ingress",
      metadata: { name: "octogee-edge-ingress", namespace: "octogee" },
      spec: { rules: [] },
    };

    const applied = await client.serverSideApply(
      "/apis/networking.k8s.io/v1/namespaces/octogee/ingresses/octogee-edge-ingress",
      manifest,
    );

    expect(applied).toEqual(manifest);
    expect(requests).toHaveLength(1);
    expect(requests[0]!.method).toBe("PATCH");
    expect(requests[0]!.query).toEqual({
      fieldManager: DEFAULT_SSA_FIELD_MANAGER,
      force: "true",
    });
    expect(requests[0]!.headers?.["content-type"]).toBe(APPLY_PATCH_JSON);
  });

  it("returns null on 404 for get() and throws K8sApiError for other status codes", async () => {
    const transport = makeFakeTransport({
      request: async (req) => {
        if (req.path.endsWith("/missing")) {
          return { status: 404, headers: {}, body: JSON.stringify({ reason: "NotFound" }) };
        }
        return { status: 403, headers: {}, body: JSON.stringify({ reason: "Forbidden", message: "denied" }) };
      },
    });
    const client = createK8sApiClient(transport);

    expect(await client.get("/api/v1/namespaces/octogee/configmaps/missing")).toBeNull();
    await expect(client.get("/api/v1/namespaces/octogee/configmaps/secret")).rejects.toBeInstanceOf(K8sApiError);
  });

  it("parses multi-document rendered Helm YAML manifests and applies them via SSA", async () => {
    const renderedYaml = `
---
# Source: octogee-gateway/templates/configmap.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: gw-config
  labels:
    app: octogee-gateway
data:
  mode: "shared"
  retries: "3"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: octogee-gateway-gw1
  namespace: octogee
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: gateway
          image: ghcr.io/octogee-ai/octogee-gateway:v1
`;
    const manifests = parseRenderedManifests(renderedYaml);
    expect(manifests).toHaveLength(2);
    expect(k8sResourcePath(manifests[0]!, "octogee")).toBe("/api/v1/namespaces/octogee/configmaps/gw-config");
    expect(k8sResourcePath(manifests[1]!, "octogee")).toBe("/apis/apps/v1/namespaces/octogee/deployments/octogee-gateway-gw1");

    const appliedPaths: string[] = [];
    const transport = makeFakeTransport({
      request: async (req) => {
        appliedPaths.push(`${req.method}:${req.path}:${req.headers?.["content-type"]}:${req.query?.fieldManager}:${req.query?.force}`);
        return { status: 200, headers: {}, body: req.body ?? "{}" };
      },
    });
    const count = await applyManifestsServerSide(createK8sApiClient(transport), manifests, {
      defaultNamespace: "octogee",
    });

    expect(count).toBe(2);
    expect(appliedPaths).toEqual([
      `PATCH:/api/v1/namespaces/octogee/configmaps/gw-config:${APPLY_PATCH_JSON}:octogee-fleet-controller:true`,
      `PATCH:/apis/apps/v1/namespaces/octogee/deployments/octogee-gateway-gw1:${APPLY_PATCH_JSON}:octogee-fleet-controller:true`,
    ]);
  });

  it("parses real octogee-gateway-shaped YAML including sequence block scalars, blank lines, flow arrays/maps, and zero-indented sequences", () => {
    const gatewayYaml = `
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: octogee-gateway-gw-test
  namespace: octogee
  labels: { app: octogee-gateway, gateway-id: gw-test }
spec:
  replicas: 1
  template:
    spec:
      initContainers:
      - name: boot
        command:
        - /bin/sh
        - -c
        - |
          set -eu
          echo "line one"

          echo "line after blank"
      containers:
      - name: gateway
        image: ghcr.io/octogee-ai/octogee-gateway:abc1234
        securityContext:
          capabilities:
            drop: [ALL]
      - name: gateway-edge
        image: ghcr.io/octogee-ai/gateway-edge:abc1234
      volumes:
      - name: home
        emptyDir: {}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: octogee-gateway-gw-test
  namespace: octogee
spec:
  podSelector:
    matchLabels: { app: octogee-gateway }
  policyTypes: [Ingress, Egress]
`;

    const manifests = parseRenderedManifests(gatewayYaml);
    expect(manifests).toHaveLength(2);

    const deployment = manifests[0] as Record<string, any>;
    expect(deployment.kind).toBe("Deployment");
    expect(deployment.metadata.labels).toEqual({ app: "octogee-gateway", "gateway-id": "gw-test" });
    const podSpec = deployment.spec.template.spec;
    expect(podSpec.initContainers).toHaveLength(1);
    expect(podSpec.initContainers[0].command[2]).toContain('echo "line one"\n\necho "line after blank"\n');
    expect(podSpec.containers).toHaveLength(2);
    expect(podSpec.containers[0].name).toBe("gateway");
    expect(podSpec.containers[0].securityContext.capabilities.drop).toEqual(["ALL"]);
    expect(podSpec.containers[1].name).toBe("gateway-edge");
    expect(podSpec.volumes).toEqual([{ name: "home", emptyDir: {} }]);

    const netpol = manifests[1] as Record<string, any>;
    expect(netpol.kind).toBe("NetworkPolicy");
    expect(netpol.spec.policyTypes).toEqual(["Ingress", "Egress"]);
  });
});

describe("K8sResourceInformer", () => {
  it("lists initial objects, applies ADDED/MODIFIED/DELETED/BOOKMARK watch events, and recovers from 410 Gone", async () => {
    let listCalls = 0;
    let watchCalls = 0;
    const watchVersions: string[] = [];

    const transport = makeFakeTransport({
      request: async () => {
        listCalls += 1;
        if (listCalls === 1) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({
              metadata: { resourceVersion: "10" },
              items: [{ metadata: { name: "cm-a", resourceVersion: "10" }, data: { v: "1" } }],
            }),
          };
        }
        return {
          status: 200,
          headers: {},
          body: JSON.stringify({
            metadata: { resourceVersion: "50" },
            items: [{ metadata: { name: "cm-relisted", resourceVersion: "50" }, data: { v: "2" } }],
          }),
        };
      },
      watch: async (req) => {
        watchCalls += 1;
        watchVersions.push(req.query?.resourceVersion ?? "");
        const currentCall = watchCalls;
        return {
          lines: (async function* () {
            if (currentCall === 1) {
              yield JSON.stringify({
                type: "ADDED",
                object: { metadata: { name: "cm-b", resourceVersion: "11" }, data: { v: "b" } },
              });
              yield JSON.stringify({
                type: "MODIFIED",
                object: { metadata: { name: "cm-a", resourceVersion: "12" }, data: { v: "1-updated" } },
              });
              yield JSON.stringify({
                type: "DELETED",
                object: { metadata: { name: "cm-b", resourceVersion: "13" } },
              });
              yield JSON.stringify({
                type: "BOOKMARK",
                object: { metadata: { name: "", resourceVersion: "14" } },
              });
              yield JSON.stringify({
                type: "ERROR",
                object: { kind: "Status", status: "Failure", code: 410, reason: "Expired" },
              });
              return;
            }
            await new Promise<void>((resolve) => {
              req.signal?.addEventListener("abort", () => resolve(), { once: true });
            });
          })(),
          close: () => {},
        };
      },
    });

    const informer = createK8sResourceInformer<K8sObject & { data?: Record<string, string> }>({
      client: createK8sApiClient(transport),
      path: "/api/v1/namespaces/octogee/configmaps",
      initialRetryMs: 5,
      maxRetryMs: 20,
      log: vi.fn(),
    });

    await informer.waitForSync();
    await vi.waitFor(() => expect(listCalls).toBe(2));
    expect(informer.get("cm-relisted")?.data?.v).toBe("2");
    expect(informer.get("cm-a")).toBeUndefined();
    expect(watchVersions[0]).toBe("10");
    expect(watchVersions[1]).toBe("50");

    informer.stop();
  });
});

describe("decodeHelmReleaseSecret", () => {
  it("decodes standard Helm v3/v4 double-base64 gzipped release secrets", () => {
    const encoded = encodeHelmRelease({
      name: "octogee-gw-shared-001",
      version: 3,
      info: { status: "deployed" },
      config: {
        gatewayId: "shared-001",
        imageTag: "abc1234",
        image: { repository: "ghcr.io/octogee-ai/octogee-gateway" },
      },
      manifest: "kind: Deployment\n",
    });

    const decoded = decodeHelmReleaseSecret({
      apiVersion: "v1",
      kind: "Secret",
      metadata: {
        name: "sh.helm.release.v1.octogee-gw-shared-001.v3",
        namespace: "octogee",
        labels: { owner: "helm", name: "octogee-gw-shared-001", version: "3", status: "deployed" },
      },
      data: { release: encoded },
    });

    expect(decoded).toEqual({
      name: "octogee-gw-shared-001",
      version: 3,
      status: "deployed",
      config: {
        gatewayId: "shared-001",
        imageTag: "abc1234",
        image: { repository: "ghcr.io/octogee-ai/octogee-gateway" },
      },
      manifest: "kind: Deployment\n",
    });
  });

  it("renders Helm template and applies manifests via native K8s SSA when applyViaServerSideApply is enabled", async () => {
    const { createHelmSubprocessRunner } = await import("../helm-runner.js");
    const patches: K8sHttpRequest[] = [];
    const transport = makeFakeTransport({
      request: async (req) => {
        if (req.method === "PATCH") patches.push(req);
        return { status: 200, headers: {}, body: req.body ?? "{}" };
      },
    });
    const runHelm = vi.fn(async (args: string[]) => {
      if (args[0] === "status") {
        return { stdout: "", stderr: "Error: release: not found", code: 1 };
      }
      if (args[0] === "template") {
        return {
          stdout: [
            "apiVersion: v1",
            "kind: Service",
            "metadata:",
            "  name: gateway-gw1",
            "  namespace: octogee",
            "spec:",
            "  type: ClusterIP",
            "---",
            "apiVersion: apps/v1",
            "kind: Deployment",
            "metadata:",
            "  name: octogee-gateway-gw1",
            "  namespace: octogee",
            "spec:",
            "  replicas: 1",
          ].join("\n"),
          stderr: "",
          code: 0,
        };
      }
      throw new Error(`unexpected helm call: ${args.join(" ")}`);
    });

    const runner = createHelmSubprocessRunner({
      runHelm,
      k8sClient: createK8sApiClient(transport),
      applyViaServerSideApply: true,
      log: vi.fn(),
    });

    await runner.upsertInstance({
      namespace: "octogee",
      gatewayId: "gw1",
      imageRepository: "ghcr.io/octogee-ai/octogee-gateway",
      imageTag: "abc1234",
      chartPath: "/charts/octogee-gateway",
    });

    expect(runHelm).toHaveBeenCalledWith(expect.arrayContaining(["template", "octogee-gw-gw1"]));
    expect(patches).toHaveLength(2);
    for (const patch of patches) {
      expect(patch.method).toBe("PATCH");
      expect(patch.headers?.["content-type"]).toBe(APPLY_PATCH_JSON);
      expect(patch.query).toEqual({ fieldManager: DEFAULT_SSA_FIELD_MANAGER, force: "true" });
    }
  });

  it("evicts deleted Helm release secrets from decoded cache and skips caching when resourceVersion is empty", async () => {
    const { createFleetK8sInformerCache } = await import("../k8s-api-client.js");
    const secretV1 = {
      apiVersion: "v1",
      kind: "Secret",
      metadata: {
        name: "sh.helm.release.v1.octogee-gw-evict.v1",
        namespace: "octogee",
        resourceVersion: "1",
        labels: { owner: "helm", name: "octogee-gw-evict", version: "1", status: "deployed" },
      },
      data: {
        release: encodeHelmRelease({
          name: "octogee-gw-evict",
          version: 1,
          info: { status: "deployed" },
          config: { gatewayId: "evict", imageTag: "v1", image: { repository: "repo" } },
          manifest: "kind: Deployment\n",
        }),
      },
    };
    const secretNoRvV1 = {
      ...secretV1,
      metadata: { ...secretV1.metadata, name: "sh.helm.release.v1.octogee-gw-norv.v1", resourceVersion: "", labels: { owner: "helm", name: "octogee-gw-norv", version: "1", status: "deployed" } },
      data: {
        release: encodeHelmRelease({
          name: "octogee-gw-norv",
          version: 1,
          info: { status: "deployed" },
          config: { gatewayId: "norv", imageTag: "v1", image: { repository: "repo" } },
          manifest: "kind: Deployment\n",
        }),
      },
    };
    const secretNoRvUpdated = {
      ...secretNoRvV1,
      data: {
        release: encodeHelmRelease({
          name: "octogee-gw-norv",
          version: 1,
          info: { status: "deployed" },
          config: { gatewayId: "norv", imageTag: "v2", image: { repository: "repo" } },
          manifest: "kind: Deployment\n",
        }),
      },
    };

    let pushSecretEvent!: (line: string) => void;
    const transport = makeFakeTransport({
      request: async (req) => {
        if (req.path.endsWith("/secrets")) {
          return {
            status: 200,
            headers: {},
            body: JSON.stringify({ metadata: { resourceVersion: "10" }, items: [secretV1, secretNoRvV1] }),
          };
        }
        return { status: 200, headers: {}, body: JSON.stringify({ metadata: { resourceVersion: "10" }, items: [] }) };
      },
      watch: async (req) => {
        if (!req.path.endsWith("/secrets")) {
          return {
            lines: {
              [Symbol.asyncIterator]: () => ({
                next: async () => {
                  await new Promise<void>((resolve) => req.signal?.addEventListener("abort", () => resolve(), { once: true }));
                  return { done: true as const, value: undefined };
                },
              }),
            },
            close: () => {},
          };
        }
        const queue: string[] = [];
        let notify: (() => void) | null = null;
        pushSecretEvent = (line: string) => {
          queue.push(line);
          const fn = notify;
          notify = null;
          fn?.();
        };
        return {
          lines: (async function* () {
            while (!req.signal?.aborted) {
              if (queue.length > 0) {
                yield queue.shift()!;
                continue;
              }
              await new Promise<void>((resolve) => {
                notify = resolve;
                req.signal?.addEventListener("abort", () => resolve(), { once: true });
              });
            }
          })(),
          close: () => {},
        };
      },
    });

    const cache = createFleetK8sInformerCache({
      client: createK8sApiClient(transport),
      namespace: "octogee",
      log: vi.fn(),
    });
    await cache.waitForSync();

    expect(cache.getHelmRelease("octogee-gw-evict")?.config.imageTag).toBe("v1");
    expect(cache.getHelmRelease("octogee-gw-norv")?.config.imageTag).toBe("v1");

    pushSecretEvent(JSON.stringify({ type: "DELETED", object: secretV1 }));
    pushSecretEvent(JSON.stringify({ type: "MODIFIED", object: secretNoRvUpdated }));

    await vi.waitFor(() => {
      expect(cache.getHelmRelease("octogee-gw-evict")).toBeNull();
      expect(cache.getHelmRelease("octogee-gw-norv")?.config.imageTag).toBe("v2");
    });

    cache.stop();
  });
});
