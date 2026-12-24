import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-mattermost-callback-router-");
const DIGEST = `sha256:${"3".repeat(64)}`;

const IMAGE = {
  "mattermostCallbackRouter.image.repository": "registry.example/mattermost-callback-router",
  "mattermostCallbackRouter.image.tag": "ccccccc",
  "mattermostCallbackRouter.image.digest": DIGEST,
};

interface RouterContainer {
  name: string;
  image: string;
  command?: string[];
  args?: string[];
  env: Array<{ name: string; value?: string; valueFrom?: { secretKeyRef?: { name: string; key: string } } }>;
}

function routerContainer(sets: Record<string, string> = IMAGE): RouterContainer {
  const deployment = findDoc(chart.helmTemplate({ sets }), "Deployment", "mattermost-callback-router");
  expect(deployment, "the callback router renders its Deployment").not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: { containers: RouterContainer[] } } } };
  return parsed.spec.template.spec.containers[0]!;
}

describe("the Mattermost callback router", () => {
  it("runs its own image's entry point, not the gateway-edge image in a router mode", () => {
    const container = routerContainer();

    expect(container.image).toBe(`registry.example/mattermost-callback-router:ccccccc@${DIGEST}`);
    expect(container.command).toBeUndefined();
    expect(container.args).toBeUndefined();
    expect(container.env.map((entry) => entry.name)).not.toContain("GATEWAY_EDGE_MODE");
  });

  it("signs with the agent-control-router private key", () => {
    const key = routerContainer().env.find((entry) => entry.name === "AGENT_CONTROL_ROUTER_KEY");

    expect(key?.valueFrom?.secretKeyRef).toEqual({ name: "agent-control-router", key: "secret" });
  });

  it.each([true, false])("labels only pods mounting VM routes when computer.enabled is %s", (enabled) => {
    const output = chart.helmTemplate({ sets: {
      ...IMAGE,
      "global.computer.enabled": String(enabled),
      "global.computer.cidr": "10.8.0.0/16",
      "global.computer.projectId": "example",
      "global.computer.serviceAccountEmail": "vm@example.iam.gserviceaccount.com",
      "global.computer.kubernetesApiHost": "10.0.0.1",
      "global.computer.vmSpec.machineType": "n2-standard-2",
      "global.computer.bridge.image.tag": "aaaaaaa",
      "global.computer.bridge.image.digest": DIGEST,
    } });
    for (const router of ["gateway-router", "mattermost-callback-router"]) {
      const { spec } = parse(findDoc(output, "Deployment", router)!);
      const template = spec.template;
      expect(template.metadata.labels["octogee.ai/vm-route-consumer"]).toBe(enabled ? "true" : undefined);
      expect(spec.selector.matchLabels["octogee.ai/vm-route-consumer"]).toBeUndefined();
      const env = template.spec.containers[0].env as RouterContainer["env"];
      expect(env.find(entry => entry.name === "GATEWAY_VM_ROUTES_FILE")?.value)
        .toBe(enabled ? "/etc/octogee/vm-routes/routes.json" : undefined);
    }
  });

  it.each(["repository", "tag", "digest"])("stops at render when mattermostCallbackRouter.image.%s is empty", (field) => {
    expect(() => chart.helmTemplate({ sets: { ...IMAGE, [`mattermostCallbackRouter.image.${field}`]: "" } }))
      .toThrow(`mattermostCallbackRouter.image.${field} is required`);
  });

  it("defaults to two replicas and honors mattermostCallbackRouter.replicas", () => {
    const replicasFor = (sets: Record<string, string> = IMAGE) => {
      const deployment = findDoc(chart.helmTemplate({ sets }), "Deployment", "mattermost-callback-router");
      expect(deployment).not.toBeNull();
      return (parse(deployment!) as { spec: { replicas: number } }).spec.replicas;
    };

    expect(replicasFor()).toBe(2);
    expect(replicasFor({ ...IMAGE, "mattermostCallbackRouter.replicas": "1" })).toBe(1);
    expect(replicasFor({ ...IMAGE, "mattermostCallbackRouter.replicas": "0" })).toBe(0);
  });

  it("renders a PodDisruptionBudget with minAvailable: 1 only when replicas >= 2", () => {
    const multiOut = chart.helmTemplate({ sets: IMAGE });
    const pdb = findDoc(multiOut, "PodDisruptionBudget", "mattermost-callback-router");
    expect(pdb).not.toBeNull();
    expect((parse(pdb!) as { spec: { minAvailable: number } }).spec.minAvailable).toBe(1);

    expect(findDoc(chart.helmTemplate({ sets: { ...IMAGE, "mattermostCallbackRouter.replicas": "1" } }), "PodDisruptionBudget", "mattermost-callback-router")).toBeNull();
    expect(findDoc(chart.helmTemplate({ sets: { ...IMAGE, "mattermostCallbackRouter.replicas": "0" } }), "PodDisruptionBudget", "mattermost-callback-router")).toBeNull();
  });
});
