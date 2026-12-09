import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { describe, expect, it } from "vitest";
import { commitCutoverAtomic } from "./fleet-state.js";

const uid = "uid-alice";
const slug = "alice";
const toGatewayId = "shared-green";
const defaultAgent = "octogee-alice-coach";
const earlierAgent = "octogee-alice-atlas";

function root(gatewayId: string, isolated: boolean) {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
    latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1,
    gatewayClass: isolated ? "isolated" : "shared", imageProfile: isolated ? "isolated" : "standard",
    profile: null, sizingTier: "s", sizingProfile: isolated ? "hobby" : null, gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
    ownerUid: isolated ? uid : null, builderSlug: isolated ? slug : null, modelBrokerLimits: null,
  };
}

async function harness(fromGatewayId: string, isolatedSource: boolean) {
  const store = createDocumentFixtureStore(new Map<string, Record<string, unknown>>([
    [`gateways/${fromGatewayId}`, root(fromGatewayId, isolatedSource)],
    [`gateways/${toGatewayId}`, root(toGatewayId, false)],
    [`gateways/${fromGatewayId}/assignments/${uid}`, {
      uid, slug, gatewayId: fromGatewayId, state: "quiescing", source: "migrate-user", epoch: 23, createdAt: 1, updatedAt: 1,
    }],
    [`users/${uid}`, {
      username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: fromGatewayId } },
    }],
  ]));
  await store.users.agentStores.put(uid, {
    kind: "agent", agentId: defaultAgent, storeId: "default-store", schema: "alice_default", gatewayId: fromGatewayId,
    generation: null, assignmentEpoch: 23, recordedAt: 8_900,
  });
  await store.users.agentStores.put(uid, {
    kind: "agent", agentId: earlierAgent, storeId: "atlas-store", schema: "alice_atlas", gatewayId: "shared-retired",
    generation: null, assignmentEpoch: 21, recordedAt: 7_000,
  });
  await commitCutoverAtomic({ store, now: () => new Date(10_000), readSizingKey: async () => "hobby" }, {
    uid, slug, fromGatewayId, toGatewayId, flipMirror: true, automatic: true,
    assignment: { source: "migrate-user", updatedByOperationId: null },
  });
  expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: 24 });
  const stores = await store.users.agentStores.list(uid);
  return Object.fromEntries(stores.map(row => [row.kind === "agent" ? row.agentId : row.kind, row]));
}

describe("agent store custody at cutover", () => {
  it("follows the assignment when a user moves between shared gateways", async () => {
    const stores = await harness("shared-blue", false);

    expect(stores[defaultAgent]).toMatchObject({
      storeId: "default-store", schema: "alice_default", gatewayId: toGatewayId, assignmentEpoch: 24, generation: null, recordedAt: 8_900,
    });
    expect(stores[earlierAgent]).toMatchObject({ gatewayId: "shared-retired", assignmentEpoch: 21 });
  });

  it("stays with an isolated source that returns its user to a shared gateway", async () => {
    const stores = await harness("builder-alice", true);

    expect(stores[defaultAgent]).toMatchObject({ gatewayId: "builder-alice", assignmentEpoch: 23 });
  });
});
