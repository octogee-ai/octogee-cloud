import type pg from "pg";
import { describe, expect, it, vi } from "vitest";
import { FenceMismatchError, MissingRecordError } from "../../errors.js";
import type { Revision } from "../../store.js";
import { deleteRecord, revisionFence, updateRecord } from "../records.js";
import {
  DEFAULT_RETRY_POLICY,
  DirectPostgresSession,
  TransactionPostgresSession,
  type PostgresContext,
  type TransactionRunner,
} from "../session.js";
import { createPostgresUserRecordsRepository } from "../user-records.js";
import { column, type TableSpec } from "../values.js";

const rev = (value: string) => value as Revision;

const TABLE: TableSpec = {
  table: "operations",
  aggregate: "operation",
  keyColumns: ["id"],
  columns: [column("id", "text"), column("status", "text")],
};

interface QueryCall {
  readonly text: string;
  readonly values: unknown[];
}

function createFakePool(handler: (text: string, values: unknown[]) => readonly Record<string, unknown>[]) {
  const queries: QueryCall[] = [];
  const connect = vi.fn(async () => {
    throw new Error("pool.connect should not be called on single-statement fast path");
  });
  const pool = {
    query: vi.fn(async (config: { text: string; values: unknown[] }) => {
      queries.push({ text: config.text, values: config.values });
      return { rows: [...handler(config.text, config.values)] };
    }),
    connect,
  } as unknown as pg.Pool;
  return { pool, queries, connect };
}

function createContext(pool: pg.Pool): PostgresContext {
  return {
    pool,
    schema: '"platform"',
    retry: DEFAULT_RETRY_POLICY,
    logger: { warn: vi.fn(), error: vi.fn() },
  };
}

describe("PostgreSQL single-statement fenced mutation fast path", () => {
  it("runs fenced updateRecord directly on DirectPostgresSession without calling runTransaction when a row is updated", async () => {
    const { pool, queries, connect } = createFakePool(() => [{ revision: "2" }]);
    const context = createContext(pool);
    const runTransaction = vi.fn(async () => {
      throw new Error("runTransaction should not be called when the fast path updates a row");
    });
    const session = new DirectPostgresSession(context, runTransaction);

    await updateRecord(
      session,
      "journal.operations.patch",
      { table: TABLE, key: ["op-1"] },
      { status: "running" },
      revisionFence(rev("1")),
    );

    expect(runTransaction).not.toHaveBeenCalled();
    expect(connect).not.toHaveBeenCalled();
    expect(queries).toHaveLength(1);
    expect(queries[0].text).toContain('UPDATE "platform".operations SET status = $1::text WHERE id = $2::text AND revision::text = $3::text RETURNING revision');
    expect(queries[0].values).toEqual(["running", "op-1", "1"]);
  });

  it("falls back to session.atomically when fenced updateRecord matches zero rows and diagnoses MissingRecordError vs FenceMismatchError", async () => {
    const { pool } = createFakePool(() => []);
    const context = createContext(pool);
    const txQueries: QueryCall[] = [];
    let currentRow: Record<string, unknown> | null = null;
    const runTransactionSpy = vi.fn(async (_ctx: PostgresContext, _opts: { readonly label: string }, body: (s: TransactionPostgresSession) => Promise<unknown>) => {
      const client = {
        query: vi.fn(async (config: { text: string; values: unknown[] }) => {
          txQueries.push({ text: config.text, values: config.values });
          if (config.text.startsWith("UPDATE ")) return { rows: [] };
          if (config.text.startsWith("SELECT ")) return { rows: currentRow ? [currentRow] : [] };
          return { rows: [] };
        }),
      } as unknown as pg.PoolClient;
      const txSession = new TransactionPostgresSession(context, client, { label: "test", readOnly: false, attempt: 1 });
      return body(txSession);
    });
    const session = new DirectPostgresSession(context, runTransactionSpy as unknown as TransactionRunner);

    await expect(
      updateRecord(
        session,
        "journal.operations.patch",
        { table: TABLE, key: ["missing-op"] },
        { status: "running" },
        revisionFence(rev("1")),
      ),
    ).rejects.toBeInstanceOf(MissingRecordError);
    expect(runTransactionSpy).toHaveBeenCalledTimes(1);

    currentRow = { revision: "2" };
    await expect(
      updateRecord(
        session,
        "journal.operations.patch",
        { table: TABLE, key: ["op-1"] },
        { status: "running" },
        revisionFence(rev("1")),
      ),
    ).rejects.toMatchObject({ constructor: FenceMismatchError, fence: "revision", expected: "1", actual: "2" });
    expect(runTransactionSpy).toHaveBeenCalledTimes(2);
    expect(txQueries.some((q) => q.text.startsWith("SELECT "))).toBe(true);
  });

  it("runs fenced deleteRecord directly on DirectPostgresSession and falls back to session.atomically only on zero rows", async () => {
    let deleteReturnsRow = true;
    const { pool } = createFakePool(() => (deleteReturnsRow ? [{ deleted: 1 }] : []));
    const context = createContext(pool);
    const runTransactionSpy = vi.fn(async (_ctx: PostgresContext, _opts: { readonly label: string }, body: (s: TransactionPostgresSession) => Promise<unknown>) => {
      const client = {
        query: vi.fn(async (config: { text: string }) => {
          if (config.text.startsWith("DELETE ")) return { rows: [] };
          if (config.text.startsWith("SELECT ")) return { rows: [{ revision: "9" }] };
          return { rows: [] };
        }),
      } as unknown as pg.PoolClient;
      const txSession = new TransactionPostgresSession(context, client, { label: "test", readOnly: false, attempt: 1 });
      return body(txSession);
    });
    const session = new DirectPostgresSession(context, runTransactionSpy as unknown as TransactionRunner);

    await deleteRecord(session, "journal.operations.delete", { table: TABLE, key: ["op-1"] }, revisionFence(rev("1")));
    expect(runTransactionSpy).not.toHaveBeenCalled();

    deleteReturnsRow = false;
    await expect(
      deleteRecord(session, "journal.operations.delete", { table: TABLE, key: ["op-1"] }, revisionFence(rev("1"))),
    ).rejects.toMatchObject({ constructor: FenceMismatchError, fence: "revision", expected: "1", actual: "9" });
    expect(runTransactionSpy).toHaveBeenCalledTimes(1);
  });

  it("runs fenced user-records updates directly on DirectPostgresSession and falls back to session.atomically only on zero rows", async () => {
    let updateReturnsRow = true;
    const { pool, queries } = createFakePool(() => (updateReturnsRow ? [{ revision: "4" }] : []));
    const context = createContext(pool);
    let selectRow: Record<string, unknown> | null = null;
    const runTransactionSpy = vi.fn(async (_ctx: PostgresContext, _opts: { readonly label: string }, body: (s: TransactionPostgresSession) => Promise<unknown>) => {
      const client = {
        query: vi.fn(async (config: { text: string }) => {
          if (config.text.startsWith("UPDATE ") || config.text.startsWith("INSERT ")) return { rows: [] };
          if (config.text.startsWith("SELECT ")) return { rows: selectRow ? [selectRow] : [] };
          return { rows: [] };
        }),
      } as unknown as pg.PoolClient;
      const txSession = new TransactionPostgresSession(context, client, { label: "test", readOnly: false, attempt: 1 });
      return body(txSession);
    });
    const session = new DirectPostgresSession(context, runTransactionSpy as unknown as TransactionRunner);
    const users = createPostgresUserRecordsRepository(session);

    await users.patch("u1", { displayName: "Alice" }, { revision: rev("3") });
    await users.setFence("u1", "restoreFence", { operationId: "op-1" }, "absent");
    await users.admit("u1", {
      slug: "alice",
      persona: { name: "Alice" },
      createdAt: 100,
      provisioningStartedAt: 200,
    });
    expect(runTransactionSpy).not.toHaveBeenCalled();
    expect(queries).toHaveLength(3);

    updateReturnsRow = false;
    selectRow = null;
    await expect(users.patch("missing", { displayName: "Alice" }, { revision: rev("3") })).rejects.toBeInstanceOf(MissingRecordError);
    expect(runTransactionSpy).toHaveBeenCalledTimes(1);

    selectRow = {
      uid: "u1",
      slug: "alice",
      channel_host_user_id: null,
      admitted: true,
      persona: null,
      workspace_id: null,
      role: null,
      created_at: 100,
      updated_at: 100,
      activated_agents: [],
      agent_ids: [],
      revision: "5",
    };
    await expect(users.patch("u1", { displayName: "Alice" }, { revision: rev("3") })).rejects.toMatchObject({
      constructor: FenceMismatchError,
      fence: "revision",
      expected: "3",
      actual: "5",
    });
    expect(runTransactionSpy).toHaveBeenCalledTimes(2);
  });

  it("keeps fenced mutations inside the enclosing TransactionPostgresSession when session.transactional is true", async () => {
    const { pool } = createFakePool(() => {
      throw new Error("pool.query should not be called when inside TransactionPostgresSession");
    });
    const context = createContext(pool);
    const txQueries: QueryCall[] = [];
    let updateMatches = true;
    const client = {
      query: vi.fn(async (config: { text: string; values: unknown[] }) => {
        txQueries.push({ text: config.text, values: config.values });
        if (config.text.startsWith("UPDATE ") || config.text.startsWith("DELETE ")) {
          return { rows: updateMatches ? [{ revision: "2", deleted: 1 }] : [] };
        }
        if (config.text.startsWith("SELECT ")) return { rows: [{ revision: "9" }] };
        return { rows: [] };
      }),
    } as unknown as pg.PoolClient;
    const txSession = new TransactionPostgresSession(context, client, { label: "outer", readOnly: false, attempt: 1 });
    const users = createPostgresUserRecordsRepository(txSession);

    await updateRecord(txSession, "op.patch", { table: TABLE, key: ["op-1"] }, { status: "running" }, revisionFence(rev("1")));
    await deleteRecord(txSession, "op.delete", { table: TABLE, key: ["op-1"] }, revisionFence(rev("2")));
    await users.patch("u1", { displayName: "Alice" }, { revision: rev("1") });
    expect(txQueries).toHaveLength(3);

    updateMatches = false;
    await expect(
      updateRecord(txSession, "op.patch", { table: TABLE, key: ["op-1"] }, { status: "running" }, revisionFence(rev("1"))),
    ).rejects.toMatchObject({ constructor: FenceMismatchError, fence: "revision", expected: "1", actual: "9" });
    expect(txQueries).toHaveLength(5);
  });
});
