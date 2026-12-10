import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { describe, expect, it } from "vitest";
import {
  requestDurableRebuildRollback, DurableRebuildRollbackRefused, advanceDurableRebuildRollback, assertDurableRebuildRollbackClaimable, reserveDurableRebuild, durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableScheduleApprovalHash, durableWorkspaceApprovalHash, readDurableRebuildProgress,
  readDurableRebuildRequest, readSharedRebuildAgentIds, recordDurableRebuildTargetProgress, saveDurableRebuild, saveAutomaticSharedRebuild, reserveAutomaticSharedRebuild, recordAutomaticSharedPreflight, recordAutomaticSharedSourceExclusion, beginAutomaticSharedExclusion, armAutomaticSharedRebuild, retryRolledBackSharedRebuild, isCompensatedSharedRebuildRetryParent, canRestoreAutomaticSharedSourceAgentStores, setAutomaticSharedSourceRollback, setDurableRebuildSourceAdmission,
} from "./durable-user-rebuild.js";
import { runNormalFleetMutation } from "./normal-fleet-mutation.js";
import { continuousPlacementMigrationOperationId } from "./placement-migrations.js";
import { acknowledgeUserRestore, beginUserRestore, hasBoundFreshBuilderRestoreStores, readUserRestoreAuthoritySnapshot } from "./fleet-state.js";

const now = 10_000;
const uid = "uid-alice";
const slug = "alice";
const operationId = "op-1";
const fromGatewayId = "builder-from";
const toGatewayId = "builder-to";
const sourceEpoch = 4;
const configRevision = "a".repeat(40);
const workspace = { workspace: "b".repeat(40) };
const schedule = { version: 1 as const, operationId: `mig-${operationId}`, agentIds: ["octogee-alice-coach"], jobs: [], scratch: [] };
const artifact = { imageRepository: "registry.example/octogee-gateway", imageTag: `abcdef0@sha256:${"c".repeat(64)}`, openclawSourceSha: "d".repeat(40) };
const sharedSourceArtifact = { ...artifact, openclawSourceSha: "e".repeat(40) };
const targetRelease = { release: 2, openclawSourceSha: artifact.openclawSourceSha, payloadHash: releasePayloadHash(artifact) };
const candidateHome = { projectId: "project", zone: "zone", name: "target-home", id: "3", sizeGb: 20,
  diskType: "pd-ssd" as const, source: "projects/project/zones/zone/disks/target-home" };
const sourceHome = { ...candidateHome, name: "source-home", id: "1", source: "projects/project/zones/zone/disks/source-home" };
const writers = { source: { name: "from", zone: "a", instanceId: "1" }, target: { name: "to", zone: "a", instanceId: "2" } };

function root(gatewayId: string) {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
    latestRelease: 2, desiredRelease: 2, liveRelease: 2, desiredStatus: "running", configSchemaVersion: 1,
    gatewayClass: "isolated", imageProfile: "isolated", profile: null, sizingTier: "s", sizingProfile: "hobby", gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
    ownerUid: uid, builderSlug: slug, modelBrokerLimits: null,
  };
}

function runtime(gatewayId: string, vm: typeof writers.source, state: string) {
  return {
    docKind: "runtime", gatewayId, runtime: "gce-vm", release: 2, lifecycle: "serving",
    heartbeat: { status: "ready", lastHeartbeatAt: 9_900, mountedCustomers: [], openclawProcess: { state, migrationId: null } },
    vm: { instanceId: vm.instanceId, instanceName: vm.name, zone: vm.zone, status: "RUNNING" },
  };
}

async function fixture(shared = false) {
  const source = shared ? { podUid: "shared-pod-uid" } : writers.source;
  const store = createDocumentFixtureStore({
    [`gateways/${fromGatewayId}`]: {
      ...root(fromGatewayId), ...(shared ? { gatewayClass: "shared", imageProfile: "standard", ownerUid: null, builderSlug: null } : {}),
    },
    [`gateways/${toGatewayId}`]: { ...root(toGatewayId), allocation: {
      kind: "disposable-builder", schemaVersion: 1, leaseId: "one", generation: 5, claimedByUid: uid,
    } },
    [`gateways/${fromGatewayId}/releases/2`]: { gatewayId: fromGatewayId, release: 2, payload: sharedSourceArtifact, payloadHash: releasePayloadHash(sharedSourceArtifact) },
    [`gateways/${toGatewayId}/releases/2`]: { gatewayId: toGatewayId, release: 2, payload: artifact, payloadHash: targetRelease.payloadHash },
    [`glmGateways/${fromGatewayId}`]: {
      ...runtime(fromGatewayId, writers.source, "serving"),
      ...(shared ? { runtime: "cluster", vm: null, kubernetes: {
        status: "ready", totalPods: 1, readyPods: 1, observedAt: 9_800, pods: [{ uid: "shared-pod-uid" }],
      } } : {}),
    },
    [`glmGateways/${toGatewayId}`]: {
      ...runtime(toGatewayId, writers.target, "held"),
      vmHome: { durableRebuildCandidate: { uid, sourceGatewayId: fromGatewayId, sourceAssignmentEpoch: sourceEpoch,
        targetRelease, phase: "preparing", home: candidateHome, instanceId: writers.target.instanceId } },
    },
    [`gateways/${fromGatewayId}/assignments/${uid}`]: {
      uid, slug, gatewayId: fromGatewayId, state: "serving", source: "migrate-user", epoch: sourceEpoch, createdAt: 1, updatedAt: 1,
    },
    [`users/${uid}`]: {
      username: slug, provisioning: { status: "complete", ...(shared ? {} : { homeDisk: sourceHome }), openclaw: {
        slug, status: "complete", gatewayId: fromGatewayId,
        activationLease: { leaseId: "one", generation: 5, status: shared ? "parked" : "active", targetGatewayId: fromGatewayId, entitlementTier: "pro" },
      } },
      workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: 9_950, commits: workspace },
    },
  });
  const created = {
    id: operationId, kind: "migrate-user" as const, status: "running" as const, origin: "operator" as const,
    createdAt: 9_000, createdBy: "test", startedAt: 9_200, completedAt: null, steps: [],
    input: { uid, userSlug: slug, fromGatewayId, toGatewayId, durableRebuild: true, source: "operator-durable-rebuild", expectedSourceEpoch: sourceEpoch, targetRelease,
      ...(shared ? { sourcePodUid: "shared-pod-uid" } : { sourceInstanceId: writers.source.instanceId }),
      targetInstanceId: writers.target.instanceId,
      approvedDurableInputs: { configRevision, workspaceCheckpoint: durableWorkspaceApprovalHash(workspace),
        scheduleCheckpoint: durableScheduleApprovalHash(schedule), configOmissions: [], heldScheduleIds: [] } },
  };
  await store.journal.operations.create(created);
  const input = readDurableRebuildRequest(created);
  const quiesce = () => setDurableRebuildSourceAdmission(store, input, source, "quiescing", 9_500);
  const save = (changes = {}) => saveDurableRebuild(store, input, {
    writers: { ...writers, source }, disks: { ...(shared ? {} : { sourceHomeDiskId: "1", sourceBootDiskId: "2" }),
      targetHomeDiskId: "3", targetBootDiskId: "4" },
    flushStartedAt: 9_900, systemConfigCommit: configRevision, scheduleSnapshot: schedule, ...changes,
  }, now);
  return { store, input, quiesce, save };
}

describe("planned durable rebuild transaction", () => {
  it("pins the quiescent source save, requires its excluded VM, then reserves exactly one non-serving restore", async () => {
    const h = await fixture();
    expect(await readDurableRebuildProgress(h.store, h.input)).toMatchObject({ saved: false, writers });
    await h.quiesce();
    await h.save();
    await expect(reserveDurableRebuild(h.store, h.input, writers.target, now + 1)).rejects.toThrow("no saved and excluded source");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(await h.store.gateways.roots.get(fromGatewayId)).toMatchObject({ desiredStatus: "paused", updatedBy: operationId });

    const result = await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    expect(result).toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true,
      expectedSystemConfigCommit: configRevision, schedulerMigrationId: "mig-op-1-declarations" });
    const recovery = (await h.store.journal.operations.get(operationId))?.sourceRuntimeRecovery;
    expect(recovery?.targetSchedulerMigrationId).toBe(result.schedulerMigrationId);
    const { targetSchedulerMigrationId: _legacy, ...previousRecovery } = recovery!;
    await h.store.journal.operations.patch(operationId, { sourceRuntimeRecovery: previousRecovery });
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 2)).resolves.toEqual(result);
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating", epoch: sourceEpoch + 1, updatedByOperationId: operationId });
    expect((await h.store.users.records.get(uid))?.gateway?.gatewayId).toBe(fromGatewayId);
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
    expect(await readUserRestoreAuthoritySnapshot({ store: h.store }, { uid, slug, gatewayId: toGatewayId })).toMatchObject({
      assignmentEpoch: sourceEpoch + 1, freshRuntimeStores: true, expectedSystemConfigCommit: configRevision,
    });
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 2)).resolves.toEqual(result);
  });

  it("only proves a bound receipt on the exact VM and current rebound Builder dispatch", async () => {
    const h = await fixture();
    await h.quiesce();
    await h.save();
    await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    const scope = { uid, slug, gatewayId: toGatewayId };
    const oldAuthority = await readUserRestoreAuthoritySnapshot({ store: h.store }, scope);
    expect(oldAuthority).toBeDefined();
    const initial = (await h.store.journal.operations.get(operationId))!.restoreAttempt!;
    const agentId = "octogee-alice-coach";
    const staged = { podUid: writers.target.instanceId, reservedAt: now + 2, roster: [agentId], sourceAnchors: [] };
    const bound = { ...staged, boundAt: now + 3, anchors: [{ agentId, storeId: "fresh", schema: "fresh_schema" }] };
    const setReceipt = (receipt: typeof staged | undefined) => h.store.journal.operations.patch(operationId, {
      restoreAttempt: { ...initial, freshRuntimeStoreReceipt: receipt },
    });
    const read = (authority = oldAuthority!, instanceId = writers.target.instanceId) =>
      h.store.transaction({ label: "test-private-fresh-store-receipt", readOnly: true }, tx =>
        hasBoundFreshBuilderRestoreStores(tx, { authority, targetInstanceId: instanceId, now: now + 99 }));
    await expect(read()).resolves.toBe(false);
    await setReceipt(staged);
    await expect(read()).resolves.toBe(false);
    await setReceipt({ ...bound, podUid: "987654" });
    await expect(read()).resolves.toBe(false);
    await setReceipt(bound);
    await expect(read()).resolves.toBe(true);
    await expect(read(oldAuthority, "987654")).resolves.toBe(false);
    await expect(read({ ...oldAuthority!, attemptId: "foreign-attempt" })).resolves.toBe(false);
    const newClaimStartedAt = now + 5;
    await h.store.journal.operations.patch(operationId, { startedAt: newClaimStartedAt });
    await beginUserRestore({ store: h.store }, { ...oldAuthority!, claimStartedAt: newClaimStartedAt }, { resume: true });
    const authority = await readUserRestoreAuthoritySnapshot({ store: h.store }, scope);
    expect(authority?.claimStartedAt).toBe(newClaimStartedAt);
    await expect(read(authority)).resolves.toBe(true);
    await expect(read()).resolves.toBe(false);
    await h.store.gateways.assignments.patch(fromGatewayId, uid, { state: "serving" });
    await expect(read(authority)).resolves.toBe(false);
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
  });

  it("keeps a planned Shared target non-serving until the exact fresh receipt is acknowledged", async () => {
    const h = await fixture(true);
    await h.quiesce();
    const op = (await h.store.journal.operations.get(operationId))!;
    const podName = "octogee-gateway-builder-to-abcdef-abcde";
    const targetPodUid = "fresh-shared-target";
    await h.store.gateways.roots.patch(toGatewayId, {
      gatewayClass: "shared", imageProfile: "standard", ownerUid: null, builderSlug: null, allocation: null,
      ephemeralWriter: { podUid: targetPodUid, podName },
    });
    await h.store.fleetRegistry.patch(toGatewayId, {
      runtime: "cluster", vm: null, release: 2, openclawHealthyBuild: targetRelease.openclawSourceSha,
      kubernetes: { observedAt: now, status: "ready", totalPods: 1, readyPods: 1,
        pods: [{ uid: targetPodUid, name: podName, nodeName: "node", replicaSetUid: "rs", instanceId: null, nodePool: null }] },
    });
    await h.store.gateways.assignments.put({ uid, slug, gatewayId: toGatewayId, state: "migrating", source: "migrate-user",
      epoch: sourceEpoch + 1, updatedByOperationId: operationId, createdAt: now, updatedAt: now });
    const updatedInput = { ...op.input, source: "continuous-placement-policy", plannedSharedRestore: { targetPodUid, targetPodName: podName } };
    const intent = { uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1, operationId,
      claimStartedAt: h.input.claimStartedAt, attemptId: "shared-restore", dispatchClaimStartedAt: h.input.claimStartedAt,
      phase: "dispatched", dispatchedAt: now, targetRelease, expectedSystemConfigCommit: configRevision, freshRuntimeStores: true,
      plannedSharedRestore: updatedInput.plannedSharedRestore, rebuildActivationScope: {
        leaseId: "one", generation: 5, status: "parked", targetGatewayId: fromGatewayId,
      }, sharedSourceExclusion: { podUid: "shared-pod-uid", excludedAgentIds: schedule.agentIds },
    };
    await h.store.users.records.setFence(uid, "restoreFence", intent);
    await h.store.journal.operations.patch(operationId, { origin: "automatic", restoreAttempt: intent, input: updatedInput,
      schedulerHandoff: { uid, slug, migrationId: `mig-${operationId}`, fromGatewayId, toGatewayId, stageAfterCutover: true } });
    const userRestore = { uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1,
      operationId, claimStartedAt: h.input.claimStartedAt, attemptId: String(intent.attemptId) };

    expect(await readUserRestoreAuthoritySnapshot({ store: h.store, now: () => new Date(now) }, userRestore)).toMatchObject({ freshRuntimeStores: true });
    const acknowledge = () => acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, userRestore);
    await expect(acknowledge()).rejects.toThrow("fresh runtime store receipt");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    await h.store.journal.operations.patch(operationId, {
      restoreAttempt: { ...intent, freshRuntimeStoreReceipt: { podUid: targetPodUid, boundAt: now + 2, anchors: [{ storeId: "fresh" }] } },
    });
    const targetRuntime = (await h.store.fleetRegistry.get(toGatewayId))!;
    const observation = targetRuntime.kubernetes!;
    await h.store.fleetRegistry.patch(toGatewayId, { kubernetes: { ...observation, observedAt: 1 } });
    expect(await readUserRestoreAuthoritySnapshot({ store: h.store, now: () => new Date(now + 300_000) }, userRestore)).toBeUndefined();
    await expect(acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 300_000) }, userRestore)).rejects.toThrow("destination pod");
    await h.store.fleetRegistry.patch(toGatewayId, { kubernetes: observation });
    await acknowledge();
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toBeNull();
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch + 1 });
    expect((await h.store.users.records.get(uid))?.gateway?.gatewayId).toBe(toGatewayId);
    expect((await h.store.users.records.get(uid))?.activationLease?.status).toBe("parked");
  });

  it("keeps the existing home until verified restore and atomically promotes the new disk on acknowledgement", async () => {
    const h = await fixture();
    const homeMigration = { phase: "complete", preparedFor: { leaseId: "one", generation: 5, sizingKey: "pro" } };
    await h.store.users.records.patch(uid, { home: { homeMigration } });
    await h.quiesce();
    await h.save();
    await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    expect((await h.store.users.records.get(uid))?.home).toMatchObject({ homeDisk: sourceHome, homeMigration });
    const op = (await h.store.journal.operations.get(operationId))!;
    const intent = op.restoreAttempt!;
    const ack = {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1, operationId,
      claimStartedAt: h.input.claimStartedAt, attemptId: intent.attemptId as string,
    };
    await expect(acknowledgeUserRestore({ store: h.store }, ack)).rejects.toThrow("fresh runtime store receipt");
    await expect(recordDurableRebuildTargetProgress(h.store, h.input, "scheduler-activated", now + 2)).rejects.toThrow("acknowledged placement");
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
    await h.store.journal.operations.patch(operationId, { restoreAttempt: {
      ...intent, freshRuntimeStoreReceipt: { boundAt: now + 2, anchors: [{ storeId: "fresh" }] },
    } });
    await acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, ack);
    const user = await h.store.users.records.get(uid);
    expect(user?.home.homeDisk).toEqual(candidateHome);
    expect(user?.home.homeMigration).toBeUndefined();
    expect(user?.activationLease).toMatchObject({ status: "active", targetGatewayId: toGatewayId, recoveryReadyAt: now + 3 });
    expect(durableRebuildAllowsSourceHome(user!, toGatewayId)).toBe(true);
    expect(user?.gateway?.gatewayId).toBe(toGatewayId);
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch + 1 });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBe(now + 3);
    expect(user?.fences.restoreFence).toBeUndefined();
    expect((await h.store.fleetRegistry.get(toGatewayId))?.vmHome?.durableRebuildCandidate).toMatchObject({ phase: "promoted" });
    expect((await h.store.fleetRegistry.get(fromGatewayId))?.vmHome?.durableRebuildRetiredHome).toMatchObject({ home: sourceHome });
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 4)).resolves.toMatchObject({
      restorePending: false, schedulerMigrationId: "mig-op-1-declarations",
    });
    await expect(recordDurableRebuildTargetProgress(h.store, h.input, "serving", now + 4)).rejects.toThrow("scheduler is not activated");
    await recordDurableRebuildTargetProgress(h.store, h.input, "scheduler-activated", now + 4);
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 5)).resolves.toMatchObject({ schedulerActivated: true });
    await recordDurableRebuildTargetProgress(h.store, h.input, "serving", now + 5);
    await recordDurableRebuildTargetProgress(h.store, h.input, "serving", now + 6);
    expect((await h.store.users.records.get(uid))?.activationLease?.recoveryReadyAt).toBe(now + 5);
    const recovery = (await h.store.journal.operations.get(operationId))!.sourceRuntimeRecovery!;
    const { targetSchedulerMigrationId: _legacy, ...previousRecovery } = recovery;
    await h.store.journal.operations.patch(operationId, { sourceRuntimeRecovery: previousRecovery });
    const legacy = await reserveDurableRebuild(h.store, h.input, writers.source, now + 5);
    expect(legacy).toMatchObject({ restorePending: false });
    expect(legacy).not.toHaveProperty("schedulerMigrationId");
  });

  it.each([
    { phase: "copying" },
    { phase: "complete", preparedFor: { leaseId: "stale", generation: 5, sizingKey: "pro" } },
    { phase: "complete", preparedFor: { leaseId: "one", generation: 4, sizingKey: "pro" } },
    { phase: "complete", preparedFor: { leaseId: "one", generation: 5, sizingKey: "hobby" } },
    { phase: "complete", preparedFor: { leaseId: "one", generation: 5, sizingKey: "pro" }, id: "retained-copy" },
    { phase: "complete", preparedFor: { leaseId: "one", generation: 5, sizingKey: "pro" }, target: sourceHome },
  ])("refuses unresolved or differently scoped native home preparation before source effects: %j", async homeMigration => {
    const h = await fixture();
    await h.store.users.records.patch(uid, { home: { homeMigration } });

    await expect(h.quiesce()).rejects.toThrow("source preparation custody changed");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect((await h.store.users.records.get(uid))?.home).toMatchObject({ homeDisk: sourceHome, homeMigration });
  });

  it("rejects a newly unsettled home at acknowledgement even after the target receipt", async () => {
    const h = await fixture();
    await h.quiesce();
    await h.save();
    await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    const op = (await h.store.journal.operations.get(operationId))!;
    const intent = op.restoreAttempt!;
    await h.store.journal.operations.patch(operationId, { restoreAttempt: {
      ...intent, freshRuntimeStoreReceipt: { boundAt: now + 2, anchors: [{ storeId: "fresh" }] },
    } });
    const homeMigration = { phase: "releasing", id: "active-copy" };
    await h.store.users.records.patch(uid, { home: { homeMigration } });

    await expect(acknowledgeUserRestore({ store: h.store }, {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1, operationId,
      claimStartedAt: h.input.claimStartedAt, attemptId: intent.attemptId as string,
    })).rejects.toThrow("home promotion lost source preparation custody");
    expect((await h.store.users.records.get(uid))?.home).toMatchObject({ homeDisk: sourceHome, homeMigration });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
  });

  it("rejects a candidate prelaunched with a different activation generation before quiescing", async () => {
    const h = await fixture();
    const target = (await h.store.gateways.roots.get(toGatewayId))!;
    await h.store.gateways.roots.patch(toGatewayId, { allocation: { ...target.allocation!, generation: 1 } });
    await expect(h.quiesce()).rejects.toThrow("source activation ownership changed");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
  });

  it("rejects verified restore acknowledgement if activation ownership changed while the destination was held", async () => {
    const h = await fixture();
    await h.quiesce();
    await h.save();
    await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    const op = (await h.store.journal.operations.get(operationId))!;
    const attempt = op.restoreAttempt!;
    await h.store.journal.operations.patch(operationId, { restoreAttempt: {
      ...attempt, freshRuntimeStoreReceipt: { boundAt: now + 2, anchors: [{ storeId: "fresh" }] },
    } });
    await h.store.users.records.patchActivationLease(uid, { targetGatewayId: "other-gateway" }, { leaseId: "one", generation: 5, status: ["active"] });
    const ack = { uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1, operationId,
      claimStartedAt: h.input.claimStartedAt, attemptId: attempt.attemptId as string };
    await expect(acknowledgeUserRestore({ store: h.store }, ack)).rejects.toThrow("activation lease changed before cutover");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
  });

  it("moves one Shared tenant after exact tenant exclusion without pausing the source or changing another tenant", async () => {
    const h = await fixture(true);
    await h.store.gateways.assignments.put({
      gatewayId: fromGatewayId, uid: "uid-other", slug: "other", epoch: 2, source: "migrate-user",
      state: "serving", createdAt: 1, updatedAt: 1, updatedByOperationId: null,
    });
    await h.quiesce();
    await h.save();
    const incomplete = { podUid: "shared-pod-uid", excludedAgentIds: [] };
    await expect(reserveDurableRebuild(h.store, h.input, incomplete, now + 1)).rejects.toThrow("exact agent roster");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    const proof = { ...incomplete, excludedAgentIds: ["octogee-alice-coach"] };
    await expect(reserveDurableRebuild(h.store, h.input, proof, now + 1)).resolves.toMatchObject({ restorePending: true });
    expect(await h.store.gateways.roots.get(fromGatewayId)).toMatchObject({ desiredStatus: "running" });
    expect(await h.store.gateways.assignments.get(fromGatewayId, "uid-other")).toMatchObject({ state: "serving", epoch: 2 });
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect((await h.store.users.records.get(uid))?.activationLease).toMatchObject({ status: "parked", targetGatewayId: fromGatewayId });
    const op = (await h.store.journal.operations.get(operationId))!;
    expect(op.restoreAttempt?.sharedSourceExclusion).toEqual(proof);
  });

  it("rejects turning a serving VM into a fresh candidate", async () => {
    const h = await fixture();
    const current = (await h.store.fleetRegistry.get(toGatewayId))!;
    expect(() => durableRebuildCandidateRuntime(current, { uid, sourceGatewayId: fromGatewayId, sourceAssignmentEpoch: sourceEpoch, targetRelease }))
      .toThrow("unallocated candidate runtime");
  });

  it.each([
    { systemConfigCommit: "e".repeat(40) },
    { flushStartedAt: 9_995 },
    { scheduleSnapshot: { ...schedule, retainedJobIds: ["unapproved"] } },
  ])("preserves the live assignment when the final durable save differs from its approval", async changes => {
    const h = await fixture();
    await h.quiesce();
    await expect(h.save(changes)).rejects.toThrow("durable rebuild");
    expect(await h.store.gateways.roots.get(fromGatewayId)).toMatchObject({ desiredStatus: "running" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(await h.store.journal.operations.get(operationId)).not.toHaveProperty("sourceRuntimeRecovery");
  });
});


describe("automatic Shared durable source checkpoint", () => {
  async function sharedCheckpoint(quiesce = true) {
    const h = await fixture(true);
    if (quiesce) await h.quiesce();
    const previous = (await h.store.journal.operations.get(operationId))!;
    const sourcePod = { name: "from-pod", uid: "shared-pod-uid" };
    const targetPod = { name: "to-pod", uid: "target-pod-uid" };
    const sourceRelease = { release: 2, openclawSourceSha: sharedSourceArtifact.openclawSourceSha, payloadHash: releasePayloadHash(sharedSourceArtifact) };
    for (const [gatewayId, pod, build] of [[fromGatewayId, sourcePod, sourceRelease], [toGatewayId, targetPod, targetRelease]] as const) {
      await h.store.gateways.roots.patch(gatewayId, { gatewayClass: "shared", ownerUid: null, builderSlug: null,
        desiredStatus: gatewayId === fromGatewayId ? "draining" : "running" });
      await h.store.fleetRegistry.patch(gatewayId, { runtime: "cluster", vm: null, release: 2,
        openclawHealthyBuild: build.openclawSourceSha, kubernetes: { observedAt: now - 10, status: "ready", totalPods: 1, readyPods: 1,
          pods: [{ ...pod, nodeName: "node", replicaSetUid: "rs", instanceId: null, nodePool: null }] } });
    }
    const plannedSharedRestore = { targetPodUid: targetPod.uid, targetPodName: targetPod.name };
    await h.store.journal.operations.patch(operationId, { origin: "automatic", input: { ...previous.input,
      source: "continuous-placement-policy", sourcePodUid: sourcePod.uid, sourcePodName: sourcePod.name,
      sourceRelease, plannedSharedRestore } });
    const save = (flushStartedAt = 9_900, scheduleSnapshot: unknown = schedule) => saveAutomaticSharedRebuild(h.store,
      { operationId, claimStartedAt: previous.startedAt! }, { flushStartedAt, systemConfigCommit: configRevision, scheduleSnapshot }, now);
    const reserve = (excludedAgentIds = schedule.agentIds) => reserveAutomaticSharedRebuild(h.store,
      { operationId, claimStartedAt: previous.startedAt! }, {
        podUid: sourcePod.uid, excludedAgentIds,
      }, now + 1);
    const authorizeTarget = (reportRevision = configRevision) => recordAutomaticSharedPreflight(h.store,
      { operationId, claimStartedAt: previous.startedAt! }, { configRevision: reportRevision, skippedSettings: [] }, now);
    const beginExclusion = () => beginAutomaticSharedExclusion(h.store, { operationId, claimStartedAt: previous.startedAt! }, now);
    const rollback = (phase: "start" | "complete") => setAutomaticSharedSourceRollback(h.store,
      { operationId, claimStartedAt: previous.startedAt! }, phase, now + 1);
    const confirmExclusion = () => recordAutomaticSharedSourceExclusion(h.store, { operationId, claimStartedAt: previous.startedAt! },
      { podUid: sourcePod.uid, excludedAgentIds: schedule.agentIds }, now);
    return { ...h, save, reserve, authorizeTarget, beginExclusion, confirmExclusion, rollback, selection: { sourceAssignmentEpoch: sourceEpoch,
      source: { podUid: sourcePod.uid, podName: sourcePod.name, release: sourceRelease },
      target: { podUid: targetPod.uid, podName: targetPod.name, release: targetRelease },
    } };
  }

  async function retainNativeReturn(h: Awaited<ReturnType<typeof sharedCheckpoint>>, options: {
    completedAt?: number; priorJournal?: "missing" | "mismatch"; homeDiskId?: string;
  } = {}) {
    const returnOperationId = "prior-native-return";
    const migrationId = `mig-${returnOperationId}`;
    const sourceGatewayId = "parked-native";
    const sharedGatewayId = "pre-bridge-shared";
    const cutoverCommittedAt = 2_000;
    const receipt = { uid, slug, returnOperationId, migrationId, sourceGatewayId, sharedGatewayId, instanceName: "old-vm",
      instanceId: "123", zone: "test-zone", homeDiskId: options.homeDiskId ?? sourceHome.id, homeDiskSource: sourceHome.source,
      completedAt: options.completedAt ?? 2_010, cutoverCommittedAt, assignmentEpoch: sourceEpoch - 2 };
    await h.store.users.records.patch(uid, { home: { homeDisk: sourceHome } });
    await h.store.users.records.setFence(uid, "pendingNativeSchedulerRetirement", receipt);
    if (options.priorJournal !== "missing") {
      await h.store.journal.operations.create({ id: returnOperationId, kind: "migrate-user", status: "succeeded", origin: "automatic",
        createdAt: 1_000, startedAt: 1_500, completedAt: 2_010, createdBy: "test", steps: [], cutoverCommittedAt,
        input: { uid, fromGatewayId: sourceGatewayId, toGatewayId: sharedGatewayId },
        schedulerHandoff: { uid, slug, migrationId, fromGatewayId: sourceGatewayId, toGatewayId: options.priorJournal === "mismatch"
          ? "unexpected-shared" : sharedGatewayId } });
    }
    return receipt;
  }

  async function armFromServing(h: Awaited<ReturnType<typeof sharedCheckpoint>>) {
    const previous = (await h.store.journal.operations.get(operationId))!;
    const placementId = continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: sourceEpoch });
    await h.store.journal.operations.create({ ...previous, id: placementId, input: {
      uid, userSlug: slug, fromGatewayId, toGatewayId, source: "continuous-placement-policy",
    } });
    return armAutomaticSharedRebuild(h.store, { operationId: placementId, claimStartedAt: previous.startedAt! }, h.selection, now);
  }

  async function compensatedSharedFixture(saveSource = false, storeTransfer = saveSource) {
    const h = await sharedCheckpoint(false);
    const originalId = continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId,
      sourceAssignmentEpoch: sourceEpoch });
    const originalInput = (await h.store.journal.operations.get(operationId))!.input;
    const rollbackSteps = [
      ...(saveSource ? [
        { name: "save-schedules", status: "done" as const, completedAt: now - 70 },
        { name: "save-source", status: "done" as const, completedAt: now - 55 },
        { name: "preflight-target", status: "failed" as const, completedAt: now - 40 },
      ] : []),
      { name: "resume-source-scheduler", status: "done" as const, completedAt: now - 30 },
      { name: "resume-source-ingress", status: "done" as const, completedAt: now - 20 },
    ];
    await h.store.config.orchestrator.patch({ placementAutomationOwner: "client", placementAutomationYieldedAt: now - 1000 });
    await h.store.gateways.assignments.patch(fromGatewayId, uid, { state: "serving", updatedByOperationId: originalId,
      updatedAt: now - 10 });
    await h.store.journal.operations.create({
      id: originalId, gatewayId: toGatewayId, inputUid: uid, kind: "migrate-user", origin: "automatic",
      createdBy: "glm-controller-placement-policy", status: "failed", createdAt: now - 200, startedAt: now - 100,
      completedAt: now - 5, attempts: 1, rolledBack: true, steps: rollbackSteps,
      attemptHistory: [{ attempt: 1, startedAt: now - 100, completedAt: now - 5,
        error: "automatic Shared rebuild restored its original source", classification: "terminal", steps: rollbackSteps }],
      error: "automatic Shared rebuild restored its original source",
      sourceRuntimeRecovery: { sharedSourceRollback: "complete", ...(saveSource ? {
        kind: "durable-rebuild", sourceEpoch, expectedSystemConfigCommit: configRevision,
        workspaceCommits: workspace, flushStartedAt: now - 60, savedAt: now - 50,
      } : {}) }, input: { ...originalInput, durableRebuild: true },
    });
    if (storeTransfer) {
      const migrationId = `mig-${originalId}`;
      await h.store.users.scheduleTransfers.put(uid, { migrationId, slug, sourceGatewayId: fromGatewayId, targetGatewayId: toGatewayId,
        nativeExport: { agentIds: schedule.agentIds, snapshot: { ...schedule, operationId: migrationId } },
        records: [], skipped: [], snapshotAt: now - 50 });
    }
    await h.store.journal.operations.delete(operationId);
    await h.store.fleetRegistry.patch(fromGatewayId, { heartbeat: { ...((await h.store.fleetRegistry.get(fromGatewayId))!.heartbeat), mountedCustomers: [slug] } });
    return { h, originalId, rollbackSteps };
  }

  it.each([false, true])("creates a fresh attempt after full rollback with saved transfer %s", async saveSource => {
    const { h, originalId } = await compensatedSharedFixture(saveSource);
    const originalTransfer = await h.store.users.scheduleTransfers.get(uid, `mig-${originalId}`);
    const prior = await h.store.journal.operations.get(originalId);
    const preview = () => h.store.transaction({ label: "preview-retry", readOnly: true }, tx =>
      retryRolledBackSharedRebuild(tx, { operationId: originalId, now }));
    const plan = await preview();
    expect(await h.store.journal.operations.get(plan.retryOperationId)).toBeNull();
    const result = await runNormalFleetMutation(h.store, { actor: "operator", forced: false,
      what: "retry Shared rebuild", why: "repair accepted", target: plan, preActionStatus: {},
      mutation: { kind: "retry-rolled-back-shared-rebuild", ...plan },
      action: claim => h.store.transaction({ label: "retry" }, tx =>
        retryRolledBackSharedRebuild(tx, { operationId: originalId, auditId: claim.auditId, now })),
    });
    expect(result.retryOperationId).not.toBe(originalId);
    await expect(preview()).resolves.toEqual(result);
    expect(await h.store.journal.operations.get(originalId)).toEqual(prior);
    expect(await h.store.journal.operations.get(result.retryOperationId)).toMatchObject({
      status: "pending", origin: "automatic", steps: [], input: { sharedRebuildRetryOf: originalId, sharedRebuildRetryAuditId: expect.any(String) },
    });
    const child = (await h.store.journal.operations.get(result.retryOperationId))!;
    await h.store.transaction({ label: "provisioning-lineage", readOnly: true }, async tx => {
      await expect(isCompensatedSharedRebuildRetryParent(tx, child, prior!)).resolves.toBe(true);
      await expect(isCompensatedSharedRebuildRetryParent(tx, { ...child,
        input: { ...child.input, sharedRebuildRetryAuditId: "wrong-audit" } }, prior!)).resolves.toBe(false);
    });
    expect(child.sourceRuntimeRecovery).toBeUndefined();
    expect(child.restoreAttempt).toBeUndefined();
    expect(child.input.durableRebuild).toBeUndefined();
    await h.store.journal.operations.patch(result.retryOperationId, { status: "running", startedAt: now + 1 });
    const claim = { operationId: result.retryOperationId, claimStartedAt: now + 1 };
    await expect(armAutomaticSharedRebuild(h.store, claim, { ...h.selection,
      target: { ...h.selection.target, podUid: "replacement-pod" } }, now + 1)).rejects.toThrow("original writer pair");
    await armAutomaticSharedRebuild(h.store, claim, h.selection, now + 1);
    expect(await h.store.journal.operations.get(result.retryOperationId)).toMatchObject({
      input: { durableRebuild: true, sharedRebuildRetryOf: originalId },
    });
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({
      state: "quiescing", epoch: sourceEpoch, updatedByOperationId: result.retryOperationId,
    });
    await expect(preview()).resolves.toEqual(result);

    await h.store.users.records.patch(uid, { workspaceCheckpoint: {
      gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: now + 2, commits: { workspace: "d".repeat(40) },
    } });
    const checkpoint = { flushStartedAt: now + 2, systemConfigCommit: "e".repeat(40), scheduleSnapshot: originalTransfer?.nativeExport?.snapshot ?? schedule };
    await expect(saveAutomaticSharedRebuild(h.store, claim, checkpoint, now + 2)).rejects.toThrow("scheduler");
    const freshSchedule = { ...schedule, operationId: `mig-${claim.operationId}`,
      jobs: [{ id: "new-job", agentId: schedule.agentIds[0] }] };
    const freshCheckpoint = { ...checkpoint, scheduleSnapshot: freshSchedule };
    const saved = await saveAutomaticSharedRebuild(h.store, claim, freshCheckpoint, now + 2);
    expect(saved).toMatchObject({ expectedSystemConfigCommit: "e".repeat(40), workspaceCommits: { workspace: "d".repeat(40) } });
    expect(await h.store.users.scheduleTransfers.get(uid, freshSchedule.operationId)).toMatchObject({ nativeExport: { snapshot: freshSchedule } });
    expect(await h.store.users.scheduleTransfers.get(uid, `mig-${originalId}`)).toEqual(originalTransfer);
    expect(await h.store.journal.operations.get(originalId)).toEqual(prior);
    await expect(saveAutomaticSharedRebuild(h.store, claim, freshCheckpoint, now + 3)).resolves.toEqual(saved);
    expect(await h.store.users.scheduleTransfers.get(uid, schedule.operationId)).toBeNull();
    await expect(setAutomaticSharedSourceRollback(h.store, { operationId: originalId, claimStartedAt: now - 100 },
      "complete", now + 1)).rejects.toThrow("claim changed");
  });

  it.each(["no transfer", "partial receipt", "wrong pair", "wrong export", "attempted restore", "save timestamp mismatch", "unconfirmed flush"] as const)(
    "refuses saved rollback authority with %s", async issue => {
      const { h, originalId } = await compensatedSharedFixture(true, issue !== "no transfer" && issue !== "partial receipt");
      const migrationId = `mig-${originalId}`;
      const original = (await h.store.journal.operations.get(originalId))!;
      const transfer = (await h.store.users.scheduleTransfers.get(uid, migrationId))!;
      if (issue === "partial receipt") {
        await h.store.journal.operations.patch(originalId, {
          sourceRuntimeRecovery: { sharedSourceRollback: "complete", expectedSystemConfigCommit: configRevision },
        });
      }
      if (issue === "wrong pair") await h.store.users.scheduleTransfers.put(uid, { ...transfer, targetGatewayId: "foreign" });
      if (issue === "wrong export") await h.store.users.scheduleTransfers.put(uid, { ...transfer, nativeExport: {
        agentIds: schedule.agentIds, snapshot: { ...schedule, operationId: "foreign-operation" },
      } });
      if (issue === "attempted restore") await h.store.users.scheduleTransfers.put(uid, { ...transfer, restoreAttemptedAt: now - 40 });
      if (issue === "save timestamp mismatch") await h.store.users.scheduleTransfers.put(uid, { ...transfer, snapshotAt: now - 49 });
      if (issue === "unconfirmed flush") {
        await h.store.journal.operations.patch(originalId, { attemptHistory: original.attemptHistory?.map(attempt => ({
          ...attempt, steps: attempt.steps.filter(step => step.name !== "save-source"),
        })) });
      }
      await expect(h.store.transaction({ label: "preview-refusal", readOnly: true }, tx =>
        retryRolledBackSharedRebuild(tx, { operationId: originalId, now }))).rejects.toThrow(/rollback/);
      expect((await h.store.gateways.assignments.get(fromGatewayId, uid))?.state).toBe("serving");
    },
  );

  it.each(["partial compensation", "source epoch", "foreign fence", "target mounted", "active work", "source exclusion"] as const)(
    "refuses retry after %s and leaves the original serving", async issue => {
      const { h, originalId } = await compensatedSharedFixture();
      const original = (await h.store.journal.operations.get(originalId))!;
      if (issue === "partial compensation") {
        await h.store.journal.operations.patch(originalId, { attemptHistory: original.attemptHistory?.map(attempt => ({
          ...attempt, steps: attempt.steps.filter(step => step.name !== "resume-source-ingress"),
        })) });
      }
      if (issue === "source epoch") await h.store.gateways.assignments.patch(fromGatewayId, uid, { epoch: sourceEpoch + 1 });
      if (issue === "foreign fence") await h.store.users.records.setFence(uid, "migration", { operationId: "other", state: "moving", startedAt: now - 1 });
      if (issue === "target mounted") {
        const target = (await h.store.fleetRegistry.get(toGatewayId))!;
        await h.store.fleetRegistry.patch(toGatewayId, { heartbeat: { ...target.heartbeat, mountedCustomers: [slug] } });
      }
      if (issue === "active work") await h.store.journal.operations.create({ ...original, id: "active-other", status: "pending" });
      if (issue === "source exclusion") await h.store.journal.operations.patch(originalId, {
        sourceRuntimeRecovery: { ...original.sourceRuntimeRecovery, sharedSourceExclusionStarted: { podUid: "old" } },
      });
      await expect(h.store.transaction({ label: "preview-refusal", readOnly: true }, tx =>
        retryRolledBackSharedRebuild(tx, { operationId: originalId, now }))).rejects.toThrow(/rollback/);
      expect((await h.store.gateways.assignments.get(fromGatewayId, uid))?.state).toBe("serving");
    },
  );

  it("arms a later Shared move with a proven dormant native return from a different Shared gateway", async () => {
    const h = await sharedCheckpoint(false);
    const retired = await retainNativeReturn(h);
    await armFromServing(h);
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect((await h.store.users.records.get(uid))?.fences.pendingNativeSchedulerRetirement).toEqual(retired);
  });

  it.each(["matching", "changed receipt", "unrelated snapshot", "different restored disk", "different lease"] as const)(
    "revalidates restored native scheduler custody before the Shared move (%s)", async lineage => {
      const h = await sharedCheckpoint(false);
      const retired = await retainNativeReturn(h);
      await h.store.users.records.patch(uid, { home: {
        homeDisk: lineage === "different restored disk" ? { ...candidateHome, id: "4" } : candidateHome,
        homeArchive: {
          phase: "restored", operationId: "archive-native-home", gatewayId: retired.sourceGatewayId, instanceId: retired.instanceId,
          bootDisk: { id: "2", source: "boot-disk" },
          snapshot: { projectId: "project", name: "snapshot", id: "10", sizeGb: 20, sourceDisk: sourceHome.source,
            sourceDiskId: lineage === "unrelated snapshot" ? "99" : sourceHome.id },
          nativeSchedulerRetirement: lineage === "changed receipt" ? { ...retired, migrationId: "other" } : retired,
          targetGatewayId: fromGatewayId, leaseId: lineage === "different lease" ? "other" : "one", generation: 5,
          restoredDisk: candidateHome, restoredInstanceId: "456",
        },
      } });
      if (lineage === "matching") {
        await armFromServing(h);
        expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
        expect(await h.store.users.records.get(uid)).toMatchObject({ fences: { pendingNativeSchedulerRetirement: retired },
          home: { homeDisk: candidateHome, homeArchive: { phase: "restored" } } });
      } else {
        await expect(armFromServing(h)).rejects.toThrow("cannot take source custody");
        expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch });
      }
    },
  );

  it("keeps the platform routing fallback out of the tenant's saved and excluded roster", async () => {
    const h = await sharedCheckpoint();
    await h.store.users.agentStores.put(uid, {
      kind: "agent", agentId: "octogee-unmatched-route", storeId: "routing-store", schema: "routing",
      gatewayId: fromGatewayId, generation: null, assignmentEpoch: sourceEpoch, recordedAt: now - 100,
    });
    await h.save();
    await h.authorizeTarget();
    await h.beginExclusion();
    await h.confirmExclusion();
    await expect(h.reserve()).resolves.toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true });
  });

  it.each(["octogee-unmatched-route-extra", "octogee-other-coach"])("rejects foreign or unknown anchored agent %s", async agentId => {
    const h = await sharedCheckpoint();
    await h.store.users.agentStores.put(uid, {
      kind: "agent", agentId, storeId: "other-store", schema: "other",
      gatewayId: fromGatewayId, generation: null, assignmentEpoch: sourceEpoch, recordedAt: now - 100,
    });
    await expect(h.save()).rejects.toThrow("agent roster is incomplete or foreign");
  });

  it("rejects a platform routing fallback declared as a tenant agent", async () => {
    const h = await sharedCheckpoint();
    await h.store.users.records.patch(uid, { openclaw: { agentId: "octogee-unmatched-route" } });
    await expect(h.save()).rejects.toThrow("agent roster is incomplete or foreign");
  });

  it("preserves the dormant receipt through save, preflight, exclusion, reservation and replay", async () => {
    const h = await sharedCheckpoint();
    const retired = await retainNativeReturn(h);
    await h.save();
    await h.authorizeTarget();
    await h.beginExclusion();
    await h.confirmExclusion();
    await expect(h.reserve()).resolves.toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true });
    await expect(h.reserve()).resolves.toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true });
    expect((await h.store.users.records.get(uid))?.fences.pendingNativeSchedulerRetirement).toEqual(retired);
  });

  it("refuses changed native retirement or an independent fence after restore reservation", async () => {
    const h = await sharedCheckpoint();
    const retired = await retainNativeReturn(h);
    await h.save();
    await h.authorizeTarget();
    await h.beginExclusion();
    await h.confirmExclusion();
    await h.reserve();
    const op = (await h.store.journal.operations.get(operationId))!;
    const attempt = op.restoreAttempt!;
    const input = { uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1,
      operationId, claimStartedAt: op.startedAt!, attemptId: String(attempt.attemptId) };
    const acknowledge = () => acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, input);
    await h.store.journal.operations.patch(operationId, { restoreAttempt: {
      ...attempt, freshRuntimeStoreReceipt: { podUid: h.selection.target.podUid, boundAt: now + 2, anchors: [{ storeId: "fresh" }] },
    } });

    await h.store.users.records.setFence(uid, "pendingNativeSchedulerRetirement", { ...retired, completedAt: 1 });
    await expect(h.reserve()).rejects.toThrow(/retirement|fence/);
    await expect(acknowledge()).rejects.toThrow(/retirement|fence/);
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    await h.store.users.records.setFence(uid, "pendingNativeSchedulerRetirement", retired);
    await h.store.users.records.setFence(uid, "computerRecovery", { operationId: "other-operation", gatewayId: fromGatewayId });
    await expect(acknowledge()).rejects.toThrow(/retirement|fence/);
    await h.store.users.records.setFence(uid, "computerRecovery", { clear: true });
    await acknowledge();
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch + 1 });
    expect((await h.store.users.records.get(uid))?.fences.pendingNativeSchedulerRetirement).toEqual(retired);
    expect((await h.store.users.records.get(uid))?.home.homeDisk).toEqual(sourceHome);
  });

  it("prunes dropped archived project agent IDs from the user roster on fresh restore cutover", async () => {
    const h = await sharedCheckpoint();
    const archivedAgentId = `octogee-${slug}-proj-shelved-coach`;
    const activeProjectAgentId = `octogee-${slug}-proj-orbit-coach`;
    const coachAgentId = `octogee-${slug}-coach`;
    await h.store.users.records.addAgents(uid, [coachAgentId, activeProjectAgentId, archivedAgentId]);
    await h.store.users.agentStores.put(uid, {
      kind: "agent", agentId: archivedAgentId, storeId: "1b7e0f4c-5c0d-4f43-9a55-0b8f1f6f2a10",
      schema: "octogee_agent_1b7e0f4c5c0d4f43", gatewayId: fromGatewayId, generation: null, assignmentEpoch: sourceEpoch, recordedAt: now - 10,
    });
    const sourceRoster = [coachAgentId, activeProjectAgentId, archivedAgentId].sort();
    await h.save(9_900, { ...schedule, agentIds: sourceRoster });
    await h.authorizeTarget();
    const exclusion = await h.beginExclusion();
    expect(exclusion.excludedAgentIds).toEqual(sourceRoster);
    const opBefore = (await h.store.journal.operations.get(operationId))!;
    await recordAutomaticSharedSourceExclusion(h.store, { operationId, claimStartedAt: opBefore.startedAt! }, exclusion, now);
    await h.reserve(sourceRoster);
    const op = (await h.store.journal.operations.get(operationId))!;
    const attempt = op.restoreAttempt!;
    const activeRoster = [coachAgentId, activeProjectAgentId].sort();
    await h.store.users.agentStores.delete(uid, archivedAgentId);
    await h.store.journal.operations.patch(operationId, {
      restoreAttempt: {
        ...attempt,
        freshRuntimeStoreReceipt: {
          podUid: h.selection.target.podUid,
          roster: activeRoster,
          boundAt: now + 2,
          anchors: activeRoster.map((agentId, index) => ({
            agentId, storeId: `6b7e0f4c-5c0d-4f43-9a55-0b8f1f6f2a1${index}`, schema: `octogee_agent_6b7e0f4c5c0d4f4${index}`,
          })),
        },
      },
    });
    await acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1,
      operationId, claimStartedAt: op.startedAt!, attemptId: String(attempt.attemptId),
    });
    expect((await h.store.users.records.get(uid))?.agents.agentIds).toEqual(activeRoster);
    expect(await readSharedRebuildAgentIds(h.store, uid, slug)).toEqual(activeRoster);
  });

  it("does not prune the user roster when fresh receipt roster disagrees with bound anchors", async () => {
    const h = await sharedCheckpoint();
    const coachAgentId = `octogee-${slug}-coach`;
    const activeProjectAgentId = `octogee-${slug}-proj-orbit-coach`;
    const fullRoster = [coachAgentId, activeProjectAgentId].sort();
    await h.store.users.records.addAgents(uid, fullRoster);
    await h.save(9_900, { ...schedule, agentIds: fullRoster });
    await h.authorizeTarget();
    const exclusion = await h.beginExclusion();
    const opBefore = (await h.store.journal.operations.get(operationId))!;
    await recordAutomaticSharedSourceExclusion(h.store, { operationId, claimStartedAt: opBefore.startedAt! }, exclusion, now);
    await h.reserve(fullRoster);
    const op = (await h.store.journal.operations.get(operationId))!;
    const attempt = op.restoreAttempt!;
    await h.store.journal.operations.patch(operationId, {
      restoreAttempt: {
        ...attempt,
        freshRuntimeStoreReceipt: {
          podUid: h.selection.target.podUid,
          roster: [coachAgentId],
          boundAt: now + 2,
          anchors: fullRoster.map((agentId, index) => ({
            agentId, storeId: `7b7e0f4c-5c0d-4f43-9a55-0b8f1f6f2a1${index}`, schema: `octogee_agent_7b7e0f4c5c0d4f4${index}`,
          })),
        },
      },
    });
    await acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1,
      operationId, claimStartedAt: op.startedAt!, attemptId: String(attempt.attemptId),
    });
    expect((await h.store.users.records.get(uid))?.agents.agentIds).toEqual(fullRoster);
  });

  it.each([
    { completedAt: 1_999 },
    { completedAt: 2_011 },
    { homeDiskId: "999" },
    { priorJournal: "mismatch" as const },
  ])("preserves the serving source for unresolved native retirement %o", async options => {
    const h = await sharedCheckpoint(false);
    await retainNativeReturn(h, options);
    await expect(armFromServing(h)).rejects.toThrow("cannot take source custody");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch });
  });

  it("reports a missing prior native retirement journal before taking any Shared custody", async () => {
    const h = await sharedCheckpoint(false);
    await retainNativeReturn(h, { priorJournal: "missing" });
    await expect(armFromServing(h)).rejects.toThrow("requires the prior native retirement journal");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
  });

  it("keeps a previous live attempt on its original protocol and arms a clean continuous operation atomically", async () => {
    const h = await sharedCheckpoint(false);
    const previous = (await h.store.journal.operations.get(operationId))!;
    const placementId = continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: sourceEpoch });
    await h.store.journal.operations.create({ ...previous, id: placementId, input: {
      uid, userSlug: slug, fromGatewayId, toGatewayId, source: "continuous-placement-policy",
    }, schedulerHandoff: { uid, slug, migrationId: `mig-${placementId}`, fromGatewayId, toGatewayId } });
    const arm = () => armAutomaticSharedRebuild(h.store, { operationId: placementId, claimStartedAt: previous.startedAt! }, h.selection, now);
    await expect(arm()).rejects.toThrow("existing custody");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving" });
    await h.store.journal.operations.delete(placementId);
    await h.store.journal.operations.create({ ...previous, id: placementId, input: {
      uid, userSlug: slug, fromGatewayId, toGatewayId, source: "continuous-placement-policy",
    } });
    await arm();
    const op = await h.store.journal.operations.get(placementId);
    expect(op?.input).toMatchObject({ durableRebuild: true, expectedSourceEpoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", updatedByOperationId: placementId });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
  });

  it("persists an exact same-epoch Git and tenant schedule checkpoint before source exclusion", async () => {
    const h = await sharedCheckpoint();
    await h.save();
    const op = await h.store.journal.operations.get(operationId);
    expect(op?.sourceRuntimeRecovery).toMatchObject({ expectedSystemConfigCommit: configRevision, sourceEpoch, workspaceCommits: workspace });
    expect(await h.store.users.scheduleTransfers.get(uid, schedule.operationId)).toMatchObject({ nativeExport: { snapshot: schedule } });
    await expect(h.save()).resolves.toEqual(op?.sourceRuntimeRecovery);
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
  });

  it("requires the target preflight and complete source exclusion before reserving a non-serving target", async () => {
    const h = await sharedCheckpoint();
    await h.save();
    await expect(h.reserve()).rejects.toThrow("preflight");
    await expect(h.authorizeTarget("f".repeat(40))).rejects.toThrow("preflight");
    await h.authorizeTarget();
    await expect(h.reserve()).rejects.toThrow("exclusion");
    await expect(h.beginExclusion()).resolves.toEqual({ podUid: "shared-pod-uid", excludedAgentIds: schedule.agentIds });
    await expect(h.beginExclusion()).resolves.toEqual({ podUid: "shared-pod-uid", excludedAgentIds: schedule.agentIds });
    await expect(h.reserve()).rejects.toThrow("exclusion");
    await h.confirmExclusion();
    await expect(h.reserve(["octogee-other-coach"])).rejects.toThrow("exclusion");
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    await expect(h.reserve()).resolves.toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true });
    await expect(h.reserve()).resolves.toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true });
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.users.records.get(uid))?.gateway?.gatewayId).toBe(fromGatewayId);
  });

  it("reopens only the original source before exclusion and freezes rollback after exclusion dispatch", async () => {
    const recovering = await sharedCheckpoint();
    const retired = await retainNativeReturn(recovering);
    await recovering.save();
    await recovering.authorizeTarget();
    await expect(recovering.rollback("complete")).rejects.toThrow("no dispatch");
    await expect(recovering.rollback("start")).resolves.toBe(true);
    await expect(recovering.beginExclusion()).rejects.toThrow("requires its persisted preflight");
    await expect(recovering.rollback("complete")).resolves.toBe(true);
    expect(await recovering.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch });
    expect((await recovering.store.users.records.get(uid))?.fences.pendingNativeSchedulerRetirement).toEqual(retired);

    const forward = await sharedCheckpoint();
    await forward.save();
    await forward.authorizeTarget();
    await forward.beginExclusion();
    await expect(forward.rollback("start")).resolves.toBe(false);
    expect(await forward.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
  });

  it("allows restoring source agent-store ownership before exclusion even when source pod is not-ready, and refuses after exclusion or cutover", async () => {
    const h = await sharedCheckpoint();
    const op = (await h.store.journal.operations.get(operationId))!;
    const claim = { operationId, claimStartedAt: op.startedAt! };

    const canRestore = () => canRestoreAutomaticSharedSourceAgentStores(h.store, claim, now + 1);
    await expect(canRestore()).resolves.toBe(true);

    const k8s = (await h.store.fleetRegistry.get(fromGatewayId))!.kubernetes!;
    await h.store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...k8s, status: "not-ready", readyPods: 0 },
    });
    await expect(canRestore()).resolves.toBe(true);
    await expect(h.rollback("start")).resolves.toBe(false);

    await h.store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...k8s, status: "not-ready", readyPods: 0, totalPods: 2 },
    });
    await expect(canRestore()).resolves.toBe(false);

    await h.store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...k8s, status: "not-ready", readyPods: 0, pods: [{ ...k8s.pods![0], uid: "other-pod" }] },
    });
    await expect(canRestore()).resolves.toBe(false);

    await h.store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...k8s, status: "not-ready", readyPods: 0 },
    });
    await expect(canRestoreAutomaticSharedSourceAgentStores(
      h.store,
      claim,
      k8s.observedAt + GATEWAY_UNREACHABLE_AFTER_MS + 1,
    )).resolves.toBe(false);

    await h.store.fleetRegistry.patch(fromGatewayId, { kubernetes: k8s });
    await h.save();
    await h.authorizeTarget();
    await expect(canRestore()).resolves.toBe(true);

    await h.store.journal.operations.patch(operationId, {
      sourceRuntimeRecovery: { ...(await h.store.journal.operations.get(operationId))!.sourceRuntimeRecovery, sharedSourceRollback: "started" },
    });
    await expect(canRestore()).resolves.toBe(true);

    await h.store.journal.operations.patch(operationId, {
      sourceRuntimeRecovery: { ...(await h.store.journal.operations.get(operationId))!.sourceRuntimeRecovery, sharedSourceRollback: "complete" },
    });
    await expect(canRestore()).resolves.toBe(false);

    const excluded = await sharedCheckpoint();
    const excludedOp = (await excluded.store.journal.operations.get(operationId))!;
    const excludedClaim = { operationId, claimStartedAt: excludedOp.startedAt! };
    await excluded.save();
    await excluded.authorizeTarget();
    await excluded.beginExclusion();
    await expect(canRestoreAutomaticSharedSourceAgentStores(excluded.store, excludedClaim, now + 1)).resolves.toBe(false);

    await excluded.confirmExclusion();
    await excluded.reserve();
    await expect(canRestoreAutomaticSharedSourceAgentStores(excluded.store, excludedClaim, now + 1)).resolves.toBe(false);
  });

  async function addRosteredProject(h: Awaited<ReturnType<typeof sharedCheckpoint>>, archived: boolean, ownerUid = uid) {
    const projectSlug = "shelved";
    const agentId = `octogee-${slug}-proj-${projectSlug}-coach`;
    await h.store.workspaces.projects.put({
      workspaceSlug: slug, projectSlug, ownerUid, ownerActive: true, giteaRepoName: projectSlug,
      provisioningState: "active", provisioningError: null, pendingVisibility: null, visibility: null,
      checkoutEnabled: true, status: "building", archived, archivedAt: archived ? now - 100 : null,
      commercialLifecycleStatus: archived ? "archived" : "active", repoSource: null, agent: {}, updatedAt: now - 100,
    });
    await h.store.users.records.addAgents(uid, [agentId]);
    return agentId;
  }

  it.each([false, true])("accepts an archived project missing from the scheduler while retaining source exclusion coverage (store: %s)", async hasStore => {
    const h = await sharedCheckpoint();
    const agentId = await addRosteredProject(h, true);
    if (hasStore) {
      await h.store.users.agentStores.put(uid, {
        kind: "agent", agentId, storeId: "archived-store", schema: "archived_schema",
        gatewayId: fromGatewayId, generation: null, assignmentEpoch: sourceEpoch, recordedAt: now - 100,
      });
    }
    await h.save();
    expect(await h.store.users.scheduleTransfers.get(uid, schedule.operationId)).toMatchObject({ nativeExport: { snapshot: schedule } });
    await h.authorizeTarget();
    const exclusion = await h.beginExclusion();
    expect(exclusion.excludedAgentIds).toEqual([...schedule.agentIds, agentId].sort());
    const op = (await h.store.journal.operations.get(operationId))!;
    await recordAutomaticSharedSourceExclusion(h.store, { operationId, claimStartedAt: op.startedAt! }, exclusion, now);
    await expect(h.reserve(exclusion.excludedAgentIds)).resolves.toMatchObject({ restorePending: true });
    expect(await h.store.workspaces.projects.get(slug, "shelved")).toMatchObject({ archived: true, commercialLifecycleStatus: "archived" });
    expect((await h.store.users.records.get(uid))?.agents.agentIds).toContain(agentId);
    if (hasStore) expect(await h.store.users.agentStores.list(uid)).toEqual([expect.objectContaining({ agentId, storeId: "archived-store" })]);
  });

  it.each([
    { archived: false, ownerUid: uid },
    { archived: true, ownerUid: "different-owner" },
  ])("still requires a scheduler receipt when the project's archive does not apply to this user (%j)", async ({ archived, ownerUid }) => {
    const h = await sharedCheckpoint();
    await addRosteredProject(h, archived, ownerUid);
    await expect(h.save()).rejects.toThrow("same-epoch");
  });

  it("rejects a job whose archived agent was omitted from the scheduler receipt", async () => {
    const h = await sharedCheckpoint();
    const agentId = await addRosteredProject(h, true);
    await expect(h.save(9_900, { ...schedule, jobs: [{ id: "job", agentId }] })).rejects.toThrow("same-epoch");
  });

  it("refuses stale Git and a cross-tenant schedule before recording a checkpoint", async () => {
    const h = await sharedCheckpoint();
    await expect(h.save(9_975)).rejects.toThrow("same-epoch");
    await expect(h.save(9_900, { ...schedule, agentIds: ["octogee-other-coach"] })).rejects.toThrow("same-epoch");
    expect((await h.store.journal.operations.get(operationId))?.sourceRuntimeRecovery).toBeUndefined();
  });
});

describe("parked isolated durable rebuild rollback", () => {
  async function parked() {
    const h = await fixture();
    await h.quiesce();
    await h.save();
    await reserveDurableRebuild(h.store, h.input, writers.source, now + 1);
    await h.store.users.agentStores.put(uid, { kind: "agent", agentId: "octogee-alice-coach", gatewayId: fromGatewayId,
      storeId: "original", schema: "original_schema", assignmentEpoch: sourceEpoch, generation: null, recordedAt: now });
    const parkedAt = now + 20;
    await h.store.journal.operations.patch(operationId, {
      status: "pending", startedAt: null,
      attemptHistory: [{ attempt: 1, startedAt: h.input.claimStartedAt, completedAt: parkedAt - 1, error: "failed", classification: "transient", steps: [] }],
      stallPark: { parkedAt, reason: "repeated-failure", repeatedError: "failed", lastError: "failed",
        attempts: 2, consecutiveFailures: 2, stuckSince: now, stalledSince: now, queuedBehind: [], auditId: "stall-audit" },
    });
    return { ...h, parkedAt, request: (approval?: Parameters<typeof requestDurableRebuildRollback>[1]["approval"]) =>
      h.store.transaction({ label: "rollback.spec", readOnly: !approval }, tx =>
        requestDurableRebuildRollback(tx, { operationId, now: parkedAt + 1, approval })) };
  }

  it("revokes destination restore authority when arming a positively scoped rollback, leaving both writers denied", async () => {
    const h = await parked();
    const plan = await h.request();
    expect(plan).toEqual({ operationId, uid, sourceGatewayId: fromGatewayId, targetGatewayId: toGatewayId,
      sourceAssignmentEpoch: sourceEpoch, targetAssignmentEpoch: sourceEpoch + 1, parkedAt: h.parkedAt });
    const approval = { ...plan, actor: "test-admin", reason: "recover original source", auditId: "approval" };
    await expect(h.request({ ...approval, sourceAssignmentEpoch: sourceEpoch + 99 })).rejects.toThrow(DurableRebuildRollbackRefused);
    await expect(h.request(approval)).resolves.toEqual(plan);
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.users.records.get(uid))?.fences.restoreFence).toBeUndefined();
    expect(await h.store.gateways.roots.get(toGatewayId)).toMatchObject({ desiredStatus: "paused" });
    expect(await h.store.journal.operations.get(operationId)).toMatchObject({ status: "pending",
      stallPark: { resumedBy: "test-admin", resumeAuditId: "approval" } });
  });

  it.each([{ gatewayId: fromGatewayId }, { expectedGatewayId: toGatewayId }, { ownerUid: uid }])(
    "does not arm while exact matching VM work is running", async input => {
      const h = await parked();
      await h.store.journal.operations.create({ id: "run-vm", kind: "gateway-vm", createdBy: "admin", createdAt: now,
        startedAt: now + 1, completedAt: null, status: "running", origin: "operator", steps: [], input });
      const plan = await h.request();
      await expect(h.request({ ...plan, actor: "admin", reason: "recover", auditId: "approval" })).rejects.toThrow("VM operation is already running");
      expect((await h.store.users.records.get(uid))?.fences.restoreFence).toBeDefined();
    },
  );

  it("reclaims the same rollback through a subsequent park and readmits the source only with exact physical exclusion", async () => {
    const h = await parked();
    const plan = await h.request();
    await h.request({ ...plan, actor: "test-admin", reason: "original", auditId: "original-approval" });
    const firstPark = (await h.store.journal.operations.get(operationId))!.stallPark!;
    await h.store.journal.operations.patch(operationId, { stallPark: { ...firstPark, parkedAt: h.parkedAt + 10,
      auditId: "second-park", resumedAt: h.parkedAt + 11, resumeAuditId: "later-worker-resume" } });
    await expect(h.request()).rejects.toThrow(DurableRebuildRollbackRefused);
    await h.store.transaction({ label: "reclaim rollback" }, async tx =>
      assertDurableRebuildRollbackClaimable(tx, (await tx.journal.operations.get(operationId))!));
    const claim = h.parkedAt + 12;
    await h.store.journal.operations.patch(operationId, { status: "running", startedAt: claim });
    const restore = (await h.store.journal.operations.get(operationId))!.restoreAttempt!;
    await expect(acknowledgeUserRestore({ store: h.store }, {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: sourceEpoch + 1,
      operationId, claimStartedAt: Number(restore.claimStartedAt), attemptId: String(restore.attemptId),
    })).rejects.toThrow();
    const terminated = { instanceId: writers.target.instanceId, status: "TERMINATED" as const,
      bootDiskId: "4", homeDiskId: "3", observedAt: claim + 1 };
    const regrant = (proof = terminated) => advanceDurableRebuildRollback(h.store, { operationId, claimStartedAt: claim, observedPhase: "armed", now: claim + 2, targetExclusion: proof });
    await expect(regrant({ ...terminated, instanceId: "foreign" })).rejects.toThrow("physical target exclusion");
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    await regrant();
    expect(await h.store.gateways.assignments.listForUid(uid)).toMatchObject([{ gatewayId: fromGatewayId, state: "serving", epoch: sourceEpoch }]);
    expect(await h.store.gateways.roots.get(fromGatewayId)).toMatchObject({ desiredStatus: "running", runtimeRestartFence: { auditId: "original-approval" } });
    for (const phase of ["target-excluded", "scheduler-resumed", "ingress-resumed"] as const) {
      await advanceDurableRebuildRollback(h.store, { operationId, claimStartedAt: claim, observedPhase: phase, now: claim + 10 });
    }
    expect(await h.store.users.records.get(uid)).toMatchObject({ gateway: { gatewayId: fromGatewayId }, fences: {},
      activationLease: { status: "active", targetGatewayId: fromGatewayId, recoveryReadyAt: claim + 10 } });
    expect((await h.store.users.records.get(uid))?.fences.computerRecovery).toBeUndefined();
    expect((await h.store.gateways.roots.get(toGatewayId))?.runtimeRestartFence).toBeUndefined();
    expect(await h.store.journal.operations.get(operationId)).toMatchObject({
      schedulerHandoffReleased: true, sourceRuntimeRecovery: { parkedRollback: { phase: "complete", targetExclusion: terminated } },
    });
  });

  it("refuses rollback after commit, fresh store binding, or a third assignment", async () => {
    const committed = await parked();
    await committed.store.journal.operations.patch(operationId, { cutoverCommittedAt: now + 5 });
    await expect(committed.request()).rejects.toThrow(DurableRebuildRollbackRefused);
    const bound = await parked();
    const operation = (await bound.store.journal.operations.get(operationId))!;
    await bound.store.journal.operations.patch(operationId, { restoreAttempt: { ...operation.restoreAttempt,
      freshRuntimeStoreReceipt: { boundAt: now + 5, anchors: [{}] } } });
    await expect(bound.request()).rejects.toThrow(DurableRebuildRollbackRefused);
    const ambiguous = await parked();
    await ambiguous.store.gateways.assignments.put({ gatewayId: "foreign", uid, slug, state: "serving",
      source: "migrate-user", epoch: sourceEpoch + 5, updatedByOperationId: "foreign", createdAt: now, updatedAt: now });
    await expect(ambiguous.request()).rejects.toThrow(DurableRebuildRollbackRefused);
  });
});
