import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { expect, it } from "vitest";
import { readTargetedDurableRuntimeGateways } from "../index.js";

const gatewayId = "builder-candidate";
const uid = "alice";
const deletionId = "delete-alice";
const expiryOperationId = `expired-rebuild-preparation-${gatewayId}`;
const heldHome = { projectId: "project", zone: "test-zone", name: "test-builder-home", id: "123", sizeGb: 20,
  diskType: "pd-ssd", source: "projects/project/zones/test-zone/disks/test-builder-home" };
const expiryCustody = { home: heldHome, instanceId: "421" };
function fixture({ jobOwner = uid, requestedBy = uid as unknown, proofRuntime = "cluster", status = "SUSPENDED", assigned = false, malformed = false, completedAt = 3, operationId = "delete-retire-delete-alice-builder-candidate",
  jobStatus = "hibernating", candidate: custody = {}, binding = false } = {}) {
  return createDocumentFixtureStore({
    [`users/${uid}`]: { username: uid, accountLifecycle: { status: "deletion_scheduled", deletionId, eraseAfter: 2 } },
    [`customerDeletionJobs/${deletionId}`]: { version: 1, uid: jobOwner, status: jobStatus, requestedBy,
      retiredGatewayProofs: { [gatewayId]: { runtime: proofRuntime, gatewayId, version: 1, operationId, completedAt } } },
    [`glmGateways/${gatewayId}`]: { docKind: "runtime", gatewayId, lifecycle: "failed", release: 1, runtime: "gce-vm", retiredAt: 2,
      vm: { instanceId: "421", instanceName: "test-builder", zone: heldHome.zone, status },
      ...(binding ? { vmInstance: { ownerUid: uid } } : {}), vmHome: { durableRebuildCandidate: { uid, phase: malformed ? "invalid" : "preparing", sourceGatewayId: "builder-old",
        sourceAssignmentEpoch: 1, targetRelease: { release: 1, payloadHash: "b".repeat(64), openclawSourceSha: "c".repeat(40) }, ...custody } } },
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

it("keeps an expired held preparation that the live deletion job already owns outside serving inventory", async () => {
  const store = fixture({ proofRuntime: "gce-vm", operationId: expiryOperationId, candidate: expiryCustody,
    status: "TERMINATED", jobStatus: "suspending" });
  await expect(readTargetedDurableRuntimeGateways(store, [gatewayId])).resolves.toEqual({
    gateways: [], runtimeDocs: [], invalidRootIds: [], strayGlmDocs: [],
  });
  expect((await store.fleetRegistry.get(gatewayId))?.vmHome?.durableRebuildCandidate).toMatchObject(expiryCustody);
});

it.each(["succeeded", "failed", "missing", "changed-cutover"] as const)(
  "uses the journaled scheduler return for a stopped deletion-owned candidate: %s", async scenario => {
    const store = fixture({ proofRuntime: "gce-vm", operationId: expiryOperationId, candidate: expiryCustody,
      status: "TERMINATED" });
    const sourceGatewayId = "builder-old";
    const sharedGatewayId = "shared-new";
    const returnOperationId = "builder-return";
    const migrationId = "scheduler-handoff";
    const receipt = {
      uid, slug: uid, returnOperationId, migrationId, sourceGatewayId, sharedGatewayId,
      instanceName: "retired-vm", instanceId: "321", zone: heldHome.zone,
      homeDiskId: "432", homeDiskSource: "projects/project/zones/test-zone/disks/retired-home",
      cutoverCommittedAt: 1, completedAt: 2,
    };
    await store.users.records.setFence(uid, "pendingNativeSchedulerRetirement", receipt, "absent");
    if (scenario !== "missing") {
      await store.journal.operations.create({
        id: returnOperationId, kind: "migrate-user", status: scenario === "failed" ? "failed" : "succeeded",
        createdAt: 0, createdBy: "test", startedAt: 1, completedAt: 2,
        cutoverCommittedAt: scenario === "changed-cutover" ? 2 : 1, steps: [],
        input: { uid, fromGatewayId: sourceGatewayId, toGatewayId: sharedGatewayId },
        schedulerHandoff: { migrationId, uid, slug: uid, fromGatewayId: sourceGatewayId, toGatewayId: sharedGatewayId },
      });
    }

    const result = await readTargetedDurableRuntimeGateways(store, [gatewayId]);
    expect(result.strayGlmDocs.map(doc => doc.id)).toEqual(scenario === "succeeded" ? [] : [gatewayId]);
    expect((await store.fleetRegistry.get(gatewayId))?.vmHome?.durableRebuildCandidate).toMatchObject(expiryCustody);
    expect((await store.users.records.get(uid))?.fences.pendingNativeSchedulerRetirement).toEqual(receipt);
  },
);

it.each([
  { proofRuntime: "cluster" }, { candidate: {} }, { candidate: { ...expiryCustody, phase: "promoted" } },
  { candidate: { ...expiryCustody, instanceId: "987" } },
  { candidate: { ...expiryCustody, home: { ...heldHome, zone: "another-zone",
    source: "projects/project/zones/another-zone/disks/test-builder-home" } } },
  { candidate: { ...expiryCustody, home: { ...heldHome, name: "different-home",
    source: "projects/project/zones/test-zone/disks/different-home" } } },
  { binding: true }, { completedAt: 1 }, { assigned: true }, { status: "RUNNING" }, { jobOwner: "another-owner" },
  { operationId: expiryOperationId + "-foreign" },
])("refuses stray expired candidate with conflicting evidence %j", async options => {
  const store = fixture({ proofRuntime: "gce-vm", operationId: expiryOperationId, candidate: expiryCustody,
    status: "TERMINATED", jobStatus: "suspending", ...options });
  const result = await readTargetedDurableRuntimeGateways(store, [gatewayId]);
  expect(result.strayGlmDocs.map(doc => doc.id)).toEqual([gatewayId]);
});
