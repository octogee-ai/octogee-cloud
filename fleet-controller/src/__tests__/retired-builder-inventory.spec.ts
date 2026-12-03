import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { expect, it } from "vitest";
import { readTargetedDurableRuntimeGateways } from "../index.js";

const gatewayId = "builder-candidate";
const uid = "alice";
const deletionId = "delete-alice";
function fixture({ jobOwner = uid, requestedBy = uid as unknown, proofRuntime = "cluster", status = "SUSPENDED", assigned = false, malformed = false, completedAt = 3, operationId = "delete-retire-delete-alice-builder-candidate" } = {}) {
  return createDocumentFixtureStore({
    [`users/${uid}`]: { username: uid, accountLifecycle: { status: "deletion_scheduled", deletionId, eraseAfter: 2 } },
    [`customerDeletionJobs/${deletionId}`]: { version: 1, uid: jobOwner, status: "hibernating", requestedBy,
      retiredGatewayProofs: { [gatewayId]: { runtime: proofRuntime, gatewayId, version: 1, operationId, completedAt } } },
    [`glmGateways/${gatewayId}`]: { docKind: "runtime", gatewayId, lifecycle: "failed", release: 1, runtime: "gce-vm", retiredAt: 2,
      vm: { instanceId: "421", status }, vmHome: { durableRebuildCandidate: { uid, phase: malformed ? "invalid" : "preparing", sourceGatewayId: "builder-old",
        sourceAssignmentEpoch: 1, targetRelease: { release: 1, payloadHash: "b".repeat(64), openclawSourceSha: "c".repeat(40) } } } },
    ...(assigned ? { [`gateways/${gatewayId}/assignments/${uid}`]: { uid, slug: uid, gatewayId, epoch: 1, state: "serving", source: "migrate-user" } } : {}),
  });
}

it.each(["SUSPENDED", "TERMINATED", "STOPPED"])("excludes deletion-owned %s Builder custody from serving inventory and retains it for erasure", async status => {
  const store = fixture({status});
  await expect(readTargetedDurableRuntimeGateways(store, [gatewayId])).resolves.toEqual({
    gateways: [], runtimeDocs: [], invalidRootIds: [], strayGlmDocs: [],
  });
  expect(await store.fleetRegistry.get(gatewayId)).toMatchObject({ retiredAt: 2 });
});

it.each([{ jobOwner: "other" }, { requestedBy: {} }, { proofRuntime: "unknown" }, { status: "RUNNING" }, { assigned: true }, { malformed: true }, { completedAt: 1 }, { operationId: "unrelated" }])(
  "refuses an orphan with conflicting custody %j", async options => {
    const result = await readTargetedDurableRuntimeGateways(fixture(options), [gatewayId]);
    expect(result.strayGlmDocs.map(doc => doc.id)).toEqual([gatewayId]);
  },
);
