import { describe, expect, it, vi } from "vitest";
import type { GatewayStateReader } from "@octogee/core/gateway-live-release";
import type { FleetRegistryRecord, GatewayRoot } from "@octogee/core/platform-state";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { readVerifiedGatewayOpenClawBuild } from "./verified-openclaw-build.js";
import type { SurgePod } from "../surge-user-handoff.js";

const gatewayId = "shared-blue";
const now = 5_000;
const observedAt = now - 100;
const digest = `sha256:${"a".repeat(64)}`;
const openclawSourceSha = "b".repeat(40);
const payload: ReleasePayload = {
  imageRepository: "registry.example/octogee-gateway",
  imageTag: `abcdef0@${digest}`,
  openclawSourceSha,
  profileImages: { isolated: { imageRepository: "registry.example/octogee-gateway-builder", imageTag: `abcdef0@sha256:${"c".repeat(64)}` } },
  gatewayEdgeImage: { imageRepository: "registry.example/gateway-edge", imageTag: `abcdef0@sha256:${"d".repeat(64)}` },
};

function fixture() {
  const root = { gatewayId, desiredRelease: 2, liveRelease: 2, desiredStatus: "running", gatewayClass: "shared" } as GatewayRoot;
  const runtime = {
    gatewayId, release: 2, lifecycle: "serving", runtime: "cluster",
    openclawHealthyBuild: openclawSourceSha,
    heartbeat: { status: "ready", version: "abcdef0", lastHeartbeatAt: observedAt },
  } as FleetRegistryRecord;
  const pod: SurgePod = {
    uid: "pod-uid", name: "gateway-pod", podIP: "10.0.0.2", ready: true,
    terminating: false, crashLooping: false, gatewayContainerRunning: true,
    image: `${payload.imageRepository}:${payload.imageTag}`,
  };
  const store = {
    gateways: {
      roots: { get: vi.fn(async () => root) },
      releases: { get: vi.fn(async () => ({ gatewayId, release: 2, payload })) },
    },
    fleetRegistry: { get: vi.fn(async () => runtime) },
  } as unknown as GatewayStateReader;
  const listClusterPods = vi.fn(async () => ({ observedPodUids: [pod.uid], pods: [pod] }));
  const read = (rebuildTarget?: Parameters<typeof readVerifiedGatewayOpenClawBuild>[3]["rebuildTarget"]) =>
    readVerifiedGatewayOpenClawBuild(store, gatewayId, 2, { listClusterPods, now, rebuildTarget });
  return { root, runtime, pod, listClusterPods, read };
}

function dispatchedCandidate() {
  const h = fixture();
  const isolated = payload.profileImages!;
  if (!("isolated" in isolated)) throw new Error("isolated image is required");
  const targetRelease = { release: 2, openclawSourceSha, payloadHash: releasePayloadHash(payload) };
  const authority = { operationId: "rebuild-operation", migrationId: "mig-rebuild-operation", attemptId: "old-dispatch",
    claimStartedAt: now - 300, dispatchClaimStartedAt: now - 460, dispatchedAt: now - 450, phase: "dispatched" as const,
    uid: "uid-alice", slug: "alice", gatewayId, fromGatewayId: "builder-source", assignmentEpoch: 5,
    freshRuntimeStores: true as const, expectedSystemConfigCommit: "e".repeat(40) };
  Object.assign(h.root, { gatewayClass: "isolated", imageProfile: "isolated", ownerUid: authority.uid, builderSlug: authority.slug,
    allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "active", generation: 2, claimedByUid: authority.uid } });
  const observed = {
    instanceId: "42", observedAt, containers: Object.entries({ gateway: isolated.isolated, "gateway-edge": payload.gatewayEdgeImage! })
      .map(([name, image]) => ({ name, running: true, imageReference: `${image.imageRepository}:${image.imageTag}`,
        digests: [`${image.imageRepository}@${image.imageTag.split("@")[1]}`] })),
  };
  Object.assign(h.runtime, { runtime: "gce-vm", lifecycle: "provisioning", vm: { status: "RUNNING", instanceId: "42", startedAt: now - 500 },
    vmImages: observed, vmHome: { durableRebuildCandidate: { phase: "preparing", uid: authority.uid,
      sourceGatewayId: authority.fromGatewayId, sourceAssignmentEpoch: 4, targetRelease, instanceId: "42",
      home: { id: "3", projectId: "project", zone: "zone", name: "home", sizeGb: 20, diskType: "pd-ssd",
        source: "projects/project/zones/zone/disks/home" } } } });
  Object.assign(h.runtime.heartbeat, { status: "booting", startedAt: now - 400, mountedCustomers: [], migratingIn: [],
    configuredBuilder: { state: "claimed", generation: 2 }, openclawProcess: null, configStatus: { runtimeReady: true } });
  const proof = { phase: "resuming" as const, authority, targetInstanceId: "42" };
  return { ...h, authority, observed, proof };
}

describe("dispatched Builder resume build proof", () => {
  it.each(["booting", "ready"])("proves the exact private %s candidate only under its active restore dispatch", async status => {
    const h = dispatchedCandidate();
    Object.assign(h.runtime.heartbeat, { status });
    await expect(h.read(h.proof)).resolves.toMatchObject({ release: 2, openclawSourceSha });
    await expect(h.read({ phase: "held", migrationId: h.authority.migrationId })).resolves.toBeNull();
    await expect(h.read({ phase: "restoring", migrationId: h.authority.migrationId })).resolves.toBeNull();
    await expect(h.read()).resolves.toBeNull();
  });
  it("admits a ready process with the same migration, empty mounts, and verified bound stores only for private retry", async () => {
    const h = dispatchedCandidate();
    Object.assign(h.runtime.heartbeat, { status: "ready", openclawProcess: { state: "serving", migrationId: h.authority.migrationId } });
    const anchored = { ...h.proof, boundFreshStores: true };
    await expect(h.read(anchored)).resolves.toMatchObject({ release: 2, openclawSourceSha });
    await expect(h.read(h.proof)).resolves.toBeNull();
    await expect(h.read({ phase: "held", migrationId: h.authority.migrationId })).resolves.toBeNull();
    await expect(h.read({ phase: "restoring", migrationId: h.authority.migrationId })).resolves.toBeNull();
    await expect(h.read()).resolves.toBeNull();
    Object.assign(h.runtime.heartbeat, { openclawProcess: { state: "serving", migrationId: "different-operation" } });
    await expect(h.read(anchored)).resolves.toBeNull();
  });

  it("requires the exact held deployment to have its restored native process before cutover", async () => {
    const h = dispatchedCandidate();
    const proof = { ...h.proof, requireRestoredProcess: true as const };
    await expect(h.read({ ...proof, boundFreshStores: true })).resolves.toBeNull();
    Object.assign(h.runtime.heartbeat, { status: "ready", openclawProcess: { state: "serving", migrationId: h.authority.migrationId } });
    await expect(h.read(proof)).resolves.toBeNull();
    await expect(h.read({ ...proof, boundFreshStores: true })).resolves.toMatchObject({ release: 2, openclawSourceSha });
  });

  it("proves post-acknowledgement continuation while the exact promoted process is still private", async () => {
    const h = dispatchedCandidate();
    const proof = { phase: "acknowledged" as const, migrationId: h.authority.migrationId, uid: h.authority.uid, targetInstanceId: "42" };
    Object.assign(h.runtime.heartbeat, { status: "ready", openclawProcess: { state: "serving", migrationId: h.authority.migrationId } });
    await expect(h.read(proof)).resolves.toBeNull();
    Object.assign(h.runtime.vmHome!.durableRebuildCandidate!, { phase: "promoted" });
    await expect(h.read(proof)).resolves.toMatchObject({ release: 2, openclawSourceSha });
    await expect(h.read({ ...proof, targetInstanceId: "43" })).resolves.toBeNull();
    await expect(h.read({ ...proof, migrationId: "foreign" })).resolves.toBeNull();
    await expect(h.read({ phase: "restoring", migrationId: proof.migrationId })).resolves.toBeNull();
    Object.assign(h.runtime.heartbeat, { mountedCustomers: [h.authority.slug], openclawProcess: { state: "serving", migrationId: null } });
    await expect(h.read(proof)).resolves.toMatchObject({ release: 2, openclawSourceSha });
  });

  it.each([
    (h: ReturnType<typeof dispatchedCandidate>) => { h.proof.targetInstanceId = "41"; },
    (h: ReturnType<typeof dispatchedCandidate>) => { h.authority.assignmentEpoch += 1; },
    (h: ReturnType<typeof dispatchedCandidate>) => { h.authority.fromGatewayId = "different-source"; },
    (h: ReturnType<typeof dispatchedCandidate>) => { h.authority.uid = "different-owner"; },
    (h: ReturnType<typeof dispatchedCandidate>) => { h.authority.migrationId = "different-operation"; },
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime, { openclawHealthyBuild: "f".repeat(40) }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { openclawProcess: { state: "unavailable" } }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { status: "failed" }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { configuredBuilder: { state: "claimed", generation: 3 } }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { configStatus: { runtimeReady: false } }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { mountedCustomers: ["alice"] }),
    (h: ReturnType<typeof dispatchedCandidate>) => Object.assign(h.runtime.heartbeat, { migratingIn: ["alice"] }),
    (h: ReturnType<typeof dispatchedCandidate>) => { h.observed.containers[1]!.digests = [`registry.example/gateway-edge@sha256:${"e".repeat(64)}`]; },
  ])("rejects inconsistent dispatched candidate evidence regardless of readiness", async change => {
    for (const status of ["booting", "ready"]) {
      const h = dispatchedCandidate();
      Object.assign(h.runtime.heartbeat, { status });
      change(h);
      await expect(h.read(h.proof)).resolves.toBeNull();
    }
  });

});

describe("verified gateway OpenClaw build", () => {
  it("binds runtime evidence to the immutable release payload", async () => {
    const h = fixture();
    await expect(h.read()).resolves.toEqual({ release: 2, imageDigest: digest, isolatedImageDigest: `sha256:${"c".repeat(64)}`, openclawSourceSha, payloadHash: releasePayloadHash(payload) });
  });

  it("uses the running container ID for evidence and rejects a reported immutable mismatch", async () => {
    const h = fixture();
    h.pod.observedGatewayImage = `docker-pullable://${payload.imageRepository}@${digest}`;
    await expect(h.read()).resolves.toMatchObject({ observedImageReference: `${payload.imageRepository}@${digest}` });
    h.pod.observedGatewayImage = `${payload.imageRepository}@sha256:${"c".repeat(64)}`;
    await expect(h.read()).resolves.toBeNull();
  });

  it.each([
    (h: ReturnType<typeof fixture>) => Object.assign(h.root, { desiredRelease: 3 }),
    (h: ReturnType<typeof fixture>) => Object.assign(h.runtime, { openclawHealthyBuild: "c".repeat(40) }),
    (h: ReturnType<typeof fixture>) => { h.pod.image = `${payload.imageRepository}:abcdef0@sha256:${"c".repeat(64)}`; },
    (h: ReturnType<typeof fixture>) => { delete h.pod.gatewayContainerRunning; },
    (h: ReturnType<typeof fixture>) => { h.pod.ready = false; },
    (h: ReturnType<typeof fixture>) => { h.listClusterPods.mockResolvedValue({ observedPodUids: [h.pod.uid, "other"], pods: [h.pod] }); },
  ])("rejects inconsistent or ambiguous pod proof", async change => {
    const h = fixture();
    change(h);
    await expect(h.read()).resolves.toBeNull();
  });

  it("proves VM workload image digests on the current boot", async () => {
    const h = fixture();
    const isolated = payload.profileImages!;
    if (!("isolated" in isolated)) throw new Error("isolated image is required");
    Object.assign(h.root, { gatewayClass: "isolated", imageProfile: "isolated" });
    const observed = {
      instanceId: "42", observedAt, containers: Object.entries({ gateway: isolated.isolated, "gateway-edge": payload.gatewayEdgeImage! })
        .map(([name, image]) => ({
          name, running: true, imageReference: `${image.imageRepository}:${image.imageTag}`,
          digests: [`${image.imageRepository}@${image.imageTag.split("@")[1]}`],
        })),
    };
    Object.assign(h.runtime, { runtime: "gce-vm", vm: { status: "RUNNING", instanceId: "42", startedAt: now - 500 }, vmImages: observed });
    await expect(h.read()).resolves.toMatchObject({ release: 2, imageDigest: digest, openclawSourceSha });
    expect(h.listClusterPods).not.toHaveBeenCalled();
    observed.instanceId = "41";
    await expect(h.read()).resolves.toBeNull();
  });
});
