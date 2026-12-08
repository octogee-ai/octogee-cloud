import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { continuousPlacementMigrationOperationId } from "@octogee/core/placement-migrations";
import type { OperationRecord } from "@octogee/core/platform-state";
import { sharedDeparturesYieldingToRecoveredRollout, verifiedIncomingSharedMoveCanYield } from "./owner-activation-queue.js";

const source = "shared-old";
const shared = "shared-live";
const target = "builder-owner";
const activationId = "builder-activate-builder-owner-g2";
const actor = "glm-controller-placement-policy";
const sourceFailure = "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support";
const targetFailure = "automatic Shared durable rebuild pending: status 503: Target native durable rebuild preflight returned HTTP 400";
const home = { projectId: "test", zone: "us-central1-a", name: "old-home", id: "458",
  source: "projects/test/zones/us-central1-a/disks/old-home", sizeGb: 20, diskType: "pd-balanced" };
const pendingRetirement = { uid: "bob", slug: "bob", returnOperationId: "builder-return-old-g1", migrationId: "mig-old",
  sourceGatewayId: "builder-old", sharedGatewayId: source, instanceName: "old", instanceId: "133", zone: home.zone,
  homeDiskId: home.id, homeDiskSource: home.source, completedAt: 4, cutoverCommittedAt: 3 };

function placementOperation(id: string, uid: string, fromGatewayId: string, toGatewayId: string, kind: string): OperationRecord {
  return {
    id, kind: "migrate-user", status: "pending", origin: "automatic", createdBy: actor, createdAt: 1,
    startedAt: null, completedAt: null, steps: [], inputUid: uid, gatewayId: toGatewayId,
    input: { uid, userSlug: uid, fromGatewayId, toGatewayId, source: kind },
  };
}

function fixture(overrides: { leaseOperation?: string; anotherAssignment?: boolean; movingFence?: boolean; schedulerRetirement?: "dormant" | "active" | "wrong-home";
  leaseSource?: string; leaseEpoch?: number; allocationOwner?: string; falseSharedOwner?: boolean; taskOwner?: string; recovered?: boolean; detachedReturn?: "completed" | "missing" | "mismatch" } = {}) {
  const root = (gatewayId: string, gatewayClass: "isolated" | "shared") =>
    ({ gatewayId, gatewayClass, desiredRelease: 1, liveRelease: 1, latestRelease: 1, desiredStatus: "running",
      ownerUid: null, builderSlug: null, allocation: null });
  const assigned = (uid: string, gatewayId: string) => ({ uid, slug: uid, gatewayId, source: "migrate-user", state: "serving",
    epoch: 8, createdAt: 1, updatedAt: 1, updatedByOperationId: null });
  const previousShared = "shared-previous";
  const detached = overrides.detachedReturn;
  const store = createDocumentFixtureStore({
    ...(detached && detached !== "missing" ? {
      [`glmOperations/${pendingRetirement.returnOperationId}`]: {
        kind: "migrate-user", status: "succeeded", completedAt: 5, cutoverCommittedAt: 3,
        input: { uid: "bob", fromGatewayId: pendingRetirement.sourceGatewayId, toGatewayId: previousShared },
        schedulerHandoff: { uid: "bob", slug: "bob", migrationId: detached === "mismatch" ? "other-migration" : pendingRetirement.migrationId,
          fromGatewayId: pendingRetirement.sourceGatewayId, toGatewayId: previousShared },
      },
    } : {}),
    [`gateways/${source}`]: { ...root(source, "shared"), ...(overrides.falseSharedOwner ? { ownerUid: "bob" } : {}),
      ...(overrides.recovered ? { desiredStatus: "draining", desiredRelease: 2, latestRelease: 2 } : {}) },
    ...(overrides.recovered ? { "glmOperations/recovery": { kind: "restart-gateway", status: "succeeded",
      createdBy: "operator", createdAt: 1, startedAt: 2, completedAt: 9, input: { gatewayId: source,
        sourceRecovery: { assignments: [{ uid: "bob", slug: "bob", assignmentEpoch: 8, assignment: { gatewayId: source } }] },
      }, steps: [],
      sourceRuntimeRecovery: { gatewayId: source, podUid: "recovered-pod",
        release: { release: 2, operationId: "recovered-rollout" }, managementHealth: { health: true } },
    } } : {}),
    [`gateways/${shared}`]: root(shared, "shared"),
    [`gateways/${target}`]: { ...root(target, "isolated"), ownerUid: "alice", builderSlug: "alice",
      allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "lease", generation: 2, claimedByUid: overrides.allocationOwner ?? "alice" } },
    "users/alice": { username: "alice", provisioning: { openclaw: { slug: "alice", gatewayId: shared, status: "complete",
      activationLease: { leaseId: "lease", generation: 2, status: "activating", targetGatewayId: target,
        sourceGatewayId: overrides.leaseSource ?? shared, sourceAssignmentEpoch: overrides.leaseEpoch ?? 8,
        activationOperationId: overrides.leaseOperation ?? activationId } } } },
    "users/bob": { username: "bob", provisioning: { ...(detached ? { pendingNativeSchedulerRetirement: { ...pendingRetirement, sharedGatewayId: previousShared } } : { homeDisk: home }),
      ...(overrides.schedulerRetirement ? { pendingNativeSchedulerRetirement: {
        ...pendingRetirement,
        ...(overrides.schedulerRetirement === "active" ? { completedAt: undefined, cutoverCommittedAt: undefined } : {}),
        ...(overrides.schedulerRetirement === "wrong-home" ? { homeDiskId: "wrong-home" } : {}),
      } } : {}),
      openclaw: { slug: "bob", gatewayId: source, status: "complete",
        ...(overrides.movingFence ? { migration: { operationId: "incoming", state: "preparing", phase: "preparing", startedAt: 2 } } : {}) } } },
    [`gateways/${source}/assignments/bob`]: assigned("bob", source),
    [`gateways/${shared}/assignments/alice`]: assigned("alice", shared),
    ...(overrides.anotherAssignment ? { [`gateways/${shared}/assignments/bob`]: assigned("bob", shared) } : {}),
  });
  const activation = placementOperation(activationId, "alice", shared, target, "builder-activation-lease");
  const untouched = placementOperation("placement-bob", "bob", source, shared, "continuous-placement-policy");
  const backingOff: OperationRecord = { ...untouched, attempts: 2, firstStartedAt: 2, lastProgressAt: 8, nextAttemptAt: 18_000,
    attemptHistory: [
      { attempt: 1, startedAt: 2, completedAt: 3, classification: "transient", error: targetFailure, steps: [] },
      { attempt: 2, startedAt: 8, completedAt: 9, classification: "transient", error: sourceFailure, steps: [] },
    ] };
  const prove = (move: OperationRecord, candidate = activation) => store.transaction({ label: "test.activation-queue" },
    tx => verifiedIncomingSharedMoveCanYield(tx, candidate, move));
  const putRunningTransfer = () => store.migrationTasks.claim({
    id: "unrelated-path", kind: "workspace-sync", migrationId: "mig-independent", slug: overrides.taskOwner!,
    mode: "pre", sourceGatewayId: "shared-another", targetGatewayId: "shared-foreign",
    status: "running", attempt: 1, attemptId: "active-attempt", leaseOwner: null, leasePod: null,
    leaseExpiresAt: null, leaseRestartCount: null, createdAt: 1, updatedAt: 1, startedAt: 1,
    completedAt: null, error: null,
  }, "absent");
  return { store, prove, activation, backingOff, untouched, putRunningTransfer };
}

describe("incoming Shared operation yield", () => {
  it("admits a never-claimed placement and complete pre-arm capability failures", async () => {
    const { prove, untouched, backingOff } = fixture();
    await expect(prove(untouched)).resolves.toBe(true);
    await expect(prove(backingOff)).resolves.toBe(true);
  });

  it("admits a positively proven pre-arm operation while stall-parked", async () => {
    const { prove, backingOff } = fixture();
    const parked = { ...backingOff, stallPark: {
      parkedAt: 13, reason: "holding-queue" as const, repeatedError: null, lastError: sourceFailure, attempts: 2,
      consecutiveFailures: 2, stuckSince: 2, stalledSince: 10, queuedBehind: [activationId], auditId: "stall-audit",
    } };
    await expect(prove(parked)).resolves.toBe(true);
    await expect(prove({ ...parked, attemptHistory: [] })).resolves.toBe(false);
  });

  it("requires complete known read-only attempt history and rejects possible custody", async () => {
    const { prove, backingOff } = fixture();
    const attempt = backingOff.attemptHistory![0];
    await expect(prove({ ...backingOff, attempts: 3 })).resolves.toBe(false);
    await expect(prove({ ...backingOff, lastProgressAt: 9 })).resolves.toBe(false);
    await expect(prove({ ...backingOff, attemptHistory: [{ ...attempt, error: "status 503: unknown failure" }] })).resolves.toBe(false);
    await expect(prove({ ...backingOff, restoreAttempt: { epoch: 9 } })).resolves.toBe(false);
    await expect(prove({ ...backingOff, input: { ...backingOff.input, plannedSharedRestore: {} } })).resolves.toBe(false);
    await expect(prove({ ...backingOff, status: "running", startedAt: 4 })).resolves.toBe(false);
  });

  it.each([["dormant", true], ["active", false], ["wrong-home", false]] as const)(
    "applies existing exact retained disk and completed-return proof for %s scheduler retirement", async (schedulerRetirement, allowed) => {
      const { prove, backingOff } = fixture({ schedulerRetirement });
      await expect(prove(backingOff)).resolves.toBe(allowed);
    },
  );

  it.each([
    { leaseSource: "shared-elsewhere" }, { leaseEpoch: 7 }, { allocationOwner: "wrong" }, { falseSharedOwner: true },
  ])("preserves FIFO when the activation source, epoch, or root custody does not match: %#", async overrides => {
    const { prove, backingOff } = fixture(overrides);
    await expect(prove(backingOff)).resolves.toBe(false);
  });

  it.each([["alice", false], ["bob", false], ["unrelated", true]] as const)(
    "checks running workspace transfer authority for %s even at other endpoints", async (taskOwner, allowed) => {
      const { prove, backingOff, putRunningTransfer } = fixture({ taskOwner });
      await putRunningTransfer();
      await expect(prove(backingOff)).resolves.toBe(allowed);
    },
  );

  it("requires the exact activation lease and both owners' untouched serving assignment custody", async () => {
    const wrongLease = fixture({ leaseOperation: "another-activation" });
    const extraAssignment = fixture({ anotherAssignment: true });
    const fenced = fixture({ movingFence: true });
    await expect(wrongLease.prove(wrongLease.backingOff)).resolves.toBe(false);
    await expect(extraAssignment.prove(extraAssignment.backingOff)).resolves.toBe(false);
    await expect(fenced.prove(fenced.backingOff)).resolves.toBe(false);
    const { prove, activation, untouched } = fixture();
    await expect(prove(untouched, { ...activation, input: { ...activation.input, recoverSourceOnly: true } })).resolves.toBe(false);
  });
});

describe("rollout after stopped-source recovery", () => {
  it("lets the proven rollout precede only the paired, effectless moves on the current assignment", async () => {
    const { store, untouched, backingOff } = fixture({ recovered: true });
    await store.controllerState.sharedPoolScaler.put({ schemaVersion: 1, actionSequence: 1, lastActionAt: 5,
      replacements: [{ sourceGatewayId: source, targetGatewayId: shared, updatedAt: 5 }] }, "absent");
    const id = continuousPlacementMigrationOperationId({
      uid: "bob", builderSlug: "bob", fromGatewayId: source, toGatewayId: shared, sourceAssignmentEpoch: 8,
    });
    const rollout: OperationRecord = { id: "recovered-rollout", kind: "rollout", status: "pending",
      origin: "operator", createdBy: "recovery", createdAt: 10, startedAt: null, completedAt: null,
      input: { gatewayId: source, targetRelease: 2 }, steps: [] };
    const matches = (moves: OperationRecord[], candidate = rollout) =>
      store.transaction({ label: "test.recovered-rollout-queue" }, tx => sharedDeparturesYieldingToRecoveredRollout(tx, candidate, moves));
    await expect(matches([{ ...untouched, id }])).resolves.toEqual(new Set([id]));
    await expect(matches([{ ...backingOff, id }])).resolves.toEqual(new Set([id]));
    await expect(matches([{ ...untouched, id: "stale-assignment" }, { ...untouched, id, restoreAttempt: {} }])).resolves.toEqual(new Set());
    await expect(matches([{ ...untouched, id, input: { ...untouched.input, toGatewayId: "shared-foreign" } }])).resolves.toEqual(new Set());
    await expect(matches([{ ...untouched, id }], { ...rollout, id: "different-rollout" })).resolves.toEqual(new Set());
    await expect(matches([{ ...untouched, id }], { ...rollout, input: { ...rollout.input, targetRelease: 3 } })).resolves.toEqual(new Set());
    await expect(matches([{ ...untouched, id }], { ...rollout, createdBy: "normal-operator" })).resolves.toEqual(new Set());
  });
  it.each([
    ["completed", false, true], ["missing", false, false], ["mismatch", false, false], ["completed", true, false],
  ] as const)("requires the terminal journal for a detached return (%s) with an active fence (%s)", async (detachedReturn, movingFence, yields) => {
    const { store, untouched } = fixture({ recovered: true, detachedReturn, movingFence });
    await store.controllerState.sharedPoolScaler.put({ schemaVersion: 1, actionSequence: 1, lastActionAt: 5,
      replacements: [{ sourceGatewayId: source, targetGatewayId: shared, updatedAt: 5 }] }, "absent");
    const id = continuousPlacementMigrationOperationId({
      uid: "bob", builderSlug: "bob", fromGatewayId: source, toGatewayId: shared, sourceAssignmentEpoch: 8,
    });
    const rollout: OperationRecord = { id: "recovered-rollout", kind: "rollout", status: "pending", origin: "operator",
      createdBy: "recovery", createdAt: 10, startedAt: null, completedAt: null, input: { gatewayId: source, targetRelease: 2 }, steps: [] };
    const matches = store.transaction({ label: "test.recovered-rollout-queue" }, tx =>
      sharedDeparturesYieldingToRecoveredRollout(tx, rollout, [{ ...untouched, id }]));
    await expect(matches).resolves.toEqual(new Set(yields ? [id] : []));
  });

});
