import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { centralGatewayReleasePayload, resolveImmutableGatewayRelease, type CentralReleaseAuthority, type ReleaseDigestManifest } from "@octogee/core/artifact-registry";

vi.mock("@octogee/core/artifact-registry", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@octogee/core/artifact-registry")>();
  return {
    ...actual,
    resolveImmutableGatewayRelease: vi.fn(actual.resolveImmutableGatewayRelease),
  };
});
import { appendGatewayRelease, asDurableGatewayRoot } from "@octogee/core/gateway-release-append";
import { gatewayArtifactFromReleasePayload } from "@octogee/core/gateway-live-release";
import { createDocumentFixtureStore, FIXTURE_SIZING_PROFILES } from "@octogee/core-testing/journal-store";
import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { advanceActivationLease } from "@octogee/core/isolated-gateway-lifecycle";
import { enqueuePlacementMigrationInTransaction } from "@octogee/core/placement-migrations";
import { builderReturnOperationId } from "@octogee/shared/types/isolated-operation-ids";
import { scheduleExpiredRebuildCandidateRetirement } from "../lib/rebuild-source-retirement.js";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { markGatewayLive, markHeldRebuildInstalled, refineGatewayConvergenceAction } from "../index.js";
import { closeUnstartedCrossBuildEnvironmentRollout } from "../handlers/rollout.js";
import { operationFromRecord } from "../background/operation-worker.js";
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

function fixture(
  compatibility: DurableRebuildCompatibility | null,
  seededTarget = true,
  shared = false,
  owner = false,
  environment: boolean | ReleaseDigestManifest = false,
) {
  const now = Date.now();
  let observedNow: number | undefined;
  const sourceManifest: ReleaseDigestManifest = typeof environment === "object" ? environment : environment ? {
    ...manifest, sourceSha: "1".repeat(40), openclawSourceSha: "2".repeat(40), openclawVersion: "2026.11.13",
    surfaces: { ...manifest.surfaces, gateway: { "octogee-gateway": digest("4"), "octogee-gateway-builder": digest("5"), "gateway-edge": digest("6") } },
  } : manifest;
  const sourcePayload = centralGatewayReleasePayload(sourceManifest);
  const sourcePayloadHash = releasePayloadHash(sourcePayload);
  const targetLease = shared ? { leaseId: "pinned", generation: 5 } : { leaseId: "one", generation: 1 };
  function runtime(gatewayId: string, instanceId: string, held: boolean) {
    const installed = held ? manifest : sourceManifest;
    const builderDigest = installed.surfaces.gateway["octogee-gateway-builder"];
    const edgeDigest = installed.surfaces.gateway["gateway-edge"];
    const tag = `${installed.sourceSha.slice(0, 7)}-oc${installed.openclawVersion}`;
    return {
      docKind: "runtime", gatewayId, release: 1, lifecycle: held ? "provisioning" : "serving", runtime: "gce-vm",
      vm: { status: "RUNNING", instanceId, instanceName: gatewayId, internalIp: "192.0.2.10", startedAt: now - 500 },
      heartbeat: { status: held ? "booting" : "ready", configuredBuilder: { state: "claimed", generation: held ? targetLease.generation : 1 }, startedAt: now - 400, version: tag, lastHeartbeatAt: now, mountedCustomers: held ? [] : [slug],
        openclawProcess: { state: held ? "held" : "serving", migrationId: null } },
      vmImages: { instanceId, observedAt: now, containers: [
        { name: "gateway", running: true, imageReference: `${installed.repository}/octogee-gateway-builder:${tag}@${builderDigest}`, digests: [`${installed.repository}/octogee-gateway-builder@${builderDigest}`] },
        { name: "gateway-edge", running: true, imageReference: `${installed.repository}/gateway-edge:${tag}@${edgeDigest}`, digests: [`${installed.repository}/gateway-edge@${edgeDigest}`] },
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
    [`gateways/${from}/releases/1`]: { gatewayId: from, release: 1, payload: sourcePayload, payloadHash: sourcePayloadHash, createdBy: "test", createdAt: 1, sourceRelease: null, note: null },
    [`glmGateways/${from}`]: { ...runtime(from, "111", false), openclawHealthyBuild: sourceManifest.openclawSourceSha, ...(shared ? { runtime: "cluster", vm: null,
      kubernetes: { status: "ready", observedAt: now, totalPods: 1, readyPods: 1, pods: [{ uid: "shared-pod-uid" }] } } : {}) },
    [`gateways/${from}/assignments/${uid}`]: { uid, slug, gatewayId: from, state: "serving", source: "migrate-user", epoch: 4, createdAt: 1, updatedAt: 1,
      ...(shared ? { updatedByOperationId: "spot-return" } : {}) },
    ...(shared ? { "glmOperations/spot-return": {
      id: "spot-return", kind: "migrate-user", status: "succeeded", input: { durableRecovery: true, uid, userSlug: slug, toGatewayId: from },
      restoreAttempt: { phase: "acknowledged", assignmentEpoch: 4, sourceConfigCheckpoint: { commit: evidence.configRevision } },
      steps: [], createdAt: 100, startedAt: 110, completedAt: 120,
    } } : {}),
    ...(seededTarget ? {
      [`gateways/${to}`]: { ...root(to, targetLease), createdAt: now - 1000 },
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
  const deps = { store, releaseEnvironment: "test" as const, releaseAuthority, verifyPreflight, now: () => observedNow ?? Date.now() };
  addAdminDurableRebuildRoutes(app, deps);
  const ownerRouter = express.Router();
  addOwnerDurableRebuildRoutes(ownerRouter, deps);
  app.use("/owner", ownerRouter);
  const call = (action: "prepare" | "preview" | "confirm" | "wake", body: Record<string, unknown> = selection) =>
    request(app).post(`/users/${uid}/durable-rebuild/${action}`).send(body);
  const advanceClock = async (time: number) => {
    observedNow = time;
    const source = (await store.fleetRegistry.get(from))!;
    await store.fleetRegistry.patch(from, {
      heartbeat: { ...source.heartbeat, lastHeartbeatAt: time },
      vmImages: { ...source.vmImages!, observedAt: time },
    });
  };
  return { app, store, call, verifyPreflight, runtime, sourcePayloadHash, advanceClock };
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

  it.each(["cluster", "ephemeral"] as const)("rejects an isolated %s source before target preflight", async source => {
    const { store, call, verifyPreflight } = fixture(evidence);
    if (source === "cluster") {
      await store.fleetRegistry.patch(from, { runtime: "cluster", vm: null });
    } else {
      const { allocation } = (await store.gateways.roots.get(from))!;
      await store.gateways.roots.patch(from, { allocation: { ...allocation!, ephemeralHomeGiB: 10 } });
    }
    const denied = await call("preview");
    expect(denied.status).toBe(409);
    expect(denied.body.error).toMatch(/running persistent Builder VM/i);
    expect(verifyPreflight).not.toHaveBeenCalled();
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


describe("automatic environment Builder release", () => {
  const compatible = { ...evidence, skippedSettings: [] };

  async function environmentFixture(
    compatibility: DurableRebuildCompatibility,
    manualPreview = false,
    different: boolean | ReleaseDigestManifest = true,
  ) {
    const { app, store, runtime, sourcePayloadHash, advanceClock } = fixture(compatibility, manualPreview, false, true, different);
    const call = () => request(app).post(`/users/${uid}/durable-rebuild/environment`).send({
      sourceSha: selection.sourceSha, manifestDigest: selection.manifestDigest, sourceGatewayId: from,
      sourceAssignmentEpoch: 4, sourcePayloadHash,
    });
    const installed = async () => {
      const candidates = await store.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid });
      const id = candidates.find(item => item.gatewayId !== from)!.gatewayId;
      const original = (await store.fleetRegistry.get(id))!;
      await store.gateways.roots.patch(id, { liveRelease: 1 });
      await store.fleetRegistry.patch(id, { ...runtime(id, "222", true), vmHome: { durableRebuildCandidate: {
        ...readDurableRebuildCandidateHome(original)!, instanceId: "222",
        home: { projectId: "local", zone: "us-central1-a", name: "target-home", id: "400",
          source: "projects/local/zones/us-central1-a/disks/target-home", sizeGb: 20, diskType: "pd-balanced" },
      } } } as never);
    };
    return { call, installed, store, advanceClock };
  }

  it("queues one durable rebuild on clean preflight and reads back terminal failure without retrying", async () => {
    const { call, installed, store } = await environmentFixture(compatible);
    expect((await call().expect(202)).body.status).toBe("preparing");
    await installed();
    const queued = await call().expect(202);
    expect(queued.body.status).toBe("queued");
    const opId = queued.body.operationId;
    expect(await store.journal.operations.get(opId)).toMatchObject({
      origin: "automatic", input: { durableRebuild: true, environmentBuilderRollout: true, fromGatewayId: from },
    });
    await store.journal.operations.patch(opId, { status: "failed" });
    await call().expect(200, { status: "existing", operationId: opId, operationStatus: "failed" });
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toHaveLength(1);
  });

  it("keeps material omissions for explicit review while leaving the source serving", async () => {
    const { call, installed, store } = await environmentFixture(evidence);
    await call().expect(202);
    await installed();
    expect((await call().expect(202)).body.status).toBe("review-required");
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toHaveLength(0);
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("preserves a manual prepared destination instead of adopting it into automatic rollout", async () => {
    const { call, store } = await environmentFixture(compatible, true);
    await call().expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toHaveLength(0);
  });

  it("refuses an accepted explicit owner release even if Product pin observation is stale", async () => {
    const { call, store } = await environmentFixture(compatible);
    await store.journal.operations.create({
      id: "owner-previous-choice", kind: "migrate-user", status: "succeeded", origin: "operator",
      createdBy: uid, createdAt: 1, startedAt: 2, completedAt: 3, inputUid: uid, steps: [],
      input: { source: "operator-durable-rebuild", durableRebuild: true },
    });
    const result = await call().expect(409);
    expect(result.body.error).toContain("owner release selection");
  });

  it("allows one cooled-down retry of an expired uninstalled candidate only after retirement finishes", async () => {
    const { call, store, advanceClock } = await environmentFixture(compatible);
    const first = (await call().expect(202)).body.toGatewayId;
    const finishExpiry = async (destination: string) => {
      const root = (await store.gateways.roots.get(destination))!;
      const completedAt = root.createdAt + 31 * 60_000;
      await advanceClock(completedAt);
      await expect(scheduleExpiredRebuildCandidateRetirement(store, root, await store.fleetRegistry.get(destination),
        completedAt)).resolves.toBe(true);
      const operationId = `expired-rebuild-preparation-${destination}`;
      await store.journal.operations.patch(operationId, { status: "succeeded", completedAt });
      return completedAt;
    };
    const completedAt = await finishExpiry(first);
    expect((await call().expect(202)).body.status).toBe("blocked");
    await advanceClock(completedAt + 31 * 60_000);
    const second = (await call().expect(202)).body.toGatewayId;
    expect(second).not.toBe(first);
    expect(second).toBeTypeOf("string");
    await advanceClock(await finishExpiry(second) + 31 * 60_000);
    expect((await call().expect(202)).body.status).toBe("blocked");
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("does not treat a receipt for different installed source bytes as the same rebuild", async () => {
    const { call, store } = await environmentFixture(compatible);
    await store.journal.operations.create({
      id: "old-environment-attempt", kind: "migrate-user", status: "failed", origin: "automatic",
      createdBy: "product", createdAt: 1, startedAt: 2, completedAt: 3, inputUid: uid, steps: [],
      input: { environmentBuilderRollout: true, fromGatewayId: from, expectedSourceEpoch: 4, sourcePayloadHash: "f".repeat(64),
        sourceSha: manifest.sourceSha, manifestDigest: manifest.manifestDigest },
    });
    expect((await call().expect(202)).body.status).toBe("preparing");
  });

  it("refuses the legacy environment deploy before appending a different-build release", async () => {
    const { store } = await environmentFixture(compatible);
    const gateway = asDurableGatewayRoot(await store.gateways.roots.get(from), from)!;
    await expect(appendGatewayRelease(store, { gateway, artifact: gatewayArtifactFromReleasePayload(payload), payload,
      createdBy: "product", now: 200, sourceRelease: 1, note: null, origin: "automatic", environmentBuilderOwnerUid: uid,
    })).rejects.toThrow("requires durable rebuild");
    expect(await store.gateways.releases.get(from, 2)).toBeNull();
  });

  it.each(["unstarted", "started", "operator"] as const)("closes only an untouched, incompatible automatic rollout before custody: %s", async mode => {
    const { store } = await environmentFixture(compatible);
    const now = Date.now();
    await store.gateways.releases.append({
      gatewayId: from, expectedLatestRelease: 1, createdAt: now, createdBy: "product",
      sourceRelease: 1, payload, payloadHash, note: null, activate: false, updatedBy: "product",
    });
    const operationId = "legacy-environment-rollout";
    await store.journal.operations.create({
      id: operationId, kind: "rollout", status: "pending", origin: mode === "operator" ? "operator" : "automatic",
      createdBy: "product", createdAt: now, startedAt: null, completedAt: null, inputUid: uid, steps: [],
      ...(mode === "started" ? { firstStartedAt: now } : {}),
      input: { gatewayId: from, targetRelease: 2, uid, environmentRollout: true, imageTag: gatewayArtifactFromReleasePayload(payload).imageTag },
    });
    const operation = operationFromRecord((await store.journal.operations.get(operationId))!);
    const result = await store.transaction({ label: "test.close-legacy-environment-rollout" },
      tx => closeUnstartedCrossBuildEnvironmentRollout(tx, operation, now));
    const obsolete = mode === "unstarted";
    expect(result).toBe(obsolete);
    expect(await store.journal.operations.get(operationId)).toMatchObject({
      status: obsolete ? "failed" : "pending", startedAt: null, completedAt: obsolete ? now : null,
    });
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("retains ordinary deploy for an exact equal verified build", async () => {
    const { call } = await environmentFixture(compatible, false, false);
    expect((await call().expect(200)).body).toEqual({ status: "use-live-deploy" });
  });

  it("retains ordinary deploy when only the gateway-edge digest changes under the same OpenClaw and gateway digests", async () => {
    const edgeOnlyChange: ReleaseDigestManifest = {
      ...manifest,
      sourceSha: "1".repeat(40),
      surfaces: {
        ...manifest.surfaces,
        gateway: {
          ...manifest.surfaces.gateway,
          "gateway-edge": digest("6"),
        },
      },
    };
    const { call } = await environmentFixture(compatible, false, edgeOnlyChange);
    expect((await call().expect(200)).body).toEqual({ status: "use-live-deploy" });
  });

  it("prepares and queues a durable rebuild when octogee-gateway-builder digest changes with the same openclawSourceSha", async () => {
    const sameOpenclawDifferentBuilderDigest: ReleaseDigestManifest = {
      ...manifest,
      sourceSha: "1".repeat(40),
      surfaces: {
        ...manifest.surfaces,
        gateway: {
          "octogee-gateway": digest("4"),
          "octogee-gateway-builder": digest("5"),
          "gateway-edge": digest("6"),
        },
      },
    };
    const { call, installed, store } = await environmentFixture(compatible, false, sameOpenclawDifferentBuilderDigest);
    const preparing = await call().expect(202);
    expect(preparing.body).toMatchObject({ status: "preparing", toGatewayId: expect.any(String) });
    expect(preparing.body.toGatewayId).not.toBe(from);

    await installed();
    const queued = await call().expect(202);
    expect(queued.body).toMatchObject({ status: "queued", operationId: expect.any(String) });
    expect(await store.journal.operations.get(queued.body.operationId)).toMatchObject({
      origin: "automatic",
      input: {
        durableRebuild: true,
        environmentBuilderRollout: true,
        fromGatewayId: from,
        toGatewayId: preparing.body.toGatewayId,
      },
    });
  });

  it("preserves a manual prepared destination when builder digest changes under the same openclawSourceSha", async () => {
    const sameOpenclawDifferentBuilderDigest: ReleaseDigestManifest = {
      ...manifest,
      sourceSha: "1".repeat(40),
      surfaces: {
        ...manifest.surfaces,
        gateway: {
          ...manifest.surfaces.gateway,
          "octogee-gateway-builder": digest("5"),
        },
      },
    };
    const { call, store } = await environmentFixture(compatible, true, sameOpenclawDifferentBuilderDigest);
    await call().expect(409);
    expect(await store.journal.operations.listForUid(uid, { kind: "migrate-user" })).toHaveLength(0);
  });

  it("returns blocked without preparing a rebuild candidate when a same-OpenClaw target digest is unverifiable", async () => {
    const { call, store } = await environmentFixture(compatible, false, false);
    const unverifiableArtifact = { ...gatewayArtifactFromReleasePayload(payload), profileImages: undefined };
    vi.mocked(resolveImmutableGatewayRelease).mockResolvedValueOnce({
      ok: {
        sourceSha: manifest.sourceSha,
        manifestDigest: manifest.manifestDigest,
        openclawVersion: manifest.openclawVersion,
        openclawSourceSha: manifest.openclawSourceSha ?? null,
        openclawUpstreamRef: manifest.openclawUpstreamRef,
        payloadHash,
        payload: { ...payload, profileImages: undefined },
        artifact: unverifiableArtifact,
      },
    });
    const res = await call().expect(200);
    expect(res.body).toEqual({ status: "blocked" });
    expect(await store.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid })).toHaveLength(1);
  });
});


describe("prepared Builder candidate lifetime", () => {
  const returnId = builderReturnOperationId(from, 1);
  const returnRequest = { uid, builderSlug: slug, fromGatewayId: from, toGatewayId: "shared-target",
    source: "builder-activation-lease" as const, operationId: returnId };
  const returnLease = { uid, leaseId: "one", generation: 1, fromStatus: "active" as const, toStatus: "returning" as const };
  const requireOwner = async () => undefined;

  it.each(["held", "expired", "explicit"] as const)("treats idle and explicitly requested returns differently with a %s preparation", async mode => {
    const { store } = fixture(evidence, true, false, true);
    const now = Date.now() + (mode === "expired" ? 31 * 60_000 : 0);
    if (mode === "explicit") await store.users.records.patchActivationLease(uid, { returnRequestedAt: now }, { leaseId: "one", generation: 1 });
    const enqueue = () => store.transaction({ label: "test.return" }, tx => enqueuePlacementMigrationInTransaction(tx, {
      requireOwner, now, operationFailureIsTransient: () => false, gatewayStartupUnavailable: () => false,
      sourceRecoveryForwardRetryable: () => false, platformArtifact: null,
    }, returnRequest));
    const advance = () => advanceActivationLease({ store, requireOwner, now: () => now }, returnLease);
    if (mode === "held") {
      await expect(enqueue()).rejects.toThrow("prepared");
      await expect(advance()).rejects.toThrow("prepared");
      expect(await store.journal.operations.get(returnId)).toBeNull();
      expect((await store.users.records.get(uid))?.activationLease?.status).toBe("active");
    } else {
      await expect(enqueue()).resolves.toBe("created");
      await advance();
      expect((await store.users.records.get(uid))?.activationLease?.status).toBe("returning");
    }
  });

  it("claims retirement for a stalled candidate before any VM, heartbeat, or live release was published", async () => {
    const { store } = fixture(evidence, true, false, true);
    await store.gateways.roots.patch(to, { liveRelease: null });
    const root = (await store.gateways.roots.get(to))!;
    const fixtureHeartbeat = (await store.fleetRegistry.get(to))!.heartbeat!;
    await store.fleetRegistry.patch(to, { vm: null, heartbeat: { ...fixtureHeartbeat, lastHeartbeatAt: null }, vmHome: { durableRebuildCandidate: {
      uid, sourceGatewayId: from, sourceAssignmentEpoch: 4, phase: "preparing",
      targetRelease: { release: 1, payloadHash, openclawSourceSha: manifest.openclawSourceSha },
    } } });
    await expect(scheduleExpiredRebuildCandidateRetirement(store, root, (await store.fleetRegistry.get(to))!,
      root.createdAt + 31 * 60_000)).resolves.toBe(true);
    expect(await store.gateways.roots.get(to)).toMatchObject({ desiredStatus: "retired", liveRelease: null });
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("leaves an assigned destination running even if its preparation marker has expired", async () => {
    const { store } = fixture(evidence, true, false, true);
    const root = (await store.gateways.roots.get(to))!;
    const runtime = (await store.fleetRegistry.get(to))!;
    const expiredAt = root.createdAt + 31 * 60_000;
    await store.gateways.assignments.put({
      uid: "another-user", slug: "other", gatewayId: to, state: "serving", source: "migrate-user",
      epoch: 1, createdAt: 1, updatedAt: 1, updatedByOperationId: null,
    });
    await expect(scheduleExpiredRebuildCandidateRetirement(store, root, runtime, expiredAt)).resolves.toBe(false);
    expect(await store.gateways.roots.get(to)).toMatchObject({ desiredStatus: "running" });
  });

  it("rechecks destination journal custody inside the expiry retirement claim", async () => {
    const { store } = fixture(evidence, true, false, true);
    await store.gateways.roots.patch(to, { liveRelease: null });
    const root = (await store.gateways.roots.get(to))!;
    const runtime = (await store.fleetRegistry.get(to))!;
    const expiredAt = root.createdAt + 31 * 60_000;
    vi.spyOn(store.journal.operations, "listForUid").mockImplementationOnce(async () => {
      await store.journal.operations.create({
        id: "already-confirmed", kind: "migrate-user", status: "failed", origin: "operator",
        createdBy: "test", createdAt: 1, startedAt: 2, completedAt: 3, inputUid: uid, steps: [],
        input: { uid, fromGatewayId: from, toGatewayId: to, durableRebuild: true },
      });
      return [];
    });
    await expect(scheduleExpiredRebuildCandidateRetirement(store, root, runtime, expiredAt)).rejects.toThrow("no longer owns");
    expect(await store.gateways.roots.get(to)).toMatchObject({ desiredStatus: "running" });
    expect(await store.journal.operations.get(`expired-rebuild-preparation-${to}`)).toBeNull();
  });

  it.each([false, true])("retires an abandoned candidate only when confirmation has not acquired custody: %s", async confirmed => {
    const { store, call } = fixture(evidence, true, false, true);
    if (confirmed) {
      const preview = await call("preview").expect(200);
      await call("confirm", { ...selection, previewId: preview.body.previewId }).expect(202);
    }
    const root = (await store.gateways.roots.get(to))!;
    const runtime = (await store.fleetRegistry.get(to))!;
    await expect(scheduleExpiredRebuildCandidateRetirement(store, root, runtime, root.createdAt + 29 * 60_000)).resolves.toBe(false);
    const expiredAt = root.createdAt + 31 * 60_000;
    await store.fleetRegistry.patch(to, { heartbeat: { ...runtime.heartbeat!, lastHeartbeatAt: expiredAt } });
    await expect(scheduleExpiredRebuildCandidateRetirement(store, root, runtime, expiredAt)).resolves.toBe(!confirmed);
    expect((await store.gateways.roots.get(to))?.desiredStatus).toBe(confirmed ? "running" : "retired");
    expect(await store.gateways.assignments.get(from, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("aligns prepare, preview, and confirm lease checks with durable rebuild execution for operator-placed Builders", async () => {
    const { store, call } = fixture(evidence, false, false, false);
    const sourceRoot = (await store.gateways.roots.get(from))!;
    await store.gateways.roots.patch(from, {
      allocation: { ...sourceRoot.allocation!, leaseId: "operator-11111111-1111-4111-8111-111111111111", generation: 1 },
    });

    // In-flight or conflicting activation leases are rejected up front instead of failing transiently after confirm.
    let expectedFence: { leaseId: string | null; generation: number | null } = { leaseId: null, generation: null };
    for (const badLease of [
      { leaseId: "lease-x", generation: 3, status: "returning" as const, targetGatewayId: from },
      { leaseId: "lease-x", generation: 3, status: "requested" as const, targetGatewayId: from },
      { leaseId: "lease-x", generation: 3, status: "active" as const, targetGatewayId: "other-builder" },
    ]) {
      await store.users.records.setActivationLease(uid, badLease, expectedFence);
      expectedFence = { leaseId: badLease.leaseId, generation: badLease.generation };
      const res = await call("prepare", { sourceSha: manifest.sourceSha, manifestDigest: selection.manifestDigest }).expect(409);
      expect(res.body.error).toContain("activation lease");
    }

    // Settled parked lease on an operator-placed Builder succeeds through prepare -> preview -> confirm.
    await store.users.records.setActivationLease(uid, {
      leaseId: "lease-x", generation: 3, status: "parked", targetGatewayId: "older-builder",
    }, expectedFence);
    const prepared = await call("prepare", { sourceSha: manifest.sourceSha, manifestDigest: selection.manifestDigest }).expect(202);
    const targetId = prepared.body.toGatewayId as string;
    const targetRoot = (await store.gateways.roots.get(targetId))!;
    expect(targetRoot.allocation).toMatchObject({ leaseId: "lease-x", generation: 3 });

    // Simulate the prepared VM booting held so preview and confirm can run against it.
    await store.gateways.roots.patch(targetId, { liveRelease: 1 });
    const targetRuntime = (await store.fleetRegistry.get(targetId))!;
    const builderDigest = manifest.surfaces.gateway["octogee-gateway-builder"];
    const edgeDigest = manifest.surfaces.gateway["gateway-edge"];
    const tag = `${manifest.sourceSha.slice(0, 7)}-oc${manifest.openclawVersion}`;
    const now = Date.now();
    await store.fleetRegistry.patch(targetId, {
      vm: {
        status: "RUNNING", instanceId: "333", instanceName: targetId, zone: "us-central1-a",
        internalIp: "192.0.2.20", startedAt: now - 500, provisioningModel: "STANDARD", stopReason: null, updatedAt: now,
      },
      heartbeat: {
        ...targetRuntime.heartbeat,
        status: "booting",
        configuredBuilder: { state: "claimed", generation: 3 },
        startedAt: now - 400,
        version: tag,
        lastHeartbeatAt: now,
        mountedCustomers: [],
        openclawProcess: { state: "held", migrationId: null },
      },
      vmImages: {
        instanceId: "333",
        observedAt: now,
        containers: [
          { name: "gateway", running: true, imageReference: `${manifest.repository}/octogee-gateway-builder:${tag}@${builderDigest}`, digests: [`${manifest.repository}/octogee-gateway-builder@${builderDigest}`] },
          { name: "gateway-edge", running: true, imageReference: `${manifest.repository}/gateway-edge:${tag}@${edgeDigest}`, digests: [`${manifest.repository}/gateway-edge@${edgeDigest}`] },
        ],
      },
      vmHome: {
        durableRebuildCandidate: {
          ...(targetRuntime.vmHome?.durableRebuildCandidate as Record<string, unknown>),
          instanceId: "333",
          home: { projectId: "test", zone: "us-central1-a", name: "target-home-333", id: "433",
            source: "projects/test/zones/us-central1-a/disks/target-home-333", sizeGb: 20, diskType: "pd-balanced" },
        },
      },
    });

    const preview = await call("preview", { toGatewayId: targetId, sourceSha: manifest.sourceSha, manifestDigest: selection.manifestDigest }).expect(200);
    expect(preview.body).toMatchObject({ status: "ready", fromGatewayId: from });
    const confirmed = await call("confirm", {
      toGatewayId: targetId, sourceSha: manifest.sourceSha, manifestDigest: selection.manifestDigest, previewId: preview.body.previewId,
    }).expect(202);
    expect(confirmed.body.operationId).toBe(preview.body.previewId);
  });

  it("still rejects owner-requested and environment rebuild admission when the activation lease is parked", async () => {
    const { app, store, sourcePayloadHash } = fixture(evidence, false, false, true);
    await store.users.records.setActivationLease(uid, {
      leaseId: "one", generation: 1, status: "parked", targetGatewayId: from,
    }, { leaseId: "one", generation: 1, status: ["active"] });
    const scopedBody = {
      sourceSha: manifest.sourceSha,
      manifestDigest: selection.manifestDigest,
      sourceGatewayId: from,
      sourceAssignmentEpoch: 4,
      sourcePayloadHash,
    };

    await request(app).post("/owner/prepare").set("x-test-operator", uid).send(scopedBody).expect(403);
    await request(app).post(`/users/${uid}/durable-rebuild/environment`).send(scopedBody).expect(403);
  });
});
