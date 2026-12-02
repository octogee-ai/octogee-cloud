import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { createTenantEnforcementMiddleware } from "../middleware/tenant-enforcement.js";
import { createFleetBrokerRoutes } from "./fleet-broker/index.js";

const source = "shared-17";
const target = "builder-alice";
const uid = "owner-one";
const podUid = "42";
const podName = gatewayVmPodName(target, podUid);
const sharedPod = "octogee-gateway-shared-17-abc-123";
const operationId = "rebuild-id";
const sha = "a".repeat(40);
const now = Date.now();
const restore = {
  operationId, uid, slug: "alice", gatewayId: target, fromGatewayId: source, assignmentEpoch: 2,
  attemptId: "restore-2", phase: "dispatched", claimStartedAt: now, freshRuntimeStores: true,
  targetRelease: { release: 1, openclawSourceSha: sha },
};
function root(gatewayId: string, shared: boolean) {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test", latestRelease: 1,
    desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1,
    gatewayClass: shared ? "shared" : "isolated", imageProfile: shared ? "standard" : "isolated",
    profile: null, ownerUid: shared ? null : uid, builderSlug: shared ? null : "alice",
  };
}

function assignment(gatewayId: string, state: string, epoch: number) {
  return { gatewayId, uid, slug: "alice", state, epoch, source: "migrate-user", updatedByOperationId: operationId };
}
function fixture({ checkpoint = false, stalePod = false, genericPreparation = false, foreignFence = false, multiple = false, mounted = "alice" } = {}) {
  const docs = {
    [`gateways/${source}`]: { ...root(source, true), ephemeralWriter: { podUid: "active-shared", podName: sharedPod } },
    [`gateways/${target}`]: root(target, false),
    [`glmGateways/${source}`]: { docKind: "runtime", gatewayId: source, lifecycle: "serving", release: 1, heartbeat: { mountedCustomers: [mounted] } },
    [`glmGateways/${target}`]: { docKind: "runtime", gatewayId: target, lifecycle: "provisioning", release: 1, runtime: "gce-vm",
      vm: { status: "RUNNING", instanceId: podUid }, openclawHealthyBuild: sha, heartbeat: { mountedCustomers: [] } },
    [`gateways/${source}/assignments/${uid}`]: assignment(source, checkpoint ? "serving" : "quiescing", 1),
    ...(multiple ? { [`gateways/${source}/assignments/other`]: { ...assignment(source, "serving", 1), uid: "other", slug: "betty" } } : {}),
    ...(!genericPreparation ? {
      [`gateways/${target}/assignments/${uid}`]: assignment(target, "migrating", 2),
      [`glmOperations/${operationId}`]: { id: operationId, kind: "migrate-user", status: "running", startedAt: now, steps: [],
        input: { uid, userSlug: "alice", fromGatewayId: source, toGatewayId: target, durableRebuild: true, targetInstanceId: podUid, expectedSourceEpoch: 1 },
        restoreAttempt: restore },
    } : {}),
    [`users/${uid}`]: { username: "alice", provisioning: { openclaw: { gatewayId: source,
      ...(!genericPreparation ? { restoreFence: foreignFence ? { ...restore, attemptId: "foreign" } : restore } : {}) } } },
  };
  const store = createDocumentFixtureStore(docs);
  const createBlobSignedUrl = vi.fn(async () => ({ url: "http://local.invalid/blob", method: "GET" as const, gcsPath: "fixture", expiresAt: new Date(now).toISOString() }));
  const app = express().use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = checkpoint
      ? { kind: "gateway", saName: "gateway", gatewayId: source, podName: sharedPod, podUid: stalePod ? "stale" : "active-shared" }
      : { kind: "gateway", saName: "gateway", gatewayId: target, ownerUid: uid, podName, podUid: stalePod ? "43" : podUid };
    next();
  });
  app.use(createTenantEnforcementMiddleware({ readFlowGateway: async () => null, store, onDenied: async () => {} }));
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, createBlobSignedUrl,
    readBlobMetadata: async () => ({ generation: "10", size: "4", md5Hash: "a".repeat(22) + "==" }) }));
  return { app, store, createBlobSignedUrl };
}

describe("Builder rebuild broker custody", () => {
  it.each([false, true])("records the Shared checkpoint only for the published unowned writer (stale=%s)", async stalePod => {
    const { app, store } = fixture({ checkpoint: true, stalePod });
    await request(app).post("/internal/fleet/system-config-status")
      .send({ gatewayId: source, revisionId: source, status: { state: "clean", acceptedCommit: sha } }).expect(204);
    const checkpoint = (await store.fleetRegistry.get(source))?.heartbeat.configStatus?.acceptedCheckpoint;
    if (stalePod) expect(checkpoint).toBeUndefined();
    else expect(checkpoint).toMatchObject({ uid, assignmentEpoch: 1, commit: sha, podUid: "active-shared" });
  });

  it.each([{ multiple: true }, { mounted: "former-owner" }])("declines ambiguous Shared config telemetry %j", async state => {
    const { app, store } = fixture({ checkpoint: true, ...state });
    await request(app).post("/internal/fleet/system-config-status")
      .send({ gatewayId: source, revisionId: source, status: { state: "clean", acceptedCommit: sha } }).expect(204);
    expect((await store.fleetRegistry.get(source))?.heartbeat.configStatus?.acceptedCheckpoint).toBeUndefined();
  });

  it("authorizes exact pre-ack blob materialization, without opening ordinary download or another tenant", async () => {
    const { app, createBlobSignedUrl } = fixture();
    const materialize = (slug: string) => request(app).post("/internal/fleet/blob/materialization/read-url")
      .send({ gatewayId: target, slug, workspace: true, path: "assets/file.bin", size: 4, sha256: sha.padEnd(64, "a") });
    await materialize("alice").expect(200);
    expect(createBlobSignedUrl).toHaveBeenCalledWith({ gcsPath: `customers/alice/.objects/${sha.padEnd(64, "a")}`, action: "read", generation: "10" });
    await materialize("betty").expect(403);
    await request(app).post("/internal/fleet/blob/download-url").send({ gatewayId: target, slug: "alice", path: "assets/file.bin" }).expect(403);
  });

  it.each([{ stalePod: true }, { genericPreparation: true }, { foreignFence: true }])("refuses blob signing without exact restore custody %j", async opts => {
    const { app, createBlobSignedUrl } = fixture(opts);
    await request(app).post("/internal/fleet/blob/materialization/read-url")
      .send({ gatewayId: target, slug: "alice", workspace: true, path: "assets/file.bin", size: 4, sha256: "a".repeat(64) }).expect(403);
    expect(createBlobSignedUrl).not.toHaveBeenCalled();
  });
});
