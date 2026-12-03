import { describe, expect, it } from "vitest";
import { completeSharedConfigHistory } from "./initial-shared-config.js";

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
    const chain = [{ id: "move", ...move(a, b, 10) }, old];
    expect(completeSharedConfigHistory(chain, b, 1)).toBe(false);
    expect(completeSharedConfigHistory(chain, b, 1, "old")).toBe(true);
    expect(completeSharedConfigHistory([...chain, { ...old, id: "ambiguous" }], b, 1, "old")).toBe(false);
    expect(completeSharedConfigHistory([chain[0], { ...old, sourceRuntimeRecovery: { sharedSourceRollback: "started" } }], b, 1, "old")).toBe(false);
    expect(completeSharedConfigHistory([chain[0], { ...old, sourceRuntimeRecovery: { sharedSourceRollback: "complete", expectedSystemConfigCommit: "root" } }], b, 1, "old")).toBe(false);
  });

  it("blocks a prior isolated path or persisted config receipt", () => {
    expect(completeSharedConfigHistory([move("isolated", c, 20)], c, 1)).toBe(false);
    expect(completeSharedConfigHistory([{ ...move(a, b, 10), restoreAttempt: { expectedSystemConfigCommit: "old" } }], b, 1)).toBe(false);
  });
});
