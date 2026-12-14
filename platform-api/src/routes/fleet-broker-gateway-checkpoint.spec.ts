import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./fleet-broker/index.js";

const GATEWAY_ID = "shared-blue";
const POD = { podUid: "pod-one", podName: "octogee-gateway-shared-blue-rs-one" };
const NOW = 1_000_000;
const AGENT = workspaceDefaultAgentId("alice");

function seed(fences: Record<string, unknown> = {}): Record<string, Record<string, unknown>> {
  return {
    [`gateways/${GATEWAY_ID}`]: {
      gatewayId: GATEWAY_ID, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test", latestRelease: 1,
      desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1, profile: null, gatewayClass: "shared",
      imageProfile: "standard", sizingTier: null, gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null,
      serviceAccount: null, builderAccess: null, ownerUid: null, builderSlug: null, modelBrokerLimits: null, preemption: null,
    },
    [`glmGateways/${GATEWAY_ID}`]: {
      docKind: "runtime", gatewayId: GATEWAY_ID, release: 1, lifecycle: "serving", createdAt: 1,
      createdByOperationId: null, helm: {}, heartbeat: {}, lastError: { message: null, at: null },
      kubernetes: { status: "ready", readyPods: 1, totalPods: 1, observedAt: NOW - 1_000,
        pods: [{ uid: POD.podUid, name: POD.podName, replicaSetUid: "rs", nodeName: "node", nodePool: "pool", instanceId: "1" }] },
    },
    "users/uid-alice": { provisioning: { ...fences, openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } } },
    [`gateways/${GATEWAY_ID}/assignments/uid-alice`]: {
      uid: "uid-alice", slug: "alice", gatewayId: GATEWAY_ID, state: "serving", epoch: 3, source: "onboarding", createdAt: 1, updatedAt: 1,
    },
  };
}

function server(docs: Record<string, Record<string, unknown>>, pod: () => typeof POD = () => POD) {
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa", ...pod() } as never;
    next();
  }) as RequestHandler);
  const store = createDocumentFixtureStore(new RecordingDocuments(docs));
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, now: () => NOW }));
  return Object.assign(app, { store });
}

const JOB = { id: "job", agentId: AGENT, state: { nextRunAtMs: NOW - 60_000 } };

function scheduleCheckpoint(app: express.Express, jobs: unknown[] = [JOB], observedAt = NOW - 100) {
  return request(app).post("/internal/fleet/schedule-checkpoint").send({
    gatewayId: GATEWAY_ID, uid: "uid-alice", assignmentEpoch: 3, observedAt,
    snapshot: { version: 1, operationId: "checkpoint-alice", agentIds: [AGENT], jobs, scratch: [], retainedJobIds: ["job-host"] },
  });
}

const REPLACEMENT = { podUid: "pod-two", podName: "octogee-gateway-shared-blue-rs-two" };

async function replacedPod(fences: Record<string, unknown> = {}) {
  let pod = POD;
  const app = server(seed(fences), () => pod);
  await scheduleCheckpoint(app).expect(204);
  pod = REPLACEMENT;
  const kubernetes = { status: "ready" as const, readyPods: 1, totalPods: 1, observedAt: NOW - 1_000,
    pods: [{ uid: pod.podUid, name: pod.podName, replicaSetUid: "rs", nodeName: "node", nodePool: "pool", instanceId: "1" }] };
  await app.store.fleetRegistry.patch(GATEWAY_ID, { kubernetes });
  await scheduleCheckpoint(app, [], NOW - 50).expect(409);
  return app;
}

function scheduleRestore(app: express.Express) {
  return request(app).post("/internal/fleet/schedule-restore").send({ uid: "uid-alice", assignmentEpoch: 3 });
}

function refusedWith(reason: string) {
  return { error: "schedule_restore_refused", reason };
}

describe("gateway checkpoint routes", () => {
  it("acknowledges a checkpoint from the sole observed Shared writer", async () => {
    const response = await scheduleCheckpoint(server(seed()));
    expect(response.status).toBe(204);
  });

  it("names the reason a checkpoint is refused", async () => {
    const response = await scheduleCheckpoint(server(seed({ pendingNativeSchedulerRetirement: { uid: "uid-alice", slug: "alice" } }))).expect(409);
    expect(response.body).toEqual({ error: "schedule_checkpoint_writer_conflict", reason: "user_fenced" });
  });

  it("hands a replacement pod the recorded schedules with their ids and recorded state", async () => {
    const app = await replacedPod();
    const { body } = await scheduleRestore(app).expect(200);
    expect(body.snapshot.jobs).toEqual([JOB]);
    expect(body.snapshot.operationId).toMatch(/^restore-[0-9a-f]{32}$/u);
    expect(body.snapshot).not.toHaveProperty("retainedJobIds");
    expect((await scheduleRestore(app).expect(200)).body.snapshot.operationId).toBe(body.snapshot.operationId);
  });

  it("refuses the pod that recorded the schedules", async () => {
    await scheduleRestore(server(seed())).expect(409);
    const app = server(seed());
    await scheduleCheckpoint(app).expect(204);
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("nothing_to_restore"));
  });

  it("refuses again once the replacement pod reports every recorded schedule", async () => {
    const app = await replacedPod();
    await scheduleRestore(app).expect(200);
    await scheduleCheckpoint(app, [JOB], NOW - 10).expect(204);
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("nothing_to_restore"));
  });

  it("refuses an isolated gateway", async () => {
    const app = await replacedPod();
    await app.store.gateways.roots.patch(GATEWAY_ID, { gatewayClass: "isolated" });
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("gateway_not_shared"));
  });

  it("refuses during a planned handoff", async () => {
    const app = await replacedPod();
    await app.store.gateways.assignments.patch(GATEWAY_ID, "uid-alice", { state: "quiescing" });
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("assignment_not_serving"));
  });

  it("refuses during a move", async () => {
    const app = await replacedPod();
    await app.store.users.records.setFence("uid-alice", "migration", { migrationId: "move-1" } as never);
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("user_fenced"));
  });

  it("refuses while a schedule transfer is unresolved", async () => {
    const app = await replacedPod();
    await app.store.users.scheduleTransfers.put("uid-alice", {
      migrationId: "move-1", slug: "alice", sourceGatewayId: "shared-green", targetGatewayId: GATEWAY_ID, records: [], skipped: [], snapshotAt: 1,
    });
    expect((await scheduleRestore(app).expect(409)).body).toEqual(refusedWith("schedule_transfer_unresolved"));
  });
});

