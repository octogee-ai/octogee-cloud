import type { ClientBase } from "pg";
import type { FleetBrokerAgentAnchor } from "@octogee/shared/types/fleet-broker";

// Parent rows precede their children. The new runtime owns queues, tool runs,
// credentials, schedules, search projections and embedding caches.
const historyTables = [
  "conversations", "session_nodes", "session_entry_snapshots", "session_participants",
  "session_members", "session_windows", "session_conversations", "transcript_events",
  "transcript_event_identities", "transcript_rewrite_watermarks", "session_transcript_archives",
  "session_transcript_cold_archives", "session_transcript_cold_archive_chunks", "memory_session_tombstones",
] as const;

type HistoryTable = typeof historyTables[number];

async function checkStore(
  client: ClientBase,
  anchor: FleetBrokerAgentAnchor,
  role: "source" | "target",
): Promise<string> {
  const schema = client.escapeIdentifier(anchor.schema);
  const accessCheck = role === "target"
    ? "n.nspowner = current_user::regrole"
    : "has_schema_privilege(current_user, n.nspname, 'USAGE')";
  const result = await client.query(`
    SELECT 1 FROM pg_namespace n, ${schema}.openclaw_schema_meta e, ${schema}.schema_meta a
    WHERE n.nspname = $1 AND ${accessCheck} AND e.store = 'agent'
      AND e.store_id = $2 AND a.meta_key = 'primary' AND a.role = 'agent' AND a.agent_id = $3`,
  [anchor.schema, anchor.storeId, anchor.agentId]);
  if (result.rowCount !== 1) throw new Error("Transcript store identity or database owner changed");
  return schema;
}

async function historyColumns(client: ClientBase, source: string, target: string) {
  // Map by name, allowing a newer OpenClaw to supply defaults for added fields.
  // A removed field or incompatible type needs an explicit migration.
  const { rows } = await client.query<{ name: HistoryTable; field: string; compatible: boolean }>(`
    SELECT s.table_name AS name, s.column_name AS field,
      t.udt_name = s.udt_name AND t.is_generated = 'NEVER' AS compatible
    FROM information_schema.columns s LEFT JOIN information_schema.columns t
      ON t.table_schema = $2 AND t.table_name = s.table_name AND t.column_name = s.column_name
    WHERE s.table_schema = $1 AND s.table_name = ANY($3) AND s.is_generated = 'NEVER'
    ORDER BY s.table_name, s.ordinal_position`, [source, target, historyTables]);
  const columns = new Map<HistoryTable, string[]>();
  for (const { name, field, compatible } of rows) {
    if (!compatible) throw new Error(`Incompatible OpenClaw history column in ${name}`);
    const fields = columns.get(name) ?? [];
    // OpenClaw's snapshot triggers own this revision on the destination.
    if (name !== "session_nodes" || field !== "snapshot_revision") fields.push(client.escapeIdentifier(field));
    columns.set(name, fields);
  }
  return columns;
}

async function copyHistoryTable(client: ClientBase, table: HistoryTable, fields: string[], source: string, target: string) {
  const names = fields.join(", ");
  const original = `SELECT ${names} FROM ${source}.${table}`;
  const restored = `SELECT ${names} FROM ${target}.${table}`;
  // Retries may find an already committed copy after a lost broker acknowledgement.
  // Never replace a target row. Verify the complete source projection, including blobs.
  await client.query(`INSERT INTO ${target}.${table} (${names}) ${original} ON CONFLICT DO NOTHING`);
  const difference = await client.query(`SELECT 1 FROM (${original} EXCEPT ${restored}) AS missing LIMIT 1`);
  if (difference.rowCount) throw new Error(`Transcript verification failed for ${table}`);
}

/** The caller holds the fresh target's transaction and the source writer is fenced. */
export async function transferAgentTranscripts(
  client: ClientBase, source: FleetBrokerAgentAnchor, target: FleetBrokerAgentAnchor,
): Promise<void> {
  if (source.agentId !== target.agentId || source.schema === target.schema || source.storeId === target.storeId) {
    throw new Error("Transcript transfer requires distinct stores for the same agent");
  }
  const from = await checkStore(client, source, "source");
  const to = await checkStore(client, target, "target");
  const columns = await historyColumns(client, source.schema, target.schema);
  const invalid = await client.query(`
    SELECT 1 FROM ${from}.session_nodes WHERE session_key LIKE 'agent:%' AND split_part(session_key, ':', 2) <> $1
    UNION ALL SELECT 1 FROM ${from}.session_windows WHERE session_key LIKE 'agent:%' AND split_part(session_key, ':', 2) <> $1
    UNION ALL SELECT 1 FROM ${from}.session_transcript_archives WHERE session_key LIKE 'agent:%' AND split_part(session_key, ':', 2) <> $1
    UNION ALL SELECT 1 FROM ${from}.memory_session_tombstones WHERE agent_id <> $1
    UNION ALL SELECT 1 FROM ${from}.session_transcript_cold_archives WHERE storage = 'file'
    LIMIT 1`, [source.agentId]);
  if (invalid.rowCount) throw new Error("Transcript checkpoint contains foreign sessions or external cold files");
  for (const table of historyTables) {
    const fields = columns.get(table);
    if (!fields?.length) {
      // Before agent schema 37 a cold transcript was always one self-contained blob.
      if (table === "session_transcript_cold_archive_chunks") continue;
      throw new Error(`Missing OpenClaw history table ${table}`);
    }
    await copyHistoryTable(client, table, fields, from, to);
  }
}
