/* eslint-disable sonarjs/sql-queries -- Disposable schema and role identifiers use pg.escapeIdentifier. */
import { createHash, randomUUID } from "node:crypto";
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
  createHeldReturnDatabaseBarrier,
  createHeldReturnStoreCustodyVerifier,
} from "./agent-store-credentials.js";

const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;

function roleFor(kind: string, id: string): string {
  return `octogee_${kind}_${createHash("sha256").update(id).digest("hex").slice(0, 24)}`;
}

function dbScope(connectionString: string): string {
  return decodeURIComponent(new URL(connectionString).pathname.slice(1));
}

interface RecordedQuery {
  sql: string;
  params?: unknown[];
  durationMs: number;
}

async function captureQueries<T>(fn: () => Promise<T>): Promise<{ value: T; queries: RecordedQuery[] }> {
  const queries: RecordedQuery[] = [];
  const origQuery = pg.Client.prototype.query;
  const origPoolQuery = pg.Pool.prototype.query;
  const spy = function (this: pg.Client | pg.Pool, textOrConfig: unknown, valuesOrCb?: unknown, cb?: unknown) {
    const sql =
      typeof textOrConfig === "string"
        ? textOrConfig
        : textOrConfig && typeof textOrConfig === "object" && "text" in textOrConfig
          ? String((textOrConfig as { text: unknown }).text)
          : "";
    const params = Array.isArray(valuesOrCb) ? valuesOrCb : undefined;
    const start = performance.now();
    const record = () => {
      queries.push({ sql, params, durationMs: performance.now() - start });
    };
    const orig = this instanceof pg.Pool ? origPoolQuery : origQuery;
    const result = (orig as (...args: unknown[]) => unknown).call(this, textOrConfig, valuesOrCb, cb);
    if (result && typeof (result as Promise<unknown>).finally === "function") {
      return (result as Promise<unknown>).finally(record);
    }
    record();
    return result;
  };
  pg.Client.prototype.query = spy as typeof pg.Client.prototype.query;
  pg.Pool.prototype.query = spy as typeof pg.Pool.prototype.query;
  try {
    const value = await fn();
    return { value, queries };
  } finally {
    pg.Client.prototype.query = origQuery;
    pg.Pool.prototype.query = origPoolQuery;
  }
}

async function createRolesBatch(admin: pg.Client, roles: readonly string[], options = "NOLOGIN"): Promise<void> {
  for (let i = 0; i < roles.length; i += 100) {
    const chunk = roles.slice(i, i + 100);
    const body = chunk.map((r) => `CREATE ROLE ${pg.escapeIdentifier(r)} ${options};`).join(" ");
    await admin.query(`DO $$ BEGIN ${body} END $$;`);
  }
}

async function explain(admin: pg.Client, sql: string, params: unknown[] = []): Promise<string> {
  const res = await admin.query(`EXPLAIN (FORMAT JSON) ${sql}`, params);
  return JSON.stringify(res.rows[0]["QUERY PLAN"], null, 2);
}

describe.skipIf(!dsn)("agent-store catalog SQL scale and semantics", () => {
  const prefix = `ts_scale_${Date.now()}_${randomUUID().slice(0, 6)}`;
  const scope = dsn ? dbScope(dsn) : "";
  const createdRoles: string[] = [];
  const createdSchemas: string[] = [];
  let admin: pg.Client;

  beforeAll(async () => {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
  });

  afterAll(async () => {
    if (!admin) return;
    for (const s of createdSchemas) {
      await admin.query(`DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(s)} CASCADE`);
    }
    for (const r of createdRoles) {
      await admin.query(`DROP ROLE IF EXISTS ${pg.escapeIdentifier(r)}`);
    }
    await admin.end();
  });

  it("uses recursive pg_auth_members traversal instead of pg_has_role over all pg_roles in barrier and custody checks", async () => {
    const uid = `${prefix}_custody_u`;
    const srcGw = `${prefix}-src-gw`;
    const dstGw = `${prefix}-dst-gw`;
    const owner = roleFor("builder", `${scope}:${uid}`);
    const srcLogin = roleFor("gateway", `${scope}:${srcGw}`);
    const dstLogin = roleFor("gateway", `${scope}:${dstGw}`);
    const dstShared = roleFor("shared", `${scope}:${dstGw}`);
    const midInherit = `${prefix}_mid_inherit`;
    const midSet = `${prefix}_mid_set`;
    const writerInherit = `${prefix}_writer_inherit`;
    const writerSet = `${prefix}_writer_set`;
    const nonWriterNoOpt = `${prefix}_nonwriter_noopt`;
    const nonWriterMixed = `${prefix}_nonwriter_mixed`;
    const schema = `${prefix}_custody_schema`;

    const noise: string[] = [];
    for (let i = 0; i < 800; i++) {
      noise.push(roleFor("shared", `${scope}:${prefix}:custody-noise:${i}`));
    }
    createdRoles.push(
      owner, srcLogin, dstLogin, dstShared,
      midInherit, midSet, writerInherit, writerSet, nonWriterNoOpt, nonWriterMixed,
      ...noise,
    );
    createdSchemas.push(schema);

    await createRolesBatch(admin, [owner, dstShared, midInherit, midSet, ...noise], "NOLOGIN");
    for (const r of [srcLogin, dstLogin, writerInherit, writerSet, nonWriterNoOpt, nonWriterMixed]) {
      await admin.query(`CREATE ROLE ${pg.escapeIdentifier(r)} LOGIN`);
    }
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(srcLogin)} WITH INHERIT TRUE, SET TRUE`);
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO CURRENT_USER WITH INHERIT TRUE, SET TRUE`);
    await admin.query(`CREATE SCHEMA ${pg.escapeIdentifier(schema)} AUTHORIZATION ${pg.escapeIdentifier(owner)}`);
    await admin.query(`CREATE TABLE ${pg.escapeIdentifier(schema)}.notes (id int)`);
    await admin.query(`ALTER TABLE ${pg.escapeIdentifier(schema)}.notes OWNER TO ${pg.escapeIdentifier(owner)}`);
    await admin.query("ANALYZE pg_catalog.pg_authid; ANALYZE pg_catalog.pg_auth_members;");

    const operators = (
      await admin.query<{ oid: string; name: string }>(
        "SELECT oid::text, rolname AS name FROM pg_roles WHERE rolname IN (current_user, 'postgres') AND rolcanlogin",
      )
    ).rows;
    const barrier = createHeldReturnDatabaseBarrier(dsn!);
    const scopeInput = { uid, sourceGatewayId: srcGw, schemas: [schema], trustedOperators: operators };

    // 1. Clean state succeeds and emits writersSql without pg_has_role over pg_roles.
    const cleanBarrier = await captureQueries(() => barrier.inspect(scopeInput, async () => {}));
    const writersQuery = cleanBarrier.queries.find((q) => q.sql.includes("pg_write_all_data"));
    expect(writersQuery).toBeDefined();
    expect(writersQuery!.sql).not.toContain("pg_has_role(");
    const writersPlan = await explain(admin, writersQuery!.sql, writersQuery!.params);
    expect(writersPlan).not.toContain("pg_has_role(");

    // 2. Two-hop INHERIT chain -> rejected.
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(midInherit)} WITH INHERIT TRUE, SET FALSE`);
    await admin.query(`GRANT ${pg.escapeIdentifier(midInherit)} TO ${pg.escapeIdentifier(writerInherit)} WITH INHERIT TRUE, SET FALSE`);
    await expect(barrier.inspect(scopeInput, async () => {})).rejects.toThrow(/writer/);
    await admin.query(`REVOKE ${pg.escapeIdentifier(midInherit)} FROM ${pg.escapeIdentifier(writerInherit)}`);

    // 3. Two-hop SET chain -> rejected.
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(midSet)} WITH INHERIT FALSE, SET TRUE`);
    await admin.query(`GRANT ${pg.escapeIdentifier(midSet)} TO ${pg.escapeIdentifier(writerSet)} WITH INHERIT FALSE, SET TRUE`);
    await expect(barrier.inspect(scopeInput, async () => {})).rejects.toThrow(/writer/);
    await admin.query(`REVOKE ${pg.escapeIdentifier(midSet)} FROM ${pg.escapeIdentifier(writerSet)}`);

    // 4. Direct NOINHERIT NOSET -> allowed.
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(nonWriterNoOpt)} WITH INHERIT FALSE, SET FALSE`);
    await expect(barrier.inspect(scopeInput, async () => {})).resolves.toBeDefined();
    await admin.query(`REVOKE ${pg.escapeIdentifier(owner)} FROM ${pg.escapeIdentifier(nonWriterNoOpt)}`);

    // 5. Mixed chain (INHERIT TRUE/SET FALSE -> INHERIT FALSE/SET TRUE) -> allowed.
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(midInherit)} WITH INHERIT TRUE, SET FALSE`);
    await admin.query(`GRANT ${pg.escapeIdentifier(midInherit)} TO ${pg.escapeIdentifier(nonWriterMixed)} WITH INHERIT FALSE, SET TRUE`);
    await expect(barrier.inspect(scopeInput, async () => {})).resolves.toBeDefined();
    await admin.query(`REVOKE ${pg.escapeIdentifier(midInherit)} FROM ${pg.escapeIdentifier(nonWriterMixed)}`);

    // 6. Custody verifier check: emits HELD_RETURN_STORE_CUSTODY without pg_has_role inside target_roles.
    const verifyCustody = createHeldReturnStoreCustodyVerifier(dsn!, { serializeCredentialChanges: true });
    const cleanCustody = await captureQueries(() =>
      verifyCustody({ uid, sourceGatewayId: srcGw, targetGatewayId: dstGw, schemas: [schema] }),
    );
    const custodyQuery = cleanCustody.queries.find((q) => q.sql.includes("target_roles"));
    expect(custodyQuery).toBeDefined();
    expect(custodyQuery!.sql).not.toContain("pg_has_role(roles.target");

    // Target inheriting owner via two-hop INHERIT chain -> rejected.
    await admin.query(`GRANT ${pg.escapeIdentifier(midInherit)} TO ${pg.escapeIdentifier(dstLogin)} WITH INHERIT TRUE, SET FALSE`);
    await expect(
      verifyCustody({ uid, sourceGatewayId: srcGw, targetGatewayId: dstGw, schemas: [schema] }),
    ).rejects.toThrow(/custody|exclusion/);
    await admin.query(`REVOKE ${pg.escapeIdentifier(midInherit)} FROM ${pg.escapeIdentifier(dstLogin)}`);

    // Target that can SET ROLE midInherit, which inherits owner's schema privileges -> rejected.
    await admin.query(`GRANT ${pg.escapeIdentifier(midInherit)} TO ${pg.escapeIdentifier(dstLogin)} WITH INHERIT FALSE, SET TRUE`);
    await expect(
      verifyCustody({ uid, sourceGatewayId: srcGw, targetGatewayId: dstGw, schemas: [schema] }),
    ).rejects.toThrow(/custody|exclusion/);
    await admin.query(`REVOKE ${pg.escapeIdentifier(midInherit)} FROM ${pg.escapeIdentifier(dstLogin)}`);

    // Target with direct NOINHERIT NOSET -> allowed.
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(dstLogin)} WITH INHERIT FALSE, SET FALSE`);
    await expect(
      verifyCustody({ uid, sourceGatewayId: srcGw, targetGatewayId: dstGw, schemas: [schema] }),
    ).resolves.toBeUndefined();
    await admin.query(`REVOKE ${pg.escapeIdentifier(owner)} FROM ${pg.escapeIdentifier(dstLogin)}`);
  }, 60_000);
});
