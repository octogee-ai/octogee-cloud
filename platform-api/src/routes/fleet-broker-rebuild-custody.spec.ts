import express from "express";
import rateLimit from "express-rate-limit";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { configuredUserPreparationAllowed } from "../lib/user-preparation.js";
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
const tag = "abcdef0";
const repo = "registry.example/octogee";
const image = (name: string, char: string) => ({ imageRepository: `${repo}/${name}`, imageTag: `${tag}@sha256:${char.repeat(64)}` });
const payload = { ...image("octogee-gateway", "b"), openclawSourceSha: sha,
  profileImages: { isolated: image("octogee-gateway-builder", "c") }, gatewayEdgeImage: image("gateway-edge", "d") };
const pinned = { release: 1, openclawSourceSha: sha, payloadHash: releasePayloadHash(payload) };
const disk = { projectId: "test-project", zone: "test-zone", name: "target-home", id: "123",
  source: "projects/test-project/zones/test-zone/disks/target-home", sizeGb: 10, diskType: "pd-balanced" };
const restore = {
  operationId, uid, slug: "alice", gatewayId: target, fromGatewayId: source, assignmentEpoch: 2,
  attemptId: "restore-2", phase: "dispatched", claimStartedAt: now, dispatchedAt: now + 1, freshRuntimeStores: true,
  targetRelease: pinned, rebuildActivationScope: null, expectedSystemConfigCommit: sha,
  durableRebuildHomePromotion: { sourceHome: null, targetHome: disk, sourcePodUid: "active-shared", targetInstanceId: podUid },
};
function root(gatewayId: string, shared: boolean) {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test", latestRelease: 1,
    desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1,
    gatewayClass: shared ? "shared" : "isolated", imageProfile: shared ? "standard" : "isolated",
    profile: null, sizingTier: null, gcpProject: null, gatewayContainerSecurityContext: null,
    serviceAccountName: null, serviceAccount: null, builderAccess: null, modelBrokerLimits: null, ownerUid: shared ? null : uid, builderSlug: shared ? null : "alice",
  };
}

function assignment(gatewayId: string, state: string, epoch: number) {
  return { gatewayId, uid, slug: "alice", state, epoch, source: "migrate-user", updatedByOperationId: operationId };
}
function fixture({ checkpoint = false, stalePod = false, genericPreparation = false, foreignFence = false, multiple = false, mounted = "alice", staleImages = false, changedEdge = false, changedRelease = false } = {}) {
  const containers = [{ name: "gateway", ...payload.profileImages.isolated }, { name: "gateway-edge", ...payload.gatewayEdgeImage }]
    .map(({ name, imageRepository, imageTag }) => {
      const actualTag = changedEdge && name === "gateway-edge" ? `${tag}@sha256:${"e".repeat(64)}` : imageTag;
      return { name, running: true, imageReference: `${imageRepository}:${actualTag}`, digests: [`${imageRepository}@${actualTag.split("@")[1]}`] };
    });
  const docs = {
    [`gateways/${source}`]: { ...root(source, true), ephemeralWriter: { podUid: "active-shared", podName: sharedPod } },
    [`gateways/${target}`]: root(target, false),
    [`gateways/${target}/releases/1`]: { gatewayId: target, release: 1, payloadHash: pinned.payloadHash,
      payload: changedRelease ? { ...payload, openclawSourceSha: "e".repeat(40) } : payload },
    [`glmGateways/${source}`]: { docKind: "runtime", gatewayId: source, lifecycle: "serving", release: 1, heartbeat: { mountedCustomers: [mounted] } },
    [`glmGateways/${target}`]: { docKind: "runtime", gatewayId: target, lifecycle: "provisioning", release: 1, runtime: "gce-vm",
      vm: { status: "RUNNING", instanceId: podUid, startedAt: now - 1000 },
      vmInstance: { ownerUid: uid, builderSlug: "alice" },
      vmImages: { instanceId: podUid, observedAt: now - (staleImages ? 2000 : 500), containers },
      vmHome: { durableRebuildCandidate: { phase: "preparing", uid, sourceGatewayId: source, sourceAssignmentEpoch: 1,
        targetRelease: pinned, instanceId: podUid, home: disk } },
      heartbeat: { mountedCustomers: [], openclawProcess: { state: "held", migrationId: `mig-${operationId}` } } },
    [`gateways/${source}/assignments/${uid}`]: assignment(source, checkpoint ? "serving" : "quiescing", 1),
    ...(multiple ? { [`gateways/${source}/assignments/other`]: { ...assignment(source, "serving", 1), uid: "other", slug: "betty" } } : {}),
    ...(!genericPreparation ? {
      [`gateways/${target}/assignments/${uid}`]: assignment(target, "migrating", 2),
      [`glmOperations/${operationId}`]: { id: operationId, kind: "migrate-user", status: "running", startedAt: now, steps: [], inputUid: uid, gatewayId: target,
        input: { uid, userSlug: "alice", fromGatewayId: source, toGatewayId: target, durableRebuild: true, targetRelease: pinned, targetInstanceId: podUid, expectedSourceEpoch: 1 },
        restoreAttempt: restore,
        schedulerHandoff: { uid, slug: "alice", fromGatewayId: source, toGatewayId: target, migrationId: `mig-${operationId}:scheduler:1:claim:${now}` } },
    } : {}),
    [`users/${uid}`]: { username: "alice", provisioning: { openclaw: { gatewayId: source, status: "complete",
      ...(!genericPreparation ? { restoreFence: foreignFence ? { ...restore, attemptId: "foreign" } : restore } : {}) } } },
  };
  const store = createDocumentFixtureStore(docs);
  const createBlobSignedUrl = vi.fn(async () => ({ url: "http://local.invalid/blob", method: "GET" as const, gcsPath: "fixture", expiresAt: new Date(now).toISOString() }));
  const app = express();
  app.disable("x-powered-by");
  app.use(rateLimit({ windowMs: 60_000, limit: 100 }));
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = checkpoint
      ? { kind: "gateway", saName: "gateway", gatewayId: source, podName: sharedPod, podUid: stalePod ? "stale" : "active-shared" }
      : { kind: "gateway", saName: "gateway", gatewayId: target, ownerUid: uid, podName, podUid: stalePod ? "43" : podUid };
    next();
  });
  app.use(createTenantEnforcementMiddleware({ readFlowGateway: async () => null, store, onDenied: async () => {} }));
  const reconcileDefaultAgentProjectMembership = vi.fn(async () => ({ pendingProjectIds: [] }));
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, createBlobSignedUrl, reconcileDefaultAgentProjectMembership,
    readBlobMetadata: async () => ({ generation: "10", size: "4", md5Hash: "a".repeat(22) + "==" }) }));
  app.get("/internal/gitea/user-pubkeys", (_req, res) => { res.status(204).end(); });
  app.post("/internal/gitea/ensure-user", (_req, res) => { res.status(204).end(); });
  app.post("/internal/gitea/ensure-project-coach-repo", (_req, res) => { res.status(204).end(); });
  app.post("/internal/gitea/ensure-system-config-repo", (_req, res) => { res.status(204).end(); });
  app.post("/internal/gitea/archive-repo", (_req, res) => { res.status(204).end(); });
  return { app, store, createBlobSignedUrl, reconcileDefaultAgentProjectMembership };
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

  it("defers project membership during an exact fenced restore", async () => {
    const { app, store, reconcileDefaultAgentProjectMembership } = fixture();
    await request(app).post("/internal/fleet/reconcile-project-coach-membership").send({ uid }).expect(204);
    expect(reconcileDefaultAgentProjectMembership).not.toHaveBeenCalled();
    expect((await store.users.records.get(uid))?.gateway?.gatewayId).toBe(source);
  });

  it.each([{ genericPreparation: true }, { stalePod: true }, { foreignFence: true }, { changedEdge: true }])(
    "refuses deferred project membership without the exact target custody %j",
    async options => {
      const { app, reconcileDefaultAgentProjectMembership } = fixture(options);
      await request(app).post("/internal/fleet/reconcile-project-coach-membership").send({ uid }).expect(403);
      expect(reconcileDefaultAgentProjectMembership).not.toHaveBeenCalled();
    },
  );

  it("limits held Builder Git access to the dispatched restore and its own prerequisites", async () => {
    const ready = fixture();
    const listed = await request(ready.app).get("/internal/gitea/user-pubkeys").query({ slug: "alice" });
    expect(listed.status).toBe(204);
    await request(ready.app).post("/internal/gitea/ensure-user").send({ slug: "alice" }).expect(204);
    await request(ready.app).post("/internal/gitea/ensure-project-coach-repo").send({ slug: "alice" }).expect(204);
    await request(ready.app).post("/internal/gitea/ensure-system-config-repo").send({ slug: "alice" }).expect(403);
    await request(ready.app).get("/internal/gitea/user-pubkeys").query({ slug: "betty" }).expect(403);
    await request(ready.app).post("/internal/gitea/archive-repo").send({ org: "alice", repo: "workspace" }).expect(403);
    for (const invalid of [{ genericPreparation: true }, { stalePod: true }, { foreignFence: true }, { changedEdge: true }]) {
      await request(fixture(invalid).app).get("/internal/gitea/user-pubkeys").query({ slug: "alice" }).expect(403);
    }
  });

  it("denies ordinary owner bootstrap and full snapshots before assignment but admits the dispatched fresh restore", async () => {
    const cold = fixture({ genericPreparation: true });
    const bootstrap = (app: ReturnType<typeof fixture>["app"]) => request(app).post("/internal/fleet/configured-builder-bootstrap")
      .send({ gatewayId: target, revisionId: target, slug: "alice" });
    const snapshot = (app: ReturnType<typeof fixture>["app"]) =>
      request(app).post("/internal/fleet/user-snapshot").send({ gatewayId: target, uid });
    await bootstrap(cold.app).expect(404);
    await snapshot(cold.app).expect(403);
    const dispatched = fixture();
    await bootstrap(dispatched.app).expect(404);
    const response = await snapshot(dispatched.app).expect(200);
    expect(response.body.user).toMatchObject({
      uid, gatewayId: target, runtimeMutationFenced: true,
      restoreAuthority: { phase: "dispatched", gatewayId: target, freshRuntimeStores: true, expectedSystemConfigCommit: sha },
    });
    expect((await dispatched.store.users.records.get(uid))?.gateway?.gatewayId).toBe(source);
    await snapshot(fixture({ stalePod: true }).app).expect(403);
  });

  it("denies generic workspace preparation and NPM credentials on a held candidate during a running restore", async () => {
    const { app, store } = fixture();
    const bound = { kind: "gateway" as const, gatewayId: target, podName, podUid, ownerUid: uid };
    await expect(configuredUserPreparationAllowed(store, bound, "alice", uid)).resolves.toBe(false);
    await request(app).post("/internal/fleet/npm-registry-credentials")
      .send({ gatewayId: target, slug: "alice" }).expect(403);
  });

  it("authorizes exact cold-candidate pre-ack blob materialization, without opening ordinary download or another tenant", async () => {
    const { app, createBlobSignedUrl } = fixture();
    const materialize = (slug: string) => request(app).post("/internal/fleet/blob/materialization/read-url")
      .send({ gatewayId: target, slug, workspace: true, path: "assets/file.bin", size: 4, sha256: sha.padEnd(64, "a") });
    await materialize("alice").expect(200);
    expect(createBlobSignedUrl).toHaveBeenCalledWith({ gcsPath: `customers/alice/.objects/${sha.padEnd(64, "a")}`, action: "read", generation: "10" });
    await materialize("betty").expect(403);
    await request(app).post("/internal/fleet/blob/download-url").send({ gatewayId: target, slug: "alice", path: "assets/file.bin" }).expect(403);
  });

  it.each([{ stalePod: true }, { genericPreparation: true }, { foreignFence: true }, { staleImages: true }, { changedEdge: true }, { changedRelease: true }])("refuses blob signing without exact restore custody %j", async opts => {
    const { app, createBlobSignedUrl } = fixture(opts);
    await request(app).post("/internal/fleet/blob/materialization/read-url")
      .send({ gatewayId: target, slug: "alice", workspace: true, path: "assets/file.bin", size: 4, sha256: "a".repeat(64) }).expect(403);
    expect(createBlobSignedUrl).not.toHaveBeenCalled();
  });
});

const sharedTarget = "shared-18";
const sharedTargetPod = { uid: "target-cluster-pod", name: "octogee-gateway-shared-18-abc-123" };

async function plannedSharedFixture() {
  const claimStartedAt = Date.now() - 500;
  const plannedSharedRestore = { targetPodUid: sharedTargetPod.uid, targetPodName: sharedTargetPod.name };
  const sharedSourceExclusion = { podUid: "active-shared", excludedAgentIds: ["octogee-alice-coach"] };
  const authority = {
    operationId, uid, slug: "alice", gatewayId: sharedTarget, fromGatewayId: source, assignmentEpoch: 2,
    attemptId: "restore-shared-2", phase: "dispatched", claimStartedAt, dispatchedAt: claimStartedAt + 100,
    freshRuntimeStores: true, targetRelease: pinned, rebuildActivationScope: null, expectedSystemConfigCommit: sha,
    plannedSharedRestore, sharedSourceExclusion,
  };
  const store = createDocumentFixtureStore({
    [`gateways/${source}`]: { ...root(source, true), desiredStatus: "draining" },
    [`gateways/${sharedTarget}`]: root(sharedTarget, true),
    [`gateways/${sharedTarget}/releases/1`]: { gatewayId: sharedTarget, release: 1, payload, payloadHash: pinned.payloadHash },
    [`glmGateways/${sharedTarget}`]: {
      docKind: "runtime", gatewayId: sharedTarget, lifecycle: "serving", release: 1, runtime: "cluster", openclawHealthyBuild: sha,
      heartbeat: { mountedCustomers: [] }, kubernetes: {
        status: "ready", totalPods: 1, readyPods: 1, observedAt: claimStartedAt,
        pods: [sharedTargetPod],
      },
    },
    [`gateways/${source}/assignments/${uid}`]: assignment(source, "quiescing", 1),
    [`gateways/${sharedTarget}/assignments/${uid}`]: assignment(sharedTarget, "migrating", 2),
    [`glmOperations/${operationId}`]: {
      id: operationId, kind: "migrate-user", status: "running", origin: "automatic", startedAt: claimStartedAt,
      steps: [], inputUid: uid, gatewayId: sharedTarget,
      input: { uid, userSlug: "alice", fromGatewayId: source, toGatewayId: sharedTarget,
        source: "continuous-placement-policy", durableRebuild: true, targetRelease: pinned, expectedSourceEpoch: 1,
        plannedSharedRestore, sourcePodUid: "active-shared" },
      restoreAttempt: authority,
      schedulerHandoff: { uid, slug: "alice", fromGatewayId: source, toGatewayId: sharedTarget, migrationId: `mig-${operationId}` },
    },
    [`users/${uid}`]: { username: "alice", provisioning: { openclaw: { gatewayId: source, status: "complete",
      restoreFence: authority, migration: { operationId, state: "migrating", phase: "transferring" } } } },
    "users/foreign": { username: "betty", provisioning: { openclaw: { gatewayId: source, status: "complete" } } },
  });
  await store.secrets.put(uid, { kind: "coach-mattermost", secretId: "coachMattermost", projectId: null,
    personalToken: "fixture-coach-token", mattermostUserId: "fixture-coach-id", createdAt: claimStartedAt, rotatedAt: null });
  const targetTenant = { kind: "gateway" as const, saName: "gateway", gatewayId: sharedTarget,
    podUid: sharedTargetPod.uid, podName: sharedTargetPod.name };
  const sourceTenant = { ...targetTenant, gatewayId: source, podName: sharedPod, podUid: "active-shared" };
  const server = (boundTenant = targetTenant, beforeSnapshotLookup?: () => Promise<void>) => {
    const app = express();
    app.disable("x-powered-by");
    app.use(rateLimit({ windowMs: 60_000, limit: 100 }));
    app.use(express.json());
    app.use((req, _res, next) => { req.boundTenant = boundTenant; next(); });
    app.use(createTenantEnforcementMiddleware({ readFlowGateway: async () => null, store, onDenied: async () => {} }));
    app.use("/internal/fleet", createFleetBrokerRoutes({ store, readRuntimePolicies: async () => {
      await beforeSnapshotLookup?.();
      return new Map([[uid, {
        resolvedPolicy: { modelAccess: "house_only", spendWeekUsd: 10, spendWindowUsd: 2, toolAccess: false, houseFallback: true },
        contextTemplateKey: "free", contextFilePolicy: { templateKey: "free", removedFiles: [] },
      }]]);
    } }));
    return app;
  };
  return { store, server, targetTenant, sourceTenant, authority };
}

describe("Reserved Shared rebuild user snapshot", () => {
  it("projects the exact fenced target snapshot while the owner mirror and source authorization stay at the source", async () => {
    const f = await plannedSharedFixture();
    const target = await request(f.server()).post("/internal/fleet/user-snapshot").send({ uid }).expect(200);
    expect(target.body.user).toMatchObject({ uid, gatewayId: sharedTarget, runtimeMutationFenced: true,
      coachToken: "fixture-coach-token", restoreAuthority: { gatewayId: sharedTarget, operationId, phase: "dispatched",
        attemptId: f.authority.attemptId, assignmentEpoch: 2, freshRuntimeStores: true, expectedSystemConfigCommit: sha } });
    const sourceResponse = await request(f.server(f.sourceTenant)).post("/internal/fleet/user-snapshot").send({ uid }).expect(200);
    expect(sourceResponse.body.user).toMatchObject({ uid, gatewayId: source, coachToken: "fixture-coach-token", runtimeMutationFenced: true });
    expect(sourceResponse.body.user.restoreAuthority).toBeUndefined();
    expect((await f.store.users.records.get(uid))?.gateway?.gatewayId).toBe(source);
  });

  it("refuses foreign users, stale target pods, and an unbound target assignment", async () => {
    const f = await plannedSharedFixture();
    const foreign = await request(f.server()).post("/internal/fleet/user-snapshot").send({ uid: "foreign" }).expect(403);
    const stale = await request(f.server({ ...f.targetTenant, podUid: "old-pod" })).post("/internal/fleet/user-snapshot").send({ uid }).expect(403);
    await f.store.gateways.assignments.patch(sharedTarget, uid, { updatedByOperationId: "other-operation" });
    const foreignAssignment = await request(f.server()).post("/internal/fleet/user-snapshot").send({ uid }).expect(403);
    expect([foreign.body.user, stale.body.user, foreignAssignment.body.user]).toEqual([undefined, undefined, undefined]);
  });

  it("refuses the snapshot if exact target custody is superseded during the runtime policy lookup", async () => {
    const f = await plannedSharedFixture();
    const revoke = vi.fn(async () => { await f.store.users.records.setFence(uid, "restoreFence", { clear: true }); });
    await request(f.server(f.targetTenant, revoke)).post("/internal/fleet/user-snapshot").send({ uid }).expect(403);
    expect(revoke).toHaveBeenCalledOnce();
  });
});
