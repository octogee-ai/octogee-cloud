import { randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import pg from "pg";
import { describe, expect, it } from "vitest";
import { createAgentStoreCredentialProvisioner, createAgentStoreOwnershipTransferer, eraseUserAgentStores, type AgentStoreErasureCustody } from "./agent-store-credentials.js";
import { transferAgentTranscripts } from "./agent-transcripts.js";

const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;
const nativeDdlPath = process.env.OCTOGEE_TEST_NATIVE_AGENT_DDL;

function query(client: pg.Client, sql: string, values?: unknown[]) {
  return client.query(sql, values);
}

describe.skipIf(!dsn)("bound agent-store handoff", () => {
  it.each(["wrong-uuid", "wrong-agent", "foreign-owner", "duplicate-store", "locked-store"])("refuses %s without changing ownership", async scenario => {
    const suffix = randomUUID().replaceAll("-", ""), storeId = randomUUID();
    const user = { uid: suffix, slug: suffix }, schema = `handoff_${suffix}`, agentId = `octogee-${suffix}-coach`;
    const provision = createAgentStoreCredentialProvisioner(dsn!, dsn!);
    const shared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-${suffix}`, token: "synthetic" }, async () => {}) });
    const admin = new pg.Client({ connectionString: dsn });
    await shared.connect(); await admin.connect();
    const inventory = [{ schema, storeId: scenario === "wrong-uuid" ? randomUUID() : storeId, agentId }];
    if (scenario === "duplicate-store") inventory.push(inventory[0]!);
    try {
      const creator = scenario === "foreign-owner" ? admin : shared;
      await query(creator, `CREATE SCHEMA ${pg.escapeIdentifier(schema)}`);
      await query(creator, `CREATE TABLE ${pg.escapeIdentifier(schema)}.schema_meta (meta_key TEXT, role TEXT, agent_id TEXT)`);
      await query(creator, `INSERT INTO ${pg.escapeIdentifier(schema)}.schema_meta VALUES ('primary', 'agent', $1)`, [scenario === "wrong-agent" ? "octogee-foreign-coach" : agentId]);
      await query(creator, `CREATE TABLE ${pg.escapeIdentifier(schema)}.openclaw_schema_meta (store TEXT, store_id TEXT)`);
      await query(creator, `INSERT INTO ${pg.escapeIdentifier(schema)}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
      const before = await admin.query("SELECT nspowner FROM pg_namespace WHERE nspname = $1", [schema]);
      if (scenario === "locked-store") {
        await shared.query("BEGIN");
        await query(shared, `SELECT * FROM ${pg.escapeIdentifier(schema)}.schema_meta`);
      }
      const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => inventory);
      if (scenario === "locked-store") await expect(transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` })).rejects.toMatchObject({ code: "55P03" });
      else await expect(transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` })).rejects.toThrow(/identity|owner|inventory/);
      expect((await admin.query("SELECT nspowner FROM pg_namespace WHERE nspname = $1", [schema])).rows).toEqual(before.rows);
    } finally {
      await shared.query("ROLLBACK");
      await query(admin, `DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(schema)} CASCADE`);
      await shared.end(); await admin.end();
    }
  });

  it("moves only the recorded store while an unrelated Shared store has a reader", async () => {
    const suffix = randomUUID().replaceAll("-", "");
    const user = { uid: suffix, slug: suffix };
    const schema = `z_handoff_${suffix}`, other = `a_unrelated_${suffix}`, storeId = randomUUID();
    const agentId = `octogee-${suffix}-coach`;
    const provision = createAgentStoreCredentialProvisioner(dsn!, dsn!);
    const shared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-${suffix}`, token: "synthetic" }, async () => {}) });
    const admin = new pg.Client({ connectionString: dsn });
    await shared.connect(); await admin.connect();
    let pending: Promise<void> | undefined;
    try {
      for (const [namespace, owner] of [[schema, agentId], [other, "octogee-unrelated-coach"]]) {
        await query(shared, `CREATE SCHEMA ${pg.escapeIdentifier(namespace!)}`);
        await query(shared, `CREATE TABLE ${pg.escapeIdentifier(namespace!)}.schema_meta (meta_key TEXT, role TEXT, agent_id TEXT)`);
        await query(shared, `INSERT INTO ${pg.escapeIdentifier(namespace!)}.schema_meta VALUES ('primary', 'agent', $1)`, [owner]);
        await query(shared, `CREATE TABLE ${pg.escapeIdentifier(namespace!)}.openclaw_schema_meta (store TEXT, store_id TEXT)`);
        await query(shared, `INSERT INTO ${pg.escapeIdentifier(namespace!)}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
      }
      await shared.query("BEGIN");
      await query(shared, `SELECT * FROM ${pg.escapeIdentifier(other)}.schema_meta`);
      const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => [{ schema, storeId, agentId }]);
      pending = transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` });
      const result = await Promise.race([pending.then(() => "moved"), new Promise<string>(resolve => setTimeout(() => resolve("blocked"), 1000))]);
      expect(result).toBe("moved");
      await transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` });
      await shared.query("ROLLBACK");
      await expect(query(shared, `SELECT * FROM ${pg.escapeIdentifier(schema)}.schema_meta`)).rejects.toMatchObject({ code: "42501" });
      expect((await query(shared, `SELECT * FROM ${pg.escapeIdentifier(other)}.schema_meta`)).rowCount).toBe(1);
    } finally {
      await shared.query("ROLLBACK");
      await pending?.catch(() => {});
      for (const namespace of [schema, other]) await query(admin, `DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(namespace)} CASCADE`);
      await shared.end(); await admin.end();
    }
  });

  it("grants read-only transcript access across Shared per-slot roles without transferring source ownership", async () => {
    const suffix = randomUUID().replaceAll("-", "");
    const sourceStoreId = randomUUID(), targetStoreId = randomUUID();
    const user = { uid: suffix, slug: suffix };
    const sourceSchema = `ro_src_${suffix}`, targetSchema = `ro_dst_${suffix}`;
    const agentId = `octogee-${suffix}-coach`;
    const provision = createAgentStoreCredentialProvisioner(dsn!, dsn!);
    const sourceShared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-old-${suffix}`, token: "synthetic" }, async () => {}) });
    const targetShared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-new-${suffix}`, token: "synthetic" }, async () => {}) });
    const admin = new pg.Client({ connectionString: dsn });
    await sourceShared.connect(); await targetShared.connect(); await admin.connect();

    const createAgentSchema = async (client: pg.Client, schema: string, storeId: string) => {
      const id = pg.escapeIdentifier(schema);
      await query(client, `CREATE SCHEMA ${id}`);
      await query(client, `CREATE TABLE ${id}.schema_meta (meta_key TEXT, role TEXT, agent_id TEXT)`);
      await query(client, `INSERT INTO ${id}.schema_meta VALUES ('primary', 'agent', $1)`, [agentId]);
      await query(client, `CREATE TABLE ${id}.openclaw_schema_meta (store TEXT, store_id TEXT)`);
      await query(client, `INSERT INTO ${id}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
      for (const ddl of [
        "conversations (id TEXT)",
        "session_nodes (id TEXT, session_key TEXT)",
        "session_entry_snapshots (id TEXT)",
        "session_participants (id TEXT)",
        "session_members (id TEXT)",
        "session_windows (id TEXT, session_key TEXT)",
        "session_conversations (id TEXT)",
        "transcript_events (id TEXT, body TEXT)",
        "transcript_event_identities (id TEXT)",
        "transcript_rewrite_watermarks (id TEXT)",
        "session_transcript_archives (id TEXT, session_key TEXT)",
        "session_transcript_cold_archives (id TEXT, storage TEXT)",
        "session_transcript_cold_archive_chunks (id TEXT)",
        "memory_session_tombstones (id TEXT, agent_id TEXT)",
      ]) {
        await query(client, `CREATE TABLE ${id}.${ddl}`);
      }
    };

    try {
      await createAgentSchema(sourceShared, sourceSchema, sourceStoreId);
      await createAgentSchema(targetShared, targetSchema, targetStoreId);
      await query(sourceShared, `INSERT INTO ${pg.escapeIdentifier(sourceSchema)}.transcript_events VALUES ('evt-1', 'hello')`);
      const ownerBefore = (await admin.query("SELECT nspowner FROM pg_namespace WHERE nspname = $1", [sourceSchema])).rows;

      const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => [{ schema: sourceSchema, storeId: sourceStoreId, agentId }]);
      await transfer(user, { gatewayClass: "shared", gatewayId: `shared-new-${suffix}`, grantReadOnly: true });

      expect((await admin.query("SELECT nspowner FROM pg_namespace WHERE nspname = $1", [sourceSchema])).rows).toEqual(ownerBefore);
      await expect(query(targetShared, `INSERT INTO ${pg.escapeIdentifier(sourceSchema)}.transcript_events VALUES ('evt-2', 'blocked')`))
        .rejects.toMatchObject({ code: "42501" });

      const sourceAnchor = { kind: "agent" as const, agentId, storeId: sourceStoreId, schema: sourceSchema };
      const targetAnchor = { kind: "agent" as const, agentId, storeId: targetStoreId, schema: targetSchema };
      await transferAgentTranscripts(targetShared, sourceAnchor, targetAnchor);
      expect((await query(targetShared, `SELECT id, body FROM ${pg.escapeIdentifier(targetSchema)}.transcript_events`)).rows)
        .toEqual([{ id: "evt-1", body: "hello" }]);
      await expect(transferAgentTranscripts(sourceShared, sourceAnchor, targetAnchor)).rejects.toThrow(/identity|permission denied/);

      await transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` });
      await expect(query(targetShared, `SELECT * FROM ${pg.escapeIdentifier(sourceSchema)}.transcript_events`)).rejects.toMatchObject({ code: "42501" });

      const grantTargetBack = createAgentStoreOwnershipTransferer(dsn!, async () => [{ schema: targetSchema, storeId: targetStoreId, agentId }]);
      await grantTargetBack(user, { gatewayClass: "shared", gatewayId: `shared-old-${suffix}`, grantReadOnly: true });

      const guards: AgentStoreErasureCustody = {
        assertCurrent: async () => {},
        assertWritersStopped: async () => [],
        bindTargets: async targets => targets,
      };
      await eraseUserAgentStores(dsn!, user, guards);
      expect((await admin.query("SELECT 1 FROM pg_namespace WHERE nspname = ANY($1::text[])", [[sourceSchema, targetSchema]])).rowCount).toBe(0);
    } finally {
      for (const namespace of [sourceSchema, targetSchema]) await query(admin, `DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(namespace)} CASCADE`);
      await sourceShared.end(); await targetShared.end(); await admin.end();
    }
  });
});

describe.skipIf(!dsn || !nativeDdlPath)("handoff of the pinned OpenClaw search view", () => {
  it.each(["native", "changed-definition", "view-options", "view-grant", "extra-view", "view-dependency"])("preserves ownership and access for %s", async scenario => {
    const suffix = randomUUID().replaceAll("-", ""), storeId = randomUUID();
    const user = { uid: suffix, slug: suffix }, schema = `search_${suffix}`, agentId = `octogee-${suffix}-coach`;
    const namespace = pg.escapeIdentifier(schema);
    const view = `${namespace}.openclaw_search_case_map`;
    const other = pg.escapeIdentifier(`search_neighbour_${suffix}`);
    const { agents } = JSON.parse(readFileSync(nativeDdlPath!, "utf8")) as { agents: string[] };
    const statement = agents.find(sql => sql.includes("CREATE VIEW openclaw_search_case_map"))
      ?.match(/CREATE VIEW openclaw_search_case_map AS SELECT[\s\S]+?;/u)?.[0];
    if (!statement) throw new Error("Pinned OpenClaw DDL is missing the search case-map view");
    const provision = createAgentStoreCredentialProvisioner(dsn!, dsn!);
    const shared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-${suffix}`, token: "synthetic" }, async () => {}) });
    const isolated = new pg.Client({ connectionString: await provision({ gatewayClass: "isolated", gatewayId: `isolated-${suffix}`, token: "synthetic", user }, async () => {}) });
    const admin = new pg.Client({ connectionString: dsn });
    await shared.connect(); await isolated.connect(); await admin.connect();
    try {
      await query(shared, `CREATE SCHEMA ${namespace}`);
      await query(shared, `CREATE TABLE ${namespace}.schema_meta (meta_key TEXT, role TEXT, agent_id TEXT)`);
      await query(shared, `INSERT INTO ${namespace}.schema_meta VALUES ('primary', 'agent', $1)`, [agentId]);
      await query(shared, `CREATE TABLE ${namespace}.openclaw_schema_meta (store TEXT, store_id TEXT)`);
      await query(shared, `INSERT INTO ${namespace}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
      const definition = scenario === "changed-definition"
        ? "CREATE VIEW openclaw_search_case_map AS SELECT '{}'::jsonb AS substitutions, '[a-z]'::text AS pattern;"
        : statement;
      await query(shared, definition.replace("CREATE VIEW openclaw_search_case_map", `CREATE VIEW ${view}`));
      if (scenario === "view-options") await query(shared, `ALTER VIEW ${view} SET (security_barrier = true)`);
      if (scenario === "view-grant") await query(shared, `GRANT SELECT ON ${view} TO PUBLIC`);
      if (scenario === "extra-view") await query(shared, `CREATE VIEW ${namespace}.surprise AS SELECT 1`);
      if (scenario === "view-dependency") await query(shared, `CREATE OR REPLACE VIEW ${view}
        AS SELECT '{}'::jsonb AS substitutions, agent_id AS pattern FROM ${namespace}.schema_meta`);

      const before = (await query(shared, `SELECT * FROM ${view}`)).rows;
      const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => [{ schema, storeId, agentId }]);
      const isolatedTarget = { gatewayClass: "isolated" as const, gatewayId: `isolated-${suffix}` };
      const sharedTarget = { gatewayClass: "shared" as const, gatewayId: `shared-${suffix}` };
      if (scenario === "native") {
        const catalogQuery = "SELECT $1::regclass::oid AS oid, pg_get_viewdef($1::regclass) AS definition";
        const catalog = (await query(shared, catalogQuery, [view])).rows;
        await transfer(user, isolatedTarget);
        expect((await query(isolated, catalogQuery, [view])).rows).toEqual(catalog);
        expect((await query(isolated, `SELECT * FROM ${view}`)).rows).toEqual(before);
        await expect(query(shared, `SELECT * FROM ${view}`)).rejects.toMatchObject({ code: "42501" });
        await transfer(user, sharedTarget);
        await expect(query(isolated, `SELECT * FROM ${view}`)).rejects.toMatchObject({ code: "42501" });
      } else {
        await expect(transfer(user, isolatedTarget)).rejects.toThrow(/unsafe agent-store schema/);
        await expect(query(isolated, `SELECT * FROM ${view}`)).rejects.toMatchObject({ code: "42501" });
      }
      expect((await query(shared, `SELECT * FROM ${view}`)).rows).toEqual(before);
      if (scenario === "native") {
        const guards: AgentStoreErasureCustody = {
          assertCurrent: async () => {},
          assertWritersStopped: async () => [],
          bindTargets: async targets => targets,
        };
        await query(shared, `CREATE SCHEMA ${other}`);
        await query(shared, `CREATE VIEW ${other}.foreign_reference AS SELECT * FROM ${view}`);
        await expect(eraseUserAgentStores(dsn!, user, guards)).rejects.toThrow("external or foreign-owned dependency");
        expect((await query(shared, `SELECT * FROM ${other}.foreign_reference`)).rows).toEqual(before);
        await query(shared, `DROP VIEW ${other}.foreign_reference`);
        await eraseUserAgentStores(dsn!, user, guards);
        expect((await query(admin, "SELECT 1 FROM pg_namespace WHERE nspname = $1", [schema])).rowCount).toBe(0);
      }
    } finally {
      await query(admin, `DROP SCHEMA IF EXISTS ${other}, ${namespace} CASCADE`);
      await shared.end(); await isolated.end(); await admin.end();
    }
  });
});

const USER_CREDENTIAL_LOCK = "SELECT pg_advisory_xact_lock(hashtextextended('octogee-agent-store-credentials:user:' || $1, 0))";
const delay = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms));

describe.skipIf(!dsn)("agent-store handoff queued behind the user credential lock", () => {
  it.each([
    { outcome: "moves the store once the lock is released", storeLocked: false },
    { outcome: "still refuses a locked store within the relation lock budget", storeLocked: true },
  ])("$outcome", async ({ storeLocked }) => {
    const suffix = randomUUID().replaceAll("-", ""), storeId = randomUUID();
    const user = { uid: suffix, slug: suffix }, schema = `queued_${suffix}`, agentId = `octogee-${suffix}-coach`;
    const provision = createAgentStoreCredentialProvisioner(dsn!, dsn!);
    const shared = new pg.Client({ connectionString: await provision({ gatewayClass: "shared", gatewayId: `shared-${suffix}`, token: "synthetic" }, async () => {}) });
    const admin = new pg.Client({ connectionString: dsn }), holder = new pg.Client({ connectionString: dsn });
    await shared.connect(); await admin.connect(); await holder.connect();
    let pending: Promise<void> | undefined;
    try {
      await query(shared, `CREATE SCHEMA ${pg.escapeIdentifier(schema)}`);
      await query(shared, `CREATE TABLE ${pg.escapeIdentifier(schema)}.schema_meta (meta_key TEXT, role TEXT, agent_id TEXT)`);
      await query(shared, `INSERT INTO ${pg.escapeIdentifier(schema)}.schema_meta VALUES ('primary', 'agent', $1)`, [agentId]);
      await query(shared, `CREATE TABLE ${pg.escapeIdentifier(schema)}.openclaw_schema_meta (store TEXT, store_id TEXT)`);
      await query(shared, `INSERT INTO ${pg.escapeIdentifier(schema)}.openclaw_schema_meta VALUES ('agent', $1)`, [storeId]);
      if (storeLocked) {
        await shared.query("BEGIN");
        await query(shared, `SELECT * FROM ${pg.escapeIdentifier(schema)}.schema_meta`);
      }
      await holder.query("BEGIN");
      await holder.query(USER_CREDENTIAL_LOCK, [user.uid]);
      const transfer = createAgentStoreOwnershipTransferer(dsn!, async () => [{ schema, storeId, agentId }]);
      pending = transfer(user, { gatewayClass: "isolated", gatewayId: `isolated-${suffix}` });
      const settled = pending.then(() => "moved", error => `failed:${error.code}`);
      expect(await Promise.race([settled, delay(3_000).then(() => "waiting")])).toBe("waiting");
      await holder.query("ROLLBACK");
      if (storeLocked) {
        await expect(pending).rejects.toMatchObject({ code: "55P03" });
      } else {
        await pending;
        await expect(query(shared, `SELECT * FROM ${pg.escapeIdentifier(schema)}.schema_meta`)).rejects.toMatchObject({ code: "42501" });
      }
    } finally {
      await shared.query("ROLLBACK").catch(() => {});
      await holder.query("ROLLBACK").catch(() => {});
      await pending?.catch(() => {});
      await query(admin, `DROP SCHEMA IF EXISTS ${pg.escapeIdentifier(schema)} CASCADE`);
      await shared.end(); await holder.end(); await admin.end();
    }
  }, 15_000);
});
