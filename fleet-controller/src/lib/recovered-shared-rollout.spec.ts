import { describe, expect, it, vi } from "vitest";
import type { GatewayRoot, OperationRecord, PlatformStateStore } from "@octogee/core/platform-state";
import type { ReleasePayload } from "@octogee/shared/types/gateway-releases";
import type { SurgePod } from "../surge-user-handoff.js";
import { recoveredSharedSurgeBuildMatches } from "./recovered-shared-rollout.js";
import { rolloutConvergenceTimeoutMessage } from "./rollout-convergence-timeout.js";

const gatewayId = "shared-source";
const digest = `sha256:${"a".repeat(64)}`;
const target: ReleasePayload = { imageRepository: "registry.example/octogee-gateway",
  imageTag: `abcdef0@${digest}`, openclawSourceSha: "b".repeat(40) };
const observed = `${target.imageRepository}@${digest}`;
const staleImage = `${target.imageRepository}@sha256:${"f".repeat(64)}`;
const sourcePod: SurgePod = { uid: "original", name: "original-pod", podIP: "10.0.0.1", ready: true,
  terminating: false, crashLooping: false, gatewayContainerRunning: true,
  image: `${target.imageRepository}:${target.imageTag}`, observedGatewayImage: observed };
const targetPod: SurgePod = { ...sourcePod, uid: "target", name: "target-pod", podIP: "10.0.0.2", ready: false };

function fixture() {
  const root = { gatewayId, gatewayClass: "shared", desiredStatus: "draining", latestRelease: 2, liveRelease: 1, desiredRelease: 2 } as GatewayRoot;
  const rollout: OperationRecord = { id: "linked-rollout", kind: "rollout", status: "running",
    origin: "operator", createdBy: "recovery", createdAt: 5, startedAt: 6, completedAt: null, steps: [],
    input: { gatewayId, targetRelease: 2, imageTag: target.imageTag, imageRepository: target.imageRepository } };
  const recovery: OperationRecord = { id: "recovery", kind: "restart-gateway", status: "succeeded",
    origin: "operator", createdBy: "operator", createdAt: 1, startedAt: 2, completedAt: 4, steps: [],
    input: { gatewayId, sourceRecovery: { payload: target } },
    sourceRuntimeRecovery: { gatewayId, podUid: sourcePod.uid, release: { operationId: rollout.id, release: 2 },
      installedImage: { podUid: sourcePod.uid, gatewayImageId: observed },
      managementHealth: { attemptId: "recovery", health: true } } };
  const ledger = { listByKind: vi.fn(async () => [rollout]), get: vi.fn<(id: string) => Promise<OperationRecord | null>>(async () => recovery) };
  const migrationId = `surge-${gatewayId}-${targetPod.uid}`;
  const custody = { gatewayId, uid: "synthetic-user", slug: "fixture", state: "quiescing", updatedByOperationId: migrationId,
    sharedSurgeForwardRecovery: { operationId: migrationId, targetPodUid: targetPod.uid, receivingPodUid: targetPod.uid } };
  const assignments = { list: vi.fn(async () => [custody]) };
  const candidateUser = { gateway: { gatewayId }, slug: custody.slug, fences: { migration: { operationId: migrationId, state: "moving" } } };
  const repositories = { journal: { operations: ledger }, gateways: {
    roots: { get: vi.fn(async () => root) }, releases: { get: vi.fn(async () => ({ createdBy: recovery.id })) }, assignments,
  }, users: { records: { get: vi.fn(async () => candidateUser) } } };
  const store = { ...repositories,
    transaction: (_options: unknown, callback: (tx: typeof repositories) => unknown) => callback(repositories),
  } as unknown as PlatformStateStore;
  const original = { root, target, healthyBuild: target.openclawSourceSha, sourcePod, targetPod };
  const matches = (options: Partial<typeof original> = {}) => recoveredSharedSurgeBuildMatches(store, { ...original, ...options });
  return { ledger, rollout, recovery, matches, assignments, custody };
}

function timedOutRollout(f: ReturnType<typeof fixture>, timeoutMs: number): OperationRecord {
  const message = rolloutConvergenceTimeoutMessage(gatewayId, target.imageTag, timeoutMs) + " — last status: converging r1 → r2";
  return { ...f.rollout, status: "failed", completedAt: 30, error: message,
    steps: [{ name: "release-roll", status: "failed", startedAt: 6, completedAt: 30, error: message }] };
}

function terminalFixture(rolloutPatch?: Partial<OperationRecord>, timeoutMs = 2_700_000) {
  const f = fixture();
  const terminal = { ...timedOutRollout(f, timeoutMs), ...rolloutPatch };
  f.ledger.listByKind.mockResolvedValue([]);
  f.ledger.get.mockImplementation(async id => id === terminal.id ? terminal : f.recovery);
  return f;
}

describe("recovered Shared surge build proof", () => {
  it("proves both observed image digests against the recovery that owns the running rollout", async () => {
    const { matches, ledger } = fixture();
    await expect(matches()).resolves.toBe(true);
    expect(ledger.get).toHaveBeenCalledWith("recovery");
  });

  it("fails closed without the exact recovered Pod, installed digests, and healthy OpenClaw build", async () => {
    const { matches } = fixture();
    await expect(matches({ sourcePod: { ...sourcePod, uid: "another-source" } })).resolves.toBe(false);
    await expect(matches({ targetPod: { ...targetPod, observedGatewayImage: staleImage } })).resolves.toBe(false);
    await expect(matches({ targetPod: { ...targetPod, observedGatewayImage: undefined } })).resolves.toBe(false);
    await expect(matches({ healthyBuild: "c".repeat(40) })).resolves.toBe(false);
  });

  it("requires a unique rollout and its exact successful recovery receipt", async () => {
    const { matches, rollout, ledger, recovery } = fixture();
    ledger.listByKind.mockResolvedValueOnce([rollout, { ...rollout, id: "other-rollout" }]);
    await expect(matches()).resolves.toBe(false);
    ledger.get.mockResolvedValueOnce({ ...recovery, status: "failed" });
    await expect(matches()).resolves.toBe(false);
    ledger.get.mockResolvedValueOnce({ ...recovery, sourceRuntimeRecovery: {
      ...recovery.sourceRuntimeRecovery, release: { operationId: "other-rollout", release: 2 },
    } });
    await expect(matches()).resolves.toBe(false);
    ledger.get.mockResolvedValueOnce({ ...recovery, sourceRuntimeRecovery: {
      ...recovery.sourceRuntimeRecovery, installedImage: { podUid: sourcePod.uid, gatewayImageId: staleImage },
    } });
    await expect(matches()).resolves.toBe(false);
  });

  it.each([2_700_000, 3_000_000])("continues the same durably owned Shared surge after a %dms convergence timeout", async timeoutMs => {
    const f = terminalFixture(undefined, timeoutMs);
    await expect(f.matches()).resolves.toBe(true);
  });

  it("refuses a timed-out rollout without the forward marker for the current receiving Pod", async () => {
    const f = terminalFixture();
    f.assignments.list.mockResolvedValueOnce([]);
    await expect(f.matches()).resolves.toBe(false);
    f.custody.sharedSurgeForwardRecovery.receivingPodUid = "another-pod";
    await expect(f.matches()).resolves.toBe(false);
  });

  it("refuses a failed rollout with a different error or a competing active rollout", async () => {
    await expect(terminalFixture({ error: "desired authority lost" }).matches()).resolves.toBe(false);
    const f = terminalFixture();
    f.ledger.listByKind.mockResolvedValue([{ ...f.rollout, id: "competing-rollout", status: "pending", input: { ...f.rollout.input, targetRelease: 3 } }]);
    await expect(f.matches()).resolves.toBe(false);
  });
});
