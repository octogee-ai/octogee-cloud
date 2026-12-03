import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { describe, expect, it } from "vitest";
import {
  reserveDurableRebuild, durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableScheduleApprovalHash, durableWorkspaceApprovalHash, readDurableRebuildProgress,
  readDurableRebuildRequest, saveDurableRebuild, setDurableRebuildSourceAdmission,
} from "./durable-user-rebuild.js";
import { acknowledgeUserRestore, readUserRestoreAuthoritySnapshot } from "./fleet-state.js";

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
    expect(result).toMatchObject({ targetEpoch: sourceEpoch + 1, restorePending: true, expectedSystemConfigCommit: configRevision });
    expect(await h.store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: sourceEpoch });
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating", epoch: sourceEpoch + 1, updatedByOperationId: operationId });
    expect((await h.store.users.records.get(uid))?.gateway?.gatewayId).toBe(fromGatewayId);
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
    expect(await readUserRestoreAuthoritySnapshot({ store: h.store }, { uid, slug, gatewayId: toGatewayId })).toMatchObject({
      assignmentEpoch: sourceEpoch + 1, freshRuntimeStores: true, expectedSystemConfigCommit: configRevision,
    });
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 2)).resolves.toEqual(result);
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
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBeUndefined();
    await h.store.journal.operations.patch(operationId, { restoreAttempt: {
      ...intent, freshRuntimeStoreReceipt: { boundAt: now + 2, anchors: [{ storeId: "fresh" }] },
    } });
    await acknowledgeUserRestore({ store: h.store, now: () => new Date(now + 3) }, ack);
    const user = await h.store.users.records.get(uid);
    expect(user?.home.homeDisk).toEqual(candidateHome);
    expect(user?.home.homeMigration).toBeUndefined();
    expect(user?.activationLease).toMatchObject({ status: "active", targetGatewayId: toGatewayId });
    expect(durableRebuildAllowsSourceHome(user!, toGatewayId)).toBe(true);
    expect(user?.gateway?.gatewayId).toBe(toGatewayId);
    expect(await h.store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch + 1 });
    expect((await h.store.journal.operations.get(operationId))?.cutoverCommittedAt).toBe(now + 3);
    expect(user?.fences.restoreFence).toBeUndefined();
    expect((await h.store.fleetRegistry.get(toGatewayId))?.vmHome?.durableRebuildCandidate).toMatchObject({ phase: "promoted" });
    expect((await h.store.fleetRegistry.get(fromGatewayId))?.vmHome?.durableRebuildRetiredHome).toMatchObject({ home: sourceHome });
    await expect(reserveDurableRebuild(h.store, h.input, writers.source, now + 4)).resolves.toMatchObject({ restorePending: false });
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
