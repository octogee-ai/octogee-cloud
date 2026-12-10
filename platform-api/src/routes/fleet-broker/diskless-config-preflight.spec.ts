import type { Request, Response } from "express";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { describe, expect, it, vi } from "vitest";
import { readBrokeredDisklessConfigPreflight, readBrokeredIsolatedConfigPreflight, readBrokeredPlannedSharedConfigPreflight } from "./diskless-config-preflight.js";

const COMMIT = "a".repeat(40);
const INPUT = { uid: "uid-alice", slug: "alice", migrationId: "mig-spot", fromGatewayId: "builder-alice",
  expectedSystemConfigCommit: COMMIT, claimStartedAt: 10_000,
  targetRelease: { release: 1, payloadHash: "b".repeat(64), openclawSourceSha: "c".repeat(40) } };
const desired = { agents: { entries: {
  "octogee-alice-coach": { name: "Alice", workspace: "/old/host/path", identity: { name: "Alice", emoji: "🐙", theme: "old" } },
  "octogee-other-coach": { name: "Other" },
} }, channels: { mattermost: { botToken: "private" } } };
const mocks = vi.hoisted(() => ({ read: vi.fn(), git: vi.fn(), projects: vi.fn(), artifact: vi.fn() }));
vi.mock("@octogee/core/fleet-state", async (source) => ({ ...await source<object>(), readDisklessSharedFreshPreflight: mocks.read }));
vi.mock("@octogee/core/gateway-live-release", () => ({ readGatewayArtifactInStore: mocks.artifact }));
vi.mock("@octogee/core/git-host/gitea-client", () => ({ giteaApi: mocks.git }));
vi.mock("@octogee/core/user-snapshot-mapping", () => ({ collectStoredProjectAgentStates: mocks.projects }));

async function call(podUid: string) {
  const result = { status: 200, body: undefined as unknown };
  const req = { body: { disklessConfigPreflight: INPUT } } as Request;
  const res = { status: (code: number) => { result.status = code; return res; },
    json: (body: unknown) => { result.body = body; return res; } } as Response;
  await readBrokeredDisklessConfigPreflight({} as PlatformStateStore,
    { kind: "gateway", gatewayId: "shared-blue", podUid, podName: "gateway-shared-blue" }, req, res);
  return result;
}

describe("brokered Shared diskless config preflight", () => {
  it("never reads Gitea for a different Shared pod", async () => {
    mocks.git.mockReset();
    mocks.read.mockResolvedValue({ configRevision: COMMIT, targetPodUid: "current" });
    expect((await call("other")).status).toBe(403);
    expect(mocks.git).not.toHaveBeenCalled();
  });

  it("limits acknowledged config to the exact tenant's portable fields", async () => {
    mocks.read.mockResolvedValue({ configRevision: COMMIT, targetPodUid: "current" });
    mocks.projects.mockResolvedValue([
      { projectId: "active", enabled: true, mmUserId: "bot-1", token: "pat-1", status: "ready", activationId: null },
      { projectId: "archived", enabled: false, mmUserId: "bot-2", token: "pat-2", status: "ready", activationId: null },
      { projectId: "broken", enabled: true, mmUserId: "bot-3", token: "pat-3", status: "error", activationId: null },
      { projectId: "pending", enabled: true, mmUserId: null, token: null, status: "provisioning", activationId: null },
    ]);
    mocks.git.mockImplementation(async (_org, endpoint: string) => endpoint.endsWith("/branches/main")
      ? { commit: { id: COMMIT } }
      : { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify({
        ...desired,
        agents: { entries: {
          ...desired.agents.entries,
          "octogee-alice-proj-active-coach": { name: "Active" },
          "octogee-alice-proj-archived-coach": { name: "Archived" },
          "octogee-alice-proj-broken-coach": { name: "Broken" },
          "octogee-alice-proj-pending-coach": { name: "Pending" },
        } },
      })).toString("base64") });
    expect(await call("current")).toEqual({ status: 200, body: {
      configRevision: COMMIT, agentIds: ["octogee-alice-coach", "octogee-alice-proj-active-coach"], desired: { agents: { entries: {
        "octogee-alice-coach": { name: "Alice", identity: { name: "Alice", emoji: "🐙" } },
        "octogee-alice-proj-active-coach": { name: "Active" },
      } } },
    } });
  });
});

describe("brokered isolated candidate preflight", () => {
  function isolatedCandidate() {
    const gatewayId = "builder-alice-target";
    const targetInstanceId = "123";
    const artifact = { openclawSourceSha: INPUT.targetRelease.openclawSourceSha } as ReleasePayload;
    const targetRelease = { ...INPUT.targetRelease, payloadHash: releasePayloadHash(artifact) };
    const sourceAssignmentEpoch = 7;
    const candidate = { uid: INPUT.uid, phase: "preparing", instanceId: targetInstanceId,
      sourceGatewayId: INPUT.fromGatewayId, sourceAssignmentEpoch, targetRelease,
      home: { projectId: "local-test", zone: "local-test-a", name: "candidate", id: "1", sizeGb: 10, diskType: "pd-balanced",
        source: "projects/local-test/zones/local-test-a/disks/candidate" } };
    const user = { slug: INPUT.slug, gateway: { gatewayId: INPUT.fromGatewayId }, fences: {} };
    const tx = {
      users: { records: { get: vi.fn(async () => user) } },
      fleetRegistry: { get: vi.fn(async (id: string) => id === INPUT.fromGatewayId
        ? { runtime: "gce-vm", heartbeat: { configStatus: { state: "clean", acceptedCommit: COMMIT } } }
        : { runtime: "gce-vm", vm: { instanceId: targetInstanceId }, release: targetRelease.release,
          heartbeat: { openclawProcess: { state: "held", migrationId: null }, mountedCustomers: [] },
          vmHome: { durableRebuildCandidate: candidate } }) },
      gateways: {
        assignments: { get: vi.fn(async () => ({ slug: INPUT.slug, state: "serving", epoch: sourceAssignmentEpoch })),
          isEmpty: vi.fn(async () => true) },
        roots: { get: vi.fn(async () => ({ gatewayClass: "isolated", ownerUid: INPUT.uid, builderSlug: INPUT.slug,
          allocation: { claimedByUid: INPUT.uid }, liveRelease: targetRelease.release, desiredRelease: targetRelease.release })) },
      },
    };
    const transaction = vi.fn(async (_opts, callback) => callback(tx));
    const req = { body: { isolatedConfigPreflight: { ...INPUT, sourceAssignmentEpoch, targetInstanceId, targetRelease } } } as Request;
    const result = { status: 200, body: undefined as unknown };
    const res = { status: (code: number) => { result.status = code; return res; },
      json: (body: unknown) => { result.body = body; return res; } } as Response;
    const run = (instanceId = targetInstanceId) => readBrokeredIsolatedConfigPreflight(
      { transaction } as unknown as PlatformStateStore, { kind: "gateway", gatewayId, ownerUid: INPUT.uid, podUid: "bound",
        podName: `octogee-gateway-${gatewayId}-vm-${instanceId}` }, req, res);
    mocks.artifact.mockResolvedValue(artifact);
    mocks.projects.mockResolvedValue([]);
    const stored = { ...desired, agents: { ...desired.agents, defaults: { timeoutSeconds: 120, model: { primary: "private" } } } };
    mocks.git.mockImplementation(async (_org, endpoint: string) => endpoint.endsWith("/branches/main")
      ? { commit: { id: COMMIT } } : { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(stored)).toString("base64") });
    mocks.git.mockClear();
    return { run, result, transaction, user };
  }

  it("denies a different VM incarnation before opening Gitea", async () => {
    const { run, result, transaction } = isolatedCandidate();
    await run("321");
    expect(result.status).toBe(403);
    expect(transaction).not.toHaveBeenCalled();
    expect(mocks.git).not.toHaveBeenCalled();
  });

  it("supplies only the pinned owner's portable agent and default preferences", async () => {
    const { run, result, transaction } = isolatedCandidate();
    mocks.projects.mockResolvedValue([
      { projectId: "archived", enabled: false, mmUserId: "bot-2", token: "pat-2", status: "ready", activationId: null },
    ]);
    await run();
    expect(result).toEqual({ status: 200, body: { configRevision: COMMIT, agentIds: ["octogee-alice-coach"], desired: {
      agents: { entries: { "octogee-alice-coach": { name: "Alice", identity: { name: "Alice", emoji: "🐙" } } },
        defaults: { timeoutSeconds: 120 } },
    } } });
    expect(transaction).toHaveBeenCalledTimes(2);
    expect(mocks.git).toHaveBeenCalledWith(expect.any(String), expect.stringContaining(`ref=${COMMIT}`), "GET", undefined, expect.anything());
  });

  it("withholds the preferences when a source fence appears during the pinned Git read", async () => {
    const { run, result, user } = isolatedCandidate();
    mocks.git.mockImplementation(async (_org, endpoint: string) => {
      if (endpoint.endsWith("/branches/main")) return { commit: { id: COMMIT } };
      user.fences = { restoreFence: {} };
      return { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") };
    });
    await run();
    expect(result.status).toBe(403);
    expect(result.body).not.toHaveProperty("desired");
  });
});

describe("brokered planned Shared config preflight", () => {
  function fixture({ keepRetirement = false, retargeted = false, sourcePodRestarted = false, opPatch = {} }: {
    keepRetirement?: boolean; retargeted?: boolean; sourcePodRestarted?: boolean; opPatch?: Record<string, unknown>;
  } = {}) {
    const retired = { uid: INPUT.uid, slug: INPUT.slug, returnOperationId: "prior-native-return",
      migrationId: "mig-prior-native-return", sourceGatewayId: "prior-native", sharedGatewayId: "prior-shared",
      instanceName: "old-vm", instanceId: "123", zone: "local-a", homeDiskId: "disk-1", homeDiskSource: "disks/home",
      completedAt: 5_002, cutoverCommittedAt: 5_001 };
    const homeDisk = { id: retired.homeDiskId, source: retired.homeDiskSource };
    const evidence = { record: { kind: "migrate-user", status: "succeeded", completedAt: 5_003, cutoverCommittedAt: 5_001,
      input: { uid: INPUT.uid, fromGatewayId: retired.sourceGatewayId, toGatewayId: retired.sharedGatewayId },
      schedulerHandoff: { uid: INPUT.uid, slug: INPUT.slug, migrationId: retired.migrationId,
        fromGatewayId: retired.sourceGatewayId, toGatewayId: retired.sharedGatewayId },
    } as Record<string, unknown> | null };
    const fromGatewayId = "shared-red";
    const toGatewayId = "shared-blue";
    const artifact = { imageTag: `gateway@sha256:${"e".repeat(64)}`,
      openclawSourceSha: INPUT.targetRelease.openclawSourceSha } as ReleasePayload;
    const targetRelease = { ...INPUT.targetRelease, payloadHash: releasePayloadHash(artifact) };
    const sourceArtifact = { ...artifact, openclawSourceSha: "f".repeat(40) };
    const sourceRelease = { ...targetRelease, openclawSourceSha: sourceArtifact.openclawSourceSha, payloadHash: releasePayloadHash(sourceArtifact) };
    const observedSource = { build: sourceRelease.openclawSourceSha };
    const plannedSharedRestore = { targetPodName: "blue-pod", targetPodUid: "blue-uid" };
    const operationId = "placement-" + "9".repeat(32);
    const fences: Record<string, unknown> = { migration: { operationId } };
    if (keepRetirement) fences.pendingNativeSchedulerRetirement = retired;
    const input = { ...INPUT, migrationId: `mig-${operationId}`, fromGatewayId, targetRelease };
    const source = { state: "quiescing", epoch: 7, slug: INPUT.slug, updatedByOperationId: operationId };
    const root = (id: string) => ({ gatewayClass: "shared", desiredStatus: id === fromGatewayId ? "draining" : "running", liveRelease: 1, desiredRelease: 1 });
    const exclusion = { podUid: "red-uid", excludedAgentIds: ["octogee-alice-coach"] };
    const tx = {
      journal: { operations: { get: vi.fn(async (id: string) => id === retired.returnOperationId ? evidence.record : ({ status: "running", kind: "migrate-user",
        createdAt: 9_999, startedAt: input.claimStartedAt, origin: "automatic", input: { source: "continuous-placement-policy",
          durableRebuild: true, uid: INPUT.uid, fromGatewayId, toGatewayId, userSlug: INPUT.slug, expectedSourceEpoch: 7,
          sourcePodUid: "red-uid", sourcePodName: "red-pod", plannedSharedRestore, sourceRelease, targetRelease,
          ...(retargeted ? { retargetedFrom: { toGatewayId: "shared-broken", targetRelease, plannedSharedRestore: { targetPodUid: "broken-uid", targetPodName: "broken-pod" }, auditId: "audit-retarget", at: 10_080 } } : {}) },
        sourceRuntimeRecovery: { kind: "durable-rebuild", savedAt: 10_050, expectedSystemConfigCommit: COMMIT, sourceEpoch: 7, flushStartedAt: 10_010, workspaceCommits: { workspace: COMMIT },
          ...(retargeted ? { sharedSourceExclusionStarted: exclusion, sharedSourceExclusionConfirmed: exclusion } : {}) },
        ...opPatch,
      })) } },
      users: { records: { get: vi.fn(async () => ({ uid: INPUT.uid, slug: INPUT.slug, gateway: { gatewayId: fromGatewayId }, fences, home: { homeDisk },
        workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: 7, observedAt: 10_020, commits: { workspace: COMMIT } } })) },
        scheduleTransfers: { get: vi.fn(async () => ({ migrationId: input.migrationId, sourceGatewayId: fromGatewayId,
          slug: INPUT.slug, targetGatewayId: toGatewayId, nativeExport: { agentIds: [], snapshot: {} }, snapshotAt: 10_050 })) } },
      fleetRegistry: { get: vi.fn(async (id: string) => ({ runtime: "cluster", release: 1,
        openclawHealthyBuild: id === fromGatewayId ? observedSource.build : targetRelease.openclawSourceSha,
        kubernetes: { status: "ready", totalPods: 1, readyPods: 1, observedAt: Date.now() - 100, pods: [id === fromGatewayId
          ? { uid: sourcePodRestarted ? "red-uid-restarted" : "red-uid", name: sourcePodRestarted ? "red-pod-restarted" : "red-pod" }
          : { uid: plannedSharedRestore.targetPodUid, name: plannedSharedRestore.targetPodName }] } })) },
      gateways: { assignments: { get: vi.fn(async (id: string) => id === fromGatewayId ? source : null) },
        roots: { get: vi.fn(async (id: string) => root(id)) } },
    };
    const transaction = vi.fn(async (_opts, callback) => callback(tx));
    const req = { body: { plannedSharedConfigPreflight: input } } as Request;
    const result = { status: 200, body: undefined as unknown };
    const res = { status: (code: number) => { result.status = code; return res; },
      json: (body: unknown) => { result.body = body; return res; } } as Response;
    const run = (podUid = "blue-uid") => readBrokeredPlannedSharedConfigPreflight(
      { transaction } as unknown as PlatformStateStore, { kind: "gateway", gatewayId: toGatewayId, podUid, podName: "blue-pod" }, req, res);
    mocks.artifact.mockImplementation(async (_tx, gatewayId: string) => gatewayId === fromGatewayId ? sourceArtifact : artifact);
    mocks.projects.mockResolvedValue([]);
    mocks.git.mockImplementation(async (_org, endpoint: string) => endpoint.endsWith("/branches/main")
      ? { commit: { id: COMMIT } } : { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") });
    mocks.git.mockClear();
    return { run, result, source, input, observedSource, evidence, fences };
  }

  it("denies a replacement pod and a serving source before opening Gitea", async () => {
    const { run, result, source } = fixture();
    await run("replacement");
    expect(result.status).toBe(403);
    source.state = "serving";
    await run();
    expect(result.status).toBe(403);
    expect(mocks.git).not.toHaveBeenCalled();
  });

  it("reads only the held owner revision for the exact automatic placement claim", async () => {
    const { run, result } = fixture();
    mocks.projects.mockResolvedValue([
      { projectId: "archived", enabled: false, mmUserId: "bot-2", token: "pat-2", status: "ready", activationId: null },
    ]);
    await run();
    expect(result).toEqual({ status: 200, body: { configRevision: COMMIT, agentIds: ["octogee-alice-coach"], desired: {
      agents: { entries: { "octogee-alice-coach": { name: "Alice", identity: { name: "Alice", emoji: "🐙" } } } },
    } } });
  });

  it("reads the portable config for a retry child with a proved dormant native retirement", async () => {
    const { run, result, fences } = fixture({ keepRetirement: true });
    await run();
    expect(result.status).toBe(200);
    expect(result.body).toMatchObject({ configRevision: COMMIT, agentIds: ["octogee-alice-coach"] });
    expect(fences.pendingNativeSchedulerRetirement).toHaveProperty("returnOperationId", "prior-native-return");
  });

  it.each(["missing journal", "late retirement", "independent fence"] as const)(
    "refuses %s before opening the private config", async failure => {
      const { run, result, evidence, fences } = fixture({ keepRetirement: true });
      if (failure === "missing journal") evidence.record = null;
      if (failure === "late retirement") evidence.record = { ...evidence.record, completedAt: 5_001 };
      if (failure === "independent fence") fences.restoreFence = {};
      await run();
      expect(result.status).toBe(403);
      expect(mocks.git).not.toHaveBeenCalled();
    },
  );

  it("reproves the dormant native journal before returning preferences after the Gitea read", async () => {
    const { run, result, evidence } = fixture({ keepRetirement: true });
    mocks.git.mockImplementation(async (_org, endpoint: string) => {
      if (endpoint.endsWith("/branches/main")) return { commit: { id: COMMIT } };
      evidence.record = null;
      return { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") };
    });
    await run();
    expect(mocks.git).toHaveBeenCalled();
    expect(result.status).toBe(403);
    expect(result.body).not.toHaveProperty("desired");
  });

  it("denies a changed installed source build in the same pod before opening Gitea", async () => {
    const { run, result, observedSource } = fixture();
    observedSource.build = "a".repeat(40);
    await run();
    expect(result.status).toBe(403);
    expect(mocks.git).not.toHaveBeenCalled();
  });

  it("accepts the retained same-operation checkpoint after a new claim", async () => {
    const { run, result, input } = fixture();
    input.claimStartedAt = 11_000;
    await run();
    expect(result.status).toBe(200);
  });

  it("withholds private preferences when the Gitea revision moves", async () => {
    const { run, result } = fixture();
    mocks.git.mockResolvedValueOnce({ commit: { id: COMMIT } })
      .mockResolvedValueOnce({ type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") })
      .mockResolvedValueOnce({ commit: { id: "d".repeat(40) } });
    await run();
    expect(result.status).toBe(409);
    expect(result.body).not.toHaveProperty("desired");
  });

  it("withholds private preferences when source quiescence changes during Gitea read", async () => {
    const { run, result, source } = fixture();
    mocks.git.mockImplementation(async (_org, endpoint: string) => {
      if (endpoint.endsWith("/branches/main")) return { commit: { id: COMMIT } };
      source.state = "serving";
      return { type: "file", encoding: "base64", content: Buffer.from(JSON.stringify(desired)).toString("base64") };
    });
    await run();
    expect(mocks.git).toHaveBeenCalled();
    expect(result.status).toBe(403);
    expect(result.body).not.toHaveProperty("desired");
  });

  it("authorizes preflight for a retargeted Shared rebuild after confirmed source exclusion even if the source pod restarted", async () => {
    const { run, result } = fixture({ retargeted: true, sourcePodRestarted: true });
    await run();
    expect(result.status).toBe(200);
    expect(result.body).toMatchObject({ configRevision: COMMIT, agentIds: ["octogee-alice-coach"] });
  });

  it.each([
    { label: "non-retargeted post-exclusion", retargeted: false, opPatch: { sourceRuntimeRecovery: { kind: "durable-rebuild", savedAt: 10_050, expectedSystemConfigCommit: COMMIT, sourceEpoch: 7, flushStartedAt: 10_010, workspaceCommits: { workspace: COMMIT }, sharedSourceExclusionStarted: { podUid: "red-uid", excludedAgentIds: ["octogee-alice-coach"] } } } },
    { label: "retargeted with active restoreAttempt", retargeted: true, opPatch: { restoreAttempt: { phase: "dispatched" } } },
    { label: "retargeted without confirmed exclusion", retargeted: true, opPatch: { sourceRuntimeRecovery: { kind: "durable-rebuild", savedAt: 10_050, expectedSystemConfigCommit: COMMIT, sourceEpoch: 7, flushStartedAt: 10_010, workspaceCommits: { workspace: COMMIT }, sharedSourceExclusionStarted: { podUid: "red-uid", excludedAgentIds: ["octogee-alice-coach"] } } } },
  ])("refuses $label before opening Gitea", async ({ retargeted, opPatch }) => {
    const { run, result } = fixture({ retargeted, opPatch });
    await run();
    expect(result.status).toBe(403);
    expect(mocks.git).not.toHaveBeenCalled();
  });
});
