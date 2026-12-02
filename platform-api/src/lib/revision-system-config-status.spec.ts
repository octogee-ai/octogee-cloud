import { describe, expect, it } from "vitest";
import { MalformedRecordError } from "@octogee/core/platform-state";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

import { recordRevisionSystemConfigStatus } from "./revision-system-config-status.js";

const runtime = {
  docKind: "runtime",
  gatewayId: "walter",
  release: 7,
  lifecycle: "serving",
  heartbeat: { status: "ready", mountedCustomers: ["walter"], lastHeartbeatAt: 1_000 },
};

describe("gateway system config status telemetry", () => {
  it("updates the matching stable runtime heartbeat", async () => {
    const documents = new Map<string, Record<string, unknown>>([["glmGateways/walter", runtime]]);

    await expect(recordRevisionSystemConfigStatus(createDocumentFixtureStore(documents), {
      gatewayId: "walter",
      revisionId: "walter",
      status: { state: "clean", acceptedCommit: "a".repeat(40) },
    })).resolves.toBe(true);
    expect(documents.get("glmGateways/walter")?.heartbeat).toEqual({
      status: "ready",
      mountedCustomers: ["walter"],
      lastHeartbeatAt: 1_000,
      configStatus: { state: "clean", acceptedCommit: "a".repeat(40), observedAt: { serverNow: true } },
    });
  });

  it.each(["pod-a", "stale"])("binds only the current Spot writer's accepted config to its assignment (%s)", async podUid => {
    const gatewayId = "walter";
    const root = { gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      latestRelease: 7, desiredRelease: 7, liveRelease: 7, desiredStatus: "running", configSchemaVersion: 1,
      gatewayClass: "isolated", imageProfile: "isolated", profile: null, sizingTier: "s", sizingProfile: null,
      gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null,
      builderAccess: null, ownerUid: "uid", builderSlug: "walter", modelBrokerLimits: null,
      ephemeralWriter: { podUid: "pod-a", podName: "octogee-gateway-walter-a" } };
    const documents = new Map<string, Record<string, unknown>>([
      ["glmGateways/walter", runtime], ["gateways/walter", root], ["gateways/walter/assignments/uid",
        { gatewayId, uid: "uid", slug: "walter", state: "serving", source: "migrate-user", epoch: 3, createdAt: 1, updatedAt: 1 }],
    ]);
    const store = createDocumentFixtureStore(documents);
    await recordRevisionSystemConfigStatus(store, { gatewayId, revisionId: gatewayId,
      writer: { uid: "uid", podUid, podName: "octogee-gateway-walter-a" }, status: { state: "clean", acceptedCommit: "a".repeat(40) } });
    const checkpoint = (await store.fleetRegistry.get(gatewayId))?.heartbeat.configStatus?.acceptedCheckpoint;
    if (podUid === "pod-a") expect(checkpoint).toMatchObject({ uid: "uid", assignmentEpoch: 3, podUid, commit: "a".repeat(40) });
    else expect(checkpoint).toBeUndefined();
  });

  it("refuses a revision that is not the gateway or a document that is not its runtime record", async () => {
    const legacy = { docKind: "revision", gateway: "other", revisionId: "walter-r7" };
    const documents = new Map<string, Record<string, unknown>>([["glmGateways/walter", legacy]]);
    const store = createDocumentFixtureStore(documents);

    await expect(recordRevisionSystemConfigStatus(store, {
      gatewayId: "walter",
      revisionId: "walter",
      status: { state: "error" },
    })).resolves.toBe(false);
    await expect(recordRevisionSystemConfigStatus(createDocumentFixtureStore({ "glmGateways/walter": runtime }), {
      gatewayId: "walter",
      revisionId: "walter-r7",
      status: { state: "error" },
    })).resolves.toBe(false);
    expect(documents.get("glmGateways/walter")).toEqual(legacy);
  });

  it("fails closed on a runtime record stored under another gateway", async () => {
    const store = createDocumentFixtureStore({ "glmGateways/walter": { ...runtime, gatewayId: "other" } });

    await expect(recordRevisionSystemConfigStatus(store, {
      gatewayId: "walter",
      revisionId: "walter",
      status: { state: "error" },
    })).rejects.toBeInstanceOf(MalformedRecordError);
  });
});
