import { describe, expect, it } from "vitest";
import { builderHasActiveEnvironmentRollout } from "../../../environment-builder-rollout.js";
import { appendGatewayRelease } from "../../../gateway-release-append.js";
import { initialGatewayReleaseDocuments } from "../../../gateway-live-release.js";
import { enqueueParkedGuestRelease } from "../../../parked-gateway-prewarm.js";
import { createHarness, dsn, operation } from "./fixtures/harness.js";

const uid = "alice";
const gatewayId = "builder-alice";
const sourceSha = "a".repeat(40);
const artifact = { imageRepository: "registry.example/octogee-gateway", imageTag: `abcdef0@sha256:${"a".repeat(64)}`,
  gatewayEdgeImage: { imageRepository: "registry.example/gateway-edge", imageTag: `abcdef0@sha256:${"c".repeat(64)}` },
  openclawSourceSha: "d".repeat(40) };
const desiredArtifact = { ...artifact, imageTag: `abcdef1@sha256:${"b".repeat(64)}` };

async function seed(harness: Awaited<ReturnType<typeof createHarness>>, action: "deploy" | "prewarm") {
  const { gatewayDoc, releaseDoc } = initialGatewayReleaseDocuments({
    gatewayId, artifact, createdBy: "test", now: 1,
    desiredStatus: action === "deploy" ? "running" : "paused",
    config: { configSchemaVersion: 1, profile: null, gatewayClass: "isolated", imageProfile: "isolated",
      sizingTier: "s", gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null,
      serviceAccount: null, builderAccess: null, ownerUid: uid, builderSlug: uid, modelBrokerLimits: null,
      allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "lease", generation: 1, claimedByUid: uid } },
  });
  const gateway = { ...gatewayDoc, liveRelease: 1 };
  await harness.store.gateways.roots.create(gateway);
  await harness.store.gateways.releases.createInitial(releaseDoc);
  return gateway;
}

function latch() {
  let resolve!: () => void;
  const promise = new Promise<void>(done => { resolve = done; });
  return { promise, resolve };
}

describe.skipIf(!dsn)("Builder release rollout serialization", () => {
  it.each(["deploy", "prewarm"] as const)("detects the %s committed after a concurrent confirmation read", async action => {
    const harness = await createHarness();
    const { store } = harness;
    const loaded = latch();
    const proceed = latch();
    try {
      const gateway = await seed(harness, action);
      const confirm = store.transaction({ label: "test.confirm-rebuild" }, async tx => {
        if (await builderHasActiveEnvironmentRollout(tx, uid)) return "busy";
        loaded.resolve();
        await proceed.promise;
        await tx.journal.operations.create(operation({
          id: "rebuild", kind: "migrate-user", origin: "operator", inputUid: uid,
          input: { uid, durableRebuild: true, source: "operator-durable-rebuild" },
        }));
        return "confirmed";
      });
      await loaded.promise;
      if (action === "deploy") {
        await expect(appendGatewayRelease(store, {
          gateway, artifact: desiredArtifact, createdBy: "environment", now: 2, sourceRelease: 1, note: null,
          origin: "automatic", environmentBuilderOwnerUid: uid,
        })).resolves.toMatchObject({ release: 2 });
      } else {
        await expect(enqueueParkedGuestRelease(store, {
          gatewayId, uid, createdBy: "environment", sourceSha, payload: desiredArtifact, environmentRollout: true,
        })).resolves.toMatchObject({ status: "queued" });
      }
      proceed.resolve();
      await expect(confirm).resolves.toBe("busy");
      expect(await store.journal.operations.get("rebuild")).toBeNull();
    } finally {
      proceed.resolve();
      await harness.dispose();
    }
  });
});
