import type { PlatformStateStore } from "@octogee/core/platform-state";
import { describe, expect, it, vi } from "vitest";
import { completeSharedConfigHistory, readInitialSharedConfigSource } from "./initial-shared-config.js";

const a = "shared-111111111111";
const b = "shared-222222222222";
const c = "shared-333333333333";
const move = (fromGatewayId: string, toGatewayId: string, at: number) => ({
  kind: "migrate-user", status: "succeeded", cutoverCommittedAt: at, input: { fromGatewayId, toGatewayId },
});

describe("initial Shared config history", () => {
  it("requires every historical epoch from the first Shared placement through the exact source", () => {
    expect(completeSharedConfigHistory([move(b, c, 20), move(a, b, 10)], c, 2)).toBe(true);
    expect(completeSharedConfigHistory([move(b, c, 20)], c, 2)).toBe(false);
    expect(completeSharedConfigHistory([move(a, b, 10), move(a, c, 20)], c, 2)).toBe(false);
    expect(completeSharedConfigHistory([move(a, b, 10), move(b, c, 10)], c, 2)).toBe(false);
  });

  it("accepts only the exact proven predecessor's compensated pre-save attempt", () => {
    const old = { id: "old", kind: "migrate-user", status: "failed", input: { fromGatewayId: a, toGatewayId: b },
      sourceRuntimeRecovery: { sharedSourceRollback: "complete" } };
    const older = { id: "older", kind: "migrate-user", status: "failed", input: { fromGatewayId: a, toGatewayId: b },
      sourceRuntimeRecovery: { sharedSourceRollback: "complete" } };
    const chain = [{ id: "move", ...move(a, b, 10) }, old];
    expect(completeSharedConfigHistory(chain, b, 1)).toBe(false);
    expect(completeSharedConfigHistory(chain, b, 1, "old")).toBe(true);
    expect(completeSharedConfigHistory([...chain, older], b, 1, "old")).toBe(false);
    expect(completeSharedConfigHistory([...chain, older], b, 1, new Set(["old", "older"]))).toBe(true);
    expect(completeSharedConfigHistory([...chain, { ...old, id: "ambiguous" }], b, 1, "old")).toBe(false);
    expect(completeSharedConfigHistory([chain[0], { ...old, sourceRuntimeRecovery: { sharedSourceRollback: "started" } }], b, 1, "old")).toBe(false);
    expect(completeSharedConfigHistory([chain[0], { ...old, sourceRuntimeRecovery: { sharedSourceRollback: "complete", expectedSystemConfigCommit: "root" } }], b, 1, "old")).toBe(false);
  });

  it("blocks a prior isolated path or persisted config receipt", () => {
    expect(completeSharedConfigHistory([move("isolated", c, 20)], c, 1)).toBe(false);
    expect(completeSharedConfigHistory([{ ...move(a, b, 10), restoreAttempt: { expectedSystemConfigCommit: "old" } }], b, 1)).toBe(false);
  });
});

describe("initial Shared config current source admission", () => {
  function sourceFixture() {
    const input = { uid: "uid-alice", slug: "alice", gatewayId: b, sourcePodUid: "pod-blue",
      operationId: "new", claimStartedAt: 100 };
    const op = { id: input.operationId, kind: "migrate-user", origin: "automatic", status: "running", startedAt: 100,
      input: { uid: input.uid, userSlug: input.slug, fromGatewayId: b, sourcePodUid: input.sourcePodUid,
        expectedSourceEpoch: 1, durableRebuild: true } };
    const assignment = { uid: input.uid, slug: input.slug, gatewayId: b, epoch: 1, state: "quiescing", updatedByOperationId: "new" };
    const owner = { uid: input.uid, slug: input.slug, admitted: true, gateway: { gatewayId: b },
      openclaw: { status: "complete" }, accountLifecycle: null, activationLease: { status: "parked" }, createdAt: 5,
      provisioning: { startedAt: 10, gitCreatedAt: 20 }, home: {}, fences: { migration: { operationId: "new" } } };
    const root = { gatewayClass: "shared" };
    const moves = [{ id: "prior", ...move(a, b, 50) }];
    const tx = {
      journal: { operations: { get: vi.fn(async () => op), listForUid: vi.fn(async () => moves) } },
      users: { records: { get: vi.fn(async () => owner) } },
      gateways: { assignments: { listForUid: vi.fn(async () => [assignment]) }, roots: { get: vi.fn(async () => root) } },
    };
    const transaction = vi.fn(async (_: unknown, work: (current: typeof tx) => Promise<unknown>) => work(tx));
    const run = () => readInitialSharedConfigSource({ transaction } as unknown as PlatformStateStore, input);
    return { input, op, assignment, owner, root, tx, transaction, run };
  }

  it("binds original provisioning to the active claimed quiesced source in a read-only transaction", async () => {
    const f = sourceFixture();
    await expect(f.run()).resolves.toEqual({ startedAt: 10, gitCreatedAt: 20 });
    expect(f.transaction).toHaveBeenCalledWith({ label: "initial-shared-config.source", readOnly: true }, expect.any(Function));
  });

  it("rejects stale scope, another move, foreign pods, non-Shared and retained-home ownership", async () => {
    const changes = [
      (f: ReturnType<typeof sourceFixture>) => { f.op.startedAt++; },
      (f: ReturnType<typeof sourceFixture>) => { f.op.input.sourcePodUid = "other-pod"; },
      (f: ReturnType<typeof sourceFixture>) => { f.assignment.epoch++; },
      (f: ReturnType<typeof sourceFixture>) => { f.assignment.updatedByOperationId = "other-operation"; },
      (f: ReturnType<typeof sourceFixture>) => { f.root.gatewayClass = "isolated"; },
      (f: ReturnType<typeof sourceFixture>) => { f.owner.home = { homeArchive: {} }; },
      (f: ReturnType<typeof sourceFixture>) => { f.owner.provisioning.gitCreatedAt = 2; },
      (f: ReturnType<typeof sourceFixture>) => { f.owner.fences = Object.assign(f.owner.fences, { restoreFence: {} }); },
      (f: ReturnType<typeof sourceFixture>) => { Object.assign(f.op.input, { sharedRebuildRetryOf: "missing-parent" }); },
    ];
    for (const change of changes) {
      const f = sourceFixture();
      change(f);
      await expect(f.run()).resolves.toBeNull();
    }
  });
});
