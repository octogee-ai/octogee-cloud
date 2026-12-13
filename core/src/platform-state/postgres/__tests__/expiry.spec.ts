import type pg from "pg";
import { describe, expect, it, vi } from "vitest";
import { AlreadyExistsError } from "../../errors.js";
import { sweepExpiredPostgresState } from "../expiry.js";
import { DEFAULT_RETRY_POLICY, type PostgresContext } from "../session.js";

describe("sweepExpiredPostgresState", () => {
  it("executes deleteExpired and purgeChangeLog as single autocommit pool queries without opening transactions", async () => {
    const queries: Array<{ text: string; values: unknown[] }> = [];
    const connect = vi.fn(async () => {
      throw new Error("pool.connect should not be called by sweepExpiredPostgresState");
    });
    const pool = {
      query: vi.fn(async (config: { text: string; values: unknown[] }) => {
        queries.push({ text: config.text, values: config.values });
        if (config.text.includes("DELETE FROM \"platform\".operations")) return { rows: [{ deleted: 1 }, { deleted: 1 }] };
        if (config.text.includes("DELETE FROM \"platform\".gateway_tickets")) return { rows: [{ deleted: 1 }] };
        if (config.text.includes("DELETE FROM \"platform\".control_tickets")) return { rows: [{ deleted: 1 }] };
        return { rows: [] };
      }),
      connect,
    } as unknown as pg.Pool;

    const context: PostgresContext = {
      pool,
      schema: '"platform"',
      retry: DEFAULT_RETRY_POLICY,
      logger: { warn: vi.fn(), error: vi.fn() },
    };

    const result = await sweepExpiredPostgresState(context, 1_000_000, 2);

    expect(connect).not.toHaveBeenCalled();
    expect(result).toEqual({
      operations: 2,
      operationAudits: 0,
      accessGrants: 2,
      modelBrokerUsageEvents: 0,
      subscriptionFlows: 0,
      connectFlows: 0,
    });
    expect(queries.some((q) => q.text.includes("BEGIN"))).toBe(false);
    expect(queries.some((q) => q.text.includes('DELETE FROM "platform".change_log'))).toBe(true);
    const controlTicketQuery = queries.find((q) => q.text.includes('DELETE FROM "platform".control_tickets'));
    expect(controlTicketQuery?.values).toEqual([1_000_000, 1]);
    expect(queries.some((q) => q.text.includes('DELETE FROM "platform".control_sessions'))).toBe(false);
  });

  it("translates write errors on deleteExpired through translateWriteError", async () => {
    const pool = {
      query: vi.fn(async () => {
        throw Object.assign(new Error("unique violation"), { code: "23505", constraint: "operations_pkey" });
      }),
      connect: vi.fn(),
    } as unknown as pg.Pool;

    const context: PostgresContext = {
      pool,
      schema: '"platform"',
      retry: DEFAULT_RETRY_POLICY,
      logger: { warn: vi.fn(), error: vi.fn() },
    };

    await expect(sweepExpiredPostgresState(context, 1_000_000, 10)).rejects.toBeInstanceOf(AlreadyExistsError);
  });
});
