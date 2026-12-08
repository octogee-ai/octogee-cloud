import type { RecordKey } from "../errors.js";
import {
  DeliveryIntentReplacedError,
  type DeliveryIntent,
  type DeliveryIntentPatch,
  type DeliveryKind,
  type OpenedDeliveryIntent,
  type ProjectAgentDeliveryIntentsRepository,
  type ProjectDeliveryTarget,
  type QueuedProjectHandoff,
} from "../project-agent-delivery-intents.js";
import type { PostgresSession } from "./session.js";
import { SqlParameters, type Row } from "./sql.js";

function intentKey(target: ProjectDeliveryTarget, kind: DeliveryKind): RecordKey {
  return { aggregate: "project-agent-delivery-intent", key: `${target.workspaceId}/${target.projectSlug}/${kind}` };
}

function handoffKey(target: ProjectDeliveryTarget): RecordKey {
  return { aggregate: "project-agent-handoff", key: `${target.workspaceId}/${target.projectSlug}` };
}

function decodeIntent(row: Row): DeliveryIntent {
  return {
    startedAt: row.started_at as number,
    postAttempted: row.post_attempted === true,
    recoveryBefore: typeof row.recovery_before === "string" ? row.recovery_before : undefined,
  };
}

function decodeHandoff(row: Row): QueuedProjectHandoff {
  const identityRaw = row.identity;
  const identity = (typeof identityRaw === "string" ? JSON.parse(identityRaw) : identityRaw) as QueuedProjectHandoff["identity"];
  return {
    message: row.message as string,
    identity: {
      name: identity.name,
      emoji: identity.emoji,
      persona: identity.persona,
    },
    generation: row.generation as number,
  };
}

function openHandle(
  session: PostgresSession,
  target: ProjectDeliveryTarget,
  kind: DeliveryKind,
  row: Row,
  created: boolean,
): OpenedDeliveryIntent {
  let expectedRevision = String(row.revision);
  return {
    ...decodeIntent(row),
    created,
    async update(patch: DeliveryIntentPatch) {
      const parameters = new SqlParameters();
      const assignments: string[] = [];
      if (patch.startedAt !== undefined) {
        assignments.push(`started_at = ${parameters.add(patch.startedAt, "bigint")}`);
      }
      if (patch.postAttempted !== undefined) {
        assignments.push(`post_attempted = ${parameters.add(patch.postAttempted, "boolean")}`);
      }
      if (patch.recoveryBefore !== undefined) {
        assignments.push(
          patch.recoveryBefore === null
            ? "recovery_before = NULL"
            : `recovery_before = ${parameters.add(patch.recoveryBefore, "text")}`,
        );
      }
      if (assignments.length === 0) assignments.push("started_at = started_at");
      const workspaceParam = parameters.add(target.workspaceId, "text");
      const projectParam = parameters.add(target.projectSlug, "text");
      const kindParam = parameters.add(kind, "text");
      const revisionParam = parameters.add(expectedRevision, "text");
      const rows = await session.write(
        "projectAgentDeliveryIntents.update",
        intentKey(target, kind),
        `UPDATE $schema.project_agent_delivery_intents
         SET ${assignments.join(", ")}
         WHERE workspace_slug = ${workspaceParam}
           AND project_slug = ${projectParam}
           AND kind = ${kindParam}
           AND revision::text = ${revisionParam}
         RETURNING revision`,
        parameters.values,
      );
      if (rows.length === 0) throw new DeliveryIntentReplacedError();
      expectedRevision = String(rows[0].revision);
    },
  };
}

export function createPostgresProjectAgentDeliveryIntentsRepository(
  session: PostgresSession,
): ProjectAgentDeliveryIntentsRepository {
  return {
    recordsIntents: true,

    async openIntent(target, kind, initial) {
      const existing = await session.read(
        "projectAgentDeliveryIntents.openIntent",
        `SELECT started_at, post_attempted, recovery_before, revision
         FROM $schema.project_agent_delivery_intents
         WHERE workspace_slug = $1::text AND project_slug = $2::text AND kind = $3::text`,
        [target.workspaceId, target.projectSlug, kind],
      );
      if (existing.length > 0) return openHandle(session, target, kind, existing[0], false);

      const inserted = await session.write(
        "projectAgentDeliveryIntents.openIntent",
        intentKey(target, kind),
        `INSERT INTO $schema.project_agent_delivery_intents
           (workspace_slug, project_slug, kind, started_at, post_attempted)
         VALUES ($1::text, $2::text, $3::text, $4::bigint, false)
         ON CONFLICT (workspace_slug, project_slug, kind) DO NOTHING
         RETURNING started_at, post_attempted, recovery_before, revision`,
        [target.workspaceId, target.projectSlug, kind, initial.startedAt],
      );
      if (inserted.length > 0) return openHandle(session, target, kind, inserted[0], true);

      const concurrent = await session.execute(
        `SELECT started_at, post_attempted, recovery_before, revision
         FROM $schema.project_agent_delivery_intents
         WHERE workspace_slug = $1::text AND project_slug = $2::text AND kind = $3::text`,
        [target.workspaceId, target.projectSlug, kind],
      );
      if (concurrent.length === 0) {
        throw new Error("Project delivery intent was removed while it was being opened");
      }
      return openHandle(session, target, kind, concurrent[0], false);
    },

    async readIntent(target, kind) {
      const rows = await session.read(
        "projectAgentDeliveryIntents.readIntent",
        `SELECT started_at, post_attempted, recovery_before
         FROM $schema.project_agent_delivery_intents
         WHERE workspace_slug = $1::text AND project_slug = $2::text AND kind = $3::text`,
        [target.workspaceId, target.projectSlug, kind],
      );
      return rows.length === 0 ? null : decodeIntent(rows[0]);
    },

    async readHandoff(target) {
      const rows = await session.read(
        "projectAgentDeliveryIntents.readHandoff",
        `SELECT generation, message, identity
         FROM $schema.project_agent_handoffs
         WHERE workspace_slug = $1::text AND project_slug = $2::text`,
        [target.workspaceId, target.projectSlug],
      );
      return rows.length === 0 ? null : decodeHandoff(rows[0]);
    },

    async writeHandoff(target, handoff) {
      await session.write(
        "projectAgentDeliveryIntents.writeHandoff",
        handoffKey(target),
        `INSERT INTO $schema.project_agent_handoffs
           (workspace_slug, project_slug, generation, message, identity)
         VALUES ($1::text, $2::text, $3::integer, $4::text, $5::jsonb)
         ON CONFLICT (workspace_slug, project_slug) DO UPDATE SET
           generation = EXCLUDED.generation,
           message = EXCLUDED.message,
           identity = EXCLUDED.identity
         WHERE project_agent_handoffs.generation <= EXCLUDED.generation`,
        [target.workspaceId, target.projectSlug, handoff.generation, handoff.message, JSON.stringify(handoff.identity)],
      );
    },
  };
}
