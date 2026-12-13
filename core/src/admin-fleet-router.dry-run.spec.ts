import express from "express";
import request from "supertest";
import type { Router } from "express";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  FLEET,
  MANIFEST,
  SOURCE_SHA,
  VM_RUNTIME,
  gatewayRoot,
  harness,
  operation,
  placedUser,
  restoreRecoveryFleet,
  release,
  send,
  servingSharedGateway,
  sourceRecoveryFleet,
  type ChangingRequest,
  type Seed,
} from "@octogee/core-testing/admin-dry-run-app";
import { createDocumentFixtureStore, FIXTURE_SIZING_PROFILES } from "@octogee/core-testing/journal-store";
import { GLM_OPERATIONS_COLLECTION } from "@octogee/shared/types/glm";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { addAdminFleetRoutes } from "./admin-fleet-router.js";
import { continuousPlacementMigrationOperationId } from "./placement-migrations.js";
import { PARKED_OPERATION_WAITING_ON } from "./operation-stall-park.js";
import { noUserAccounts } from "./user-account.js";

const compensatedScope = { uid: "uid-retry", builderSlug: "retry", fromGatewayId: "shared-a",
  toGatewayId: "shared-b", sourceAssignmentEpoch: 1 };
const compensatedId = continuousPlacementMigrationOperationId(compensatedScope);
const sharedRetryPath = `/operations/${compensatedId}/retry-shared-rebuild`;
const sharedRetargetPath = `/operations/${compensatedId}/retarget-shared-rebuild`;

function parkedSharedRetargetFleet(): Seed {
  const { uid, builderSlug, fromGatewayId, toGatewayId: oldTarget, sourceAssignmentEpoch } = compensatedScope;
  const newTarget = "shared-c";
  const now = Date.now();
  const source = servingSharedGateway(fromGatewayId);
  const broken = servingSharedGateway(oldTarget);
  const fresh = servingSharedGateway(newTarget);
  const artifact = (digest: string, sha: string) => ({ imageRepository: "registry.example/gateway",
    imageTag: `abcdef0@sha256:${digest.repeat(64)}`, openclawSourceSha: sha.repeat(40) });
  const sourcePayload = artifact("a", "c"), oldPayload = artifact("b", "d"), newPayload = artifact("e", "f");
  const witness = (payload: ReturnType<typeof artifact>) => ({ release: 1, payloadHash: releasePayloadHash(payload),
    openclawSourceSha: payload.openclawSourceSha });
  const observed = (pod: string, sha: string, mountedCustomers: string[]) => ({
    runtime: "cluster", openclawHealthyBuild: sha, kubernetes: { status: "ready", totalPods: 1,
      readyPods: 1, observedAt: now - 50, pods: [{ uid: pod, name: pod }] },
    heartbeat: { status: "ready", lastHeartbeatAt: now - 50, mountedCustomers },
  });
  const exclusion = { podUid: "source-pod", excludedAgentIds: [`octogee-${builderSlug}-coach`] };
  const commit = "1".repeat(40);
  const savedAt = now - 200;
  const plannedSharedRestore = { targetPodUid: "old-target-pod", targetPodName: "old-target-pod" };
  const dispatch = {
    uid, slug: builderSlug, gatewayId: oldTarget, fromGatewayId, assignmentEpoch: sourceAssignmentEpoch + 1,
    operationId: compensatedId, claimStartedAt: now - 300, attemptId: `${compensatedId}-${now - 300}`,
    dispatchClaimStartedAt: now - 300, phase: "dispatched", dispatchedAt: now - 150,
    targetRelease: witness(oldPayload), expectedSystemConfigCommit: commit,
    workspaceCommits: { workspace: commit }, freshRuntimeStores: true,
    plannedSharedRestore, sharedSourceExclusion: exclusion, rebuildActivationScope: null,
  };
  const user = placedUser(uid, builderSlug, fromGatewayId);
  const migrationId = `mig-${compensatedId}`;
  return {
    ...FLEET, ...source, ...broken, ...fresh, ...user,
    [`users/${uid}`]: {
      ...user[`users/${uid}`],
      provisioning: {
        ...(user[`users/${uid}`].provisioning as Record<string, unknown>),
        openclaw: {
          ...((user[`users/${uid}`].provisioning as Record<string, Record<string, unknown>>).openclaw),
          migration: { state: "moving", operationId: compensatedId },
          restoreFence: dispatch,
        },
      },
    },
    [`users/${uid}/scheduleTransfers/${migrationId}`]: {
      migrationId, slug: builderSlug, sourceGatewayId: fromGatewayId, targetGatewayId: oldTarget,
      nativeExport: { agentIds: exclusion.excludedAgentIds, snapshot: { version: 1, operationId: migrationId, agentIds: exclusion.excludedAgentIds, jobs: [], scratch: [] } },
      records: [], skipped: [], snapshotAt: savedAt,
    },
    [`gateways/${fromGatewayId}/assignments/${uid}`]: {
      ...user[`gateways/${fromGatewayId}/assignments/${uid}`], state: "quiescing", updatedByOperationId: compensatedId, updatedAt: now - 250,
    },
    [`gateways/${oldTarget}/assignments/${uid}`]: {
      uid, slug: builderSlug, gatewayId: oldTarget, source: "migrate-user", state: "migrating",
      epoch: sourceAssignmentEpoch + 1, createdAt: now - 150, updatedAt: now - 150, updatedByOperationId: compensatedId,
    },
    ...release(fromGatewayId, 1, sourcePayload), ...release(oldTarget, 1, oldPayload), ...release(newTarget, 1, newPayload),
    [`glmGateways/${fromGatewayId}`]: { ...source[`glmGateways/${fromGatewayId}`], ...observed("source-pod", sourcePayload.openclawSourceSha, []) },
    [`glmGateways/${oldTarget}`]: { ...broken[`glmGateways/${oldTarget}`], ...observed("old-target-pod", oldPayload.openclawSourceSha, []) },
    [`glmGateways/${newTarget}`]: { ...fresh[`glmGateways/${newTarget}`], ...observed("new-target-pod", newPayload.openclawSourceSha, []) },
    ...operation(compensatedId, {
      kind: "migrate-user", status: "pending", origin: "automatic", createdBy: "glm-controller-placement-policy",
      inputUid: uid, gatewayId: oldTarget, createdAt: now - 400, startedAt: null, completedAt: null, steps: [], attempts: 3,
      waitingOn: PARKED_OPERATION_WAITING_ON,
      stallPark: {
        parkedAt: now - 50, reason: "repeated-failure", repeatedError: "restore failed", lastError: "restore failed",
        attempts: 3, consecutiveFailures: 3, stuckSince: now - 300, stalledSince: now - 100, queuedBehind: [], auditId: "audit-park",
      },
      restoreAttempt: dispatch,
      schedulerHandoff: { uid, slug: builderSlug, migrationId, fromGatewayId, toGatewayId: oldTarget, stageAfterCutover: true },
      sourceRuntimeRecovery: {
        kind: "durable-rebuild", sourceEpoch: sourceAssignmentEpoch, expectedSystemConfigCommit: commit,
        workspaceCommits: { workspace: commit }, flushStartedAt: now - 220, savedAt,
        targetPreflight: { configRevision: commit, skippedSettings: [], targetPodUid: "old-target-pod" },
        sharedSourceExclusionStarted: exclusion, sharedSourceExclusionConfirmed: exclusion,
      },
      input: {
        uid, userSlug: builderSlug, fromGatewayId, toGatewayId: oldTarget, source: "continuous-placement-policy",
        durableRebuild: true, expectedSourceEpoch: sourceAssignmentEpoch, sourcePodUid: "source-pod", sourcePodName: "source-pod",
        sourceRelease: witness(sourcePayload), targetRelease: witness(oldPayload), plannedSharedRestore,
      },
    }),
  };
}
function compensatedSharedFleet(): Seed {
  const { uid, builderSlug, fromGatewayId, toGatewayId, sourceAssignmentEpoch } = compensatedScope;
  const now = Date.now();
  const source = servingSharedGateway(fromGatewayId), target = servingSharedGateway(toGatewayId);
  const artifact = (digest: string, sha: string) => ({ imageRepository: "registry.example/gateway",
    imageTag: `abcdef0@sha256:${digest.repeat(64)}`, openclawSourceSha: sha.repeat(40) });
  const sourcePayload = artifact("a", "c"), targetPayload = artifact("b", "d");
  const witness = (payload: ReturnType<typeof artifact>) => ({ release: 1, payloadHash: releasePayloadHash(payload),
    openclawSourceSha: payload.openclawSourceSha });
  const observed = (pod: string, sha: string, mountedCustomers: string[]) => ({
    runtime: "cluster", openclawHealthyBuild: sha, kubernetes: { status: "ready", totalPods: 1,
      readyPods: 1, observedAt: now - 50, pods: [{ uid: pod, name: pod }] },
    heartbeat: { status: "ready", lastHeartbeatAt: now - 50, mountedCustomers },
  });
  const steps = [{ name: "resume-source-scheduler", status: "done", completedAt: now - 30 },
    { name: "resume-source-ingress", status: "done", completedAt: now - 20 }];
  const error = "automatic Shared rebuild restored its original source";
  const completedAt = now - 10, startedAt = now - 100;
  const user = placedUser(uid, builderSlug, fromGatewayId);
  const assignment = `gateways/${fromGatewayId}/assignments/${uid}`;
  return {
    ...FLEET, ...source, ...target, ...user,
    "config/orchestrator": { ...FLEET["config/orchestrator"], placementAutomationOwner: "client",
      placementAutomationYieldedAt: now - 200 },
    [assignment]: { ...user[assignment], updatedByOperationId: compensatedId, updatedAt: now - 15 },
    ...release(fromGatewayId, 1, sourcePayload), ...release(toGatewayId, 1, targetPayload),
    [`glmGateways/${fromGatewayId}`]: { ...source[`glmGateways/${fromGatewayId}`],
      ...observed("source-pod", sourcePayload.openclawSourceSha, [builderSlug]) },
    [`glmGateways/${toGatewayId}`]: { ...target[`glmGateways/${toGatewayId}`],
      ...observed("target-pod", targetPayload.openclawSourceSha, []) },
    ...operation(compensatedId, { kind: "migrate-user", status: "failed", origin: "automatic",
      createdBy: "glm-controller-placement-policy", inputUid: uid, gatewayId: toGatewayId, createdAt: now - 150,
      startedAt, completedAt, rolledBack: true, attempts: 1, error, steps,
      attemptHistory: [{ attempt: 1, startedAt, completedAt, classification: "terminal", steps, error }],
      sourceRuntimeRecovery: { sharedSourceRollback: "complete" },
      input: { uid, userSlug: builderSlug, fromGatewayId, toGatewayId, source: "continuous-placement-policy",
        durableRebuild: true, expectedSourceEpoch: sourceAssignmentEpoch, sourcePodUid: "source-pod", sourcePodName: "source-pod",
        sourceRelease: witness(sourcePayload), targetRelease: witness(targetPayload),
        plannedSharedRestore: { targetPodUid: "target-pod", targetPodName: "target-pod" },
      },
    }),
  };
}

function parkedReturnFleet(): Seed {
  return {
    ...FLEET,
    ...operation("parked-return", {
      kind: "migrate-user", status: "pending", origin: "automatic", createdBy: "fleet-controller", createdAt: 1,
      startedAt: null, completedAt: null, firstStartedAt: 10, steps: [], attempts: 3,
      input: { uid: "uid-ada", fromGatewayId: "iso-ada", toGatewayId: "shared-b" },
      waitingOn: PARKED_OPERATION_WAITING_ON,
      stallPark: {
        parkedAt: 100, reason: "repeated-failure", repeatedError: "status 503", lastError: "status 503",
        attempts: 3, consecutiveFailures: 3, stuckSince: 10, stalledSince: 20, queuedBehind: [], auditId: "audit-park",
      },
    }),
  };
}

function unisolatedUserFleet(): Seed {
  return {
    "config/orchestrator": { defaultGatewayId: "shared-a", sharedGatewayIds: ["shared-a"], sizingProfiles: FIXTURE_SIZING_PROFILES },
    ...servingSharedGateway("shared-a"),
    ...placedUser("uid-lin", "lin", "shared-a"),
  };
}

function parkedArchiveFleet(): Seed {
  const gatewayId = "iso-ada";
  const ownerUid = "uid-ada";
  const sharedGatewayId = "shared-a";
  const returnOperationId = "archive-fixture-return";
  const instanceName = "archive-fixture-vm";
  const zone = "us-central1-b";
  const homeSource = "projects/test/zones/us-central1-b/disks/archive-fixture-home";
  const migrationId = "archive-fixture-scheduler";
  return {
    ...FLEET,
    [`gateways/${gatewayId}`]: { ...FLEET[`gateways/${gatewayId}`], desiredStatus: "paused", liveRelease: 2, sizingProfile: "archive-fixture" },
    [`glmGateways/${gatewayId}`]: { docKind: "runtime", gatewayId, runtime: "gce-vm", lifecycle: "serving", release: 2,
      vmSpec: { desktop: "x11" }, vm: { instanceName, instanceId: "123", zone, status: "SUSPENDED" } },
    [`users/${ownerUid}`]: {
      username: "ada",
      provisioning: {
        projectStorage: { nativeBoot: true },
        homeDisk: { id: "124", source: homeSource, zone },
        pendingNativeSchedulerRetirement: { uid: ownerUid, slug: "ada", returnOperationId, migrationId,
          sourceGatewayId: gatewayId, sharedGatewayId, instanceName, instanceId: "123", zone, homeDiskId: "124",
          homeDiskSource: homeSource, cutoverCommittedAt: 5, completedAt: 10 },
        openclaw: { slug: "ada", gatewayId: sharedGatewayId, status: "complete", activationLease: {
          status: "parked", leaseId: "archive-fixture-lease", generation: 1, targetGatewayId: gatewayId, returnOperationId,
        } },
      },
    },
    ...operation(returnOperationId, {
      kind: "migrate-user", status: "succeeded", createdAt: 1, startedAt: 2, completedAt: 11, cutoverCommittedAt: 5,
      inputUid: ownerUid, input: { uid: ownerUid, fromGatewayId: gatewayId, toGatewayId: sharedGatewayId },
      schedulerHandoff: { uid: ownerUid, slug: "ada", migrationId, fromGatewayId: gatewayId, toGatewayId: sharedGatewayId },
      steps: [], output: { nativeSourcePark: { parked: "suspended" } },
    }),
  };
}

const heldNative = {
  operationId: "builder-return-iso-ada-g4",
  sourceGatewayId: "iso-ada",
  targetGatewayId: "shared-b",
  sourceEpoch: 7,
  schedulerMigrationId: "mig-builder-return-iso-ada-g4:scheduler:1:claim:100",
};

function heldNativeReturnFleet(): Seed {
  const { operationId, sourceGatewayId, targetGatewayId, sourceEpoch, schedulerMigrationId } = heldNative;
  const uid = "uid-ada", slug = "ada", leaseId = "held-lease";
  const failure = `migration forward recovery pending: status 503: /push-rsync-state/${sourceGatewayId}: 500 ${JSON.stringify({
    error: "push-rsync-state failed", message: `[migration-activation:${slug}] source has no applied fingerprint; converge it before migration`,
  })}`;
  const source = { ...FLEET[`gateways/${sourceGatewayId}`], gatewayId: sourceGatewayId, desiredRelease: 2, liveRelease: 2,
    desiredStatus: "running", gatewayClass: "isolated",
    ownerUid: uid, builderSlug: slug, allocation: { kind: "disposable-builder", claimedByUid: uid, leaseId, generation: 4 } };
  return {
    ...servingSharedGateway(targetGatewayId),
    [`gateways/${sourceGatewayId}`]: source,
    [`glmGateways/${sourceGatewayId}`]: { ...VM_RUNTIME[`glmGateways/${sourceGatewayId}`],
      vm: { instanceName: "fixture-owner", instanceId: "1234", zone: "us-central1-b", status: "RUNNING" } },
    [`gateways/${sourceGatewayId}/assignments/${uid}`]: { uid, slug, gatewayId: sourceGatewayId, epoch: sourceEpoch,
      state: "quiescing", source: "migrate-user", createdAt: 1, updatedAt: 100, updatedByOperationId: operationId },
    [`users/${uid}`]: { username: slug, provisioning: { openclaw: { slug, gatewayId: sourceGatewayId,
      migration: { phase: "transferring", state: "moving", operationId },
      activationLease: { leaseId, generation: 4, status: "returning", targetGatewayId: sourceGatewayId, returnOperationId: operationId },
    } } },
    ...operation(operationId, {
      kind: "migrate-user", origin: "automatic", createdBy: "glm-controller-placement-policy", inputUid: uid, gatewayId: targetGatewayId,
      status: "pending", startedAt: null, completedAt: null, attempts: 3,
      input: { uid, userSlug: slug, fromGatewayId: sourceGatewayId, toGatewayId: targetGatewayId, source: "builder-activation-lease" },
      schedulerHandoff: { uid, slug, fromGatewayId: sourceGatewayId, toGatewayId: targetGatewayId, migrationId: schedulerMigrationId,
        forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch } },
      schedulerHandoffReleased: false,
      attemptHistory: [{ attempt: 3, startedAt: 100, completedAt: 101, classification: "transient", error: failure, steps: [
        { name: "keys-sync-state", status: "done" }, { name: "transfer-agent-store", status: "failed" },
      ] }],
    }),
  };
}

const sharedDrainPeer = "shared-c";

function heldNativeDrainFleet(): Seed {
  const old = heldNative.targetGatewayId;
  const fleet = { ...heldNativeReturnFleet(), ...servingSharedGateway(sharedDrainPeer), ...placedUser("uid-terry", "terry", old) };
  const observedAt = Date.now();
  for (const [gatewayId, uid, mountedCustomers] of [[old, "old-pod", ["terry"]], [sharedDrainPeer, "peer-pod", []]] as const) {
    const runtime = fleet[`glmGateways/${gatewayId}`]!;
    fleet[`glmGateways/${gatewayId}`] = { ...runtime,
      heartbeat: { ...runtime.heartbeat as object, mountedCustomers },
      kubernetes: { status: "ready", totalPods: 1, readyPods: 1, observedAt, pods: [{ name: uid, uid }] } };
  }
  fleet["glmControllerState/sharedPoolScaler"] = { schemaVersion: 1, actionSequence: 1, lastActionAt: 1,
    replacements: [{ sourceGatewayId: old, targetGatewayId: sharedDrainPeer, updatedAt: 1 }] };
  return fleet;
}

afterEach(() => vi.unstubAllEnvs());

describe("a dry run of a changing request", () => {
  it("plans a gateway restart with the state the journal would record", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await send(h.app, { method: "post", path: "/gateways/shared-b/restart" }, true).expect(200);

    expect(res.body).toEqual({
      dryRun: true,
      plans: [{
        what: "restart gateway",
        why: "Admin fleet request",
        kind: "restart-gateway",
        target: { gatewayId: "shared-b" },
        preActionStatus: { desiredStatus: "running", desiredRelease: 1 },
        mutation: { kind: "restart-gateway", gatewayId: "shared-b" },
        forced: false,
      }],
    });
    expect(h.snapshot()).toBe(before);
  });

  it("plans a deploy against the resolved build manifest", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await send(h.app, { method: "post", path: "/gateways/iso-ada/deploy", body: { sourceSha: SOURCE_SHA } }, true).expect(200);

    expect(res.body.plans).toEqual([expect.objectContaining({
      what: "deploy build to gateway",
      kind: "deploy-gateway-build",
      target: { gatewayId: "iso-ada" },
      preActionStatus: { desiredStatus: "running", desiredRelease: 2, latestRelease: 2 },
      mutation: { kind: "deploy-gateway-build", gatewayId: "iso-ada", sourceSha: SOURCE_SHA, manifestDigest: MANIFEST.manifestDigest },
      forced: false,
    })]);
    expect(h.snapshot()).toBe(before);
  });

  it("plans a retirement with the retention flags it was asked for", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await send(h.app, { method: "delete", path: "/gateways/idle?retainData=true" }, true).expect(200);

    expect(res.body.plans).toEqual([expect.objectContaining({
      what: "retire gateway",
      kind: "retire-gateway",
      target: { gatewayId: "idle" },
      preActionStatus: { desiredStatus: "running", desiredRelease: 1 },
      mutation: { kind: "retire-gateway", gatewayId: "idle", retainData: true },
    })]);
    expect(h.snapshot()).toBe(before);
  });

  it("plans a user migration from the user's current gateway", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await send(h.app, { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-b" } }, true).expect(200);

    expect(res.body.plans).toEqual([expect.objectContaining({
      what: "migrate user",
      target: { uid: "uid-ada", gatewayId: "shared-b" },
      preActionStatus: { gatewayId: "shared-a" },
      mutation: expect.objectContaining({ uid: "uid-ada", fromGatewayId: "shared-a", toGatewayId: "shared-b" }),
    })]);
    expect(h.snapshot()).toBe(before);
  });

  it("says why a VM gateway cannot be restarted", async () => {
    const h = harness({ ...FLEET, ...VM_RUNTIME });

    const res = await send(h.app, { method: "post", path: "/gateways/iso-ada/restart" }, true).expect(409);

    expect(res.body).toEqual({
      code: "gateway-restart-unsupported-runtime",
      error: "gateway restart works on a pod gateway only; iso-ada runs on a VM, which has no restart path",
      gatewayId: "iso-ada",
      runtime: "gce-vm",
    });
  });

  it("still restarts an isolated gateway that runs as a pod", async () => {
    const h = harness();

    const dry = await send(h.app, { method: "post", path: "/gateways/iso-ada/restart" }, true);
    const real = await send(h.app, { method: "post", path: "/gateways/iso-ada/restart" }, false);

    expect(dry.status).toBe(200);
    expect(real.status).toBe(202);
    expect(real.body).toMatchObject({ gatewayId: "iso-ada", operationId: expect.any(String) });
  });

  it("marks a forced request as forced", async () => {
    const h = harness();

    const res = await send(h.app, {
      method: "post",
      path: "/users/uid-ada/vm/replace",
      body: { force: true, acceptBootDataLoss: true },
    }, true).expect(200);

    expect(res.body.plans).toEqual([expect.objectContaining({ what: "replace VM", forced: true })]);
  });

  const busyGateway = operation("busy", { kind: "restart-gateway", status: "running", input: { gatewayId: "shared-b" } });
  const movingAda = operation("move-ada", {
    kind: "migrate-user", status: "pending", inputUid: "uid-ada", input: { uid: "uid-ada", toGatewayId: "shared-b" },
  });
  const sharedB = (overrides: Record<string, unknown>): Seed => ({
    "gateways/shared-b": gatewayRoot("shared-b", { liveRelease: 1, ...overrides }),
  });
  const claimedForRetirement = sharedB({
    retirementClaim: { operationId: "retire-1", version: 1, claimedAt: 1, phase: "claimed", liveRelease: 1, liveRuntimeIdentity: null, previousDesiredStatus: "running" },
  });
  const restartUnresolved = sharedB({ runtimeRestartFence: { attemptId: "restart-1" } });
  const parkSharedB: ChangingRequest = { method: "patch", path: "/gateways/shared-b", body: { desiredStatus: "paused" } };

  it.each<[string, number, ChangingRequest, Seed]>([
    ["restart of an unknown gateway", 404, { method: "post", path: "/gateways/nowhere/restart" }, FLEET],
    ["restart of a retired gateway", 409, { method: "post", path: "/gateways/gone/restart" }, FLEET],
    ["restart of a gateway that runs on a VM", 409, { method: "post", path: "/gateways/iso-ada/restart" }, { ...FLEET, ...VM_RUNTIME }],
    ["restart while an operation is in flight", 409, { method: "post", path: "/gateways/shared-b/restart" }, { ...FLEET, ...busyGateway }],
    ["deploy to an unknown gateway", 404, { method: "post", path: "/gateways/nowhere/deploy", body: { sourceSha: SOURCE_SHA } }, FLEET],
    ["deploy to a retired gateway", 409, { method: "post", path: "/gateways/gone/deploy", body: { sourceSha: SOURCE_SHA } }, FLEET],
    ["deploy to a shared gateway", 409, { method: "post", path: "/gateways/shared-b/deploy", body: { sourceSha: SOURCE_SHA } }, FLEET],
    [
      "shared gateway id the store would reject",
      400,
      { method: "post", path: "/gateways", body: { gatewayId: "fleet-live-teau", gatewayClass: "shared", sourceSha: SOURCE_SHA } },
      FLEET,
    ],
    ["retirement of an unknown gateway", 404, { method: "delete", path: "/gateways/nowhere" }, FLEET],
    ["retirement of a gateway with assigned users", 409, { method: "delete", path: "/gateways/shared-a" }, FLEET],
    ["migration to an unregistered gateway", 404, { method: "post", path: "/users/uid-ada/migrate", body: { to: "nowhere" } }, FLEET],
    ["migration to the user's current gateway", 409, { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-a" } }, FLEET],
    ["migration while another is in flight", 409, { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-b" } }, { ...FLEET, ...movingAda }],
    ["update of a gateway claimed for retirement", 409, parkSharedB, { ...FLEET, ...claimedForRetirement }],
    ["update of a gateway a user is moving to", 409, parkSharedB, { ...FLEET, ...movingAda }],
    ["update of a gateway whose restart outcome is unresolved", 409, parkSharedB, { ...FLEET, ...restartUnresolved }],
  ])("refuses a %s exactly as the real request does", async (_label, status, call, seed) => {
    const h = harness(seed);
    const before = h.snapshot();

    const dry = await send(h.app, call, true);
    expect(h.snapshot()).toBe(before);
    const real = await send(h.app, call, false);

    expect(dry.status).toBe(status);
    expect(real.status).toBe(status);
    expect(dry.body).toEqual(real.body);
  });

  it("leaves the Idempotency-Key unused for the real request", async () => {
    const h = harness();
    const restart = (target: string) => request(h.app).post(target).set("Idempotency-Key", "restart-once");

    const dry = await restart("/gateways/shared-b/restart?dryRun=true");
    const real = await restart("/gateways/shared-b/restart");
    const repeated = await restart("/gateways/shared-b/restart");

    expect([dry.status, real.status, repeated.status]).toEqual([200, 202, 409]);
  });

  it("refuses a marker that is neither true nor false instead of applying the change", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await request(h.app).post("/gateways/shared-b/restart?dryRun=yes").expect(400);

    expect(res.body.error).toBe("dryRun must be true or false");
    expect(h.snapshot()).toBe(before);
  });

  it("applies the change when the marker is false", async () => {
    const h = harness();
    const before = h.snapshot();

    const res = await request(h.app).post("/gateways/shared-b/restart?dryRun=false").expect(202);

    expect(res.body).toMatchObject({ gatewayId: "shared-b", operationId: expect.any(String) });
    expect(h.snapshot()).not.toBe(before);
  });

  it("advertises dry-run support on every response so a client can require it first", async () => {
    const h = harness();

    const read = await request(h.app).get("/operations").expect(200);
    const refused = await request(h.app).post("/gateways/nowhere/restart").expect(404);

    expect(read.headers["admin-api-capabilities"]).toBe("dry-run");
    expect(refused.headers["admin-api-capabilities"]).toBe("dry-run");
  });
});

const retryId = "builder-return-iso-ada-g1";
const retryPath = "/users/uid-ada/activation-lease/return/retry";

function returnRetryFleet(overrides: Record<string, unknown> = {}): Seed {
  return {
    ...FLEET,
    "gateways/iso-ada": {
      ...FLEET["gateways/iso-ada"], gatewayClass: "isolated", ownerUid: "uid-ada", builderSlug: "ada",
      allocation: { kind: "disposable-builder", claimedByUid: "uid-ada", schemaVersion: 1, leaseId: "lease", generation: 1 },
    },
    "users/uid-ada": { username: "ada", provisioning: { status: "complete", openclaw: {
      slug: "ada", gatewayId: "iso-ada", status: "complete",
      activationLease: { status: "returning", targetGatewayId: "iso-ada", leaseId: "lease", generation: 1, returnOperationId: retryId },
    } } },
    "gateways/iso-ada/assignments/uid-ada": {
      uid: "uid-ada", slug: "ada", gatewayId: "iso-ada", source: "onboarding", state: "serving", epoch: 7,
      createdAt: 1, updatedAt: 1, updatedByOperationId: null,
    },
    ...operation(retryId, {
      kind: "migrate-user", status: "failed", origin: "automatic", createdBy: "glm-controller-placement-policy",
      inputUid: "uid-ada", gatewayId: "shared-b", rolledBack: true, steps: [], error: "checkpoint failed",
      createdAt: 2, completedAt: 3, input: {
        uid: "uid-ada", userSlug: "ada", fromGatewayId: "iso-ada", toGatewayId: "shared-b", source: "builder-activation-lease",
      },
      ...overrides,
    }),
  };
}

describe("activation lease return retry", () => {
  const buildMismatch = "Live handoff requires the same verified OpenClaw build on source and target. Placement otherwise requires durable rebuild.";

  it("rearms the failed build preflight on a serving Builder without recovering the source", async () => {
    const h = harness(returnRetryFleet({ rolledBack: false, error: buildMismatch }));
    await request(h.app).post(retryPath + "?dryRun=true").send({ operationId: retryId }).expect(200);
    expect(h.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId)).not.toHaveProperty("retryRequestedAt");
    await request(h.app).post(retryPath).send({ operationId: retryId }).expect(202);
    expect(h.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId)).toMatchObject({
      status: "failed", error: buildMismatch, retryRequestedAt: expect.any(Number), retryRequestedBy: "operator",
    });
    expect(h.effects.requestNativeReturnSourceRecovery).not.toHaveBeenCalled();
  });

  it.each([
    { steps: [{ name: "quiesce-source", status: "done" }] },
    { schedulerHandoff: { migrationId: "held-migration" } },
    { cutoverCommittedAt: 3 },
    { cancellationRequestedAt: 3 },
    { sourceTransferExecution: { phase: "running" } },
    { error: "unrelated failure" },
  ])("does not treat %j as a failed build preflight", async overrides => {
    const h = harness(returnRetryFleet({ rolledBack: false, error: buildMismatch, ...overrides }));
    h.effects.requestNativeReturnSourceRecovery.mockResolvedValue(false);
    await request(h.app).post(retryPath).send({ operationId: retryId }).expect(409);
    expect(h.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId)).not.toHaveProperty("retryRequestedAt");
  });

  it("records only the authenticated retry request, preserving the original failure across idempotent replay", async () => {
    const h = harness(returnRetryFleet());
    const apply = () => request(h.app).post(retryPath).set("Idempotency-Key", "return-retry-test").send({ operationId: retryId });
    await apply().expect(202, { status: "return-retried", operationId: retryId });
    const stored = h.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId);
    expect(stored).toMatchObject({
      status: "failed", rolledBack: true, error: "checkpoint failed", completedAt: 3,
      retryRequestedAt: expect.any(Number), retryRequestedBy: "operator",
    });
    const after = h.snapshot();
    const duplicate = await apply().expect(409);
    expect(duplicate.body.auditId).toEqual(expect.any(String));
    expect(h.snapshot()).toBe(after);
    expect(h.effects.requestNativeReturnSourceRecovery).not.toHaveBeenCalled();
  });

  it.each([true, false])("defers native recovery to its owner only on apply (accepted=%s)", async admitted => {
    const h = harness(returnRetryFleet({ rolledBack: false, schedulerHandoff: { migrationId: "held-migration" } }));
    h.effects.requestNativeReturnSourceRecovery.mockResolvedValue(admitted);
    await request(h.app).post(retryPath + "?dryRun=true").send({ operationId: retryId }).expect(200);
    expect(h.effects.requestNativeReturnSourceRecovery).not.toHaveBeenCalled();
    await request(h.app).post(retryPath).send({ operationId: retryId }).expect(admitted ? 202 : 409);
    expect(h.effects.requestNativeReturnSourceRecovery).toHaveBeenCalledWith({
      uid: "uid-ada", operationId: retryId, requestedBy: "operator", requestedAt: expect.any(Number),
    });
    expect(h.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId)).not.toHaveProperty("retryRequestedAt");
  });

  it("rejects malformed or stale requests and concurrent migrations without changing the operation", async () => {
    const h = harness(returnRetryFleet());
    for (const body of [{}, { operationId: " " }, { operationId: retryId, requestedBy: "someone" }]) {
      await request(h.app).post(retryPath).send(body).expect(400);
    }
    await request(h.app).post("/users/missing/activation-lease/return/retry").send({ operationId: retryId }).expect(404);
    await request(h.app).post(retryPath + "?dryRun=true").send({ operationId: retryId + "0" }).expect(409);
    await request(h.app).post(retryPath).send({ operationId: retryId + "0" }).expect(409);
    expect(h.effects.requestNativeReturnSourceRecovery).not.toHaveBeenCalled();
    const busy = harness({
      ...returnRetryFleet(),
      ...operation("other", { kind: "migrate-user", status: "running", inputUid: "uid-ada", input: { uid: "uid-ada" } }),
    });
    await request(busy.app).post(retryPath).send({ operationId: retryId }).expect(409);
    expect(busy.effects.requestNativeReturnSourceRecovery).not.toHaveBeenCalled();
    for (const server of [h, busy]) {
      expect(server.records.get(GLM_OPERATIONS_COLLECTION + "/" + retryId)).not.toHaveProperty("retryRequestedAt");
    }
  });
});

describe("every changing route", () => {
  const routes: Record<string, ChangingRequest & { seed?: () => Seed }> = {
    "POST /rollouts": { method: "post", path: "/rollouts", body: { gatewayId: "shared-b", targetRelease: 2, imageTag: "abc1234" } },
    "POST /gateways": {
      method: "post",
      path: "/gateways",
      body: { gatewayId: "shared-c", sourceSha: SOURCE_SHA, gatewayClass: "shared" },
    },
    "PATCH /gateways/:id": { method: "patch", path: "/gateways/shared-b", body: { desiredStatus: "paused" } },
    "DELETE /gateways/:id": { method: "delete", path: "/gateways/idle" },
    "POST /gateways/:id/restart": { method: "post", path: "/gateways/shared-b/restart" },
    "POST /gateways/:id/deploy": { method: "post", path: "/gateways/iso-ada/deploy", body: { sourceSha: SOURCE_SHA } },
    "POST /gateways/:id/releases/:n/rollback": { method: "post", path: "/gateways/iso-ada/releases/1/rollback", body: {} },
    "POST /gateways/:id/recover-source": {
      method: "post", path: "/gateways/shared-0/recover-source", body: { sourceSha: SOURCE_SHA }, seed: sourceRecoveryFleet,
    },
    "POST /gateways/:id/recover-restore": {
      method: "post",
      path: "/gateways/shared-0/recover-restore",
      body: { sourceSha: SOURCE_SHA, operationId: "return-1", reauthorizeAttemptId: "retained-1" },
      seed: restoreRecoveryFleet,
    },
    "POST /gateways/:id/vm/replace": { method: "post", path: "/gateways/iso-ada/vm/replace", body: {} },
    "POST /users": { method: "post", path: "/users", body: { name: "lin", email: "lin@example.com" } },
    "POST /users/:uid/activation-lease/return/retry": {
      method: "post", path: retryPath, body: { operationId: retryId }, seed: returnRetryFleet,
    },
    "POST /users/:uid/activation-lease/return": {
      method: "post", path: "/users/uid-ada/activation-lease/return", body: { leaseId: "lease", generation: 1 },
      seed: () => ({
        ...FLEET,
        "gateways/iso-ada": {
          ...FLEET["gateways/iso-ada"], gatewayClass: "isolated", ownerUid: "uid-ada", builderSlug: "ada",
          allocation: { kind: "disposable-builder", claimedByUid: "uid-ada", schemaVersion: 1, leaseId: "lease", generation: 1 },
        },
        "users/uid-ada": { username: "ada", provisioning: { status: "complete", openclaw: {
          slug: "ada", gatewayId: "iso-ada", status: "complete",
          activationLease: { status: "active", targetGatewayId: "iso-ada", leaseId: "lease", generation: 1 },
        } } },
        "gateways/iso-ada/assignments/uid-ada": {
          uid: "uid-ada", slug: "ada", gatewayId: "iso-ada", source: "onboarding", state: "serving", epoch: 7,
          createdAt: 1, updatedAt: 1, updatedByOperationId: null,
        },
      }),
    },
    "POST /users/:uid/one-time-passwords": { method: "post", path: "/users/uid-ada/one-time-passwords" },
    "POST /users/:uid/delete": { method: "post", path: "/users/uid-ada/delete", body: { eraseNow: false } },
    "POST /users/:uid/first-placement": {
      method: "post", path: "/users/uid-bo/first-placement",
      body: { gatewayId: "shared-b", slug: "bo", expectedTargetUsersAtMost: 0 },
    },
    "POST /users/:uid/assign": {
      method: "post", path: "/users/uid-bo/assign", body: { gatewayId: "shared-b" },
      seed: () => ({ ...FLEET, "users/uid-bo": { username: "bo", onboardingStep: "complete", provisioning: { status: "complete", openclaw: { slug: "bo" } } } }),
    },
    "POST /users/:uid/isolated-gateway": {
      method: "post", path: "/users/uid-lin/isolated-gateway", body: { sizingProfile: "hobby" }, seed: unisolatedUserFleet,
    },
    "POST /users/:uid/migrate": { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-b" } },
    "POST /users/:uid/unassign": { method: "post", path: "/users/uid-ada/unassign" },
    "PATCH /users/:uid/placement": { method: "patch", path: "/users/uid-ada/placement", body: { managedBy: "operator", gatewayId: null } },
    "POST /users/:uid/vm/archive": { method: "post", path: "/users/uid-ada/vm/archive", seed: parkedArchiveFleet },
    "POST /users/:uid/vm/replace": { method: "post", path: "/users/uid-ada/vm/replace", body: {} },
    "POST /shared-gateways": {
      method: "post",
      path: "/shared-gateways",
      body: { gatewayId: "shared-cccccccccccc", reason: "scale-out", automationState: { expectedSequence: null, replacements: [] } },
    },
    "POST /shared-gateways/:id/desired-status": {
      method: "post",
      path: "/shared-gateways/shared-b/desired-status",
      body: { decision: "begin-drain", expectedUpdatedAt: 1, automationState: { expectedSequence: null, replacements: [] } },
    },
    "POST /shared-gateways/:id/retire": {
      method: "post",
      path: "/shared-gateways/shared-b/retire",
      body: { expectedAutomationSequence: null, expectedUpdatedAt: 1 },
    },
    "POST /shared-gateways/replacements/:sourceGatewayId/finish": {
      method: "post",
      path: "/shared-gateways/replacements/shared-a/finish",
      body: { departedGatewayId: "shared-a", expectedAutomationSequence: 1 },
    },
    "POST /shared-gateways/:id/add-operations/:operationId/complete": {
      method: "post",
      path: "/shared-gateways/shared-b/add-operations/op-1/complete",
    },
    "POST /operations/:id/maintain-held-shared/:action": {
      method: "post", path: `/operations/${heldNative.operationId}/maintain-held-shared/acquire`, seed: heldNativeReturnFleet,
      body: { sourceGatewayId: heldNative.sourceGatewayId, targetGatewayId: heldNative.targetGatewayId,
        sourceEpoch: heldNative.sourceEpoch, schedulerMigrationId: heldNative.schedulerMigrationId, attemptId: "00000000-0000-4000-8000-000000000004" },
    },
    "POST /operations/:id/held-native-offline/:phase": {
      method: "post", path: `/operations/${heldNative.operationId}/held-native-offline/reserve`, seed: heldNativeReturnFleet,
      body: { sourceGatewayId: heldNative.sourceGatewayId, targetGatewayId: heldNative.targetGatewayId,
        sourceEpoch: heldNative.sourceEpoch, schedulerMigrationId: heldNative.schedulerMigrationId },
    },
    "POST /operations/:id/reconcile-held-native-source": {
      method: "post", path: `/operations/${heldNative.operationId}/reconcile-held-native-source`, seed: heldNativeReturnFleet,
      body: { sourceGatewayId: heldNative.sourceGatewayId, targetGatewayId: heldNative.targetGatewayId,
        sourceEpoch: heldNative.sourceEpoch, schedulerMigrationId: heldNative.schedulerMigrationId },
    },
    "POST /operations/:id/hold-native-return-for-shared-drain": {
      method: "post", path: `/operations/${heldNative.operationId}/hold-native-return-for-shared-drain`, seed: heldNativeDrainFleet,
      body: { sourceGatewayId: heldNative.sourceGatewayId, targetGatewayId: heldNative.targetGatewayId,
        sourceEpoch: heldNative.sourceEpoch, schedulerMigrationId: heldNative.schedulerMigrationId,
        replacementGatewayId: sharedDrainPeer, oldPodUid: "old-pod", replacementPodUid: "peer-pod", ownerCount: 1 },
    },
    "POST /operations/:id/retry-shared-rebuild": { method: "post", path: sharedRetryPath,
      body: { reason: "verified rollback" }, seed: compensatedSharedFleet },
    "POST /operations/:id/retarget-shared-rebuild": { method: "post", path: sharedRetargetPath,
      body: { toGatewayId: "shared-c", reason: "broken target build" }, seed: parkedSharedRetargetFleet },
    "POST /operations/:id/rollback-durable-rebuild": {
      method: "post", path: `/operations/rebuild-${"a".repeat(64)}/rollback-durable-rebuild`,
      body: { reason: "recover the original disposable Builder", plan: {
        operationId: `rebuild-${"a".repeat(64)}`, uid: "uid-ada", sourceGatewayId: "iso-ada",
        targetGatewayId: "iso-ada-replacement", sourceAssignmentEpoch: 1, targetAssignmentEpoch: 2, parkedAt: 10,
      } },
    },
    "POST /operations/:id/resume-parked": {
      method: "post", path: "/operations/parked-return/resume-parked", body: { reason: "restarted the target gateway" },
      seed: parkedReturnFleet,
    },
    "POST /placement-automation/owner": { method: "post", path: "/placement-automation/owner", body: { owner: "client" } },
  };

  function changingRoutes(router: Router): string[] {
    return router.stack.flatMap((layer) => {
      const route = layer.route as { path: string; methods: Record<string, boolean> } | undefined;
      const mounted = (layer.handle as { stack?: Router["stack"] }).stack;
      if (!route) return mounted ? changingRoutes({ stack: mounted } as Router) : [];
      return Object.keys(route.methods)
        .filter((method) => method !== "get")
        .map((method) => `${method.toUpperCase()} ${route.path}`);
    });
  }

  it("is listed here, so a new changing route cannot skip the dry run", () => {
    expect(changingRoutes(harness().router).sort()).toEqual(Object.keys(routes).sort());
  });

  it("has no lease creation route and no idle setting: those are the product's to mount", async () => {
    const h = harness();

    expect((await request(h.app).get("/platform-runtime-config")).status).toBe(404);
    expect((await request(h.app).post("/users/uid-ada/activation-lease")).status).toBe(404);
    expect((await request(h.app).patch("/platform-runtime-config").send({ disposableGatewayIdleMs: 60_000 })).status).toBe(404);
  });

  it("has no shared gateway autoscaling setting and no bulk move: those are the product's to mount", async () => {
    const h = harness();

    expect((await request(h.app).patch("/placement/autoscaling").send({ enabled: true, usersPerGateway: 40 })).status).toBe(404);
    expect((await request(h.app).post("/gateway-migrations/bulk").send({ userIds: ["uid-ada"], toGatewayId: "shared-b" })).status).toBe(404);
  });

  it.each(Object.entries(routes))("%s answers a dry run with a plan and writes nothing", async (_route, call) => {
    vi.stubEnv("GATEWAY_SERVICE_ACCOUNT", "gateway@example.iam.gserviceaccount.com");
    if (_route === "POST /users/:uid/vm/archive") vi.stubEnv("GATEWAY_TEST_HOME_ARCHIVE_GRANT", "uid-ada:archive-fixture");
    const h = harness(call.seed?.() ?? FLEET);
    const before = h.snapshot();

    const res = await send(h.app, call, true);

    expect(res.body).toMatchObject({ dryRun: true, plans: [{ what: expect.any(String), forced: false }] });
    expect(res.status).toBe(200);
    expect(h.snapshot()).toBe(before);
    for (const effect of Object.values(h.effects)) expect(effect).not.toHaveBeenCalled();
  });

  it("creates only the audited retry child and repeats the same result with the same idempotency key", async () => {
    const h = harness(compensatedSharedFleet());
    const apply = () => request(h.app).post(sharedRetryPath).set("Idempotency-Key", "explicit-shared-retry")
      .send({ reason: "repaired source config" }).expect(202);
    const first = await apply();
    expect(first.body).toMatchObject({ operationId: compensatedId, retryOperationId: expect.any(String) });
    const after = h.snapshot();
    await expect(apply().then(result => result.body)).resolves.toEqual(first.body);
    expect(h.snapshot()).toEqual(after);
  });

  it("validates retarget-shared-rebuild inputs strictly and applies atomically when approved", async () => {
    const h = harness(parkedSharedRetargetFleet());
    const before = h.snapshot();
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "iso-ada", reason: "wrong class" }).expect(400);
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "shared-c", reason: "" }).expect(400);
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "shared-c", reason: "x".repeat(501) }).expect(400);
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "shared-c", reason: "ok", extra: true }).expect(400);
    await request(h.app).post(`/operations/placement-${"0".repeat(32)}/retarget-shared-rebuild`)
      .send({ toGatewayId: "shared-c", reason: "missing op" }).expect(404);
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "shared-b", reason: "same old target" }).expect(409);
    expect(h.snapshot()).toBe(before);

    const dry = await request(h.app).post(`${sharedRetargetPath}?dryRun=true`)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(200);
    expect(dry.body).toMatchObject({
      dryRun: true,
      plans: [{ kind: "retarget-shared-rebuild", target: { operationId: compensatedId, toGatewayId: "shared-c", oldTargetGatewayId: "shared-b" } }],
    });
    expect(h.snapshot()).toBe(before);

    const applied = await request(h.app).post(sharedRetargetPath)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(202);
    expect(applied.body).toMatchObject({
      operationId: compensatedId, oldTargetGatewayId: "shared-b", toGatewayId: "shared-c",
      auditId: expect.any(String), park: { resumedBy: "operator", resumeReason: "broken target build" },
    });
    expect(h.snapshot()).not.toBe(before);
    // Second call fails cleanly with 409 because operation is no longer parked.
    await request(h.app).post(sharedRetargetPath).send({ toGatewayId: "shared-c", reason: "repeat" }).expect(409);
  });

  it("plans uncommitted fresh store cleanup on dry-run, runs cleanup on apply for reserved and pre-cutover bound stores, and refuses invalid bound receipts", async () => {
    const { uid, builderSlug, fromGatewayId, toGatewayId: oldTarget, sourceAssignmentEpoch } = compensatedScope;
    const sourceAnchorDoc = {
      agentId: `octogee-${builderSlug}-coach`,
      storeId: "11111111-2222-4333-8444-555555555555",
      schema: "octogee_agent_source1111111111",
      gatewayId: fromGatewayId,
      assignmentEpoch: sourceAssignmentEpoch,
      recordedAt: Date.now() - 500,
    };
    const sourceAnchor = { kind: "agent" as const, ...sourceAnchorDoc, generation: null };
    const buildSeed = (receipt: Record<string, unknown>): Seed => {
      const seed = parkedSharedRetargetFleet();
      const opKey = `glmOperations/${compensatedId}`;
      const opDoc = seed[opKey] as Record<string, unknown>;
      return {
        ...seed,
        [`users/${uid}/agentStores/${sourceAnchor.agentId}`]: sourceAnchorDoc,
        [opKey]: {
          ...opDoc,
          restoreAttempt: {
            ...(opDoc.restoreAttempt as Record<string, unknown>),
            freshRuntimeStoreReceipt: receipt,
          },
        },
      };
    };

    const reservedAt = Date.now() - 80;
    const uncommittedSeed = buildSeed({
      podUid: "old-target-pod",
      roster: [sourceAnchor.agentId],
      sourceAnchors: [sourceAnchor],
      reservedAt,
    });

    // Without cleanup capability configured: dry-run plans cleanly, apply fails closed with 503.
    const unconfigured = harness(uncommittedSeed);
    const beforeUnconfigured = unconfigured.snapshot();
    const dryUnconfigured = await request(unconfigured.app).post(`${sharedRetargetPath}?dryRun=true`)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(200);
    expect(dryUnconfigured.body).toMatchObject({
      dryRun: true,
      plans: [{
        kind: "retarget-shared-rebuild",
        target: {
          operationId: compensatedId,
          oldTargetGatewayId: oldTarget,
          toGatewayId: "shared-c",
          uncommittedFreshStoreCleanup: {
            oldTargetGatewayId: oldTarget,
            oldTargetPodUid: "old-target-pod",
            reservedAt,
            agentStoreShardId: "agent_store_01",
            sourceSchemas: [sourceAnchor.schema],
          },
        },
      }],
    });
    expect(unconfigured.snapshot()).toBe(beforeUnconfigured);
    await request(unconfigured.app).post(sharedRetargetPath)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(503);
    expect(unconfigured.snapshot()).toBe(beforeUnconfigured);

    // With cleanup capability configured: dry-run never invokes cleanup, apply runs cleanup + assertCurrent and commits.
    const store = createDocumentFixtureStore(new Map(Object.entries(structuredClone(uncommittedSeed))));
    const cleanup = vi.fn(async (scope: { assertCurrent: () => Promise<void> }) => {
      await scope.assertCurrent();
      return { droppedSchemas: ["octogee_agent_staged2222222222"], revokedSourceSchemas: [sourceAnchor.schema] };
    });
    const app = express();
    app.use(express.json());
    app.use((req, _res, next) => { (req as { uid?: string }).uid = "operator"; next(); });
    addAdminFleetRoutes(app, {
      accounts: noUserAccounts,
      store,
      logger: { info: vi.fn(), warn: vi.fn() },
      provisionGatewayAuthSecret: vi.fn(),
      listGatewayBuilds: vi.fn(),
      suspendAuthUser: vi.fn(),
      revokeConnectorGrantsForUser: vi.fn(),
      cleanupUncommittedSharedRebuildStores: cleanup,
    });

    await request(app).post(`${sharedRetargetPath}?dryRun=true`)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(200);
    expect(cleanup).not.toHaveBeenCalled();

    const applied = await request(app).post(sharedRetargetPath)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(202);
    expect(cleanup).toHaveBeenCalledTimes(1);
    expect(cleanup).toHaveBeenCalledWith(expect.objectContaining({
      uid,
      slug: builderSlug,
      oldTargetGatewayId: oldTarget,
      agentStoreShardId: "agent_store_01",
      sourceSchemas: [sourceAnchor.schema],
    }));
    expect(applied.body).toMatchObject({
      operationId: compensatedId,
      oldTargetGatewayId: oldTarget,
      toGatewayId: "shared-c",
      uncommittedFreshStoreCleanupResult: {
        droppedSchemas: ["octogee_agent_staged2222222222"],
        revokedSourceSchemas: [sourceAnchor.schema],
      },
    });
    expect((await store.journal.operations.get(compensatedId))?.restoreAttempt).toBeUndefined();

    // Pre-cutover bound receipt (anchors/boundAt present with valid sourceAnchors and pre-cutover custody)
    // plans cleanly on dry-run, requires source schema presence on cleanup, and restores source agentStores on apply.
    const boundAt = reservedAt + 5;
    const boundAnchor = {
      agentId: sourceAnchor.agentId,
      storeId: "22222222-3333-4444-8555-666666666666",
      schema: "octogee_agent_bound",
    };
    const boundSeedBase = buildSeed({
      podUid: "old-target-pod",
      roster: [sourceAnchor.agentId],
      sourceAnchors: [sourceAnchor],
      reservedAt,
      boundAt,
      anchors: [boundAnchor],
      auxiliary: [],
      state: null,
    });
    const boundSeed: Seed = {
      ...boundSeedBase,
      [`users/${uid}/agentStores/${sourceAnchor.agentId}`]: {
        ...boundAnchor,
        gatewayId: oldTarget,
        assignmentEpoch: sourceAssignmentEpoch + 1,
        recordedAt: boundAt,
      },
    };
    const boundStore = createDocumentFixtureStore(new Map(Object.entries(structuredClone(boundSeed))));
    const boundCleanup = vi.fn(async (scope: { assertCurrent: () => Promise<void> }) => {
      await scope.assertCurrent();
      return { droppedSchemas: [boundAnchor.schema], revokedSourceSchemas: [sourceAnchor.schema] };
    });
    const boundApp = express();
    boundApp.use(express.json());
    boundApp.use((req, _res, next) => { (req as { uid?: string }).uid = "operator"; next(); });
    addAdminFleetRoutes(boundApp, {
      accounts: noUserAccounts,
      store: boundStore,
      logger: { info: vi.fn(), warn: vi.fn() },
      provisionGatewayAuthSecret: vi.fn(),
      listGatewayBuilds: vi.fn(),
      suspendAuthUser: vi.fn(),
      revokeConnectorGrantsForUser: vi.fn(),
      cleanupUncommittedSharedRebuildStores: boundCleanup,
    });
    const boundDry = await request(boundApp).post(`${sharedRetargetPath}?dryRun=true`)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(200);
    expect(boundDry.body).toMatchObject({
      dryRun: true,
      plans: [{
        kind: "retarget-shared-rebuild",
        target: {
          uncommittedFreshStoreCleanup: {
            oldTargetGatewayId: oldTarget,
            oldTargetPodUid: "old-target-pod",
            reservedAt,
            boundAt,
            agentStoreShardId: "agent_store_01",
            sourceSchemas: [sourceAnchor.schema],
            boundTargetSchemas: [boundAnchor.schema],
          },
        },
      }],
    });
    expect(boundCleanup).not.toHaveBeenCalled();

    const boundApplied = await request(boundApp).post(sharedRetargetPath)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(202);
    expect(boundCleanup).toHaveBeenCalledWith(expect.objectContaining({
      uid,
      slug: builderSlug,
      oldTargetGatewayId: oldTarget,
      sourceSchemas: [sourceAnchor.schema],
      requireSourceSchemasPresent: true,
    }));
    expect(boundApplied.body).toMatchObject({
      operationId: compensatedId,
      toGatewayId: "shared-c",
      uncommittedFreshStoreCleanupResult: {
        droppedSchemas: [boundAnchor.schema],
        revokedSourceSchemas: [sourceAnchor.schema],
      },
    });
    expect((await boundStore.users.agentStores.list(uid)).map(({ revision: _rev, ...row }) => row))
      .toEqual([sourceAnchor]);

    // Malformed/unsupported bound receipt (e.g. non-null gateway state) is still refused on dry-run and apply.
    const invalidBoundSeed = buildSeed({
      podUid: "old-target-pod",
      roster: [sourceAnchor.agentId],
      sourceAnchors: [sourceAnchor],
      reservedAt,
      boundAt,
      anchors: [boundAnchor],
      state: { storeId: "33333333-4444-4555-8666-777777777777", schema: "octogee_state_bound" },
    });
    const invalidBoundHarness = harness(invalidBoundSeed);
    await request(invalidBoundHarness.app).post(`${sharedRetargetPath}?dryRun=true`)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(409);
    await request(invalidBoundHarness.app).post(sharedRetargetPath)
      .send({ toGatewayId: "shared-c", reason: "broken target build" }).expect(409);
  });

  it("refuses unconfigured Shared maintenance and rejects caller-supplied observations", async () => {
    const h = harness(heldNativeReturnFleet());
    const path = `/operations/${heldNative.operationId}/maintain-held-shared/apply`;
    const scope = { gatewayId: heldNative.targetGatewayId, attemptId: "00000000-0000-4000-8000-000000000004" };
    const before = h.snapshot();
    await request(h.app).post(path).send(scope).expect(503);
    await request(h.app).post(path).send({ ...scope, exclusiveReady: true }).expect(400);
    expect(h.snapshot()).toBe(before);
  });

  it("refuses a dry run of a changing route that does not plan, instead of letting it apply", async () => {
    const h = harness();
    const applied = vi.fn();
    h.router.post("/later-changing-route", (_req, res) => {
      applied();
      res.status(202).json({ applied: true });
    });

    const res = await request(h.app).post("/later-changing-route?dryRun=true").expect(400);

    expect(res.body.error).toBe("this route does not answer dry runs");
    expect(applied).not.toHaveBeenCalled();
    await request(h.app).post("/later-changing-route").expect(202);
  });
});
