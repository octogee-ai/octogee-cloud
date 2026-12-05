import type { PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { describe, expect, it, vi } from "vitest";
import { createPairedSharedRuntimeComparison, hasPairedSharedRuntimeAuthority } from "./paired-shared-runtime-comparison.js";
import { readSharedNativeRuntimeFingerprint } from "./shared-native-runtime-fingerprint.js";
import type { VerifiedOpenClawBuild } from "./verified-openclaw-build.js";

vi.mock("./shared-native-runtime-fingerprint.js", () => ({ readSharedNativeRuntimeFingerprint: vi.fn() }));

const now = 1_800_000_000_000;
const sourceId = "shared-source";
const targetId = "shared-target";
const sourcePayload: ReleasePayload = { imageRepository: "registry.example/octogee-gateway",
  imageTag: `aaaaaaa-oc1.0.0@sha256:${"a".repeat(64)}`, openclawSourceSha: "c".repeat(40) };
const targetPayload: ReleasePayload = { ...sourcePayload, imageTag: `bbbbbbb-oc1.0.0@sha256:${"b".repeat(64)}` };

function build(id: string, release: number, payload: ReleasePayload): VerifiedOpenClawBuild {
  const digest = payload.imageTag.split("@")[1]!;
  return { release, openclawSourceSha: payload.openclawSourceSha!, payloadHash: releasePayloadHash(payload),
    imageDigest: digest, isolatedImageDigest: null, observedImageReference: `${payload.imageRepository}@${digest}`,
    observedSharedPod: { name: `${id}-pod`, uid: `${id}-uid` }, observedSharedContainerId: `containerd://${id}` };
}

function fixture() {
  const source = build(sourceId, 2, sourcePayload), target = build(targetId, 3, targetPayload);
  const sourceRoot = { gatewayId: sourceId, gatewayClass: "shared", desiredStatus: "draining", liveRelease: 2, latestRelease: 2, desiredRelease: 2,
    ownerUid: null, builderSlug: null, runtimeRestartFence: undefined as object | undefined };
  const targetRoot = { ...sourceRoot, gatewayId: targetId, desiredStatus: "running", liveRelease: 3, latestRelease: 3, desiredRelease: 3 };
  const replacements = [{ sourceGatewayId: sourceId, targetGatewayId: targetId }];
  const recovery = { kind: "restart-gateway", status: "succeeded", input: { gatewayId: sourceId,
    sourceRecovery: { payload: sourcePayload, pairedRelease: { payload: targetPayload } } },
    sourceRuntimeRecovery: { gatewayId: sourceId, release: { release: 2 }, managementHealth: { health: true } } };
  const roots = { get: vi.fn(async (id: string) => id === sourceId ? sourceRoot : id === targetId ? targetRoot : null) };
  const tx = {
    gateways: { roots, releases: { get: vi.fn(async (id: string, release: number) => {
      if (id === sourceId && release === 2) return { createdBy: "repair", payload: sourcePayload, payloadHash: source.payloadHash };
      return id === targetId && release === 3 ? { payload: targetPayload, payloadHash: target.payloadHash } : null;
    }) } },
    controllerState: { sharedPoolScaler: { get: vi.fn(async () => ({ replacements })) } },
    journal: { operations: { get: vi.fn(async () => recovery) } },
    fleetRegistry: { get: vi.fn(async () => ({ gatewayId: targetId, release: 3, lifecycle: "serving",
      heartbeat: { status: "ready", lastHeartbeatAt: now }, kubernetes: { status: "ready", readyPods: 1, totalPods: 1, observedAt: now } })) },
  } as unknown as PlatformStateTransaction;
  const input = { fromGatewayId: sourceId, toGatewayId: targetId, source, target };
  const verify = (change = {}) => hasPairedSharedRuntimeAuthority(tx, { ...input, ...change }, now);
  return { source, target, sourceRoot, targetRoot, replacements, recovery, verify, tx, input };
}

describe("paired Shared recovery Native runtime proof", () => {
  it("requires the observed artifacts from the successful, exact paired recovery", async () => {
    const f = fixture();
    await expect(f.verify()).resolves.toBe(true);
    await expect(f.verify({ target: { ...f.target, payloadHash: f.source.payloadHash } })).resolves.toBe(false);
    f.replacements[0]!.targetGatewayId = "shared-other";
    await expect(f.verify()).resolves.toBe(false);
  });

  it("refuses lost or superseded source authority", async () => {
    const f = fixture();
    f.recovery.status = "failed";
    await expect(f.verify()).resolves.toBe(false);
    f.recovery.status = "succeeded";
    f.sourceRoot.latestRelease += 1;
    await expect(f.verify()).resolves.toBe(false);
  });

  it("reuses a matched fingerprint only for the same observed container instances", async () => {
    const f = fixture();
    const clock = vi.spyOn(Date, "now").mockReturnValue(now);
    try {
      vi.mocked(readSharedNativeRuntimeFingerprint).mockReset().mockResolvedValue("matching-runtime");
      const store = { transaction: async (_options: unknown, task: (tx: PlatformStateTransaction) => Promise<boolean>) => task(f.tx) };
      const runKubectl = vi.fn(async (args: string[]) => {
        const observed = args.some(arg => arg.endsWith(sourceId)) ? f.source : f.target;
        const { uid, name } = observed.observedSharedPod!;
        return { code: 0, stderr: "", stdout: JSON.stringify({ items: [{
          metadata: { name, uid },
          status: { phase: "Running", podIP: "192.0.2.5", conditions: [{ type: "Ready", status: "True" }],
            containerStatuses: [{ name: "gateway", imageID: observed.observedImageReference, containerID: observed.observedSharedContainerId,
              state: { running: {} } }] },
        }] }) };
      });
      const compare = createPairedSharedRuntimeComparison({ store: store as Pick<PlatformStateStore, "transaction">, runKubectl,
        namespace: "fixture", log: vi.fn() });
      await expect(compare(f.input)).resolves.toBe("same");
      await expect(compare(f.input)).resolves.toBe("same");
      expect(readSharedNativeRuntimeFingerprint).toHaveBeenCalledTimes(2);
      await expect(compare({ ...f.input, source: { ...f.source, observedSharedContainerId: "containerd://new" } })).resolves.toBe("unavailable");
      expect(readSharedNativeRuntimeFingerprint).toHaveBeenCalledTimes(4);
    } finally {
      clock.mockRestore();
    }
  });
});
