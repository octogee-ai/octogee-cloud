import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { centralGatewayReleasePayload, type CentralReleaseAuthority, type ReleaseDigestManifest } from "@octogee/core/artifact-registry";
import { createDocumentFixtureStore, FIXTURE_SIZING_PROFILES } from "@octogee/core-testing/journal-store";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { markGatewayLive, markHeldRebuildInstalled, refineGatewayConvergenceAction } from "../index.js";
import { readVerifiedGatewayOpenClawBuild } from "../lib/verified-openclaw-build.js";
import { addAdminDurableRebuildRoutes, addOwnerDurableRebuildRoutes, type DurableRebuildCompatibility } from "../admin-durable-rebuild.js";

const uid = "owner-alice";
const slug = "alice";
const from = "builder-original";
const to = "builder-fresh";
const digest = (n: string) => `sha256:${n.repeat(64)}`;
const manifest: ReleaseDigestManifest = {
  sourceSha: "a".repeat(40), openclawSourceSha: "b".repeat(40), openclawUpstreamRef: "main",
  manifestDigest: digest("8"), openclawVersion: "2026.12.1", repository: "registry.example/octogee",
  surfaces: { gateway: { "octogee-gateway": digest("1"), "octogee-gateway-builder": digest("2"), "gateway-edge": digest("3") }, platform: {} },
};
const payload = centralGatewayReleasePayload(manifest);
const payloadHash = releasePayloadHash(payload);
const selection = { toGatewayId: to, sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest };
const evidence: DurableRebuildCompatibility = {
  configRevision: "c".repeat(40), workspaceCheckpoint: "d".repeat(64), scheduleCheckpoint: "e".repeat(64),
  skippedSettings: [{ path: "agents.defaults.field", reason: "target_rejected" }], heldSchedules: [],
};

function root(gatewayId: string, lease = { leaseId: "one", generation: 1 }) {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
    latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1,
    gatewayClass: "isolated", imageProfile: "isolated", runtime: "gce-vm",
    profile: null, sizingTier: "s", sizingProfile: "pro", gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
    ownerUid: uid, builderSlug: slug, modelBrokerLimits: null,
    allocation: { kind: "disposable-builder", schemaVersion: 1, ...lease, claimedByUid: uid },
  };
}

function fixture(compatibility: DurableRebuildCompatibility | null, seededTarget = true, shared = false, owner = false) {
  const now = Date.now();
  const targetLease = shared ? { leaseId: "pinned", generation: 5 } : { leaseId: "one", generation: 1 };
  function runtime(gatewayId: string, instanceId: string, held: boolean) {
    return {
      docKind: "runtime", gatewayId, release: 1, lifecycle: held ? "provisioning" : "serving", runtime: "gce-vm",
      vm: { status: "RUNNING", instanceId, instanceName: gatewayId, internalIp: "192.0.2.10", startedAt: now - 500 },
      heartbeat: { status: held ? "booting" : "ready", configuredBuilder: { state: "claimed", generation: held ? targetLease.generation : 1 }, startedAt: now - 400, version: "aaaaaaa-oc2026.12.1", lastHeartbeatAt: now, mountedCustomers: held ? [] : [slug],
        openclawProcess: { state: held ? "held" : "serving", migrationId: null } },
      vmImages: { instanceId, observedAt: now, containers: [
        { name: "gateway", running: true, imageReference: `${manifest.repository}/octogee-gateway-builder:aaaaaaa-oc2026.12.1@${digest("2")}`, digests: [`${manifest.repository}/octogee-gateway-builder@${digest("2")}`] },
        { name: "gateway-edge", running: true, imageReference: `${manifest.repository}/gateway-edge:aaaaaaa-oc2026.12.1@${digest("3")}`, digests: [`${manifest.repository}/gateway-edge@${digest("3")}`] },
      ] },
    };
  }
  const store = createDocumentFixtureStore({
    "users/owner-bob": { username: "bob" },
    [`users/${uid}`]: { username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: from,
      ...(shared ? { activationLease: { leaseId: "pinned", generation: 5, status: "requested" } } : {}),
      ...(owner ? { activationLease: { leaseId: "one", generation: 1, status: "active", targetGatewayId: from, builderSlug: slug } } : {}) } } },
    [`gateways/${from}`]: { ...root(from), ...(shared ? { gatewayClass: "shared", imageProfile: "standard",
      sizingProfile: null, runtime: "cluster", ownerUid: null, builderSlug: null, allocation: null } : {}) },
    "config/orchestrator": { sizingProfiles: FIXTURE_SIZING_PROFILES,
      ...(shared ? { placementAutomationOwner: "client", placementAutomationYieldedAt: now - 500 } : {}) },
    [`gateways/${from}/releases/1`]: { gatewayId: from, release: 1, payload, payloadHash, createdBy: "test", createdAt: 1, sourceRelease: null, note: null },
    [`glmGateways/${from}`]: { ...runtime(from, "111", false), openclawHealthyBuild: manifest.openclawSourceSha, ...(shared ? { runtime: "cluster", vm: null,
      kubernetes: { status: "ready", observedAt: now, totalPods: 1, readyPods: 1, pods: [{ uid: "shared-pod-uid" }] } } : {}) },
    [`gateways/${from}/assignments/${uid}`]: { uid, slug, gatewayId: from, state: "serving", source: "migrate-user", epoch: 4, createdAt: 1, updatedAt: 1,
      ...(shared ? { updatedByOperationId: "spot-return" } : {}) },
    ...(shared ? { "glmOperations/spot-return": {
      id: "spot-return", kind: "migrate-user", status: "succeeded", input: { durableRecovery: true, uid, userSlug: slug, toGatewayId: from },
      restoreAttempt: { phase: "acknowledged", assignmentEpoch: 4, sourceConfigCheckpoint: { commit: evidence.configRevision } },
      steps: [], createdAt: 100, startedAt: 110, completedAt: 120,
    } } : {}),
    ...(seededTarget ? {
      [`gateways/${to}`]: root(to, targetLease),
      [`glmGateways/${to}`]: { ...runtime(to, "222", true), vmHome: { durableRebuildCandidate: {
        uid, sourceGatewayId: from, sourceAssignmentEpoch: 4, phase: "preparing",
        instanceId: "222", targetRelease: { release: 1, payloadHash, openclawSourceSha: manifest.openclawSourceSha },
        home: { projectId: "test", zone: "us-central1-a", name: "target-home", id: "400",
          source: "projects/test/zones/us-central1-a/disks/target-home", sizeGb: 20, diskType: "pd-balanced" },
      } } },
      [`gateways/${to}/releases/1`]: { gatewayId: to, release: 1, payload, payloadHash, createdBy: "test", createdAt: 1, sourceRelease: null, note: null },
    } : {}),
  });
  const verifyPreflight = vi.fn(async () => compatibility);
  const releaseAuthority = { resolveManifest: vi.fn(async () => manifest) } as unknown as CentralReleaseAuthority;
  const app = express().use(express.json());
  app.use((req, _res, next) => { req.uid = req.get("x-test-operator") ?? "operator"; next(); });
  const deps = { store, releaseEnvironment: "test" as const, releaseAuthority, verifyPreflight };
  addAdminDurableRebuildRoutes(app, deps);
  const ownerRouter = express.Router();
  addOwnerDurableRebuildRoutes(ownerRouter, deps);
  app.use("/owner", ownerRouter);
  const call = (action: "prepare" | "preview" | "confirm" | "wake", body: Record<string, unknown> = selection) =>
    request(app).post(`/users/${uid}/durable-rebuild/${action}`).send(body);
  return { app, store, call, verifyPreflight };
}

describe("durable rebuild operator admission", () => {
  it("publishes only the measured held installation and keeps generic handoff and placement closed", async () => {
    const { store, call } = fixture(evidence);
    await store.gateways.roots.patch(to, { liveRelease: null });
    const gateway = (await store.gateways.roots.get(to))!;
    const runtime = (await store.fleetRegistry.get(to))!;
    const reconcileSurgeHandoff = vi.fn();
    const passDeps = { store, reconcileSurgeHandoff, log: vi.fn() };
    const refine = () => refineGatewayConvergenceAction({ passDeps, gateway, artifact: payload,
      runtime: { docKind: "runtime", ...runtime }, helmObserved: null, action: { kind: "steady" } });
    await expect(refine()).resolves.toEqual({ kind: "mark-rebuild-installed" });
    expect(reconcileSurgeHandoff).not.toHaveBeenCalled();
    await markGatewayLive(passDeps, gateway, payload);
    expect((await store.gateways.roots.get(to))?.liveRelease).toBeNull();

    await store.fleetRegistry.patch(to, { vmImages: { ...runtime.vmImages!, instanceId: "999" } });
    await markHeldRebuildInstalled(passDeps, gateway, payload);
    expect((await store.gateways.roots.get(to))?.liveRelease).toBeNull();

    await store.fleetRegistry.patch(to, { vmImages: runtime.vmImages });
    await markHeldRebuildInstalled(passDeps, gateway, payload);
    expect((await store.gateways.roots.get(to))?.liveRelease).toBe(1);
    expect(await store.fleetRegistry.get(to)).toMatchObject({
      lifecycle: "provisioning", heartbeat: { status: "booting", mountedCustomers: [], openclawProcess: { state: "held" } },
    });
    await call("preview").expect(200);
  });

  it("keeps a promoted computer out of generic handoff until signed readiness is released", async () => {
    const { store } = fixture(evidence);
    const runtime = (await store.fleetRegistry.get(to))!;
    const gateway = (await store.gateways.roots.get(to))!;
    const candidate = runtime.vmHome?.durableRebuildCandidate as Record<string, unknown>;
    const reconcileSurgeHandoff = vi.fn();
    const health = {
      status: "ready" as const, version: "aaaaaaa-oc2026.12.1", fleetSignatureCapability: "gateway-scoped" as const,
      handoffReleased: false, publicReady: undefined as true | undefined, prelaunchState: "serving" as const, mountedCustomers: [slug],
      signedFleetState: { status: "ready", version: "aaaaaaa-oc2026.12.1", users: [slug] },
    };
    await store.fleetRegistry.patch(to, { vmHome: { durableRebuildCandidate: { ...candidate, phase: "promoted" } } });
    const readRebuildTargetHealth = vi.fn(async () => health);
    const promoted = (await store.fleetRegistry.get(to))!;
    const passDeps = { store, readRebuildTargetHealth, reconcileSurgeHandoff };
    const refine = () => refineGatewayConvergenceAction({ passDeps, gateway, artifact: payload,
      runtime: { docKind: "runtime", ...promoted }, helmObserved: null, action: { kind: "steady" } });
    await expect(refine()).resolves.toEqual({ kind: "steady" });
    health.handoffReleased = true;
    await expect(refine()).resolves.toEqual({ kind: "steady" });
    health.publicReady = true;
    await expect(refine()).resolves.toMatchObject({ kind: "mark-live", vmReady: { state: health.signedFleetState } });
    expect(reconcileSurgeHandoff).not.toHaveBeenCalled();
  });

  it("verifies the restored Native process while public readiness remains held", async () => {
    const { store } = fixture(evidence);
    const listClusterPods = vi.fn();
    const build = () => readVerifiedGatewayOpenClawBuild(store, to, 1, {
      listClusterPods, rebuildTarget: { phase: "restoring", migrationId: "mig-rebuild" },
    });
    expect(await build()).toBeNull();
    const runtime = (await store.fleetRegistry.get(to))!;
    await store.fleetRegistry.patch(to, { openclawHealthyBuild: "f".repeat(40) });
    await store.fleetRegistry.recordHeartbeat(to, { ...runtime.heartbeat, mountedCustomers: [slug],
      openclawProcess: { state: "serving", migrationId: null } });
    expect(await build()).toBeNull();
    await store.fleetRegistry.patch(to, { openclawHealthyBuild: manifest.openclawSourceSha });
    expect(await build()).toMatchObject({ openclawSourceSha: manifest.openclawSourceSha });
    expect(await readVerifiedGatewayOpenClawBuild(store, to, 1, { listClusterPods })).toBeNull();
  });

  it("prepares one digest-bound isolated candidate without changing the source assignment", async () => {
    const { store, call } = fixture(evidence, false);
    const requested = { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest };
    const prepared = await call("prepare", requested).expect(202);
    const gatewayId = prepared.body.toGatewayId;
    expect(gatewayId).not.toBe(from);
    expect((await call("prepare", requested).expect(202)).body).toEqual(prepared.body);
    expect(await store.gateways.releases.get(gatewayId, 1)).toMatchObject({ payloadHash });
    expect(await store.fleetRegistry.get(gatewayId)).toMatchObject({ lifecycle: "provisioning", vmHome: { durableRebuildCandidate: {
      uid, sourceGatewayId: from, sourceAssignmentEpoch: 4, phase: "preparing",
    } } });
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
    await call("prepare", { ...requested, sourceGatewayId: from, sourceAssignmentEpoch: 3 }).expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toEqual([]);
  });

  it("admits a Shared source only through its prior Spot receipt and binds the exact source pod", async () => {
    const h = fixture(evidence, true, true);
    const preview = await h.call("preview").expect(200);
    expect(h.verifyPreflight).toHaveBeenCalledWith(expect.objectContaining({
      sourcePodUid: "shared-pod-uid", sourceConfigRevision: evidence.configRevision,
    }));
    await h.call("confirm", { ...selection, previewId: preview.body.previewId }).expect(202);
    const queued = await h.store.journal.operations.get(preview.body.previewId);
    expect(queued?.input).toMatchObject({ sourcePodUid: "shared-pod-uid", targetInstanceId: "222" });
    expect(queued?.input).not.toHaveProperty("sourceInstanceId");
  });

  it("cannot prepare a Shared pinned wake without explicit native sizing or a current scoped Spot receipt", async () => {
    const h = fixture(evidence, false, true);
    const prepare = { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest,
      sourceGatewayId: from, sourceAssignmentEpoch: 4 };
    await h.call("prepare", prepare).expect(409);
    await h.store.gateways.assignments.patch(from, uid, { epoch: 5 });
    await h.call("prepare", { ...prepare, sizingProfile: "pro", sourceAssignmentEpoch: 5 }).expect(409);
    expect(await h.store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 5 });
  });

  function wake() {
    return { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest, sourceGatewayId: from,
      sourceAssignmentEpoch: 4, sizingProfile: "pro", leaseId: "pinned", generation: 5 };
  }

  async function readyWakeCandidate(h: ReturnType<typeof fixture>) {
    const response = await h.call("wake", wake()).expect(202);
    expect(response.body.status).toBe("preparing");
    const candidate = response.body.toGatewayId as string;
    const readyFixture = fixture(evidence, true, true);
    const runtime = (await readyFixture.store.fleetRegistry.get(to))!;
    await h.store.gateways.roots.patch(candidate, { liveRelease: 1 });
    await h.store.fleetRegistry.patch(candidate, {
      lifecycle: runtime.lifecycle, heartbeat: runtime.heartbeat, vm: runtime.vm, vmImages: runtime.vmImages, vmHome: runtime.vmHome,
    });
    return candidate;
  }

  it("does not admit a replacement or stale lease for the pinned wake", async () => {
    const h = fixture(evidence, false, true);
    await h.call("wake", { ...wake(), generation: 4 }).expect(409);
    await h.call("wake", { ...wake(), sourceAssignmentEpoch: 3 }).expect(409);
    expect(await h.store.gateways.roots.list({ ownerUid: uid })).toEqual([]);
  });

  it("waits for the exact held target and requires operator review for material omissions", async () => {
    const h = fixture(evidence, false, true);
    const toGatewayId = await readyWakeCandidate(h);
    expect((await h.call("wake", wake()).expect(202)).body).toMatchObject({
      toGatewayId, status: "review-required", skippedSettings: evidence.skippedSettings,
    });
    expect((await h.store.journal.operations.listForUid(uid, {})).filter(row => row.status !== "succeeded")).toEqual([]);
  });

  it("rechecks exact preflight on automatic enqueue and returns the same operation on retry", async () => {
    const approved = { ...evidence, skippedSettings: [] };
    const h = fixture(approved, false, true);
    const toGatewayId = await readyWakeCandidate(h);
    h.verifyPreflight.mockResolvedValueOnce(approved).mockResolvedValueOnce({ ...approved, configRevision: "d".repeat(40) });
    await h.call("wake", wake()).expect(409);
    const queued = (await h.call("wake", wake()).expect(202)).body;
    expect(queued).toMatchObject({ status: "queued", toGatewayId, sourceAssignmentEpoch: 4, operationId: expect.any(String) });
    expect((await h.call("wake", wake()).expect(202)).body.operationId).toBe(queued.operationId);
    expect(await h.store.journal.operations.get(queued.operationId)).toMatchObject({
      origin: "automatic", input: { wakeLease: { leaseId: "pinned", generation: 5 }, sourcePodUid: "shared-pod-uid" },
    });
  });

  it("binds confirmed preflight, isolated VM identities, source epoch and immutable revision to one operation", async () => {
    const { app, store, call } = fixture(evidence);
    const preview = await call("preview").expect(200);
    expect(preview.body).toMatchObject({
      status: "ready", sourceAssignmentEpoch: 4, target: { release: 1, payloadHash },
      skippedSettings: evidence.skippedSettings,
    });
    const confirmed = { ...selection, previewId: preview.body.previewId };
    const key = preview.body.previewId;
    const accepted = await call("confirm", confirmed).set("Idempotency-Key", key).expect(202);
    expect((await call("confirm", confirmed).set("Idempotency-Key", key).expect(202)).body).toEqual(accepted.body);
    await call("confirm", { ...confirmed, manifestDigest: digest("9") }).set("Idempotency-Key", key).expect(409);
    await call("confirm", confirmed).set("Idempotency-Key", key).set("x-test-operator", "other-operator").expect(409);
    const [operation] = await store.journal.operations.listForUid(uid, { kind: "migrate-user" });
    await request(app).get(`/users/${uid}/durable-rebuild/operations/${preview.body.previewId}`).expect(200).expect(response => {
      expect(response.body).toMatchObject({ status: "pending", sourceAssignmentEpoch: 4, openclawVersion: manifest.openclawVersion });
    });
    await request(app).get(`/users/other-owner/durable-rebuild/operations/${preview.body.previewId}`).expect(404);
    expect(operation?.input).toMatchObject({
      uid, fromGatewayId: from, toGatewayId: to, sourceInstanceId: "111", targetInstanceId: "222",
      expectedSourceEpoch: 4, durableRebuild: true, targetRelease: { release: 1, payloadHash },
      approvedDurableInputs: { configRevision: evidence.configRevision, configOmissions: evidence.skippedSettings },
    });
  });

  it("does not queue when preflight is unavailable or changes after review", async () => {
    const { store, call, verifyPreflight } = fixture(evidence);
    const preview = await call("preview").expect(200);
    verifyPreflight.mockResolvedValueOnce(null);
    await call("confirm", { ...selection, previewId: preview.body.previewId }).expect(409);
    verifyPreflight.mockResolvedValueOnce({ ...evidence, configRevision: "f".repeat(40) });
    await call("confirm", { ...selection, previewId: preview.body.previewId }).expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toEqual([]);
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ epoch: 4, state: "serving" });
  });

  it("refuses to prepare or preview a placement held by a different operator", async () => {
    const { store, call } = fixture(evidence);
    await store.users.records.patch(uid, { openclaw: { managedBy: "operator" } });
    await call("prepare", { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest }).expect(409);
    await call("preview").expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toEqual([]);
  });

  it.each([
    { phase: "copying" },
    { phase: "complete", preparedFor: { leaseId: "origin-lease", generation: 1, sizingKey: "pro" } },
  ])("refuses native preparation and preview with unsettled home metadata %j", async homeMigration => {
    const { store, call, verifyPreflight } = fixture(evidence);
    await store.users.records.setActivationLease(uid, {
      leaseId: "origin-lease", generation: 2, entitlementTier: "pro", status: "active", targetGatewayId: from,
    }, { leaseId: null, generation: null });
    await store.users.records.patch(uid, {
      home: {
        homeDisk: { projectId: "test", zone: "us-central1-a", name: "source-home", id: "300",
          source: "projects/test/zones/us-central1-a/disks/source-home", sizeGb: 20, diskType: "pd-balanced" },
        homeMigration,
      },
    });
    const prepared = await call("prepare", { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest }).expect(409);
    const previewed = await call("preview").expect(409);
    expect(prepared.body.error).toMatch(/unsettled or changed home preparation custody/);
    expect(previewed.body.error).toMatch(/unsettled or changed home preparation custody/);
    expect(verifyPreflight).not.toHaveBeenCalled();
  });

  it("refuses Shared preparation and preview while native home erasure is unsettled", async () => {
    const { store, call, verifyPreflight } = fixture(evidence, true, true);
    await store.users.records.patch(uid, { home: { homeErasure: [{ diskId: "retired-home", requestedAt: 100 }] } });
    const prepared = await call("prepare", { sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest,
      sizingProfile: "pro", sourceGatewayId: from, sourceAssignmentEpoch: 4 }).expect(409);
    const previewed = await call("preview").expect(409);
    expect(prepared.body.error).toMatch(/retained native home custody/);
    expect(previewed.body.error).toMatch(/retained native home custody/);
    expect(verifyPreflight).not.toHaveBeenCalled();
  });

  it("refuses an exact preview when the source assignment epoch changes", async () => {
    const { store, call } = fixture(evidence);
    const preview = await call("preview").expect(200);
    await store.gateways.assignments.patch(from, uid, { epoch: 5 });
    await call("confirm", { ...selection, previewId: preview.body.previewId }).expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toEqual([]);
  });
});


describe("active Builder owner authorization", () => {
  it("binds approval to an exact active owner release and source before preparing or switching", async () => {
    const { app, store, verifyPreflight } = fixture(evidence, true, false, true);
    const ownerRequest = (verb: "get" | "post", action: string) => request(app)[verb](`/owner/${action}`).set("x-test-operator", uid);
    await ownerRequest("get", "source").expect(200, { sourceGatewayId: from, sourceAssignmentEpoch: 4,
      running: { payloadHash, openclawSourceSha: manifest.openclawSourceSha, openclawVersion: manifest.openclawVersion } });
    await ownerRequest("post", "prepare").send({ sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest,
      sourceGatewayId: from, sourceAssignmentEpoch: 4, sourcePayloadHash: "0".repeat(64) }).expect(409);
    await ownerRequest("post", "preview").send({ ...selection, uid: "other-owner" }).expect(400);
    expect(verifyPreflight).not.toHaveBeenCalled();
    const preview = await ownerRequest("post", "preview").send(selection).expect(200);
    const previewId = preview.body.previewId;
    await ownerRequest("post", "confirm").send({ ...selection, previewId }).expect(202);
    const operation = await store.journal.operations.get(previewId);
    expect(operation).toMatchObject({ createdBy: uid, inputUid: uid, input: { ownerRequested: true, sourcePayloadHash: payloadHash } });
    await ownerRequest("get", `operations/${previewId}`).expect(200);
    await request(app).get(`/owner/operations/${previewId}`).set("x-test-operator", "owner-bob").expect(404);
  });

  it("prepares the server-selected target under the current owner and source lease", async () => {
    const { app, store } = fixture(evidence, false, false, true);
    const result = await request(app).post("/owner/prepare").set("x-test-operator", uid).send({
      sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest,
      sourceGatewayId: from, sourceAssignmentEpoch: 4, sourcePayloadHash: payloadHash,
    }).expect(202);
    expect(await store.gateways.roots.get(result.body.toGatewayId)).toMatchObject({
      ownerUid: uid, builderSlug: slug, allocation: { leaseId: "one", generation: 1 },
    });
    expect(await store.fleetRegistry.get(result.body.toGatewayId)).toMatchObject({
      vmHome: { durableRebuildCandidate: { uid, sourceGatewayId: from, sourceAssignmentEpoch: 4 } },
    });
  });

  it("does not allow a signed-in owner without an active native Builder lease to preview", async () => {
    const { app, verifyPreflight } = fixture(evidence);
    await request(app).post("/owner/preview").set("x-test-operator", uid).send(selection).expect(403);
    expect(verifyPreflight).not.toHaveBeenCalled();
  });
});
