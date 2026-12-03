import { expect, it } from "vitest";
import { refineGatewayConvergenceAction } from "../index.js";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { finishRebuildAwareRetirement, isRetainedRebuildRetirement, scheduleExpiredRebuildCandidateRetirement, scheduleRebuildSourceRetirement } from "../lib/rebuild-source-retirement.js";

const uid = "owner-alice";
const source = "builder-old";
const target = "builder-new";
const rebuild = "rebuild-one";
const home = {
  projectId: "test", zone: "us-central1-a", name: "old-builder-home", id: "90",
  source: "projects/test/zones/us-central1-a/disks/old-builder-home", sizeGb: 20, diskType: "pd-balanced",
};

const retiredMarker = { uid, operationId: rebuild, instanceId: "42", home };

function fixture({ status = "succeeded", ingress = true, sourceStatus = "paused", instanceId = "42", shared = false,
  vmHome = { durableRebuildRetiredHome: retiredMarker } as Record<string, unknown>,
} = {}) {
  function root(gatewayId: string, desiredStatus: string) {
    return {
      gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus, configSchemaVersion: 1,
      gatewayClass: "isolated", imageProfile: "isolated", profile: null, ownerUid: uid, builderSlug: "alice",
      allocation: null, retirementClaim: null, sizingTier: null, gcpProject: null, serviceAccountName: null,
      gatewayContainerSecurityContext: null, serviceAccount: null, builderAccess: null, modelBrokerLimits: null,
    };
  }
  return createDocumentFixtureStore({
    [`gateways/${source}`]: { ...root(source, sourceStatus), ...(shared ? { gatewayClass: "shared", ownerUid: null } : {}) },
    [`gateways/${target}`]: root(target, "running"),
    [`gateways/${target}/assignments/${uid}`]: { uid, slug: "alice", gatewayId: target, state: "serving", epoch: 2, source: "migrate-user" },
    [`glmGateways/${source}`]: {
      docKind: "runtime", gatewayId: source, lifecycle: "serving", release: 1, runtime: "gce-vm",
      vm: { instanceId, status: "TERMINATED" }, vmHome,
    },
    [`glmOperations/${rebuild}`]: {
      id: rebuild, status, kind: "migrate-user",
      input: { uid, durableRebuild: true, fromGatewayId: source, toGatewayId: target, sourceInstanceId: "42" },
      restoreAttempt: { phase: "acknowledged" },
      steps: [{ name: "activate-scheduler", status: "done" }, ...(ingress ? [{ name: "release-target-ingress", status: "done" }] : [])],
      startedAt: 1, cutoverCommittedAt: 2, completedAt: 2,
    },
  });
}

async function schedule(store: ReturnType<typeof fixture>) {
  return scheduleRebuildSourceRetirement(store, (await store.gateways.roots.get(source))!, await store.fleetRegistry.get(source), 3);
}

it("retires only the completed isolated rebuild source, leaving its exact retained home for erasure", async () => {
  const store = fixture();
  await expect(schedule(store)).resolves.toBe(true);
  await expect(schedule(store)).resolves.toBe(false);
  expect(await store.gateways.roots.get(source)).toMatchObject({ desiredStatus: "retired", retirementClaim: {
    operationId: `rebuild-retire-${rebuild}`, previousDesiredStatus: "paused",
  } });
  expect(await store.gateways.roots.get(target)).toMatchObject({ desiredStatus: "running" });
  expect(await store.gateways.assignments.get(target, uid)).toMatchObject({ state: "serving" });
  expect(await store.journal.operations.get(`rebuild-retire-${rebuild}`)).toMatchObject({ kind: "retire-gateway", status: "pending" });

  const gateway = (await store.gateways.roots.get(source))!;
  const runtime = (await store.fleetRegistry.get(source))!;
  await expect(refineGatewayConvergenceAction({
    passDeps: { store, reconcileSurgeHandoff: async () => { throw new Error("Unexpected handoff"); } },
    gateway, runtime: { docKind: "runtime", ...runtime }, artifact: null, helmObserved: null, action: { kind: "uninstall" },
  })).resolves.toEqual({ kind: "steady" });

  const claim = { operationId: `rebuild-retire-${rebuild}`, version: 1 };
  await expect(finishRebuildAwareRetirement(store, source, { ...claim, version: 2 }, 4)).rejects.toThrow("placement authority");
  await finishRebuildAwareRetirement(store, source, claim, 4);
  await finishRebuildAwareRetirement(store, source, claim, 5);
  const retained = await store.fleetRegistry.get(source);
  expect(retained).toMatchObject({ retiredAt: 4, lifecycle: "failed", vmHome: { durableRebuildRetiredHome: { home } } });
  expect(isRetainedRebuildRetirement(retained, uid)).toBe(true);
  expect(isRetainedRebuildRetirement(retained, "other-owner")).toBe(false);
});

it.each([{ status: "running" }, { ingress: false }, { shared: true }, { sourceStatus: "running" }])(
  "defers unsafe or inapplicable source retirement %j", async options => {
    const store = fixture(options);
    await expect(schedule(store)).resolves.toBe(false);
    expect(await store.journal.operations.get(`rebuild-retire-${rebuild}`)).toBeNull();
  },
);

it("refuses retirement after the source VM identity changes", async () => {
  const store = fixture({ instanceId: "43" });
  await expect(schedule(store)).rejects.toThrow("source VM changed");
  expect(await store.journal.operations.get(`rebuild-retire-${rebuild}`)).toBeNull();
});

it.each([
  null,
  [],
  {},
  { uid, operationId: rebuild, instanceId: "42" },
  { ...retiredMarker, home: null },
  { ...retiredMarker, home: { ...home, id: 90 } },
  { ...retiredMarker, home: { ...home, source: "projects/other/zones/us-central1-a/disks/old-builder-home" } },
  { ...retiredMarker, uid: "" },
  { ...retiredMarker, operationId: "" },
  { ...retiredMarker, instanceId: 42 },
].map(marker => [marker]))("preserves the runtime receipt if retired home custody is malformed (%j)", async marker => {
  const store = fixture({ sourceStatus: "retired", vmHome: { durableRebuildRetiredHome: marker } });
  const claim = { operationId: `rebuild-retire-${rebuild}`, version: 1 };
  await expect(finishRebuildAwareRetirement(store, source, claim, 4)).rejects.toThrow(/custody/);
  expect(await store.fleetRegistry.get(source)).toMatchObject({ vmHome: { durableRebuildRetiredHome: marker } });
});

it("finishes an ordinary retirement when there is no rebuild home marker", async () => {
  const store = fixture({ sourceStatus: "retired", vmHome: {} });
  await finishRebuildAwareRetirement(store, source, { operationId: "ordinary-retirement", version: 1 }, 4);
  expect(await store.fleetRegistry.get(source)).toBeNull();
});

it("retires a rolled-back candidate only for the exact physically excluded VM while preserving the original", async () => {
  const candidateRelease = { release: 2, openclawSourceSha: "a".repeat(40), payloadHash: "b".repeat(64) };
  const candidate = { uid, phase: "preparing", sourceGatewayId: target, sourceAssignmentEpoch: 2,
    instanceId: "42", home, targetRelease: candidateRelease };
  const store = fixture({ status: "failed", vmHome: { durableRebuildCandidate: candidate } });
  const putRecovery = (instanceId: string) => store.journal.operations.patch(rebuild, {
    origin: "operator", inputUid: uid, rolledBack: true, cutoverCommittedAt: { clear: true },
    input: { uid, fromGatewayId: target, toGatewayId: source, durableRebuild: true, targetRelease: candidateRelease, targetInstanceId: "42" },
    sourceRuntimeRecovery: { parkedRollback: { phase: "complete", plan: {
      uid, operationId: rebuild, sourceGatewayId: target, sourceAssignmentEpoch: 2, targetGatewayId: source,
    }, targetExclusion: { status: "TERMINATED", instanceId, homeDiskId: home.id } } },
  });
  const expire = async () => scheduleExpiredRebuildCandidateRetirement(store, (await store.gateways.roots.get(source))!,
    await store.fleetRegistry.get(source), 7_200_000);
  await putRecovery("wrong");
  await expect(expire()).resolves.toBe(false);
  await putRecovery("42");
  await expect(expire()).resolves.toBe(true);
  expect(await store.gateways.roots.get(target)).toMatchObject({ desiredStatus: "running" });
  expect(await store.gateways.assignments.get(target, uid)).toMatchObject({ state: "serving" });
  expect((await store.fleetRegistry.get(source))?.vmHome?.durableRebuildCandidate).toEqual(candidate);
});
