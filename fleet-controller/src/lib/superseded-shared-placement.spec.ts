import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { continuousPlacementMigrationOperationId } from "@octogee/core/placement-migrations";
import { expect, it } from "vitest";
import { closeSupersededSharedPlacement } from "./superseded-shared-placement.js";

const fromGatewayId = "shared-aaaaaaaaaaaa";
const toGatewayId = "shared-bbbbbbbbbbbb";
const replacement = "shared-cccccccccccc";
const input = {uid: "alice", userSlug: "alice", fromGatewayId, toGatewayId, source: "continuous-placement-policy"};
const id = continuousPlacementMigrationOperationId({...input, builderSlug: "alice", sourceAssignmentEpoch: 3});
function fixture({epoch = 3, pair = replacement, targetReady = true, effect = false} = {}) {
  const root = (gatewayId: string) => ({gatewayId, gatewayClass: "shared", desiredRelease: 1, latestRelease: 1,
    liveRelease: gatewayId === replacement && !targetReady ? null : 1, desiredStatus: gatewayId === fromGatewayId ? "draining" : "running"});
  const store = createDocumentFixtureStore({
    [`gateways/${fromGatewayId}`]: root(fromGatewayId), [`gateways/${toGatewayId}`]: root(toGatewayId),
    [`gateways/${replacement}`]: root(replacement),
    "glmControllerState/sharedPoolScaler": {schemaVersion: 1, actionSequence: 9, lastActionAt: 22,
      replacements: [{sourceGatewayId: fromGatewayId, targetGatewayId: pair, updatedAt: 22}]},
    "users/alice": {username: "alice", provisioning: {openclaw: {status: "complete", gatewayId: fromGatewayId}}},
    [`gateways/${fromGatewayId}/assignments/alice`]: {uid: "alice", slug: "alice", gatewayId: fromGatewayId, epoch, state: "serving", source: "migrate-user"},
    [`glmOperations/${id}`]: {id, kind: "migrate-user", status: "pending", origin: "automatic", createdBy: "glm-controller-placement-policy",
      createdAt: 10, startedAt: null, completedAt: null, steps: [], input, ...(effect ? {restoreAttempt: {phase: "reserved"}} : {})},
  });
  const close = () => store.transaction({label: "test.close-obsolete-drain"}, async tx =>
    closeSupersededSharedPlacement(tx, (await tx.journal.operations.get(id))!, 30));
  return {store,close};
}
it("closes only the obsolete intent after an active replacement pair changes, preserving the source writer", async () => {
  const {store,close} = fixture();
  await expect(close()).resolves.toBe(true);
  await expect(close()).resolves.toBe(false);
  expect(await store.journal.operations.get(id)).toMatchObject({status:"failed",supersededBy:{targetGatewayId:replacement}});
  expect(await store.gateways.assignments.listForUid("alice")).toMatchObject([{state:"serving",gatewayId:fromGatewayId,epoch:3}]);
});
it.each([{epoch:4},{pair:toGatewayId},{targetReady:false},{effect:true}])("preserves an ineligible move %j", async options => {
  const {close,store} = fixture(options);
  await expect(close()).resolves.toBe(false);
  expect(await store.journal.operations.get(id)).toMatchObject({status:"pending"});
});
