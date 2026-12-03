import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { continuousPlacementMigrationOperationId } from "@octogee/core/placement-migrations";
import { expect, it } from "vitest";
import { OPERATION_JOURNAL_RETENTION_MS } from "../operation-retry.js";
import { proveSupersedableSharedDrainMove, reconcileSupersededSharedPlacement } from "./superseded-shared-placement.js";

const fromGatewayId = "shared-aaaaaaaaaaaa";
const toGatewayId = "shared-bbbbbbbbbbbb";
const replacement = "shared-cccccccccccc";
const input = {uid: "alice", userSlug: "alice", fromGatewayId, toGatewayId, source: "continuous-placement-policy"};
const failure = "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support";
const completedAttempt = { attempt: 1, startedAt: 12, completedAt: 13, classification: "transient", error: failure, steps: [] };
const parked = {
  attempts: 1, firstStartedAt: 12, lastProgressAt: 12, nextAttemptAt: 600, attemptHistory: [completedAttempt],
  output: { gatewayCompatibilityPending: true },
  stallPark: { parkedAt: 15, reason: "holding-queue", repeatedError: null, lastError: failure, attempts: 1,
    consecutiveFailures: 1, stuckSince: 12, stalledSince: 13, queuedBehind: ["queued-operation"], auditId: "stall-audit" },
};
const id = continuousPlacementMigrationOperationId({...input, builderSlug: "alice", sourceAssignmentEpoch: 3});
function fixture({ epoch = 3, pair = replacement, targetReady = true, wasParked = false, incomplete = false,
  effect = false, pairAt = 22, otherAssignment = false, otherRunning = false, replacementRuntime = "ready", sourceStatus = "draining" } = {}) {
  const root = (gatewayId: string) => ({gatewayId, gatewayClass: "shared", desiredRelease: 1, latestRelease: 1, ownerUid: null, builderSlug: null, allocation: null,
    liveRelease: gatewayId === replacement && !targetReady ? null : 1, desiredStatus: gatewayId === fromGatewayId ? sourceStatus : "running"});
  const store = createDocumentFixtureStore({
    [`gateways/${fromGatewayId}`]: root(fromGatewayId), [`gateways/${toGatewayId}`]: root(toGatewayId),
    [`gateways/${replacement}`]: root(replacement),
    [`glmGateways/${replacement}`]: { gatewayId: replacement, docKind: "runtime", release: 1, lifecycle: "serving",
      heartbeat: { status: replacementRuntime, lastHeartbeatAt: 28, mountedCustomers: [] },
      kubernetes: { status: replacementRuntime, totalPods: 1, readyPods: 1, observedAt: 28 } },
    "glmControllerState/sharedPoolScaler": {schemaVersion: 1, actionSequence: 9, lastActionAt: 22,
      replacements: [{sourceGatewayId: fromGatewayId, targetGatewayId: pair, updatedAt: pairAt}]},
    "users/alice": {username: "alice", provisioning: {openclaw: {status: "complete", gatewayId: fromGatewayId}}},
    [`gateways/${fromGatewayId}/assignments/alice`]: {uid: "alice", slug: "alice", gatewayId: fromGatewayId, epoch, state: "serving", source: "migrate-user"},
    ...(otherAssignment ? { [`gateways/${replacement}/assignments/alice`]: { uid: "alice", slug: "alice",
      gatewayId: replacement, epoch: 4, state: "migrating", source: "migrate-user" } } : {}),
    ...(otherRunning ? { "glmOperations/running-other": { kind: "migrate-user", status: "running", origin: "automatic",
      createdAt: 9, startedAt: 11, completedAt: null, steps: [], inputUid: "alice", gatewayId: replacement, input } } : {}),
    [`glmOperations/${id}`]: {id, kind: "migrate-user", status: "pending", origin: "automatic", createdBy: "glm-controller-placement-policy",
      createdAt: 10, startedAt: null, completedAt: null, steps: [], input, ...(wasParked ? parked : {}), ...(incomplete ? { attemptHistory: [] } : {}),
      ...(effect ? {restoreAttempt: {phase: "reserved"}} : {})},
  });
  const close = () => store.transaction({label: "test.close-obsolete-drain"}, async tx =>
    reconcileSupersededSharedPlacement(tx, (await tx.journal.operations.get(id))!, 30));
  return {store,close};
}
it("closes only the obsolete intent after an active replacement pair changes, preserving the source writer", async () => {
  const {store,close} = fixture();
  await expect(close()).resolves.toBe("closed");
  await expect(close()).resolves.toBe("unaffected");
  expect(await store.journal.operations.get(id)).toMatchObject({ status: "failed", expireAt: 30 + OPERATION_JOURNAL_RETENTION_MS,
    supersededBy: { targetGatewayId: replacement } });
  expect(await store.gateways.assignments.listForUid("alice")).toMatchObject([{state:"serving",gatewayId:fromGatewayId,epoch:3}]);
});
it("closes an already parked pre-arm attempt without unpark or claim and retains the audit evidence", async () => {
  const { store, close } = fixture({ wasParked: true });
  await expect(close()).resolves.toBe("closed");
  const row = await store.journal.operations.get(id);
  expect(row).toMatchObject({ status: "failed", startedAt: null, attempts: 1, attemptHistory: [completedAttempt], stallPark: parked.stallPark });
  expect(row?.nextAttemptAt).toBeUndefined();
  const audit = await store.journal.audits.get(row?.supersededBy?.auditId as string);
  expect(audit).toMatchObject({ status: "completed", preActionStatus: { input, attempts: 1, attemptHistory: [completedAttempt], stallPark: parked.stallPark } });
});
it.each([{ epoch: 4 }, { pair: toGatewayId }, { effect: true }, { pairAt: 10 },
  { wasParked: true, incomplete: true }, { otherAssignment: true }, { otherRunning: true }])("preserves an ineligible move %j", async options => {
  const {close,store} = fixture(options);
  await expect(close()).resolves.toBe("unaffected");
  expect(await store.journal.operations.get(id)).toMatchObject({status:"pending"});
});


it.each([{ targetReady: false }, { replacementRuntime: "not-ready" }, { sourceStatus: "running" }])(
  "holds the prior never-claimed intent without writing while the new drain is preparing %j", async options => {
    const { close, store } = fixture(options);
    const before = await store.journal.operations.get(id);
    await expect(close()).resolves.toBe("waiting");
    expect(await store.journal.operations.get(id)).toEqual(before);
  });

it.each([
  { options: {}, accepted: true },
  { options: { wasParked: true }, accepted: true },
  { options: { wasParked: true, incomplete: true }, accepted: false },
  { options: { effect: true }, accepted: false },
  { options: { otherRunning: true }, accepted: false },
  { options: { otherAssignment: true }, accepted: false },
  { options: { epoch: 4 }, accepted: false },
])("proves the exact untouched current owner before creating the replacement %j", async ({ options, accepted }) => {
  const { store } = fixture({ ...options, pair: toGatewayId });
  const before = await store.journal.operations.get(id);
  await expect(store.transaction({ label: "test.prove-old-drain", readOnly: true }, async tx =>
    proveSupersedableSharedDrainMove(tx, (await tx.journal.operations.get(id))!))).resolves.toBe(accepted);
  expect(await store.journal.operations.get(id)).toEqual(before);
});
