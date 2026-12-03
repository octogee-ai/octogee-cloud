import express from "express";
import request from "supertest";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { FLEET, harness, send } from "@octogee/core-testing/admin-dry-run-app";
import { DurableRebuildRollbackRefused, requestDurableRebuildRollback } from "./durable-user-rebuild.js";

vi.mock("./durable-user-rebuild.js", async importOriginal => ({
  ...await importOriginal<typeof import("./durable-user-rebuild.js")>(),
  requestDurableRebuildRollback: vi.fn(),
}));

const operationId = `rebuild-${"a".repeat(64)}`;
const path = `/operations/${operationId}/rollback-durable-rebuild`;
const plan = {
  operationId, uid: "uid-ada", sourceGatewayId: "iso-ada", targetGatewayId: "iso-ada-replacement",
  sourceAssignmentEpoch: 1, targetAssignmentEpoch: 2, parkedAt: 1_000_000,
};
const confirm = (body: Record<string, unknown>) => ({ method: "post" as const, path, body });
const reason = "Return the disposable Builder to its retained source";

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(requestDurableRebuildRollback).mockResolvedValue(plan);
});

describe("parked durable rebuild rollback", () => {
  it("returns a read-only exact rollback plan", async () => {
    const h = harness(FLEET);
    const before = h.snapshot();
    const response = await request(h.app).get(path).expect(200);
    expect(response.headers["cache-control"]).toBe("no-store");
    expect(response.body).toEqual(plan);
    expect(requestDurableRebuildRollback).toHaveBeenCalledExactlyOnceWith(
      expect.anything(), { operationId, now: expect.any(Number) },
    );
    expect(h.snapshot()).toBe(before);
  });

  it("applies the exact approved plan and journals the authenticated operator", async () => {
    const h = harness(FLEET);
    await send(h.app, confirm({ plan, reason }), false).expect(202);
    const { operationId: approvedOperationId, ...approval } = plan;
    expect(requestDurableRebuildRollback).toHaveBeenCalledExactlyOnceWith(expect.anything(), {
      operationId: approvedOperationId, now: expect.any(Number),
      approval: { ...approval, actor: "operator", reason, auditId: expect.any(String) },
    });
    const audits = [...h.records.values()].filter(row => row.recordType === "audit");
    expect(audits).toEqual([expect.objectContaining({
      actor: "operator", why: reason, target: plan, status: "completed",
      mutation: { kind: "rollback-durable-rebuild", ...plan },
    })]);
  });

  it("rejects a malformed cross-operation confirmation before requesting rollback", async () => {
    const h = harness(FLEET);
    const before = h.snapshot();
    await send(h.app, confirm({ plan: { ...plan, operationId: `rebuild-${"b".repeat(64)}` }, reason }), false).expect(400);
    await send(h.app, confirm({ plan, reason: "" }), false).expect(400);
    expect(requestDurableRebuildRollback).not.toHaveBeenCalled();
    expect(h.snapshot()).toBe(before);
  });

  it("requires an authenticated operator for planning and confirmation", async () => {
    const h = harness(FLEET);
    const anonymous = express();
    anonymous.use(express.json());
    anonymous.use((req, _res, next) => {
      Object.assign(req, { isAdmin: true });
      next();
    });
    anonymous.use(h.router);
    await request(anonymous).get(path).expect(403);
    await send(anonymous, confirm({ plan, reason }), false).expect(403);
    expect(requestDurableRebuildRollback).not.toHaveBeenCalled();
  });

  it("reports a custody refusal and never reports a successful rollback", async () => {
    const h = harness(FLEET);
    await send(h.app, confirm({ plan, reason }), true).expect(200);
    expect(requestDurableRebuildRollback).not.toHaveBeenCalled();
    vi.mocked(requestDurableRebuildRollback).mockRejectedValueOnce(new DurableRebuildRollbackRefused("Destination acknowledged restore"));
    const response = await send(h.app, confirm({ plan, reason }), false).expect(409);
    expect(response.body.error).toBe("Destination acknowledged restore");
  });
});
