import { describe, expect, it } from "vitest";
import { spawnSync } from "node:child_process";
import * as path from "node:path";
import { parseAllDocuments } from "yaml";

import { useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-go-memory-limit-");
const DIGEST = `sha256:${"3".repeat(64)}`;
const GATEWAY_CHART = path.resolve(__dirname, "../../charts/octogee-gateway");

const ALL_GO_COMPONENTS: Record<string, string> = {
  "npmCacheProxy.enabled": "true",
  "npmCacheProxy.gcpServiceAccount": "npm-cache@example.iam.gserviceaccount.com",
  "npmCacheProxy.image.repository": "registry.example/npm-cache-proxy",
  "npmCacheProxy.image.tag": "ccccccc",
  "npmCacheProxy.image.digest": DIGEST,
  "provisioningService.enabled": "true",
  "provisioningService.image.repository": "registry.example/provisioning-service",
  "provisioningService.image.tag": "ccccccc",
  "provisioningService.image.digest": DIGEST,
  "global.platformState.expirySweepEnabled": "true",
  "global.ingressClassName": "gce",
  "edgeIngress.enabled": "true",
};

interface Container {
  name: string;
  env?: Array<{ name: string; value?: string }>;
  resources?: { limits?: { memory?: string } };
}

function containers(rendered: string): Map<string, Container> {
  const found = new Map<string, Container>();
  for (const doc of parseAllDocuments(rendered)) {
    const manifest = doc.toJS() as {
      kind?: string;
      metadata?: { name?: string };
      spec?: { template?: { spec?: { containers?: Container[] } }; jobTemplate?: { spec?: { template?: { spec?: { containers?: Container[] } } } } };
    } | null;
    const podSpec = manifest?.spec?.template?.spec ?? manifest?.spec?.jobTemplate?.spec?.template?.spec;
    for (const container of podSpec?.containers ?? []) {
      found.set(`${manifest!.kind}/${manifest!.metadata!.name}/${container.name}`, container);
    }
  }
  return found;
}

function goMemoryLimit(container: Container): string | undefined {
  return container.env?.find((entry) => entry.name === "GOMEMLIMIT")?.value;
}

function ninetyPercentOf(limit: string): string {
  const match = /^(\d+)(Mi|Gi)$/.exec(limit);
  if (!match) throw new Error(`unexpected memory limit ${limit}`);
  const mib = Number(match[1]) * (match[2] === "Gi" ? 1024 : 1);
  return `${Math.floor((mib * 9) / 10)}MiB`;
}

function renderGateway(sets: Record<string, string> = {}): string {
  const values = {
    gatewayId: "default",
    imageTag: "abc1234",
    "image.repository": "registry.example/octogee-gateway",
    "gatewayEdge.image.repository": "registry.example/gateway-edge",
    "env.mmSiteUrl": "https://mm-test.example.com",
    "env.mmInternalUrl": "http://mattermost.octogee-test.svc.cluster.local:8065",
    "gatewayEdge.publicAppOrigins[0]": "https://app-test.example.com",
    ...sets,
  };
  const args = ["template", "octogee-gw-default", GATEWAY_CHART, "--namespace=octogee-test"];
  for (const [key, value] of Object.entries(values)) args.push("--set", `${key}=${value}`);
  const result = spawnSync("helm", args, { encoding: "utf-8" });
  if (result.status !== 0) throw new Error(`helm template failed:\n${result.stderr.slice(0, 2000)}`);
  return result.stdout;
}

const PLATFORM_GO_CONTAINERS = [
  "Deployment/octogee-api/octogee-api",
  "Deployment/glm-controller/glm-controller",
  "Deployment/llm-broker/llm-broker",
  "Deployment/provisioning-service/provisioning-service",
  "Deployment/gateway-router/gateway-router",
  "Deployment/mattermost-callback-router/router",
  "Deployment/octogee-npm-cache-proxy/npm-cache-proxy",
  "Deployment/octogee-edge-default-backend/default-backend",
  "CronJob/platform-state-expiry/platform-state-expiry",
  "Job/platform-state-migrate/platform-state-migrate",
];

let platform: Map<string, Container> | undefined;
const platformContainers = () => (platform ??= containers(chart.helmTemplate({ sets: ALL_GO_COMPONENTS })));

describe("GOMEMLIMIT for Go containers", () => {
  it.each(PLATFORM_GO_CONTAINERS)("sets %s to 90 percent of its memory limit", (key) => {
    const container = platformContainers().get(key);
    expect(container, key).toBeDefined();
    const limit = container!.resources?.limits?.memory;
    expect(limit, `${key} memory limit`).toBeDefined();
    expect(goMemoryLimit(container!)).toBe(ninetyPercentOf(limit!));
  });

  it("renders the gateway router without the controller subchart", () => {
    const edge = path.resolve(__dirname, "../../charts/octogee/charts/gateway-edge");
    const result = spawnSync("helm", [
      "template", "gateway-edge", edge,
      "--set", "global.publicAppOrigins[0]=https://app-test.example.com",
      "--set", "image.repository=registry.example/edge,image.tag=latest,image.digest=" + DIGEST,
      "--set", "router.image.repository=registry.example/router,router.image.tag=latest,router.image.digest=" + DIGEST,
      "--set", "router.resources.limits.memory=2Gi",
    ], { encoding: "utf-8" });
    expect(result.status, result.stderr).toBe(0);
    const router = containers(result.stdout).get("Deployment/gateway-router/gateway-router");
    expect(router).toBeDefined();
    expect(goMemoryLimit(router!)).toBe("1843MiB");
  });

  it("follows a changed memory limit", () => {
    const rendered = containers(chart.helmTemplate({ sets: { "octogee-api.resources.limits.memory": "2Gi", "llmBroker.resources.limits.memory": "300Mi" } }));
    expect(goMemoryLimit(rendered.get("Deployment/octogee-api/octogee-api")!)).toBe("1843MiB");
    expect(goMemoryLimit(rendered.get("Deployment/llm-broker/llm-broker")!)).toBe("270MiB");
  });

  it("sets nothing when a container has no memory limit", () => {
    const rendered = containers(chart.helmTemplate({ sets: { "octogee-api.resources.limits": "null" } }));
    expect(goMemoryLimit(rendered.get("Deployment/octogee-api/octogee-api")!)).toBeUndefined();
  });

  it("stops at render on a memory limit it cannot convert", () => {
    expect(() => chart.helmTemplate({ sets: { "octogee-api.resources.limits.memory": "512M" } }))
      .toThrow('GOMEMLIMIT needs a memory limit in Mi or Gi, got "512M"');
  });

  it("sets the gateway edge sidecar to 90 percent of its memory limit and leaves the gateway container alone", () => {
    const variants: Array<Record<string, string>> = [{}, { gatewayClass: "isolated", imageProfile: "isolated", runtimeKind: "cluster" }];
    for (const sets of variants) {
      const rendered = containers(renderGateway(sets));
      const edge = rendered.get("Deployment/octogee-gateway-default/gateway-edge")!;
      expect(goMemoryLimit(edge)).toBe(ninetyPercentOf(edge.resources!.limits!.memory!));
      expect(goMemoryLimit(rendered.get("Deployment/octogee-gateway-default/gateway")!)).toBeUndefined();
    }
  });
});
