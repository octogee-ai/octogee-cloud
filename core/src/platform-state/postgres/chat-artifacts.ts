import type { ChatArtifactJob, ChatArtifactJobsRepository } from "../chat-artifacts.js";
import type { RecordKey } from "../errors.js";
import type { PostgresSession } from "./session.js";
import { SqlParameters, type Row } from "./sql.js";

function artifactKey(artifactId: string): RecordKey {
  return { aggregate: "chat-artifact-job", key: artifactId };
}

function decodeJob(row: Row): ChatArtifactJob {
  const raw = row.job;
  const parsed = typeof raw === "string" ? JSON.parse(raw) : raw;
  return structuredClone(parsed) as ChatArtifactJob;
}

function bindJobInsertValues(job: ChatArtifactJob): { readonly placeholders: string; readonly values: readonly unknown[] } {
  const parameters = new SqlParameters();
  const placeholders = [
    parameters.add(job.artifactId, "text"),
    parameters.add(job.ownerUid, "text"),
    parameters.add(job.workspaceSlug, "text"),
    parameters.add(job.workspaceOwnerUid, "text"),
    parameters.add(job.status, "text"),
    parameters.add(job.attempt, "integer"),
    parameters.add(job.lease?.expiresAt ?? null, "text"),
    parameters.add(JSON.stringify(job), "jsonb"),
    parameters.add(job.createdAt, "text"),
    parameters.add(job.updatedAt, "text"),
  ].join(", ");
  return { placeholders, values: parameters.values };
}

export function createPostgresChatArtifactJobsRepository(session: PostgresSession): ChatArtifactJobsRepository {
  return {
    createIfAbsent(job) {
      return session.atomically("chatArtifacts.createIfAbsent", async (tx) => {
        const existing = await tx.read(
          "chatArtifacts.createIfAbsent",
          "SELECT job FROM $schema.chat_artifact_jobs WHERE artifact_id = $1::text FOR UPDATE",
          [job.artifactId],
        );
        if (existing.length > 0) return decodeJob(existing[0]);
        const bound = bindJobInsertValues(job);
        const inserted = await tx.write(
          "chatArtifacts.createIfAbsent",
          artifactKey(job.artifactId),
          `INSERT INTO $schema.chat_artifact_jobs
             (artifact_id, owner_uid, workspace_slug, workspace_owner_uid, status, attempt, lease_expires_at, job, created_at, updated_at)
           VALUES (${bound.placeholders})
           ON CONFLICT (artifact_id) DO NOTHING
           RETURNING job`,
          bound.values,
        );
        if (inserted.length > 0) return decodeJob(inserted[0]);
        const concurrent = await tx.execute(
          "SELECT job FROM $schema.chat_artifact_jobs WHERE artifact_id = $1::text",
          [job.artifactId],
        );
        if (concurrent.length === 0) throw new Error("chat artifact job disappeared during creation");
        return decodeJob(concurrent[0]);
      });
    },

    async listForOwner(uid) {
      return (await session.read("chatArtifacts.listForOwner",
        "SELECT job FROM $schema.chat_artifact_jobs WHERE owner_uid = $1::text ORDER BY artifact_id", [uid])).map(decodeJob);
    },

    async deleteForOwner(uid) {
      await session.write("chatArtifacts.deleteForOwner", artifactKey(uid),
        "DELETE FROM $schema.chat_artifact_jobs WHERE owner_uid = $1::text", [uid]);
    },

    async get(artifactId) {
      const rows = await session.read(
        "chatArtifacts.get",
        "SELECT job FROM $schema.chat_artifact_jobs WHERE artifact_id = $1::text",
        [artifactId],
      );
      return rows.length === 0 ? null : decodeJob(rows[0]);
    },

    async findClaimable(now, limit) {
      if (limit <= 0) return [];
      const rows = await session.read(
        "chatArtifacts.findClaimable",
        `SELECT artifact_id FROM $schema.chat_artifact_jobs
         WHERE (status = 'queued'
            OR (status = 'processing' AND lease_expires_at IS NOT NULL AND lease_expires_at <= $1::text))
           AND NOT EXISTS (
             SELECT 1 FROM $schema.user_deletion_jobs
             WHERE uid = chat_artifact_jobs.owner_uid AND status <> 'verified'
           )
         ORDER BY created_at, artifact_id
         LIMIT $2::integer`,
        [now, limit],
      );
      return rows.map((row) => row.artifact_id as string);
    },

    transact(artifactId, update) {
      return session.atomically("chatArtifacts.transact", async (tx) => {
        const rows = await tx.read(
          "chatArtifacts.transact",
          "SELECT job FROM $schema.chat_artifact_jobs WHERE artifact_id = $1::text FOR UPDATE",
          [artifactId],
        );
        const current = rows.length === 0 ? null : decodeJob(rows[0]);
        const next = update(current);
        if (next.status === "processing" && next.attempt !== current?.attempt) {
          const deleting = await tx.read("chatArtifacts.transact",
            "SELECT 1 FROM $schema.user_deletion_jobs WHERE uid = $1::text AND status <> 'verified' LIMIT 1",
            [next.ownerUid]);
          if (deleting.length) throw new Error("artifact job is not claimable");
        }
        const bound = bindJobInsertValues({ ...next, artifactId });
        const written = await tx.write(
          "chatArtifacts.transact",
          artifactKey(artifactId),
          `INSERT INTO $schema.chat_artifact_jobs
             (artifact_id, owner_uid, workspace_slug, workspace_owner_uid, status, attempt, lease_expires_at, job, created_at, updated_at)
           VALUES (${bound.placeholders})
           ON CONFLICT (artifact_id) DO UPDATE SET
             owner_uid = EXCLUDED.owner_uid,
             workspace_slug = EXCLUDED.workspace_slug,
             workspace_owner_uid = EXCLUDED.workspace_owner_uid,
             status = EXCLUDED.status,
             attempt = EXCLUDED.attempt,
             lease_expires_at = EXCLUDED.lease_expires_at,
             job = EXCLUDED.job,
             created_at = EXCLUDED.created_at,
             updated_at = EXCLUDED.updated_at
           RETURNING job`,
          bound.values,
        );
        return decodeJob(written[0]);
      });
    },
  };
}
