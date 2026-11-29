import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import type { FleetRegistryRecord, GatewayRoot, PlatformStateStore } from "@octogee/core/platform-state";
import { createJournalFixtureStore, fixtureDocumentsAt } from "@octogee/core-testing/journal-store";
import {
  addAdminDesiredPlacementRoutes,
  reconcileDesiredPlacement,
  revertUserToShared,
  selectHealthiestSharedGateway,
} from "../desired-placement.js";

function createFixtureStore(initialDocs: Record<string, Record<string, unknown>> = {}): {
  store: PlatformStateStore;
  docs: Map<string, Record<string, unknown>>;
  seedRuntime: (record: FleetRegistryRecord) => void;
} {
  const docs = new Map<string, Record<string, unknown>>(Object.entries(initialDocs));
  const documents = fixtureDocumentsAt(docs);
  const store = createJournalFixtureStore(
    {
      get: (id) => documents.get(`glmOperations/${id}`),
      set: (id, data) => documents.set(`glmOperations/${id}`, data),
    },
    { documents },
  );
  const seedRuntime = (record: FleetRegistryRecord) => {
    docs.set(`glmGateways/${record.gatewayId}`, { docKind: "runtime", ...structuredClone(record) });
  };
  return { store, docs, seedRuntime };
}

function sharedRoot(
  gatewayId: string,
  desiredStatus: "running" | "draining" | "paused" | "retired" = "running",
): GatewayRoot {
  return {
    gatewayId,
    createdAt: 1,
    createdBy: "test",
    updatedAt: 1,
    updatedBy: "test",
    latestRelease: 1,
    desiredRelease: 1,
    liveRelease: 1,
    desiredStatus,
    configSchemaVersion: 1,
    profile: "standard",
    gatewayClass: "shared",
    imageProfile: "standard",
    sizingTier: "m",
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: null,
    ownerUid: null,
    builderSlug: null,
    modelBrokerLimits: null,
    preemption: null,
  };
}

function isolatedRoot(
  gatewayId: string,
  ownerUid: string,
  slug: string,
  desiredStatus: "running" | "paused" | "draining" | "retired" = "running",
): GatewayRoot {
  return {
    ...sharedRoot(gatewayId, desiredStatus),
    profile: "isolated",
    gatewayClass: "isolated",
    imageProfile: "isolated",
    ownerUid,
    builderSlug: slug,
  };
}

function runtimeRecord(
  gatewayId: string,
  overrides: {
    lifecycle?: "provisioning" | "serving" | "failed";
    heartbeatStatus?: "unknown" | "booting" | "ready" | "unreachable" | "error";
    lastHeartbeatAt?: number | null;
    lastErrorMessage?: string | null;
  } = {},
): FleetRegistryRecord {
  return {
    gatewayId,
    release: 1,
    lifecycle: overrides.lifecycle ?? "serving",
    createdAt: 1,
    createdByOperationId: null,
    helm: {
      releaseName: `octogee-gw-${gatewayId}-r1`,
      deploymentName: `octogee-gateway-${gatewayId}-r1`,
      gatewayServiceName: `gateway-${gatewayId}-r1`,
      gatewayEdgeServiceName: `gateway-edge-${gatewayId}-r1`,
      serviceAccountName: `octogee-gw-${gatewayId}`,
      imageRepository: "ghcr.io/octogee-ai/octogee-cloud/gateway",
      imageTag: "abc1234",
      replicas: 1,
      availableReplicas: 1,
      lastAppliedAt: 1,
    },
    heartbeat: {
      status: overrides.heartbeatStatus ?? "ready",
      lastHeartbeatAt: overrides.lastHeartbeatAt !== undefined ? overrides.lastHeartbeatAt : 10_000,
      version: "1.0.0",
      openclawVersion: "2026.1.0",
      internalUrl: null,
      startedAt: 1,
      mountedCustomers: [],
      migratingIn: [],
    },
    lastError: { message: overrides.lastErrorMessage ?? null, at: null },
  };
}

function makeApp(store: PlatformStateStore, now = () => 10_000) {
  const app = express();
  app.use(express.json());
  const router = express.Router();
  router.use((req, _res, next) => {
    req.uid = "operator:cli";
    req.isAdmin = true;
    next();
  });
  addAdminDesiredPlacementRoutes(router, {
    store,
    now,
    log: vi.fn(),
  });
  app.use("/api/admin", router);
  return app;
}

async function seedUserOnShared(store: PlatformStateStore, uid: string, slug: string, gatewayId: string, epoch = 3) {
  await store.users.records.create({ uid, createdAt: 100 });
  await store.users.records.patch(uid, { slug });
  await store.users.records.setGatewayMirror(uid, {
    gatewayId,
    gatewayAssignedAt: 100,
    gatewayProfile: "standard",
    controlUiEnabled: false,
  });
  await store.gateways.assignments.put({
    uid,
    slug,
    gatewayId,
    source: "onboarding",
    state: "serving",
    epoch,
    createdAt: 100,
    updatedAt: 100,
    updatedByOperationId: null,
  });
}

describe("Desired-Placement Admin API", () => {
  it("enforces monotonic generation: 202 accepted, 200 idempotent replay, 409 precondition-failed on stale or mismatched generation", async () => {
    const { store, seedRuntime } = createFixtureStore();
    await store.gateways.roots.create(sharedRoot("shared-a"));
    seedRuntime(runtimeRecord("shared-a", { lastHeartbeatAt: 10_000 }));
    await seedUserOnShared(store, "u1", "alice", "shared-a");

    let clock = 10_000;
    const app = makeApp(store, () => clock);

    const accepted = await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 1 })
      .expect(202);
    expect(accepted.body.desired).toEqual({
      desiredMode: "isolated",
      sizingProfile: "m",
      generation: 1,
      updatedAt: 10_000,
      updatedBy: "operator:cli",
    });
    expect(accepted.body.observed).toMatchObject({
      mode: "shared",
      gatewayId: "shared-a",
      status: "reconciling",
      lastFailure: null,
    });

    clock += 1_000;
    const replay = await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 1 })
      .expect(200);
    expect(replay.body.desired.generation).toBe(1);
    expect(replay.body.desired.updatedAt).toBe(10_000);

    const sameGenDifferentSpec = await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "shared", sizingProfile: null, generation: 1 })
      .expect(409);
    expect(sameGenDifferentSpec.body.error).toBe("precondition-failed");

    const bumped = await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "l", generation: 3 })
      .expect(202);
    expect(bumped.body.desired.generation).toBe(3);
    expect(bumped.body.desired.sizingProfile).toBe("l");

    const stale = await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "shared", generation: 2 })
      .expect(409);
    expect(stale.body).toMatchObject({
      error: "precondition-failed",
      currentGeneration: 3,
      requestedGeneration: 2,
    });

    const got = await request(app).get("/api/admin/users/u1/desired-placement").expect(200);
    expect(got.body.desired).toMatchObject({ desiredMode: "isolated", sizingProfile: "l", generation: 3 });

    await request(app).get("/api/admin/users/missing/desired-placement").expect(404);
    await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "bogus", generation: 4 })
      .expect(400);
  });

  it("explicitly reverts a user to the healthiest shared gateway via POST /revert-to-shared", async () => {
    const { store, seedRuntime } = createFixtureStore();
    await store.gateways.roots.create(sharedRoot("shared-busy"));
    await store.gateways.roots.create(sharedRoot("shared-draining", "draining"));
    await store.gateways.roots.create(sharedRoot("shared-healthy"));
    await store.gateways.roots.create(isolatedRoot("iso-alice", "u1", "alice"));
    seedRuntime(runtimeRecord("shared-busy", { lastHeartbeatAt: 10_000 }));
    seedRuntime(runtimeRecord("shared-draining", { lastHeartbeatAt: 10_000 }));
    seedRuntime(runtimeRecord("shared-healthy", { lastHeartbeatAt: 10_000 }));
    seedRuntime(runtimeRecord("iso-alice", { heartbeatStatus: "unreachable", lastHeartbeatAt: 1_000 }));

    await seedUserOnShared(store, "u2", "bob", "shared-busy", 1);
    await seedUserOnShared(store, "u3", "carol", "shared-busy", 1);

    await store.users.records.create({ uid: "u1", createdAt: 100 });
    await store.users.records.patch("u1", { slug: "alice" });
    await store.users.records.setGatewayMirror("u1", {
      gatewayId: "iso-alice",
      gatewayAssignedAt: 500,
      gatewayProfile: "isolated",
      controlUiEnabled: true,
    });
    await store.users.records.setFence("u1", "restoreFence", { operationId: "op-stuck" });
    await store.users.records.setFence("u1", "migration", {
      state: "moving",
      phase: "transferring",
      operationId: "op-mig",
      startedAt: 500,
    });
    await store.gateways.assignments.put({
      uid: "u1",
      slug: "alice",
      gatewayId: "iso-alice",
      source: "migrate-user",
      state: "migrating",
      epoch: 5,
      createdAt: 500,
      updatedAt: 500,
      updatedByOperationId: "op-mig",
    });

    const app = makeApp(store, () => 10_000);
    const res = await request(app)
      .post("/api/admin/users/u1/revert-to-shared")
      .send({ reason: "operator emergency fallback" })
      .expect(200);

    expect(res.body).toMatchObject({
      uid: "u1",
      gatewayId: "shared-healthy",
      epoch: 6,
      retiredGatewayIds: ["iso-alice"],
      observed: {
        mode: "shared",
        gatewayId: "shared-healthy",
        status: "reverted",
      },
    });
    expect(res.body.clearedFences).toEqual(expect.arrayContaining(["restoreFence", "migration"]));

    const assignments = await store.gateways.assignments.listForUid("u1");
    expect(assignments).toHaveLength(1);
    expect(assignments[0]).toMatchObject({
      gatewayId: "shared-healthy",
      state: "serving",
      epoch: 6,
    });

    const retiredRoot = await store.gateways.roots.get("iso-alice");
    expect(retiredRoot?.desiredStatus).toBe("retired");

    const user = await store.users.records.get("u1");
    expect(user?.fences.restoreFence).toBeUndefined();
    expect(user?.fences.migration).toBeUndefined();
    expect(user?.gateway?.gatewayId).toBe("shared-healthy");
  });

  it("returns 503 on POST /revert-to-shared when no healthy shared gateway exists", async () => {
    const { store, seedRuntime } = createFixtureStore();
    await store.gateways.roots.create(sharedRoot("shared-down"));
    seedRuntime(runtimeRecord("shared-down", { heartbeatStatus: "unreachable" }));
    await store.users.records.create({ uid: "u1", createdAt: 100 });

    const app = makeApp(store, () => 10_000);
    const res = await request(app).post("/api/admin/users/u1/revert-to-shared").expect(503);
    expect(res.body.error).toBe("no_healthy_shared_gateway");
  });
});

describe("reconcileDesiredPlacement — anti-state-machine reconciler & universal revert-to-shared", () => {
  it("converges shared -> isolated cleanly once the provisioned isolated gateway becomes ready", async () => {
    const { store, seedRuntime } = createFixtureStore();
    await store.gateways.roots.create(sharedRoot("shared-a"));
    seedRuntime(runtimeRecord("shared-a", { lastHeartbeatAt: 10_000 }));
    await seedUserOnShared(store, "u1", "alice", "shared-a", 2);

    let clock = 10_000;
    const app = makeApp(store, () => clock);
    await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 1 })
      .expect(202);

    const provisionIsolatedGateway = vi.fn(async () => {
      await store.gateways.roots.create(isolatedRoot("iso-alice", "u1", "alice"));
      seedRuntime(
        runtimeRecord("iso-alice", { lifecycle: "provisioning", heartbeatStatus: "booting", lastHeartbeatAt: null }),
      );
      return { gatewayId: "iso-alice" };
    });

    const step1 = await reconcileDesiredPlacement(
      { store, now: () => clock, provisionIsolatedGateway },
      "u1",
    );
    expect(step1.action).toBe("provisioning-isolated");
    expect(provisionIsolatedGateway).toHaveBeenCalledWith({
      uid: "u1",
      slug: "alice",
      sizingProfile: "m",
      generation: 1,
    });

    clock += 10_000;
    const step2 = await reconcileDesiredPlacement({ store, now: () => clock }, "u1");
    expect(step2.action).toBe("waiting");

    clock += 10_000;
    await store.fleetRegistry.patch("iso-alice", {
      lifecycle: "serving",
      heartbeat: {
        status: "ready",
        lastHeartbeatAt: clock,
        version: "1.0.0",
        openclawVersion: "2026.1.0",
        internalUrl: null,
        startedAt: clock,
        mountedCustomers: [],
        migratingIn: [],
      },
    });
    await store.fleetRegistry.patch("shared-a", {
      heartbeat: {
        status: "ready",
        lastHeartbeatAt: clock,
        version: "1.0.0",
        openclawVersion: "2026.1.0",
        internalUrl: null,
        startedAt: 1,
        mountedCustomers: [],
        migratingIn: [],
      },
    });

    const step3 = await reconcileDesiredPlacement({ store, now: () => clock }, "u1");
    expect(step3.action).toBe("activated-isolated");
    expect(step3.observed).toMatchObject({
      mode: "isolated",
      gatewayId: "iso-alice",
      status: "serving",
      lastFailure: null,
    });

    const assignments = await store.gateways.assignments.listForUid("u1");
    expect(assignments).toHaveLength(1);
    expect(assignments[0]).toMatchObject({ gatewayId: "iso-alice", state: "serving", epoch: 3 });

    const step4 = await reconcileDesiredPlacement({ store, now: () => clock }, "u1");
    expect(step4.action).toBe("converged");
  });

  it("executes universal revert-to-shared & rebuild fallback when an isolated gateway becomes unreachable, preserving durable truth", async () => {
    const { store, seedRuntime } = createFixtureStore();
    const nowMs = 100_000;

    await store.gateways.roots.create(sharedRoot("shared-heavy"));
    await store.gateways.roots.create(sharedRoot("shared-light"));
    await store.gateways.roots.create(isolatedRoot("iso-broken", "u1", "alice"));
    seedRuntime(runtimeRecord("shared-heavy", { lastHeartbeatAt: nowMs }));
    seedRuntime(runtimeRecord("shared-light", { lastHeartbeatAt: nowMs }));
    seedRuntime(
      runtimeRecord("iso-broken", { lifecycle: "serving", heartbeatStatus: "unreachable", lastHeartbeatAt: 1_000 }),
    );

    await seedUserOnShared(store, "u2", "bob", "shared-heavy", 1);

    await store.users.records.create({ uid: "u1", createdAt: 100 });
    await store.users.records.patch("u1", { slug: "alice" });
    await store.users.records.setGatewayMirror("u1", {
      gatewayId: "iso-broken",
      gatewayAssignedAt: 1_000,
      gatewayProfile: "isolated",
      controlUiEnabled: true,
    });
    await store.users.records.setFence("u1", "sourceTransferFence", {
      sourceGatewayId: "shared-heavy",
      targetGatewayId: "iso-broken",
    });
    await store.users.records.setFence("u1", "computerRecovery", {
      operationId: "op-rec",
      gatewayId: "iso-broken",
    });
    await store.gateways.assignments.put({
      uid: "u1",
      slug: "alice",
      gatewayId: "iso-broken",
      source: "migrate-user",
      state: "serving",
      epoch: 4,
      createdAt: 1_000,
      updatedAt: 1_000,
      updatedByOperationId: null,
    });

    await store.users.agentStores.put("u1", {
      kind: "agent",
      storeId: "store-1",
      agentId: "coach",
      schema: "agent_alice_coach",
      gatewayId: "iso-broken",
      generation: 1,
      assignmentEpoch: 4,
      recordedAt: 1_000,
    });
    await store.workspaces.records.put({
      slug: "alice",
      id: "alice",
      ownerUid: "u1",
      ownerActive: true,
      mattermostTeamId: "mm-team-1",
      giteaOrgName: "alice",
      giteaRepoName: "alice-workspace",
      createdAt: 100,
      updatedAt: 100,
    });

    const app = makeApp(store, () => nowMs);
    await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 2 })
      .expect(202);

    const result = await reconcileDesiredPlacement({ store, now: () => nowMs }, "u1");
    expect(result.action).toBe("reverted-to-shared");
    if (result.action !== "reverted-to-shared") throw new Error("expected reverted-to-shared");

    expect(result.gatewayId).toBe("shared-light");
    expect(result.retiredGatewayIds).toEqual(["iso-broken"]);
    expect(result.failure).toMatchObject({
      code: "isolated_gateway_unhealthy",
      gatewayId: "iso-broken",
      revertedToGatewayId: "shared-light",
      generation: 2,
    });
    expect(result.observed).toMatchObject({
      mode: "shared",
      gatewayId: "shared-light",
      status: "reverted",
    });

    const assignments = await store.gateways.assignments.listForUid("u1");
    expect(assignments).toHaveLength(1);
    expect(assignments[0]).toMatchObject({
      gatewayId: "shared-light",
      state: "serving",
      epoch: 5,
    });

    const brokenRoot = await store.gateways.roots.get("iso-broken");
    expect(brokenRoot?.desiredStatus).toBe("retired");

    const user = await store.users.records.get("u1");
    expect(user?.fences.sourceTransferFence).toBeUndefined();
    expect(user?.fences.computerRecovery).toBeUndefined();

    const stores = await store.users.agentStores.list("u1");
    expect(stores).toHaveLength(1);
    expect(stores[0].schema).toBe("agent_alice_coach");
    const workspace = await store.workspaces.records.get("alice");
    expect(workspace?.giteaRepoName).toBe("alice-workspace");
    expect(workspace?.mattermostTeamId).toBe("mm-team-1");

    const nextTick = await reconcileDesiredPlacement({ store, now: () => nowMs + 1_000 }, "u1");
    expect(nextTick.action).toBe("stay-reverted");
  });

  it("reverts to shared when isolated gateway provisioning throws or times out", async () => {
    const { store, seedRuntime } = createFixtureStore();
    const nowMs = 50_000;
    await store.gateways.roots.create(sharedRoot("shared-a"));
    seedRuntime(runtimeRecord("shared-a", { lastHeartbeatAt: nowMs }));
    await seedUserOnShared(store, "u1", "alice", "shared-a", 1);

    const app = makeApp(store, () => nowMs);
    await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 1 })
      .expect(202);

    const failedProvision = await reconcileDesiredPlacement(
      {
        store,
        now: () => nowMs,
        provisionIsolatedGateway: async () => {
          throw new Error("quota exhausted in zone");
        },
      },
      "u1",
    );
    expect(failedProvision.action).toBe("reverted-to-shared");
    if (failedProvision.action === "reverted-to-shared") {
      expect(failedProvision.failure.code).toBe("isolated_provision_failed");
      expect(failedProvision.failure.message).toContain("quota exhausted");
    }

    const app2 = makeApp(store, () => nowMs + 1_000);
    await request(app2)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "isolated", sizingProfile: "m", generation: 2 })
      .expect(202);

    const timedOutAt = nowMs + 1_000 + 600_000;
    await store.fleetRegistry.patch("shared-a", {
      heartbeat: {
        status: "ready",
        lastHeartbeatAt: timedOutAt,
        version: "1.0.0",
        openclawVersion: "2026.1.0",
        internalUrl: null,
        startedAt: 1,
        mountedCustomers: [],
        migratingIn: [],
      },
    });
    const timedOut = await reconcileDesiredPlacement(
      { store, now: () => timedOutAt, activationTimeoutMs: 60_000 },
      "u1",
    );
    expect(timedOut.action).toBe("reverted-to-shared");
    if (timedOut.action === "reverted-to-shared") {
      expect(timedOut.failure.code).toBe("isolated_gateway_timeout");
    }
  });

  it("converges isolated -> shared cleanly without recording a failure", async () => {
    const { store, seedRuntime } = createFixtureStore();
    const nowMs = 20_000;
    await store.gateways.roots.create(sharedRoot("shared-a"));
    await store.gateways.roots.create(isolatedRoot("iso-alice", "u1", "alice"));
    seedRuntime(runtimeRecord("shared-a", { lastHeartbeatAt: nowMs }));
    seedRuntime(runtimeRecord("iso-alice", { lastHeartbeatAt: nowMs }));

    await store.users.records.create({ uid: "u1", createdAt: 100 });
    await store.users.records.patch("u1", { slug: "alice" });
    await store.gateways.assignments.put({
      uid: "u1",
      slug: "alice",
      gatewayId: "iso-alice",
      source: "migrate-user",
      state: "serving",
      epoch: 2,
      createdAt: 100,
      updatedAt: 100,
      updatedByOperationId: null,
    });

    const app = makeApp(store, () => nowMs);
    await request(app)
      .put("/api/admin/users/u1/desired-placement")
      .send({ desiredMode: "shared", generation: 1 })
      .expect(202);

    const moved = await reconcileDesiredPlacement({ store, now: () => nowMs }, "u1");
    expect(moved.action).toBe("moved-to-shared");
    if (moved.action !== "moved-to-shared") throw new Error("expected moved-to-shared");
    expect(moved.gatewayId).toBe("shared-a");
    expect(moved.retiredGatewayIds).toEqual(["iso-alice"]);
    expect(moved.observed).toMatchObject({
      mode: "shared",
      gatewayId: "shared-a",
      status: "serving",
      lastFailure: null,
    });
  });

  it("selects least-loaded ready shared gateway and ignores stale or non-running candidates", async () => {
    const { store, seedRuntime } = createFixtureStore();
    const nowMs = 200_000;
    await store.gateways.roots.create(sharedRoot("shared-stale"));
    await store.gateways.roots.create(sharedRoot("shared-draining", "draining"));
    await store.gateways.roots.create(sharedRoot("shared-b"));
    await store.gateways.roots.create(sharedRoot("shared-a"));

    seedRuntime(runtimeRecord("shared-stale", { lastHeartbeatAt: 1 }));
    seedRuntime(runtimeRecord("shared-draining", { lastHeartbeatAt: nowMs }));
    seedRuntime(runtimeRecord("shared-b", { lastHeartbeatAt: nowMs }));
    seedRuntime(runtimeRecord("shared-a", { lastHeartbeatAt: nowMs }));

    await seedUserOnShared(store, "u1", "alice", "shared-a", 1);

    const [roots, runtimes, assignments] = await Promise.all([
      store.gateways.roots.list(),
      store.fleetRegistry.list(),
      store.gateways.assignments.listAll(),
    ]);

    const picked = selectHealthiestSharedGateway({ roots, runtimes, assignments, now: nowMs });
    expect(picked?.gatewayId).toBe("shared-b");

    const revertMissing = await revertUserToShared({ store, now: () => nowMs }, "unknown-uid");
    expect(revertMissing).toMatchObject({ ok: false, error: "user_not_found" });
  });
});
