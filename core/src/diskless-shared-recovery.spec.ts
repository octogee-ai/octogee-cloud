import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { builderActivateOperationId, DISKLESS_ACTIVATION_WRITER_EXCLUDED } from "@octogee/shared/types/isolated-operation-ids";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { describe, expect, it } from "vitest";
import { acknowledgeUserRestore, migrationCancellationDeferred, commitCutoverAtomic, commitDisklessSharedRecovery, readDisklessActivationWriterExcluded, readDisklessSharedFreshPreflight, readUserRestoreAuthoritySnapshot } from "./fleet-state.js";

const NOW = 10_000;
const uid = "uid-alice";
const slug = "alice";
const fromGatewayId = "builder-alice";
const toGatewayId = "shared-blue";
const operationId = "builder-return-builder-alice-g1";
const migrationId = `mig-${operationId}`;
const artifact = { imageRepository: "registry.example/octogee-gateway", imageTag: "abcdef0@sha256:" + "b".repeat(64),
  openclawSourceSha: "c".repeat(40) };
const targetRelease = { release: 1, openclawSourceSha: artifact.openclawSourceSha, payloadHash: releasePayloadHash(artifact) };
const input = { uid, slug, fromGatewayId, toGatewayId, operationId, migrationId, targetRelease, claimStartedAt: 9_000 };
const commits = { workspace: "a".repeat(40) };
const agentId = "octogee-alice-coach";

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

async function harness(excluded = true, workspaceEpoch = 4) {
  const docs = new Map<string, Record<string, unknown>>([
    [`gateways/${fromGatewayId}`, {
      ...root(fromGatewayId, true),
      allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "one", generation: 1, claimedByUid: uid, ephemeralHomeGiB: 4 },
      ephemeralWriter: { podUid: "original", podName: "builder-alice-original",
        node: { providerId: "gce://test-proj/us-central1-a/original", instanceId: "127" },
        ...(excluded ? { exclusion: { at: 8_900, method: "compute-instance-gone" } } : {}) },
    }],
    [`gateways/${toGatewayId}`, root(toGatewayId, false)],
    [`gateways/${fromGatewayId}/assignments/${uid}`, {
      uid, slug, gatewayId: fromGatewayId, state: "serving", source: "migrate-user", epoch: 4, createdAt: 1, updatedAt: 1,
    }],
    [`glmGateways/${toGatewayId}`, {
      docKind: "runtime", gatewayId: toGatewayId, openclawHealthyBuild: artifact.openclawSourceSha, release: 1, lifecycle: "serving",
      heartbeat: { status: "ready", lastHeartbeatAt: 9_900, mountedCustomers: [] },
      kubernetes: { status: "ready", totalPods: 1, readyPods: 1, observedAt: 9_900 },
    }],
    [`users/${uid}`, {
      username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: fromGatewayId,
        activationLease: { leaseId: "one", generation: 1, status: "active", targetGatewayId: fromGatewayId } } },
      workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: workspaceEpoch, observedAt: 8_500, commits },
      scheduleCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: 4, observedAt: 8_500,
        snapshot: { version: 1, operationId: "checkpoint-alice", agentIds: [agentId], jobs: [], scratch: [] } },
    }],
  ]);
  for (const gatewayId of [fromGatewayId, toGatewayId]) {
    docs.set(`gateways/${gatewayId}/releases/1`, { gatewayId, release: 1, payload: artifact,
      payloadHash: targetRelease.payloadHash, createdBy: "test", createdAt: 1, sourceRelease: null, note: null });
  }
  const store = createDocumentFixtureStore(docs);
  await store.journal.operations.create({
    id: operationId, kind: "migrate-user", status: "running", origin: "automatic",
    createdAt: 8_990, createdBy: "glm-controller-placement-policy", startedAt: 9_000, completedAt: null, steps: [],
    input: { uid, userSlug: slug, fromGatewayId, toGatewayId, durableRecovery: true },
  });
  await store.users.agentStores.put(uid, {
    kind: "agent", agentId, storeId: "durable-store", schema: "alice", gatewayId: fromGatewayId,
    generation: 1, assignmentEpoch: 4, recordedAt: 8_900,
  });
  return { docs, store, deps: { store, now: () => new Date(NOW) } };
}

describe("atomic diskless Shared recovery", () => {
  it("defers cancellation once the planned rebuild owns a saved source", () => {
    const operation = { id: operationId, input: { durableRebuild: true, uid, fromGatewayId, toGatewayId } };
    expect(migrationCancellationDeferred(operation, operationId)).toBe(false);
    expect(migrationCancellationDeferred({ ...operation, sourceRuntimeRecovery: { kind: "durable-rebuild", savedAt: NOW } }, operationId)).toBe(true);
  });

  it("publishes exactly one new assignment with a restore fence and reuses immutable checkpoints on retry", async () => {
    const { deps, store } = await harness();
    const result = await commitDisklessSharedRecovery(deps, input);
    expect(result).toMatchObject({ targetEpoch: 5, restorePending: true, workspaceCommits: commits,
      scheduler: { snapshot: { operationId: migrationId } }, schedulerMigrationId: `${migrationId}-declarations` });
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toBeNull();
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ epoch: 5, updatedByOperationId: operationId });
    expect(await store.gateways.roots.get(fromGatewayId)).toMatchObject({ desiredStatus: "paused" });
    expect(await readUserRestoreAuthoritySnapshot(deps, { uid, slug, gatewayId: toGatewayId })).toMatchObject({ migrationId, assignmentEpoch: 5 });
    expect(await store.users.scheduleTransfers.listUnrestored()).toEqual([]);
    await expect(commitDisklessSharedRecovery(deps, input)).resolves.toEqual(result);

    const op = (await store.journal.operations.get(operationId))!;
    expect(op.sourceRuntimeRecovery?.targetSchedulerMigrationId).toBe(`${migrationId}-declarations`);
    await store.journal.operations.patch(operationId, { sourceRuntimeRecovery: { clear: true } });
    await expect(commitDisklessSharedRecovery(deps, input)).resolves.toEqual(result);
    expect((await store.journal.operations.get(operationId))?.sourceRuntimeRecovery?.targetSchedulerMigrationId).toBe(`${migrationId}-declarations`);

    await store.journal.operations.patch(operationId, {
      restoreAttempt: { ...op.restoreAttempt, phase: "acknowledged" },
      sourceRuntimeRecovery: { clear: true },
    });
    const legacyAcknowledged = await commitDisklessSharedRecovery(deps, input);
    expect(legacyAcknowledged).toMatchObject({ restorePending: false });
    expect(legacyAcknowledged).not.toHaveProperty("schedulerMigrationId");
  });

  it.each(["original", "another-pod"])("journals only the excluded writer's confirmed config revision (%s)", async podUid => {
    const { docs, store, deps } = await harness();
    docs.set(`glmGateways/${fromGatewayId}`, { docKind: "runtime", gatewayId: fromGatewayId, release: 1, lifecycle: "serving",
      heartbeat: { status: "ready", mountedCustomers: [], lastHeartbeatAt: 8_000, configStatus: {
        acceptedCheckpoint: { uid, assignmentEpoch: 4, observedAt: 8_000, podUid, commit: "f".repeat(40) },
      } } });
    await commitDisklessSharedRecovery(deps, input);
    const intent = (await store.journal.operations.get(operationId))!.restoreAttempt!;
    if (podUid === "original") expect(intent.sourceConfigCheckpoint).toMatchObject({ commit: "f".repeat(40), observedAt: 8_000 });
    else expect(intent).not.toHaveProperty("sourceConfigCheckpoint");
  });

  it("refuses to attach a retained store to a different build before moving the assignment", async () => {
    const { docs, deps, store } = await harness();
    const key = `gateways/${fromGatewayId}/releases/1`;
    const previous = { ...artifact, imageTag: "abcdef0@sha256:" + "e".repeat(64) };
    docs.set(key, { ...docs.get(key)!, payload: previous, payloadHash: releasePayloadHash(previous) });
    await expect(commitDisklessSharedRecovery(deps, input)).rejects.toThrow(/fresh stores/);
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
  });

  it("binds a terminated cross-build source checkpoint and the exact native-validated Shared pod before moving custody", async () => {
    const { docs, deps, store } = await harness();
    const key = `gateways/${fromGatewayId}/releases/1`;
    const previous = { ...artifact, imageTag: "abcdef0@sha256:" + "e".repeat(64), openclawSourceSha: "a".repeat(40) };
    docs.set(key, { ...docs.get(key)!, payload: previous, payloadHash: releasePayloadHash(previous) });
    docs.set(`glmGateways/${fromGatewayId}`, { docKind: "runtime", gatewayId: fromGatewayId, release: 1, lifecycle: "serving",
      heartbeat: { status: "unreachable", mountedCustomers: [], lastHeartbeatAt: 8_000, configStatus: {
        acceptedCheckpoint: { uid, assignmentEpoch: 4, observedAt: 8_000, podUid: "original", commit: "f".repeat(40) },
      } } });
    const targetKey = `glmGateways/${toGatewayId}`;
    const target = docs.get(targetKey)!;
    const pod = { uid: "shared-current", name: "octogee-gateway-shared-blue", replicaSetUid: "rs", nodeName: "available", instanceId: null, nodePool: null };
    docs.set(targetKey, { ...target, kubernetes: { ...(target.kubernetes as object), pods: [pod] } });
    const preflight = await readDisklessSharedFreshPreflight(deps, input);
    expect(preflight).toEqual({ configRevision: "f".repeat(40), targetPodUid: "shared-current" });
    await expect(commitDisklessSharedRecovery(deps, { ...input,
      freshPreflight: { ...preflight!, targetPodUid: "replaced", configOmissions: [] } })).rejects.toThrow(/preflight changed/);
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    const freshPreflight = { ...preflight!, configOmissions: [] };
    const result = await commitDisklessSharedRecovery(deps, { ...input, freshPreflight });
    expect(result.freshPreflight).toEqual(freshPreflight);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toBeNull();
    expect(await readUserRestoreAuthoritySnapshot(deps, { uid, slug, gatewayId: toGatewayId }))
      .toMatchObject({ freshRuntimeStores: true, expectedSystemConfigCommit: freshPreflight.configRevision });
    await expect(commitDisklessSharedRecovery(deps, input)).resolves.toEqual(result);
  });

  it("holds a fresh isolated restore to its dispatched owner and verified native-store receipt", async () => {
    const { deps, store, docs } = await harness();
    await commitDisklessSharedRecovery(deps, input);
    docs.set(`gateways/${toGatewayId}`, root(toGatewayId, true));
    const op = (await store.journal.operations.get(operationId))!;
    const attempt = { ...op.restoreAttempt!, freshRuntimeStores: true, expectedSystemConfigCommit: "f".repeat(40) };
    await store.journal.operations.patch(operationId, { input: { ...op.input, durableRebuild: true, targetRelease }, restoreAttempt: attempt });
    const current = (await store.users.records.get(uid))!;
    await store.users.records.setFence(uid, "restoreFence", attempt, current.fences.restoreFence!);
    const authority = await readUserRestoreAuthoritySnapshot(deps, { uid, slug, gatewayId: toGatewayId });
    expect(authority).toMatchObject({ freshRuntimeStores: true, expectedSystemConfigCommit: "f".repeat(40) });
    await expect(acknowledgeUserRestore(deps, { ...input, gatewayId: toGatewayId, attemptId: op.restoreAttempt!.attemptId as string,
      assignmentEpoch: 5 })).rejects.toThrow(/store receipt/);
    docs.set(`gateways/${toGatewayId}`, { ...root(toGatewayId, true), ownerUid: "another-owner" });
    expect(await readUserRestoreAuthoritySnapshot(deps, { uid, slug, gatewayId: toGatewayId })).toBeUndefined();
  });

  it("requires the originally dispatched artifact on a restore retry", async () => {
    const { deps } = await harness();
    await commitDisklessSharedRecovery(deps, input);
    await expect(commitDisklessSharedRecovery(deps, { ...input, targetRelease: { ...targetRelease, release: 2 } }))
      .rejects.toThrow(/release/);
  });

  it.each([
    { excluded: false, workspaceEpoch: 4, reason: /exclusion/ },
    { excluded: true, workspaceEpoch: 3, reason: /same-epoch/ },
  ])("preserves source custody before commit without all durable evidence", async ({ excluded, workspaceEpoch, reason }) => {
    const { deps, store } = await harness(excluded, workspaceEpoch);
    await expect(commitDisklessSharedRecovery(deps, input)).rejects.toThrow(reason);
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(await store.users.records.get(uid)).toMatchObject({ gateway: { gatewayId: fromGatewayId }, fences: {} });
  });

  it.each([
    { status: "acknowledged", acknowledgedAt: 1_500, commits: true },
    { status: "pending", commits: false },
  ])("lets a diskless return pass an acknowledged runtime reset but not a pending one ($status)", async ({ commits: settled, ...state }) => {
    const { docs, deps, store } = await harness();
    const user = docs.get(`users/${uid}`)! as { provisioning: { openclaw: Record<string, unknown> } };
    docs.set(`users/${uid}`, { ...user, provisioning: { ...user.provisioning, openclaw: { ...user.provisioning.openclaw,
      runtimeReset: { uid, slug, operationId: "reset-one", sourceGatewayId: "alice-s-1", targetGatewayId: "shared-gone",
        generation: 2, disposableLeaseId: "lease-zero", disposableLeaseGeneration: 1, requestedAt: 1_000, ...state } } } });
    const recovery = commitDisklessSharedRecovery(deps, input);
    if (settled) await expect(recovery).resolves.toMatchObject({ targetEpoch: 5, restorePending: true });
    else await expect(recovery).rejects.toThrow(/source assignment changed/);
    expect((await store.users.records.get(uid))?.fences.runtimeReset).toMatchObject(state);
  });

  it.each([2, 3])("seeds immediate recovery only from the serving Shared epoch (%s)", async checkpointEpoch => {
    const { docs, deps, store } = await harness();
    const target = docs.get(`gateways/${fromGatewayId}`)!;
    docs.set(`gateways/${fromGatewayId}`, { ...target, ephemeralWriter: { podUid: "new", podName: "builder-alice-new" } });
    docs.delete(`gateways/${fromGatewayId}/assignments/${uid}`);
    docs.set(`gateways/${toGatewayId}/assignments/${uid}`, {
      uid, slug, gatewayId: toGatewayId, state: "quiescing", source: "migrate-user", epoch: 3, createdAt: 1, updatedAt: 1,
    });
    docs.set(`users/${uid}`, {
      username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: toGatewayId,
        activationLease: { leaseId: "one", generation: 1, status: "activating", targetGatewayId: fromGatewayId,
          sourceGatewayId: toGatewayId, sourceAssignmentEpoch: 3 } } },
      workspaceCheckpoint: { gatewayId: toGatewayId, assignmentEpoch: checkpointEpoch, observedAt: 8_500, commits },
      scheduleCheckpoint: { gatewayId: toGatewayId, assignmentEpoch: checkpointEpoch, observedAt: 8_500,
        snapshot: { version: 1, operationId: "checkpoint-alice", agentIds: [agentId], jobs: [], scratch: [] } },
    });
    await commitCutoverAtomic({ ...deps, readSizingKey: async () => "hobby" }, {
      uid, slug, fromGatewayId: toGatewayId, toGatewayId: fromGatewayId, flipMirror: true, automatic: true,
      assignment: { source: "migrate-user", updatedByOperationId: "activate-builder" },
    });

    const user = await store.users.records.get(uid);
    const expected = checkpointEpoch === 3 ? { gatewayId: fromGatewayId, assignmentEpoch: 4 }
      : { gatewayId: toGatewayId, assignmentEpoch: checkpointEpoch };
    expect(user?.workspaceCheckpoint).toMatchObject({ ...expected, observedAt: 8_500, commits });
    expect(user?.scheduleCheckpoint).toMatchObject({ ...expected, observedAt: 8_500 });
  });

  it("lets the exact interrupted activation end before the same lease returns to Shared", async () => {
    const { docs, deps, store } = await harness();
    const sourceShared = "shared-origin";
    const original = docs.get(`users/${uid}`)!;
    docs.set(`users/${uid}`, { ...original, provisioning: { status: "complete", openclaw: {
      slug, status: "complete", gatewayId: fromGatewayId, activationLease: {
        leaseId: "one", generation: 1, status: "activating", targetGatewayId: fromGatewayId,
        sourceGatewayId: sourceShared, sourceAssignmentEpoch: 3,
      },
    } } });
    const activationId = builderActivateOperationId(fromGatewayId, 1);
    await store.journal.operations.create({
      id: activationId, kind: "migrate-user", status: "running", origin: "automatic",
      createdAt: 7_000, createdBy: "glm-controller-placement-policy", startedAt: 8_000, completedAt: null, steps: [],
      input: { uid, userSlug: slug, fromGatewayId: sourceShared, toGatewayId: fromGatewayId, source: "builder-activation-lease" },
      cutoverCommittedAt: 8_450,
    });
    const scope = { uid, slug, gatewayId: fromGatewayId, claim: { operationId: activationId, startedAt: 8_000 } };
    await expect(readDisklessActivationWriterExcluded(store, scope)).resolves.toBe(true);
    await expect(readDisklessActivationWriterExcluded(store, { ...scope, claim: { ...scope.claim, startedAt: 8_001 } })).resolves.toBe(false);
    await expect(commitDisklessSharedRecovery(deps, input)).rejects.toThrow(/completed exclusion/);
    await store.journal.operations.patch(activationId, { status: "failed", error: DISKLESS_ACTIVATION_WRITER_EXCLUDED, completedAt: 9_020 });

    await expect(commitDisklessSharedRecovery(deps, input)).resolves.toMatchObject({ targetEpoch: 5, restorePending: true });
    expect((await store.users.records.get(uid))?.activationLease).toMatchObject({
      status: "returning", returnOperationId: operationId, returnReason: "source-unavailable",
    });
  });
});
