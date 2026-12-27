import { randomUUID } from "node:crypto";
import pg from "pg";
import { afterEach, describe, expect, it } from "vitest";
import { assertPlatformCutoverImported } from "../migrate-from-environment.js";
import { migratePlatformState } from "../migrate.js";
import { PLATFORM_STATE_MIGRATIONS } from "../migrations.js";
import { createPostgresPlatformStateStore } from "../store.js";
import { dsn, newPool, newSchemaName, operation } from "./fixtures/harness.js";

const LATEST = PLATFORM_STATE_MIGRATIONS[PLATFORM_STATE_MIGRATIONS.length - 1].version;
const ALL_VERSIONS = PLATFORM_STATE_MIGRATIONS.map((migration) => migration.version);

describe.skipIf(!dsn)("migratePlatformState", () => {
  const cleanups: (() => Promise<void>)[] = [];

  afterEach(async () => {
    for (const cleanup of cleanups.splice(0).reverse()) await cleanup();
  });

  function isolated(): { pool: pg.Pool; schema: string } {
    const pool = newPool();
    const schema = newSchemaName();
    cleanups.push(async () => {
      await pool.query(`DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(schema)} CASCADE`);
      await pool.end();
    });
    return { pool, schema };
  }

  async function tables(pool: pg.Pool, schema: string): Promise<string[]> {
    const { rows } = await pool.query<{ table_name: string }>(
      "SELECT table_name FROM information_schema.tables WHERE table_schema = $1 ORDER BY table_name",
      [schema],
    );
    return rows.map((row) => row.table_name);
  }

  async function runtimeRole(admin: pg.Pool, schema: string): Promise<{ role: string; runtime: pg.Pool }> {
    const role = `platform_runtime_${randomUUID().replaceAll("-", "")}`;
    await admin.query(`CREATE ROLE ${pg.escapeIdentifier(role)} LOGIN PASSWORD 'localonly'`);
    const url = new URL(dsn as string);
    url.username = role;
    url.password = "localonly";
    const runtime = new pg.Pool({ connectionString: url.toString(), max: 4 });
    cleanups.push(async () => {
      await runtime.end();
      await admin.query(`DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(schema)} CASCADE`);
      await admin.query(`DROP ROLE ${pg.escapeIdentifier(role)}`);
    });
    return { role, runtime };
  }

  it("gives the runtime role enough access to drive the store", async () => {
    const { pool, schema } = isolated();
    const { role, runtime } = await runtimeRole(pool, schema);

    await migratePlatformState(pool, { schema, runtimeRole: role });

    const store = createPostgresPlatformStateStore({ pool: runtime, schema });
    const record = operation();
    await store.journal.operations.create(record);
    await expect(store.journal.operations.get(record.id)).resolves.toMatchObject({ id: record.id });
    await store.close();
  });

  it("lets the runtime role read the deployment target but never change it", async () => {
    const { pool, schema } = isolated();
    const { role, runtime } = await runtimeRole(pool, schema);
    const table = `${pg.escapeIdentifier(schema)}.platform_deployment_target`;

    await migratePlatformState(pool, { schema, deploymentTargetId: "test-central", runtimeRole: role });

    await expect(runtime.query(`SELECT target_id FROM ${table}`)).resolves.toMatchObject({ rows: [{ target_id: "test-central" }] });
    await expect(runtime.query(`UPDATE ${table} SET target_id = 'prod-central'`)).rejects.toMatchObject({ code: "42501" });
    await expect(runtime.query(`DELETE FROM ${table}`)).rejects.toMatchObject({ code: "42501" });
  });

  it("holds production shipment until its bound database has a completed nonempty import", async () => {
    const { pool, schema } = isolated();
    const ledger = pg.escapeIdentifier(`${schema}_cutover`);
    await migratePlatformState(pool, { schema, deploymentTargetId: "prod-central" });
    const requireImport = () => assertPlatformCutoverImported(pool, "prod-central", "octogee", schema);
    await expect(requireImport()).rejects.toThrow("no completed platform state import for prod-central");
    try {
      await pool.query(`CREATE SCHEMA ${ledger};
        CREATE TABLE ${ledger}.import_ledger (
          singleton boolean PRIMARY KEY DEFAULT true, target_id text, source_project text, row_count bigint, completed_at bigint
        )`);
      await pool.query(`INSERT INTO ${ledger}.import_ledger (target_id, source_project, row_count, completed_at) VALUES ('prod-central', 'octogee-test', 10, 1000)`);
      await expect(requireImport()).rejects.toThrow("no completed platform state import for prod-central");
      await pool.query(`UPDATE ${ledger}.import_ledger SET source_project = 'octogee', row_count = 0`);
      await expect(requireImport()).rejects.toThrow("no completed platform state import for prod-central");
      await pool.query(`UPDATE ${ledger}.import_ledger SET row_count = 10`);
      await expect(requireImport()).resolves.toBeUndefined();
    } finally {
      await pool.query(`DROP SCHEMA IF EXISTS ${ledger} CASCADE`);
    }
  });

  it("keeps schema changes and migration history away from the runtime role", async () => {
    const { pool, schema } = isolated();
    const { role, runtime } = await runtimeRole(pool, schema);
    const qualified = pg.escapeIdentifier(schema);

    await migratePlatformState(pool, { schema, runtimeRole: role });

    await expect(runtime.query(`CREATE TABLE ${qualified}.intruder (id int)`)).rejects.toMatchObject({ code: "42501" });
    await expect(runtime.query(`DROP TABLE ${qualified}.operations`)).rejects.toMatchObject({ code: "42501" });
    await expect(runtime.query(`DELETE FROM ${qualified}.platform_state_migrations`)).rejects.toMatchObject({ code: "42501" });
  });

  it("extends runtime access to tables added by later migrations", async () => {
    const { pool, schema } = isolated();
    const { role, runtime } = await runtimeRole(pool, schema);

    await migratePlatformState(pool, { schema, through: 1, runtimeRole: role });
    await migratePlatformState(pool, { schema, runtimeRole: role });

    const { rows } = await pool.query<{ table_name: string }>(
      "SELECT table_name FROM information_schema.tables WHERE table_schema = $1 AND table_name <> 'platform_state_migrations'",
      [schema],
    );
    expect(rows.length).toBeGreaterThan(0);
    for (const { table_name: table } of rows) {
      await expect(runtime.query(`SELECT 1 FROM ${pg.escapeIdentifier(schema)}.${pg.escapeIdentifier(table)} LIMIT 1`)).resolves.toBeDefined();
    }
  });

  it("applies nothing when the runtime role does not exist", async () => {
    const { pool, schema } = isolated();

    await expect(migratePlatformState(pool, { schema, runtimeRole: "no_such_role" })).rejects.toMatchObject({ code: "42704" });

    expect(await tables(pool, schema)).toEqual([]);
  });

  it("applies every migration once and records each in the migrations table", async () => {
    const { pool, schema } = isolated();

    const first = await migratePlatformState(pool, { schema });
    const second = await migratePlatformState(pool, { schema });

    expect(first).toEqual({ applied: ALL_VERSIONS, version: LATEST });
    expect(second).toEqual({ applied: [], version: LATEST });
    const { rows } = await pool.query(
      `SELECT version, name FROM ${pg.escapeIdentifier(schema)}.platform_state_migrations ORDER BY version`,
    );
    expect(rows).toEqual(PLATFORM_STATE_MIGRATIONS.map(({ version, name }) => ({ version, name })));
  });

  it("keeps retired project stores scoped to their account across an older migration target", async () => {
    const { pool, schema } = isolated();
    const { role, runtime } = await runtimeRole(pool, schema);
    const db = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 41, runtimeRole: role });
    await runtime.query(`INSERT INTO ${db}.users (uid) VALUES ('u1'), ('u10')`);
    const upgraded = await migratePlatformState(pool, { schema, through: 42, runtimeRole: role });
    expect(upgraded.applied).toEqual([42]);
    await runtime.query(`INSERT INTO ${db}.retired_project_stores (uid, store_id)
      SELECT uid, '11111111-aaaa-bbbb-cccc-dddddddddddd' FROM ${db}.users`);
    await runtime.query(`INSERT INTO ${db}.project_store_births (uid, agent_id)
      SELECT uid, 'octogee-alice-proj-app-coach' FROM ${db}.users`);
    const older = await migratePlatformState(pool, { schema, through: 41, runtimeRole: role });
    expect(older).toEqual({ applied: [], version: 42 });
    await runtime.query(`DELETE FROM ${db}.users WHERE uid = 'u1'`);
    const { rows } = await runtime.query(`SELECT uid FROM ${db}.retired_project_stores`);
    expect(rows).toEqual([{ uid: "u10" }]);
    const births = await runtime.query(`SELECT uid FROM ${db}.project_store_births`);
    expect(births.rows).toEqual([{ uid: "u10" }]);
  });

  it("admits parked computer upgrades after upgrading the operations journal", async () => {
    const { pool, schema } = isolated();
    await migratePlatformState(pool, { schema, through: 21 });
    const store = createPostgresPlatformStateStore({ pool, schema });
    const prewarm = { ...operation(), kind: "prewarm-gateway" as const };
    await expect(store.journal.operations.create(prewarm)).rejects.toThrow();
    await migratePlatformState(pool, { schema });
    await store.journal.operations.create(prewarm);
    expect(await store.journal.operations.get(prewarm.id)).toMatchObject({ kind: "prewarm-gateway" });
  });

  it("adds Meta token and pointer support without changing existing tokens", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 10 });
    const insertToken = (provider: string, hash: string) => pool.query(
      `INSERT INTO ${table}.model_broker_tokens
        (token_hash, gateway_id, provider, purpose, secret_name, created_at, rail_policy)
        VALUES ($1, 'g1', $2, 'model', 'fixture', 1, '{}')`,
      [hash, provider],
    );
    await insertToken("openai", "a".repeat(64));
    await expect(insertToken("meta", "b".repeat(64))).rejects.toMatchObject({ code: "23514" });

    await migratePlatformState(pool, { schema });
    await insertToken("meta", "b".repeat(64));
    await pool.query(
      `INSERT INTO ${table}.model_broker_gateway_tokens
        (pointer_key, gateway_id, provider, secret_name, token_hash, updated_at)
        VALUES ('g1:meta', 'g1', 'meta', 'fixture', $1, 2)`,
      ["b".repeat(64)],
    );
    const { rows } = await pool.query(`SELECT provider FROM ${table}.model_broker_tokens ORDER BY token_hash`);
    expect(rows).toEqual([{ provider: "openai" }, { provider: "meta" }]);
    await expect(insertToken("unknown", "c".repeat(64))).rejects.toMatchObject({ code: "23514" });
  });

  it("creates every platform table, the change log outbox, and its retention watermark", async () => {
    const { pool, schema } = isolated();

    await migratePlatformState(pool, { schema });

    const created = await tables(pool, schema);
    expect(created).toEqual(
      expect.arrayContaining([
        "operations",
        "operation_audits",
        "gateway_recovery_receipts",
        "gateways",
        "users",
        "user_agents",
        "agent_stores",
        "workspaces",
        "workspace_project_members",
        "gateway_ticket_mint_log",
        "gateway_tickets",
        "change_log",
        "change_log_retention",
        "platform_state_migrations",
      ]),
    );
    const { rows: triggers } = await pool.query(
      `SELECT count(*)::int AS count FROM information_schema.triggers WHERE trigger_schema = $1 AND trigger_name LIKE '%\\_change'`,
      [schema],
    );
    expect(triggers[0].count).toBeGreaterThan(0);
  });

  it("names no product or hosting provider in any schema object", async () => {
    const { pool, schema } = isolated();
    await migratePlatformState(pool, { schema });

    const { rows } = await pool.query<{ name: string }>(
      `SELECT table_name AS name FROM information_schema.tables WHERE table_schema = $1
       UNION SELECT column_name FROM information_schema.columns WHERE table_schema = $1
       UNION SELECT indexname FROM pg_indexes WHERE schemaname = $1
       UNION SELECT c.conname FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace WHERE n.nspname = $1
       UNION SELECT t.tgname FROM pg_trigger t JOIN pg_class r ON r.oid = t.tgrelid JOIN pg_namespace n ON n.oid = r.relnamespace
             WHERE n.nspname = $1 AND NOT t.tgisinternal
       UNION SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1`,
      [schema],
    );

    expect(rows.map((row) => row.name).filter((name) => /builder|customer|mattermost|gitea/.test(name)).sort()).toEqual([]);
  });

  it("keeps external user IDs out of the user tables", async () => {
    const { pool, schema } = isolated();
    await migratePlatformState(pool, { schema });

    const { rows } = await pool.query<{ table_name: string }>(
      "SELECT table_name FROM information_schema.columns WHERE table_schema = $1 AND column_name = 'channel_host_user_id' ORDER BY table_name",
      [schema],
    );

    expect(rows.map((row) => row.table_name)).toEqual(["user_secrets", "workspace_members"]);
  });

  it("supports the Go wake receipt upsert before and after gateway resolution", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema });
    const { rows } = await pool.query(
      `SELECT is_nullable FROM information_schema.columns
       WHERE table_schema = $1 AND table_name = 'gateway_wake_receipts' AND column_name = 'gateway_id'`,
      [schema],
    );
    expect.soft(rows).toEqual([{ is_nullable: "YES" }]);
    const indexes = await pool.query(
      `SELECT indexname FROM pg_indexes WHERE schemaname = $1 AND tablename = 'gateway_wake_receipts'
       AND indexdef LIKE '%(gateway_id)'`,
      [schema],
    );
    expect.soft(indexes.rows).toContainEqual({ indexname: "gateway_wake_receipts_gateway" });
    const reserve = async (gateway: string | null, at: number) => (await pool.query(
      `INSERT INTO ${table}.gateway_wake_receipts AS saved (gateway_id, event_key, occurred_at_ms, expires_at)
       VALUES ($1, $2, $3, 600000)
       ON CONFLICT (event_key) DO UPDATE SET
         gateway_id = COALESCE(saved.gateway_id, EXCLUDED.gateway_id),
         occurred_at_ms = LEAST(saved.occurred_at_ms, EXCLUDED.occurred_at_ms)
       RETURNING gateway_id, occurred_at_ms::int AS at`,
      [gateway, Buffer.alloc(32, 1), at],
    )).rows[0];
    expect(await reserve(null, 100)).toEqual({ gateway_id: null, at: 100 });
    await pool.query(`
      INSERT INTO ${table}.gateways
        (gateway_id, created_at, created_by, updated_at, updated_by, latest_release, desired_release,
         desired_status, config_schema_version, gateway_class, image_profile)
        VALUES ('iso', 1, 'fixture', 1, 'fixture', 0, 0, 'running', 1, 'isolated', 'isolated')
    `);
    expect(await reserve("iso", 200)).toEqual({ gateway_id: "iso", at: 100 });
    expect(await reserve(null, 50)).toEqual({ gateway_id: "iso", at: 50 });
    await pool.query(`DELETE FROM ${table}.gateways WHERE gateway_id = 'iso'`);
    expect((await pool.query(`SELECT event_key FROM ${table}.gateway_wake_receipts`)).rows).toEqual([]);
  });

  it("keeps replay boundaries scoped to a single legacy sleep cycle", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 42 });
    await pool.query(`
      INSERT INTO ${table}.gateways
        (gateway_id, created_at, created_by, updated_at, updated_by, latest_release, desired_release,
         desired_status, config_schema_version, gateway_class, image_profile)
        VALUES ('iso', 1, 'fixture', 1, 'fixture', 0, 0, 'running', 1, 'isolated', 'isolated');
      INSERT INTO ${table}.gateway_sleep_state (gateway_id, sleep_state, last_activity_at, last_state_change_at)
        VALUES ('iso', 'sleeping', 1, 10);
    `);
    await migratePlatformState(pool, { schema });
    const boundary = async () => (await pool.query(
      `SELECT replay_from_ms FROM ${table}.gateway_sleep_state WHERE gateway_id = 'iso'`,
    )).rows[0].replay_from_ms;
    expect(Number(await boundary())).toBe(1);
    let prepared: number | null = null;
    // Controllers from before migration 43 update state without writing replay_from_ms.
    for (const [state, at] of [
      ["awake", 20],
      ["sleeping_prep", 30],
      ["sleeping", 40],
      ["waking", 50],
    ] as const) {
      await pool.query(
        `UPDATE ${table}.gateway_sleep_state SET sleep_state = $1, last_state_change_at = $2,
           next_scheduled_wake_at = CASE WHEN $1 = 'sleeping' THEN 90 ELSE next_scheduled_wake_at END
         WHERE gateway_id = 'iso'`,
        [state, at],
      );
      if (state === "sleeping_prep") {
        prepared = Number(await boundary());
        expect(prepared).toBeGreaterThan(at);
        await pool.query(`UPDATE ${table}.gateway_sleep_state SET next_scheduled_wake_at = 35 WHERE gateway_id = 'iso'`);
      } else if (state === "sleeping") {
        const row = await pool.query(`SELECT next_scheduled_wake_at FROM ${table}.gateway_sleep_state WHERE gateway_id = 'iso'`);
        expect(Number(row.rows[0].next_scheduled_wake_at)).toBe(35);
      }
      const value = await boundary();
      expect(value === null ? null : Number(value)).toBe(prepared);
    }
  });

  it("rewrites the removed xs size to s on gateways and sizing profiles, and adds the gateway's sizing profile", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 16 });
    const insertGateway = (gatewayId: string, sizingTier: string | null) => pool.query(
      `INSERT INTO ${table}.gateways
        (gateway_id, created_at, created_by, updated_at, updated_by, latest_release, desired_release, desired_status,
         config_schema_version, gateway_class, image_profile, sizing_tier)
        VALUES ($1, 1, 'fixture', 1, 'fixture', 0, 0, 'running', 1, 'isolated', 'isolated', $2)`,
      [gatewayId, sizingTier],
    );
    await insertGateway("g-xs", "xs");
    await insertGateway("g-m", "m");
    await insertGateway("g-none", null);
    const pod = { isolation: "isolated", sizingTier: "xs", computer: { runtime: "cluster", homeSizeGiB: 10 }, fallbackStorageGb: null };
    const shared = { isolation: "shared" };
    const pro = { isolation: "isolated", sizingTier: "m", computer: { runtime: "cluster", homeSizeGiB: 50 }, fallbackStorageGb: 500 };
    await pool.query(
      `INSERT INTO ${table}.orchestrator_config (id, sizing_profiles) VALUES ('orchestrator', $1)`,
      [JSON.stringify({ pod, shared, pro })],
    );

    await migratePlatformState(pool, { schema });

    const gateways = await pool.query(`SELECT gateway_id, sizing_tier, sizing_profile FROM ${table}.gateways ORDER BY gateway_id`);
    expect(gateways.rows).toEqual([
      { gateway_id: "g-m", sizing_tier: "m", sizing_profile: null },
      { gateway_id: "g-none", sizing_tier: null, sizing_profile: null },
      { gateway_id: "g-xs", sizing_tier: "s", sizing_profile: null },
    ]);
    const config = await pool.query(`SELECT sizing_profiles FROM ${table}.orchestrator_config`);
    expect(config.rows[0].sizing_profiles).toEqual({ pod: { ...pod, sizingTier: "s" }, shared, pro });
  });

  it("refuses to fold an xs sizing profile into s beside a profile on the same runtime with other computer settings", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 16 });
    const pod = (sizingTier: string, homeSizeGiB: number) =>
      ({ isolation: "isolated", sizingTier, computer: { runtime: "cluster", homeSizeGiB }, fallbackStorageGb: null });
    await pool.query(
      `INSERT INTO ${table}.orchestrator_config (id, sizing_profiles) VALUES ('orchestrator', $1)`,
      [JSON.stringify({ small: pod("xs", 10), roomy: pod("s", 20), other: pod("m", 30) })],
    );

    await expect(migratePlatformState(pool, { schema })).rejects.toThrow(
      "sizing profiles small and roomy would share size s on one runtime with different computer settings",
    );

    const { rows } = await pool.query(`SELECT max(version)::int AS version FROM ${table}.platform_state_migrations`);
    expect(rows).toEqual([{ version: 16 }]);
    const config = await pool.query(`SELECT sizing_profiles->'small'->>'sizingTier' AS tier FROM ${table}.orchestrator_config`);
    expect(config.rows).toEqual([{ tier: "xs" }]);
  });

  it("keeps plaintext personal tokens readable across the encrypted-personal-token migration", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 34 });
    await pool.query(`INSERT INTO ${table}.users (uid) VALUES ('u1')`);
    await pool.query(`INSERT INTO ${table}.user_secrets (uid, secret_id, personal_token) VALUES ('u1', 'mattermost', 'legacy-pat')`);

    await migratePlatformState(pool, { schema });

    const { rows } = await pool.query(`SELECT personal_token, encrypted_personal_token FROM ${table}.user_secrets`);
    expect(rows).toEqual([{ personal_token: "legacy-pat", encrypted_personal_token: null }]);
    await expect(
      pool.query(`UPDATE ${table}.user_secrets SET encrypted_personal_token = 'aes256gcm:v2:x'`),
    ).rejects.toThrow(/user_secrets_personal_token_check/);
    await expect(
      pool.query(`INSERT INTO ${table}.user_secrets (uid, secret_id, detail, encrypted_personal_token) VALUES ('u1', 'google', '{}', 'x')`),
    ).rejects.toThrow(/user_secrets_personal_token_check/);
  });

  it("stops at the requested version and resumes from it", async () => {
    const { pool, schema } = isolated();

    const partial = await migratePlatformState(pool, { schema, through: 1 });
    expect(partial).toEqual({ applied: [1], version: 1 });
    expect(await tables(pool, schema)).not.toContain("change_log");

    const rest = await migratePlatformState(pool, { schema });
    expect(rest).toEqual({ applied: ALL_VERSIONS.slice(1), version: LATEST });
    expect(await tables(pool, schema)).toContain("change_log");
  });

  it("backfills unknown team provenance conservatively and prevents project deletion from dropping tracked grants", async () => {
    const { pool, schema } = isolated();
    const table = pg.escapeIdentifier(schema);
    await migratePlatformState(pool, { schema, through: 31 });
    await pool.query(`INSERT INTO ${table}.workspaces (slug, id, owner_uid) VALUES ('mira', 'mira', 'owner-1')`);
    await pool.query(`INSERT INTO ${table}.workspace_projects (workspace_slug, project_slug, owner_uid)
      VALUES ('mira', 'orbit', 'owner-1'), ('mira', 'station', 'owner-1')`);
    await pool.query(`INSERT INTO ${table}.project_membership_grants
      (workspace_slug, project_slug, uid, id, chat_user_id, team_id, channel_id, repo, repo_id, git_username, manage_chat, manage_git)
      VALUES ('mira', 'orbit', 'uid-1', 'old-1', 'mm-user', 'mm-team', 'channel-1', 'orbit', '11', 'ws-user', true, true),
        ('mira', 'station', 'uid-1', 'old-2', 'mm-user', 'mm-team', 'channel-2', 'station', '12', 'ws-user', true, true)`);

    await migratePlatformState(pool, { schema });
    const state = createPostgresPlatformStateStore({ pool, schema });
    try {
      const key = ["mm-team", "mm-user"] as const;
      expect(await state.workspaces.projectMembershipTeams.get(...key)).toMatchObject({ manageTeam: false });
      expect(await state.workspaces.projectMembershipGrants.listForTeam(...key)).toHaveLength(2);
      await expect(pool.query(`DELETE FROM ${table}.workspace_projects WHERE project_slug = 'orbit'`))
        .rejects.toMatchObject({ code: "23503", constraint: "project_membership_grants_project_fk" });
    } finally {
      await state.close();
    }
  });

  it("rejects an unknown target version without touching the database", async () => {
    const { pool, schema } = isolated();

    await expect(migratePlatformState(pool, { schema, through: 99 })).rejects.toThrow(RangeError);
    expect(await tables(pool, schema)).toEqual([]);
  });

  it("serializes concurrent migrators so the schema is applied exactly once", async () => {
    const { pool, schema } = isolated();

    const results = await Promise.all([
      migratePlatformState(pool, { schema }),
      migratePlatformState(pool, { schema }),
      migratePlatformState(pool, { schema }),
    ]);

    expect(results.map((result) => result.applied.length).sort()).toEqual([0, 0, ALL_VERSIONS.length]);
    expect(results.every((result) => result.version === LATEST)).toBe(true);
  });

  it("rolls back a failed migration so nothing half-applied is recorded", async () => {
    const { pool, schema } = isolated();
    await migratePlatformState(pool, { schema, through: 1 });
    await pool.query(`CREATE TABLE ${pg.escapeIdentifier(schema)}.change_log (blocker integer)`);

    await expect(migratePlatformState(pool, { schema })).rejects.toThrow(/change_log/);

    const { rows } = await pool.query(
      `SELECT version FROM ${pg.escapeIdentifier(schema)}.platform_state_migrations ORDER BY version`,
    );
    expect(rows).toEqual([{ version: 1 }]);
    const { rows: functions } = await pool.query(
      "SELECT count(*)::int AS count FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1 AND p.proname = 'record_change'",
      [schema],
    );
    expect(functions[0].count).toBe(0);
  });
});
