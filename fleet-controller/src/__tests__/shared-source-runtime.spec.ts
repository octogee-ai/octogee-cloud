import { expect, it, vi } from "vitest";
import { centralGatewayReleasePayload } from "@octogee/core/artifact-registry";
import { readSharedSourceRecoveryAuthority } from "@octogee/core/shared-source-recovery";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { Operation } from "@octogee/shared/types/glm";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { reserveSharedSourceRecovery, resolveSharedSourceRecovery } from "../lib/shared-source-runtime.js";

const manifest = {
  sourceSha: "c".repeat(40),
  manifestDigest: "sha256:" + "a".repeat(64),
  openclawVersion: "2026.12.1",
  repository: "registry.example/operator",
  surfaces: { gateway: {
    "octogee-gateway": "sha256:" + "b".repeat(64),
    "gateway-edge": "sha256:" + "c".repeat(64),
    "octogee-gateway-builder": "sha256:" + "d".repeat(64),
  }, platform: {} },
};
const payload = centralGatewayReleasePayload(manifest);
const recovery = {
  sourceSha: manifest.sourceSha, payload, postgresAgentStores: [],
  images: {
    gateway: `${payload.imageRepository}:${payload.imageTag}`,
    "gateway-edge": `${payload.gatewayEdgeImage!.imageRepository}:${payload.gatewayEdgeImage!.imageTag}`,
  },
};
const op: Operation = {
  id: "source-recovery", kind: "restart-gateway", status: "running",
  createdBy: "operator", createdAt: 1, startedAt: 2, completedAt: null, steps: [],
  input: { gatewayId: "shared-source", sourceRecovery: recovery },
};
const oldBootstrapSha = "1".repeat(40);

it("resolves recovery of the installed build without another registry read", async () => {
  const authority = { resolveManifest: vi.fn(async () => manifest) };
  await expect(resolveSharedSourceRecovery(op, manifest.sourceSha, payload, authority)).resolves.toEqual(recovery);
  expect(authority.resolveManifest).not.toHaveBeenCalled();
});

it("uses the immutable Gateway release manifest when the bootstrap image is older", async () => {
  const authority = { resolveManifest: vi.fn(async () => manifest) };
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload, authority)).resolves.toEqual(recovery);
  expect(authority.resolveManifest).toHaveBeenCalledWith(manifest.sourceSha);
});

it("requires a registry authority for a release different from the installed build", async () => {
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload)).rejects.toThrow("build identity");
});

it.each(["source", "digest"])("refuses a registry manifest with a different %s", async change => {
  const returned = structuredClone(manifest);
  if (change === "source") returned.sourceSha = oldBootstrapSha;
  else returned.surfaces.gateway["octogee-gateway"] = "sha256:" + "e".repeat(64);
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload, { resolveManifest: async () => returned }))
    .rejects.toThrow("does not match the immutable Gateway release");
});

it.each(["same-native", "different-native", "different-pair-digest"])(
  "independently verifies the recovery and paired manifests (%s)", async scenario => {
    const nativeSha = "a".repeat(40);
    const candidate = { ...manifest, openclawSourceSha: nativeSha };
    const pair = { ...manifest, sourceSha: "d".repeat(40), openclawSourceSha: nativeSha };
    const pairedPayload = centralGatewayReleasePayload(pair);
    if (scenario === "different-native") pair.openclawSourceSha = "b".repeat(40);
    if (scenario === "different-pair-digest") pairedPayload.imageTag = pairedPayload.imageTag.replace("b".repeat(64), "e".repeat(64));
    const scoped = { ...recovery, payload: centralGatewayReleasePayload(candidate), pairedRelease: { sourceSha: pair.sourceSha, payload: pairedPayload } };
    const authority = { resolveManifest: vi.fn(async (sha: string) => sha === candidate.sourceSha ? candidate : pair) };
    const resolved = resolveSharedSourceRecovery({ ...op, input: { ...op.input, sourceRecovery: scoped } }, candidate.sourceSha, payload, authority);
    if (scenario === "same-native") await expect(resolved).resolves.toEqual(scoped);
    else await expect(resolved).rejects.toThrow("does not match the immutable Gateway release");
    expect(authority.resolveManifest.mock.calls).toEqual([[candidate.sourceSha], [pair.sourceSha]]);
  },
);

it("checks the live paired release before reserving the source and resumes its own fence", async () => {
  const now = 1000, source = "shared-source", target = "shared-target", owner = "owner";
  const agentId = "octogee-owner-coach";
  const root = { gatewayId: source, gatewayClass: "shared", ownerUid: null, builderSlug: null,
    desiredStatus: "draining", liveRelease: 1, desiredRelease: 1, latestRelease: 1 };
  const rows = new Map<string, Record<string, unknown>>([
    [`gateways/${source}`, root],
    [`gateways/${target}`, { ...root, gatewayId: target, desiredStatus: "running", addedBy: "automation" }],
    [`gateways/${source}/assignments/${owner}`, { gatewayId: source, uid: owner, slug: owner, source: "onboarding",
      state: "serving", epoch: 1, createdAt: 1, updatedAt: 1, updatedByOperationId: null }],
    [`users/${owner}`, { username: owner, provisioning: { openclaw: { gatewayId: source, status: "complete" } } }],
    [`users/${owner}/agentStores/${agentId}`, { agentId, gatewayId: source, assignmentEpoch: 1,
      storeId: "00000000-0000-4000-8000-000000000001", schema: "agent_owner", recordedAt: 1 }],
    [`gateways/${target}/releases/1`, { gatewayId: target, release: 1, payload, payloadHash: releasePayloadHash(payload) }],
    ["glmControllerState/sharedPoolScaler", { schemaVersion: 1, actionSequence: 1, lastActionAt: 1,
      replacements: [{ sourceGatewayId: source, targetGatewayId: target, updatedAt: 1 }] }],
  ]);
  const setReplacementReady = (ready: boolean) => rows.set(`glmGateways/${target}`, {
    docKind: "runtime", gatewayId: target, release: 1, lifecycle: "serving",
    heartbeat: { status: "ready", lastHeartbeatAt: now, mountedCustomers: [] },
    kubernetes: { status: ready ? "ready" : "not-ready", totalPods: 1, readyPods: ready ? 1 : 0, observedAt: now },
  });
  const store = createDocumentFixtureStore(rows);
  const captured = await store.transaction({ label: "test.capture", readOnly: true }, tx => readSharedSourceRecoveryAuthority(tx, source));
  const input = { ...recovery, ...captured };
  const operation = { ...op, input: { gatewayId: source, sourceRecovery: input } };
  rows.set(`glmOperations/${op.id}`, operation);
  const deps = { store, namespace: "test", sourceSha: oldBootstrapSha, runKubectl: vi.fn(), now: () => now };
  const pod = { metadata: { uid: "source-pod-uid", name: "source-pod" }, spec: { containers: [
    { name: "gateway", image: "old-gateway" }, { name: "gateway-edge", image: "old-edge" },
  ] } };
  const workload = { deploymentName: "source-deployment", deploymentUid: "deployment-uid",
    replicaSetName: "source-replicaset", replicaSetUid: "replicaset-uid" };
  const reserve = () => reserveSharedSourceRecovery(deps, operation, input, pod, workload);
  const fence = async () => (await store.gateways.roots.get(source))?.runtimeRestartFence;

  setReplacementReady(false);
  await expect(reserve()).rejects.toThrow("ready paired Shared replacement");
  expect(await fence()).toBeUndefined();

  setReplacementReady(true);
  await expect(reserve()).resolves.toBeUndefined();
  const owned = await fence();
  expect(owned).toMatchObject({ attemptId: operation.id, phase: "reserved" });

  setReplacementReady(false);
  await expect(reserve()).resolves.toBeUndefined();
  expect(await fence()).toEqual(owned);
});
