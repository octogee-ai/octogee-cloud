import { createHash, randomUUID } from "node:crypto";
import { constants } from "node:fs";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { queryAgentStore, writeAgentStore } from "@octogee/core/agent-postgres";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { OPENCLAW_CONFIG } from "@octogee/core/config";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import type { FleetBrokerAgentAnchor } from "@octogee/shared/types/fleet-broker";
import { readLocalAgentAnchors, verifyAgentAnchorInPostgres } from "./agent-anchor-record.js";
import { assertUserStorePath } from "./postgres-anchor-file.js";

interface ArchiveFile {
  archive_name: string;
  archive_bytes: string;
  archive_sha256: string;
}

function digest(bytes: Buffer): string {
  return createHash("sha256").update(bytes).digest("hex");
}

async function readColdFile(root: string, agentId: string, row: ArchiveFile) {
  if (!/^[a-f0-9]{64}\.jsonl\.zst$/.test(row.archive_name)) throw new Error("Invalid cold transcript name");
  const file = path.join(root, "agents", agentId, "sessions", "cold", row.archive_name);
  await assertUserStorePath(root, file);
  const handle = await fs.open(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await handle.stat();
    if (!stat.isFile() || stat.nlink !== 1 || stat.size !== Number(row.archive_bytes) || stat.size > 64 * 1024 * 1024) {
      throw new Error("Invalid cold transcript size or file type");
    }
    const bytes = Buffer.alloc(stat.size);
    let offset = 0;
    while (offset < bytes.length) {
      const { bytesRead } = await handle.read(bytes, offset, bytes.length - offset, offset);
      if (!bytesRead) throw new Error("Truncated cold transcript");
      offset += bytesRead;
    }
    if (digest(bytes) !== row.archive_sha256) throw new Error("Cold transcript checksum mismatch");
    return bytes;
  } finally {
    await handle.close();
  }
}

// Use OpenClaw's portable embedded representation. Keep the original immutable
// files in place so an interrupted rebuild can resume on the source.
export async function checkpointColdTranscripts(root: string, slug: string, reason: string) {
  if (reason !== "builder-durable-rebuild" && reason !== "shared-durable-rebuild") return;
  const config = JSON.parse(await fs.readFile(process.env.OPENCLAW_CONFIG_PATH || OPENCLAW_CONFIG, "utf8"));
  const ids = agentIdsFromConfig(config).filter(id => agentIdBelongsToSlug(id, slug));
  for (const anchor of await readLocalAgentAnchors(root, ids)) {
    await verifyAgentAnchorInPostgres(anchor);
    await writeAgentStore(anchor, async (client, schema) => {
      const archives = await client.query<ArchiveFile & { session_id: string }>(
        `SELECT session_id, archive_name, archive_bytes, archive_sha256 FROM ${schema}.session_transcript_cold_archives
         WHERE storage = 'file' ORDER BY session_id FOR UPDATE`);
      for (const row of archives.rows) {
        const chunks = await client.query<ArchiveFile & { chunk_index: string }>(
          `SELECT chunk_index, archive_name, archive_bytes, archive_sha256 FROM ${schema}.session_transcript_cold_archive_chunks
           WHERE session_id = $1 ORDER BY chunk_index FOR UPDATE`, [row.session_id]);
        for (const chunk of chunks.rows) {
          const bytes = await readColdFile(root, anchor.agentId, chunk);
          await client.query(`UPDATE ${schema}.session_transcript_cold_archive_chunks SET archive_blob = $1
            WHERE session_id = $2 AND chunk_index = $3`, [bytes, row.session_id, chunk.chunk_index]);
        }
        const blob = chunks.rows.length ? Buffer.alloc(0) : await readColdFile(root, anchor.agentId, row);
        await client.query(`UPDATE ${schema}.session_transcript_cold_archives SET storage = 'sqlite', archive_blob = $1
          WHERE session_id = $2`, [blob, row.session_id]);
      }
    });
  }
}

// Memory Core discovers reset and deleted archive artifacts on disk. Publish
// only the registered bytes in the owning agent's directory, one file at a time.
export async function publishTranscriptArchives(root: string, anchor: FleetBrokerAgentAnchor) {
  const dir = path.join(root, "agents", anchor.agentId, "sessions");
  const files = await queryAgentStore(anchor, "SELECT archive_name, archive_sha256 FROM $schema.session_transcript_archives");
  for (const { archive_name: name, archive_sha256: hash } of files) {
    if (typeof name !== "string" || !/^[\w.-]+\.jsonl\.(reset|deleted)\.[\w.:-]+$/.test(name)) {
      throw new Error("Invalid transcript archive name");
    }
    const file = path.join(dir, name);
    await assertUserStorePath(root, file);
    await fs.mkdir(dir, { recursive: true, mode: 0o700 });
    const [row] = await queryAgentStore(anchor,
      "SELECT archive_blob FROM $schema.session_transcript_archives WHERE archive_name = $1", [name]);
    if (!Buffer.isBuffer(row?.archive_blob) || digest(row.archive_blob) !== hash) throw new Error("Transcript archive checksum mismatch");
    const stage = path.join(dir, `.restore-${randomUUID()}`);
    try {
      await fs.writeFile(stage, row.archive_blob, { mode: 0o600, flag: "wx" });
      await fs.link(stage, file).catch(error => {
        if (error.code !== "EEXIST") throw error;
      });
    } finally {
      await fs.rm(stage, { force: true });
    }
    if (!row.archive_blob.equals(await fs.readFile(file))) throw new Error("Restored transcript archive differs");
  }
}
