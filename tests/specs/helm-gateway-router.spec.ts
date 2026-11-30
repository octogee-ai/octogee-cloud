import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-gateway-router-");
const DIGEST = `sha256:${"2".repeat(64)}`;

const IMAGE = {
  "gateway-edge.router.image.repository": "registry.example/gateway-router",
  "gateway-edge.router.image.tag": "bbbbbbb",
  "gateway-edge.router.image.digest": DIGEST,
};

interface RouterContainer {
  name: string;
  image: string;
  command?: string[];
  env: Array<{ name: string; value?: string }>;
}

function routerContainer(sets: Record<string, string> = IMAGE): RouterContainer {
  const deployment = findDoc(chart.helmTemplate({ sets }), "Deployment", "gateway-router");
  expect(deployment, "the router renders its Deployment").not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: { containers: RouterContainer[] } } } };
  return parsed.spec.template.spec.containers[0]!;
}

describe("the gateway router", () => {
  it("runs its own image's entry point, not the gateway-edge image in a router mode", () => {
    const container = routerContainer();

    expect(container.name).toBe("gateway-router");
    expect(container.image).toBe(`registry.example/gateway-router:bbbbbbb@${DIGEST}`);
    expect(container.command).toBeUndefined();
    expect(container.env.map((entry) => entry.name)).not.toContain("GATEWAY_EDGE_MODE");
  });

  it("keeps the Mattermost callback router on the gateway-edge image", () => {
    const deployment = findDoc(chart.helmTemplate({ sets: IMAGE }), "Deployment", "mattermost-callback-router");
    expect(deployment).toMatch(/image: "registry\.example\/gateway-edge:/);
  });

  it.each(["repository", "tag", "digest"])("stops at render when gateway-edge.router.image.%s is empty", (field) => {
    expect(() => chart.helmTemplate({ sets: { ...IMAGE, [`gateway-edge.router.image.${field}`]: "" } }))
      .toThrow(`gateway-edge.router.image.${field} is required`);
  });

  it("renders no router Deployment when the router is disabled", () => {
    expect(findDoc(chart.helmTemplate({ sets: { ...IMAGE, "gateway-edge.router.enabled": "false" } }), "Deployment", "gateway-router")).toBeNull();
  });
});
