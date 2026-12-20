/* eslint-disable sonarjs/sql-queries -- Disposable schema and role identifiers use pg.escapeIdentifier. */
import { createHash, randomUUID } from "node:crypto";
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
  assertNoUserAgentStores,
  createAgentStoreOwnershipTransferer,
  createHeldReturnDatabaseBarrier,
  createHeldReturnStoreCustodyVerifier,
  eraseUserAgentStores,
  type AgentStoreErasureTarget,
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

async function grantRolesToCurrentUser(admin: pg.Client, roles: readonly string[]): Promise<void> {
  for (let i = 0; i < roles.length; i += 100) {
    const chunk = roles.slice(i, i + 100);
    const body = chunk.map((r) => `GRANT ${pg.escapeIdentifier(r)} TO CURRENT_USER WITH INHERIT TRUE, SET TRUE;`).join(" ");
    await admin.query(`DO $$ BEGIN ${body} END $$;`);
  }
}

async function explainAnalyze(admin: pg.Client, sql: string, params: unknown[] = []): Promise<{ text: string; execMs: number }> {
  const res = await admin.query<{ "QUERY PLAN": Array<{ "Execution Time": number }> }>(
    `EXPLAIN (ANALYZE, FORMAT JSON) ${sql}`,
    params,
  );
  const plan = res.rows[0]?.["QUERY PLAN"];
  return { text: JSON.stringify(plan, null, 2), execMs: plan?.[0]?.["Execution Time"] ?? Infinity };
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

  it("revokes only read-only rebuild grantees in a single catalog pass without role x class joins", async () => {
    const uid = `${prefix}_ro_owner`;
    const slug = `${prefix.replaceAll("_", "-")}-ro`;
    const owner = roleFor("builder", `${scope}:${uid}`);
    const sourceSlot = roleFor("shared", `${scope}:${prefix}-src`);
    const targetIso = `${prefix}_target_iso`;
    const targetLogin = roleFor("gateway", `${scope}:${targetIso}`);
    const posShared = roleFor("shared", `${scope}:${prefix}-pos-shared`);
    const posBuilder = roleFor("builder", `${scope}:${prefix}-pos-builder`);
    const posSelectOnly = roleFor("shared", `${scope}:${prefix}-pos-selonly`);
    const negCreate = roleFor("shared", `${scope}:${prefix}-neg-create`);
    const negInsert = roleFor("shared", `${scope}:${prefix}-neg-insert`);
    const negCol = roleFor("shared", `${scope}:${prefix}-neg-col`);
    const negGrantOpt = roleFor("shared", `${scope}:${prefix}-neg-grantopt`);
    const negSeq = roleFor("shared", `${scope}:${prefix}-neg-seq`);
    const negLogin = roleFor("shared", `${scope}:${prefix}-neg-login`);
    const negPrefix = `${prefix}_unrelated_role`;
    const schema = `${prefix}_ro_schema`;
    const storeId = randomUUID();

    const noiseRoles: string[] = [];
    for (let i = 0; i < 1200; i++) {
      noiseRoles.push(roleFor(i % 2 === 0 ? "shared" : "builder", `${scope}:${prefix}:ro-noise:${i}`));
    }
    const extraPosRoles = noiseRoles.slice(0, 80);
    const baseRoles = [
      owner, sourceSlot, posShared, posBuilder, posSelectOnly,
      negCreate, negInsert, negCol, negGrantOpt, negSeq, negPrefix,
    ];
    createdRoles.push(...baseRoles, negLogin, targetLogin, ...noiseRoles);
    createdSchemas.push(schema);

    await createRolesBatch(admin, [...baseRoles, ...noiseRoles], "NOLOGIN");
    await admin.query(`CREATE ROLE ${pg.escapeIdentifier(negLogin)} LOGIN`);
    await admin.query(`CREATE ROLE ${pg.escapeIdentifier(targetLogin)} LOGIN`);
    await admin.query(`GRANT ${pg.escapeIdentifier(owner)} TO ${pg.escapeIdentifier(targetLogin)} WITH INHERIT TRUE, SET TRUE`);
    await admin.query(`GRANT ${pg.escapeIdentifier(sourceSlot)} TO CURRENT_USER WITH INHERIT TRUE, SET TRUE`);

    const qs = pg.escapeIdentifier(schema);
    await admin.query(`CREATE SCHEMA ${qs} AUTHORIZATION ${pg.escapeIdentifier(sourceSlot)}`);
    await admin.query(`CREATE TABLE ${qs}.schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, agent_id text)`);
    await admin.query(`CREATE TABLE ${qs}.openclaw_schema_meta (store text NOT NULL, store_id text NOT NULL)`);
    await admin.query(`INSERT INTO ${qs}.schema_meta VALUES ('primary', 'agent', $1)`, [`octogee-${slug}-coach`]);
    await admin.query(`INSERT INTO ${qs}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
    for (let i = 0; i < 20; i++) {
      await admin.query(`CREATE TABLE ${qs}.t_${i} (id bigint PRIMARY KEY, c1 text, c2 text, c3 text, c4 text, c5 text, c6 text, c7 text, c8 text, c9 text)`);
    }
    await admin.query(`CREATE SEQUENCE ${qs}.s_0`);
    await admin.query(`
      DO $$
      DECLARE obj record;
      BEGIN
        FOR obj IN SELECT relname, relkind FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = '${schema}' AND relkind IN ('r','S') LOOP
          IF obj.relkind = 'S' THEN
            EXECUTE format('ALTER SEQUENCE %I.%I OWNER TO %I', '${schema}', obj.relname, '${sourceSlot}');
          ELSE
            EXECUTE format('ALTER TABLE %I.%I OWNER TO %I', '${schema}', obj.relname, '${sourceSlot}');
          END IF;
        END LOOP;
      END $$;
    `);

    const grantList = [
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(posShared)}`,
      `GRANT SELECT ON ALL TABLES IN SCHEMA ${qs} TO ${pg.escapeIdentifier(posShared)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(posBuilder)}`,
      `GRANT SELECT ON ${qs}.t_0 TO ${pg.escapeIdentifier(posBuilder)}`,
      `GRANT SELECT ON ${qs}.t_0 TO ${pg.escapeIdentifier(posSelectOnly)}`,
      `GRANT USAGE, CREATE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negCreate)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negInsert)}`,
      `GRANT INSERT ON ${qs}.t_0 TO ${pg.escapeIdentifier(negInsert)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negCol)}`,
      `GRANT SELECT (c1) ON ${qs}.t_0 TO ${pg.escapeIdentifier(negCol)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negGrantOpt)}`,
      `GRANT SELECT ON ${qs}.t_0 TO ${pg.escapeIdentifier(negGrantOpt)} WITH GRANT OPTION`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negSeq)}`,
      `GRANT SELECT ON ${qs}.s_0 TO ${pg.escapeIdentifier(negSeq)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negLogin)}`,
      `GRANT SELECT ON ${qs}.t_0 TO ${pg.escapeIdentifier(negLogin)}`,
      `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(negPrefix)}`,
      `GRANT SELECT ON ${qs}.t_0 TO ${pg.escapeIdentifier(negPrefix)}`,
      ...extraPosRoles.flatMap((r) => [
        `GRANT USAGE ON SCHEMA ${qs} TO ${pg.escapeIdentifier(r)}`,
        `GRANT SELECT ON ALL TABLES IN SCHEMA ${qs} TO ${pg.escapeIdentifier(r)}`,
      ]),
    ];
    for (const g of grantList) await admin.query(g);
    await admin.query("ANALYZE pg_catalog.pg_namespace; ANALYZE pg_catalog.pg_class; ANALYZE pg_catalog.pg_attribute; ANALYZE pg_catalog.pg_authid;");

    const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => [
      { agentId: `octogee-${slug}-coach`, storeId, schema },
    ]);

    // Transfer fails closed because negative unsafe grants remain, while capturing the real lookup SQL.
    const { queries } = await captureQueries(() =>
      transfer({ uid, slug }, { gatewayClass: "isolated", gatewayId: targetIso }).catch((err: unknown) => err),
    );
    const lookup = queries.find((q) => q.sql.includes("aclexplode(col.attacl)") && q.sql.includes("octogee_(shared|builder)"));
    expect(lookup, "expected READ_ONLY_REBUILD_GRANTEES query to execute").toBeDefined();

    const plan = await explainAnalyze(admin, lookup!.sql, [schema]);
    console.log(`READ_ONLY_REBUILD_GRANTEES explainExec=${plan.execMs.toFixed(2)}ms`);
    expect(plan.text).not.toContain("Anti");
    expect(plan.text.match(/"Relation Name": "pg_attribute"/g)?.length ?? 0).toBeLessThanOrEqual(1);
    expect(plan.execMs).toBeLessThan(100);

    // Confirm positive read-only grantees were returned and negative ones were not.
    const found = await admin.query<{ rolname: string }>(lookup!.sql, [schema]);
    const foundSet = new Set(found.rows.map((r) => r.rolname));
    for (const r of [posShared, posBuilder, posSelectOnly, ...extraPosRoles]) {
      expect(foundSet.has(r), `expected positive role ${r}`).toBe(true);
    }
    for (const r of [sourceSlot, owner, negCreate, negInsert, negCol, negGrantOpt, negSeq, negLogin, negPrefix]) {
      expect(foundSet.has(r), `did not expect negative role ${r}`).toBe(false);
    }
  }, 60_000);

  it("avoids N+1 round-trips across hundreds of shared schemas in assertNoUserAgentStores and eraseUserAgentStores", async () => {
    const aliceUid = `${prefix}_alice_uid`;
    const aliceSlug = `${prefix.replaceAll("_", "-")}-alice`;
    const cleanUid = `${prefix}_clean_uid`;
    const cleanSlug = `${prefix.replaceAll("_", "-")}-clean`;
    const aliceOwner = roleFor("builder", `${scope}:${aliceUid}`);
    const cleanOwner = roleFor("builder", `${scope}:${cleanUid}`);
    const sharedCount = 300;
    const stateCount = 20;
    const sharedRoles: string[] = [];
    for (let i = 0; i < sharedCount + stateCount; i++) {
      sharedRoles.push(roleFor("shared", `${scope}:${prefix}:er-slot:${i}`));
    }
    createdRoles.push(aliceOwner, cleanOwner, ...sharedRoles);
    await createRolesBatch(admin, [aliceOwner, cleanOwner, ...sharedRoles], "NOLOGIN");
    await grantRolesToCurrentUser(admin, [aliceOwner, ...sharedRoles]);

    const aliceSharedSchema = `${prefix}_alice_shared`;
    const aliceBuilderSchema = `${prefix}_alice_builder`;
    createdSchemas.push(aliceSharedSchema, aliceBuilderSchema);

    const seedOne = async (s: string, r: string, agent: string, id: string) => {
      const qs = pg.escapeIdentifier(s);
      const qr = pg.escapeIdentifier(r);
      await admin.query(`CREATE SCHEMA ${qs} AUTHORIZATION ${qr}`);
      await admin.query(`CREATE TABLE ${qs}.schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, agent_id text)`);
      await admin.query(`CREATE TABLE ${qs}.openclaw_schema_meta (store text NOT NULL, store_id text NOT NULL)`);
      await admin.query(`ALTER TABLE ${qs}.schema_meta OWNER TO ${qr}`);
      await admin.query(`ALTER TABLE ${qs}.openclaw_schema_meta OWNER TO ${qr}`);
      await admin.query(`INSERT INTO ${qs}.schema_meta VALUES ('primary', 'agent', $1)`, [agent]);
      await admin.query(`INSERT INTO ${qs}.openclaw_schema_meta VALUES ('agent', $1)`, [id]);
    };

    await seedOne(aliceSharedSchema, sharedRoles[0]!, `octogee-${aliceSlug}-coach`, randomUUID());
    await seedOne(aliceBuilderSchema, aliceOwner, `octogee-${aliceSlug}-proj-p1-coach`, randomUUID());

    // Batch-seed 299 other users' shared schemas.
    for (let start = 1; start < sharedCount; start += 25) {
      const end = Math.min(start + 25, sharedCount);
      const stmts: string[] = [];
      for (let i = start; i < end; i++) {
        const s = `${prefix}_oth_${i}`;
        createdSchemas.push(s);
        const qs = pg.escapeIdentifier(s);
        const qr = pg.escapeIdentifier(sharedRoles[i]!);
        stmts.push(
          `CREATE SCHEMA ${qs} AUTHORIZATION ${qr}; ` +
          `CREATE TABLE ${qs}.schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, agent_id text); ` +
          `CREATE TABLE ${qs}.openclaw_schema_meta (store text NOT NULL, store_id text NOT NULL); ` +
          `ALTER TABLE ${qs}.schema_meta OWNER TO ${qr}; ` +
          `ALTER TABLE ${qs}.openclaw_schema_meta OWNER TO ${qr}; ` +
          `INSERT INTO ${qs}.schema_meta VALUES ('primary', 'agent', 'octogee-other-${i}-coach'); ` +
          `INSERT INTO ${qs}.openclaw_schema_meta VALUES ('agent', '${randomUUID()}');`,
        );
      }
      await admin.query(`DO $$ BEGIN ${stmts.join(" ")} END $$;`);
    }
    for (let i = 0; i < stateCount; i++) {
      const s = `${prefix}_st_${i}`;
      createdSchemas.push(s);
      await admin.query(
        `CREATE SCHEMA ${pg.escapeIdentifier(s)} AUTHORIZATION ${pg.escapeIdentifier(sharedRoles[sharedCount + i]!)}; ` +
        `CREATE TABLE ${pg.escapeIdentifier(s)}.control_state (k text);`,
      );
    }

    const assertClean = await captureQueries(() => assertNoUserAgentStores(dsn!, { uid: cleanUid, slug: cleanSlug }));
    console.log(`assertNoUserAgentStores(clean) across ${sharedCount + stateCount} shared schemas: queries=${assertClean.queries.length}`);
    expect(assertClean.queries.length).toBeLessThanOrEqual(20);

    await expect(assertNoUserAgentStores(dsn!, { uid: aliceUid, slug: aliceSlug })).rejects.toThrow("PostgreSQL agent stores remain");

    let discoveredTargets: AgentStoreErasureTarget[] = [];
    const eraseAlice = await captureQueries(() =>
      eraseUserAgentStores(
        dsn!,
        { uid: aliceUid, slug: aliceSlug },
        {
          assertCurrent: async () => {},
          assertWritersStopped: async () => [],
          bindTargets: async (targets) => {
            discoveredTargets = [...targets];
            return targets;
          },
        },
      ),
    );
    console.log(`eraseUserAgentStores(alice) across ${sharedCount + stateCount} shared schemas: queries=${eraseAlice.queries.length}`);
    expect(discoveredTargets.map((t) => t.namespace).sort()).toEqual([aliceBuilderSchema, aliceSharedSchema].sort());
    // Discovery + dropping only 2 schemas should not issue hundreds of sequential round-trips.
    expect(eraseAlice.queries.length).toBeLessThanOrEqual(80);
    await expect(assertNoUserAgentStores(dsn!, { uid: aliceUid, slug: aliceSlug })).resolves.toBeUndefined();
  }, 60_000);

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
    const writersPlan = await explainAnalyze(admin, writersQuery!.sql, writersQuery!.params);
    console.log(`writersSql explainExec=${writersPlan.execMs.toFixed(2)}ms`);
    expect(writersPlan.text).not.toContain("pg_has_role(");
    expect(writersPlan.execMs).toBeLessThan(50);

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
    const custodyPlan = await explainAnalyze(admin, custodyQuery!.sql, custodyQuery!.params);
    console.log(`HELD_RETURN_STORE_CUSTODY explainExec=${custodyPlan.execMs.toFixed(2)}ms`);
    expect(custodyPlan.execMs).toBeLessThan(50);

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
