import express from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { createFleetBrokerRoutes } from "./fleet-broker/index.js";

const SOURCE = "shared-source";
const UID = "uid-alice";
const POD_NAME = "octogee-gateway-shared-source-5bc59-p946t";
const POD_UID = "5c3cb6d0-ba45-4908-ac88-9136a92bedd9";
const SURGE_TARGET_POD_UID = "bbc1dc69-2131-4d70-b497-74b1a2304886";
const SURGE_MIGRATION = `surge-${SOURCE}-${SURGE_TARGET_POD_UID}`;
const OPERATION = "placement-move";
const MIGRATION = `mig-${OPERATION}`;
const NOW = 1_800_000_000_000;
const COACH = { agentId: "octogee-alice-coach", storeId: "92c817cc-770f-466d-b4a6-4e9b02998363", schema: "octogee_agent_92c817cc770f466d" };
const SHELVED = { agentId: "octogee-alice-proj-shelved-coach", storeId: "1b7e0f4c-5c0d-4f43-9a55-0b8f1f6f2a10", schema: "octogee_agent_1b7e0f4c5c0d4f43" };

const root = (gatewayId: string, gatewayClass: "shared" | "isolated") => ({
  gatewayId, createdAt: NOW - 1_000, createdBy: "signup-placement", updatedAt: NOW - 1_000, updatedBy: "signup-placement",
  latestRelease: 1, desiredRelease: 1, liveRelease: null, desiredStatus: "running", configSchemaVersion: 1, profile: null,
  gatewayClass, imageProfile: gatewayClass === "shared" ? "standard" : "isolated",sizingTier: "s", gcpProject: null, gatewayContainerSecurityContext: null,
  serviceAccountName: `octogee-gw-${gatewayId}`, serviceAccount: null, builderAccess: null, modelBrokerLimits: null,
  ...(gatewayClass === "isolated"
    ? { ownerUid: UID, builderSlug: "alice", allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "lease-alice", generation: 1, claimedByUid: UID } }
    : { ownerUid: null, builderSlug: null }),
});

async function sourceMoving(
  target: { gatewayId: string; gatewayClass: "shared" | "isolated" },
  {
    quiesced = false,
    callerGatewayId = SOURCE,
    operationPatch = {},
    surge = false,
    callerPodUid = POD_UID,
  }: {
    quiesced?: boolean;
    callerGatewayId?: string;
    operationPatch?: Record<string, unknown>;
    surge?: boolean;
    callerPodUid?: string;
  } = {},
) {
  const store = createDocumentFixtureStore({
    [`gateways/${SOURCE}`]: root(SOURCE, "shared"),
    [`gateways/${target.gatewayId}`]: root(target.gatewayId, target.gatewayClass),
    "workspaces/alice/projects/shelved": { ownerUid: UID, agent: {}, status: "archived" },
    "workspaces/alice/projects/other": { ownerUid: UID, agent: {}, status: "archived" },
    [`users/${UID}`]: { username: "alice", provisioning: { openclaw: { gatewayId: SOURCE, slug: "alice", status: "complete" } } },
  });
  const operationId = surge ? SURGE_MIGRATION : OPERATION;
  await store.gateways.assignments.put({
    uid: UID, slug: "alice", gatewayId: SOURCE, source: "onboarding", epoch: 3, createdAt: NOW - 1_000, updatedAt: NOW - 1_000,
    ...(quiesced ? { state: "quiescing", updatedByOperationId: operationId } : { state: "serving", updatedByOperationId: null }),
    ...(quiesced && surge ? { sharedSurgeForwardRecovery: {
      operationId, targetPodUid: SURGE_TARGET_POD_UID, receivingPodUid: SURGE_TARGET_POD_UID,
    } } : {}),
  });
  await store.users.records.setFence(UID, "migration", { operationId, state: "moving", startedAt: NOW - 80 });
  if (!surge) await store.journal.operations.create({
    id: OPERATION, kind: "migrate-user", status: "running", origin: "automatic", createdBy: "glm-controller-placement-policy",
    createdAt: NOW - 100, startedAt: NOW - 40, completedAt: null, steps: [],
    input: { fromGatewayId: SOURCE, toGatewayId: target.gatewayId, uid: UID, userSlug: "alice", source: "continuous-placement-policy" },
    ...operationPatch,
  });
  for (const anchor of [COACH, SHELVED]) {
    await store.users.agentStores.put(UID, { kind: "agent", ...anchor, gatewayId: SOURCE, generation: null, assignmentEpoch: 3, recordedAt: NOW });
  }
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: callerGatewayId, podName: POD_NAME.replace(SOURCE, callerGatewayId), podUid: callerPodUid };
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, now: () => NOW }));
  const post = (endpoint: "read" | "report", body: Record<string, unknown>) =>
    request(app).post(`/internal/fleet/agent-anchors/${endpoint}`)
      .send({ gatewayId: callerGatewayId, revisionId: callerGatewayId, slug: "alice", ...body });
  return Object.assign((body: Record<string, unknown>) => post("read", body), {
    report: (body: Record<string, unknown>) => post("report", body),
  });
}

describe("a Shared surge source exporting its quiesced user's state", () => {
  const target = { gatewayId: SOURCE, gatewayClass: "shared" as const };

  it("reads the assigned user's anchors with the exact surge ID and the source Pod binding", async () => {
    const read = await sourceMoving(target, { quiesced: true, surge: true });
    const response = await read({ uid: UID, migrationId: SURGE_MIGRATION });
    expect(response.status, JSON.stringify(response.body)).toBe(200);
    expect(response.body).toEqual({
      anchors: [COACH, SHELVED], archivedAgentIds: [SHELVED.agentId], assignment: { uid: UID, epoch: 3, state: "quiescing" },
    });
  });

  it.each([
    ["missing owner", true, { migrationId: SURGE_MIGRATION }],
    ["wrong owner", true, { uid: "another-user", migrationId: SURGE_MIGRATION }],
    ["wrong surge", true, { uid: UID, migrationId: `surge-${SOURCE}-${POD_UID}` }],
    ["serving assignment", false, { uid: UID, migrationId: SURGE_MIGRATION }],
  ] as const)("refuses the surge source read for a %s", async (_reason, quiesced, body) => {
    const read = await sourceMoving(target, { quiesced, surge: true });
    expect((await read(body)).status).toBe(403);
  });

  it("preserves the receiving Pod proof and refuses a migration report from the source Pod", async () => {
    const receive = await sourceMoving(target, { quiesced: true, surge: true, callerPodUid: SURGE_TARGET_POD_UID });
    const result = await receive({ uid: UID, migrationId: SURGE_MIGRATION }).expect(200);
    expect(result.body.migration).toMatchObject({ migrationId: SURGE_MIGRATION, sourceGatewayId: SOURCE, sourceEpoch: 3 });
    const source = await sourceMoving(target, { quiesced: true, surge: true });
    await source.report({ uid: UID, migration: result.body.migration, assignmentEpoch: 3, assignmentState: "quiescing",
      anchors: [COACH], configuredAgentIds: [COACH.agentId] }).expect(403);
  });
});

describe.each([
  ["an isolated gateway", { gatewayId: "lin-s-target", gatewayClass: "isolated" as const }],
  ["another shared gateway", { gatewayId: "shared-target", gatewayClass: "shared" as const }],
])("a shared source moving its user to %s, before quiesce", (_label, target) => {
  it("is refused the migration-bound anchor read until the source is quiesced", async () => {
    const read = await sourceMoving(target);
    const response = await read({ uid: UID, migrationId: MIGRATION });
    expect(response.status).toBe(403);
  });

  it("is allowed the migration-bound anchor read once the source is quiesced", async () => {
    const read = await sourceMoving(target, { quiesced: true });
    const response = await read({ uid: UID, migrationId: MIGRATION });
    expect(response.status, JSON.stringify(response.body)).toBe(200);
  });

  it("gives only migration peers the archived subset of the carried stores", async () => {
    for (const callerGatewayId of [SOURCE, target.gatewayId]) {
      const read = await sourceMoving(target, { quiesced: true, callerGatewayId });
      const response = await read({ migrationId: MIGRATION }).expect(200);
      expect(response.body.anchors).toEqual([COACH, SHELVED]);
      expect(response.body.archivedAgentIds).toEqual([SHELVED.agentId]);
    }
  });

  it("reads its assigned user's full anchor authority through its serving assignment", async () => {
    const read = await sourceMoving(target);
    const response = await read({ uid: UID });
    expect(response.status, JSON.stringify(response.body)).toBe(200);
    expect(response.body.anchors).toEqual([COACH, SHELVED]);
    expect(response.body.archivedAgentIds).toBeUndefined();
    expect(response.body.assignment).toEqual({ uid: UID, epoch: 3, state: "serving" });
  });
});

describe("a stranded shared source resuming after a failed non-cutover move", () => {
  const target = { gatewayId: "shared-target", gatewayClass: "shared" as const };

  it("reads its own anchors while quiescing when the move failed without rolling back", async () => {
    const read = await sourceMoving(target, {
      quiesced: true,
      operationPatch: { status: "failed", rolledBack: false, completedAt: NOW - 10 },
    });
    const withMigration = await read({ uid: UID, migrationId: MIGRATION });
    expect(withMigration.status, JSON.stringify(withMigration.body)).toBe(200);
    expect(withMigration.body.anchors).toEqual([COACH, SHELVED]);
    expect(withMigration.body.migration).toEqual({
      migrationId: MIGRATION,
      claimStartedAt: NOW - 40,
      sourceGatewayId: SOURCE,
      sourceEpoch: 3,
    });
    const assigned = await read({ uid: UID });
    expect(assigned.status, JSON.stringify(assigned.body)).toBe(200);
    expect(assigned.body.anchors).toEqual([COACH, SHELVED]);
    const reported = await read.report({
      uid: UID,
      assignmentEpoch: 3,
      assignmentState: "quiescing",
      anchors: [COACH],
      configuredAgentIds: [COACH.agentId],
      migration: withMigration.body.migration,
    });
    expect(reported.status, JSON.stringify(reported.body)).toBe(204);
  });

  it("derives claimStartedAt when restore-serving ended a pending move with startedAt null", async () => {
    const read = await sourceMoving(target, {
      quiesced: true,
      operationPatch: {
        status: "failed",
        startedAt: null,
        firstStartedAt: NOW - 60,
        completedAt: NOW - 10,
        rolledBack: false,
        attemptHistory: [{ attempt: 1, startedAt: NOW - 50, completedAt: NOW - 20, steps: [] }],
      },
    });
    const response = await read({ uid: UID, migrationId: MIGRATION });
    expect(response.status, JSON.stringify(response.body)).toBe(200);
    expect(response.body.migration.claimStartedAt).toBe(NOW - 50);
  });

  it("still refuses the target gateway when the move has failed", async () => {
    const read = await sourceMoving(target, {
      quiesced: true,
      callerGatewayId: target.gatewayId,
      operationPatch: { status: "failed", rolledBack: false, completedAt: NOW - 10 },
    });
    const response = await read({ uid: UID, migrationId: MIGRATION });
    expect(response.status).toBe(403);
  });

  it.each([
    ["rolled back", { status: "failed", rolledBack: true, completedAt: NOW - 10 }],
    ["failed without rolledBack=false", { status: "failed", completedAt: NOW - 10 }],
    ["failed with handoff released", { status: "failed", rolledBack: false, schedulerHandoffReleased: true, completedAt: NOW - 10 }],
    ["failed with no claim startedAt", { status: "failed", rolledBack: false, startedAt: null, completedAt: NOW - 10 }],
    ["committed cutover", { status: "failed", rolledBack: false, cutoverCommittedAt: NOW - 15, completedAt: NOW - 10 }],
    ["pending", { status: "pending", startedAt: null }],
  ])("still refuses the source gateway when the move %s", async (_label, operationPatch) => {
    const read = await sourceMoving(target, { quiesced: true, operationPatch });
    const response = await read({ uid: UID, migrationId: MIGRATION });
    expect(response.status).toBe(403);
  });
});
