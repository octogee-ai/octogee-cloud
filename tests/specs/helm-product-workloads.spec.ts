import { describe, expect, it } from "vitest";

import { useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-product-workloads-");
const PRODUCT_NAMES = [
  "octogee-ops-agent",
  "octogee-artifact-worker",
  "octogee-native-context-worker",
  "ops-agent-bearer",
  "OPS_AGENT_",
  "POSTHOG_",
];
const DIGEST = `sha256:${"1".repeat(64)}`;
const PRODUCT_WORKLOAD_VALUES = `
artifactWorker:
  enabled: true
  image: { repository: registry.example/artifact-worker, tag: aaaaaaa, digest: "${DIGEST}" }
opsAgent:
  enabled: true
  image: { repository: registry.example/octogee-ops-agent, tag: aaaaaaa, digest: "${DIGEST}" }
glm-controller:
  posthog: { host: https://posthog.example, projectId: "42" }
`;

describe("the platform chart without a product", () => {
  it("renders no product workload, secret, analytics setting or network allowance", () => {
    const rendered = chart.helmTemplate();

    for (const name of PRODUCT_NAMES) expect(rendered, name).not.toContain(name);
  });

  it("renders nothing from product workload values a deployment still passes", () => {
    const rendered = chart.helmTemplate({ extraValues: PRODUCT_WORKLOAD_VALUES });

    for (const name of PRODUCT_NAMES) expect(rendered, name).not.toContain(name);
  });
});
