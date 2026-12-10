import { describe, expect, it } from "vitest";
import { spawnSync } from "node:child_process";
import * as path from "node:path";
import { parse, parseAllDocuments } from "yaml";
import { useUmbrellaChart } from "./helpers/umbrella-chart";

const REPO_ROOT = path.resolve(__dirname, "../..");
const CONTROLLER_CHART = path.join(REPO_ROOT, "charts/octogee/charts/glm-controller");

const CONTROLLER_REQUIRED: Record<string, string> = {
  "global.ingressClassName": "gce",
  "global.deploymentTargetId": "test-central",
  "global.deploymentProjectId": "octogee-test",
  "global.publicAppOrigins[0]": "https://app-test.example.com",
  "image.repository": "registry.example/glm-controller",
  "image.tag": "abc1234",
  "image.digest": "sha256:" + "d".repeat(64),
  "platformRelease.sourceSha": "a".repeat(40),
  "platformRelease.gatewayImageRepository": "registry.example/octogee-gateway",
  "platformRelease.gatewayImageTag": "abc1234@sha256:" + "a".repeat(64),
  "platformRelease.builderImageTag": "abc1234@sha256:" + "c".repeat(64),
  "platformRelease.gatewayEdgeImageRepository": "registry.example/gateway-edge",
  "platformRelease.gatewayEdgeImageTag": "abc1234@sha256:" + "b".repeat(64),
  gatewayServiceAccount: "octogee-gateway@octogee-test.iam.gserviceaccount.com",
  workloadIdentityProject: "octogee",
  kmsKeyName: "projects/octogee-test/locations/us-central1/keyRings/octogee-creds/cryptoKeys/integrations-at-rest",
};

const umbrella = useUmbrellaChart("octogee-agent-store-cells-");

function renderController(setValues: Record<string, string>): string {
  const args = [
    "template",
    "octogee-cells-test",
    CONTROLLER_CHART,
    "--namespace=octogee-test",
    "--show-only",
    "templates/deployment.yaml",
  ];
  for (const [key, value] of Object.entries(setValues)) {
    args.push("--set", `${key}=${value}`);
  }
  const result = spawnSync("helm", args, { encoding: "utf8" });
  if (result.status !== 0) {
    throw new Error(`helm template failed: ${result.stderr || result.stdout}`);
  }
  return result.stdout;
}

describe("Helm agentStoreCells multi-cell configuration", () => {
  it("stays backward-compatible with zero cell env vars when agentStoreCells is omitted", () => {
    const out = renderController(CONTROLLER_REQUIRED);
    const deployment = parse(out);
    const env = deployment.spec.template.spec.containers[0].env as Array<{ name: string }>;
    expect(env.map((item) => item.name)).toEqual(
      expect.arrayContaining(["OPENCLAW_AGENT_STORE_ADMIN_DSN", "OPENCLAW_AGENT_STORE_CLIENT_DSN"]),
    );
    expect(env.map((item) => item.name)).not.toContain("AGENT_STORE_CELL_ADMIN_DSNS");
    expect(env.map((item) => item.name)).not.toContain("AGENT_STORE_CELL_DSNS");
    expect(env.map((item) => item.name)).not.toContain("AGENT_STORE_ACTIVE_CELLS");
    expect(env.map((item) => item.name)).not.toContain("AGENT_STORE_MAX_USERS_PER_CELL");
  });

  it("renders multi-cell secret refs, active cell list, capacity cap, and cell egress CIDRs when agentStoreCells is configured", () => {
    const out = renderController({
      ...CONTROLLER_REQUIRED,
      "agentStoreCells.secretName": "agent-store-cells-postgres",
      "agentStoreCells.maxUsersPerCell": "1750",
      "agentStoreCells.cells.agent_store_01.active": "false",
      "agentStoreCells.cells.agent_store_02.active": "true",
      "agentStoreCells.cells.agent_store_03.active": "true",
    });
    const deployment = parse(out);
    const env = deployment.spec.template.spec.containers[0].env as Array<Record<string, unknown>>;
    expect(env).toContainEqual({
      name: "AGENT_STORE_CELL_ADMIN_DSNS",
      valueFrom: { secretKeyRef: { name: "agent-store-cells-postgres", key: "admin-dsns" } },
    });
    expect(env).toContainEqual({
      name: "AGENT_STORE_CELL_DSNS",
      valueFrom: { secretKeyRef: { name: "agent-store-cells-postgres", key: "client-dsns" } },
    });
    expect(env).toContainEqual({ name: "AGENT_STORE_ACTIVE_CELLS", value: "agent_store_02,agent_store_03" });
    expect(env).toContainEqual({ name: "AGENT_STORE_MAX_USERS_PER_CELL", value: "1750" });

    const umbrellaOut = umbrella.helmTemplate({
      namespace: "octogee-test",
      sets: {
        "networkPolicy.agentStorePostgresCidr": "10.10.0.1/32",
        "global.agentStoreCells.cells.agent_store_01.cidr": "10.10.0.1/32",
        "global.agentStoreCells.cells.agent_store_02.cidr": "10.10.0.2/32",
        "global.agentStoreCells.cells.agent_store_03.cidr": "10.10.0.3/32",
      },
    });
    const docs = parseAllDocuments(umbrellaOut)
      .map((doc) => doc.toJSON() as Record<string, any> | null)
      .filter((doc): doc is Record<string, any> => doc !== null);
    const policy = docs.find((doc) => doc.kind === "NetworkPolicy" && doc.metadata?.name === "agent-store-postgres-egress");
    expect(policy).toBeDefined();
    expect(policy!.spec.egress[0].to).toEqual([
      { ipBlock: { cidr: "10.10.0.1/32" } },
      { ipBlock: { cidr: "10.10.0.2/32" } },
      { ipBlock: { cidr: "10.10.0.3/32" } },
    ]);
  });

  it("does not emit agent-store-postgres-egress NetworkPolicy when enforceDefaultDeny is false and agentStorePostgresCidr is empty", () => {
    const umbrellaOut = umbrella.helmTemplate({
      namespace: "octogee-test",
      sets: {
        "networkPolicy.enforceDefaultDeny": "false",
        "networkPolicy.agentStorePostgresCidr": "",
        "global.agentStoreCells.cells.agent_store_02.cidr": "10.10.0.2/32",
      },
    });
    const docs = parseAllDocuments(umbrellaOut)
      .map((doc) => doc.toJSON() as Record<string, any> | null)
      .filter((doc): doc is Record<string, any> => doc !== null);
    const policy = docs.find((doc) => doc.kind === "NetworkPolicy" && doc.metadata?.name === "agent-store-postgres-egress");
    expect(policy).toBeUndefined();
  });
});
