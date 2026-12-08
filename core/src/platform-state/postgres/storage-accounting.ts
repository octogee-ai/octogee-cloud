import { randomUUID } from "node:crypto";
import type { RecordKey } from "../errors.js";
import {
  WorkspaceStorageQuotaError,
  type WorkspaceStorageAccounting,
} from "../storage-accounting.js";
import type { PostgresSession } from "./session.js";

const OP_RESERVE = "storageAccounting.reserve";
const OP_FINALIZE = "storageAccounting.finalize";
const OP_ROLLBACK = "storageAccounting.rollback";
const OP_RELEASE = "storageAccounting.release";

function quotaKey(slug: string): RecordKey {
  return { aggregate: "workspace-storage-accounting", key: slug };
}

function entryKey(slug: string, path: string): RecordKey {
  return { aggregate: "workspace-storage-accounting", key: `${slug}/${path}` };
}

function finiteBytes(value: unknown): number | null {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null;
}

export const DEFAULT_STORAGE_RESERVATION_TTL_MS = 15 * 60 * 1000;

export interface PostgresStorageAccountingOptions {
  readonly pendingTtlMs?: number;
  readonly now?: () => number;
}

export function createPostgresStorageAccountingRepository(
  session: PostgresSession,
  options: PostgresStorageAccountingOptions = {},
): WorkspaceStorageAccounting {
  const pendingTtlMs = options.pendingTtlMs ?? DEFAULT_STORAGE_RESERVATION_TTL_MS;
  const now = options.now ?? Date.now;
  return {
    reserve(input) {
      const id = randomUUID();
      const nowMs = now();
      return session.atomically(OP_RESERVE, async (tx) => {
        const quotaRows = await tx.read(
          OP_RESERVE,
          "SELECT used_bytes, limit_bytes FROM $schema.workspace_storage_accounting WHERE workspace_slug = $1::text FOR UPDATE",
          [input.slug],
        );
        const entryRows = await tx.read(
          OP_RESERVE,
          `SELECT size_bytes, previous_size_bytes, pending, reservation_id, reserved_at
           FROM $schema.workspace_storage_accounting_entries
           WHERE workspace_slug = $1::text AND path = $2::text
           FOR UPDATE`,
          [input.slug, input.path],
        );
        const quotaBytes = finiteBytes(quotaRows[0]?.used_bytes) ?? input.manifestBytes;
        const entryRow = entryRows[0];
        let effectiveQuotaBytes = quotaBytes;
        let previousSize: number;
        if (entryRow?.pending === true) {
          const reservedAt = finiteBytes(entryRow.reserved_at);
          if (reservedAt !== null && nowMs - reservedAt < pendingTtlMs) {
            throw new Error(`workspace storage path ${input.path} already has a pending write`);
          }
          const staleSize = finiteBytes(entryRow.size_bytes) ?? 0;
          const committedSize = finiteBytes(entryRow.previous_size_bytes) ?? input.manifestPathBytes;
          effectiveQuotaBytes = Math.max(0, quotaBytes - staleSize + committedSize);
          previousSize = committedSize;
        } else {
          previousSize = finiteBytes(entryRow?.size_bytes) ?? input.manifestPathBytes;
        }
        const projectedBytes = effectiveQuotaBytes - previousSize + input.newSize;
        if (projectedBytes > input.limitBytes) {
          throw new WorkspaceStorageQuotaError(input.limitBytes, projectedBytes);
        }
        const nextUsedBytes = Math.max(0, projectedBytes);
        await tx.write(
          OP_RESERVE,
          quotaKey(input.slug),
          `INSERT INTO $schema.workspace_storage_accounting (workspace_slug, used_bytes, limit_bytes)
           VALUES ($1::text, $2::bigint, $3::bigint)
           ON CONFLICT (workspace_slug) DO UPDATE SET
             used_bytes = EXCLUDED.used_bytes,
             limit_bytes = EXCLUDED.limit_bytes`,
          [input.slug, nextUsedBytes, input.limitBytes],
        );
        await tx.write(
          OP_RESERVE,
          entryKey(input.slug, input.path),
          `INSERT INTO $schema.workspace_storage_accounting_entries
             (workspace_slug, path, size_bytes, previous_size_bytes, pending, reservation_id, reserved_at)
           VALUES ($1::text, $2::text, $3::bigint, $4::bigint, true, $5::text, $6::bigint)
           ON CONFLICT (workspace_slug, path) DO UPDATE SET
             size_bytes = EXCLUDED.size_bytes,
             previous_size_bytes = EXCLUDED.previous_size_bytes,
             pending = true,
             reservation_id = EXCLUDED.reservation_id,
             reserved_at = EXCLUDED.reserved_at`,
          [input.slug, input.path, input.newSize, previousSize, id, nowMs],
        );
        return {
          slug: input.slug,
          path: input.path,
          id,
          previousSize,
          newSize: input.newSize,
        };
      });
    },

    async finalize(reservation) {
      await session.atomically(OP_FINALIZE, async (tx) => {
        const rows = await tx.write(
          OP_FINALIZE,
          entryKey(reservation.slug, reservation.path),
          `UPDATE $schema.workspace_storage_accounting_entries
           SET size_bytes = $1::bigint, previous_size_bytes = $1::bigint, pending = false, reservation_id = NULL, reserved_at = NULL
           WHERE workspace_slug = $2::text AND path = $3::text AND reservation_id = $4::text
           RETURNING revision`,
          [reservation.newSize, reservation.slug, reservation.path, reservation.id],
        );
        if (rows.length === 0) {
          throw new Error("workspace storage reservation was lost before commit");
        }
      });
    },

    async rollback(reservation) {
      await session.atomically(OP_ROLLBACK, async (tx) => {
        const quotaRows = await tx.read(
          OP_ROLLBACK,
          "SELECT used_bytes FROM $schema.workspace_storage_accounting WHERE workspace_slug = $1::text FOR UPDATE",
          [reservation.slug],
        );
        const entryRows = await tx.read(
          OP_ROLLBACK,
          `SELECT reservation_id FROM $schema.workspace_storage_accounting_entries
           WHERE workspace_slug = $1::text AND path = $2::text
           FOR UPDATE`,
          [reservation.slug, reservation.path],
        );
        if (entryRows[0]?.reservation_id !== reservation.id) return;
        const usedBytes = finiteBytes(quotaRows[0]?.used_bytes);
        if (usedBytes === null) {
          throw new Error("workspace storage quota state is invalid");
        }
        const restoredBytes = Math.max(0, usedBytes - reservation.newSize + reservation.previousSize);
        await tx.write(
          OP_ROLLBACK,
          quotaKey(reservation.slug),
          "UPDATE $schema.workspace_storage_accounting SET used_bytes = $1::bigint WHERE workspace_slug = $2::text",
          [restoredBytes, reservation.slug],
        );
        if (reservation.previousSize === 0) {
          await tx.write(
            OP_ROLLBACK,
            entryKey(reservation.slug, reservation.path),
            "DELETE FROM $schema.workspace_storage_accounting_entries WHERE workspace_slug = $1::text AND path = $2::text",
            [reservation.slug, reservation.path],
          );
        } else {
          await tx.write(
            OP_ROLLBACK,
            entryKey(reservation.slug, reservation.path),
            `UPDATE $schema.workspace_storage_accounting_entries
             SET size_bytes = $1::bigint, previous_size_bytes = $1::bigint, pending = false, reservation_id = NULL, reserved_at = NULL
             WHERE workspace_slug = $2::text AND path = $3::text`,
            [reservation.previousSize, reservation.slug, reservation.path],
          );
        }
      });
    },

    async release(input) {
      await session.atomically(OP_RELEASE, async (tx) => {
        const quotaRows = await tx.read(
          OP_RELEASE,
          "SELECT used_bytes FROM $schema.workspace_storage_accounting WHERE workspace_slug = $1::text FOR UPDATE",
          [input.slug],
        );
        const entryRows = await tx.read(
          OP_RELEASE,
          `SELECT size_bytes FROM $schema.workspace_storage_accounting_entries
           WHERE workspace_slug = $1::text AND path = $2::text
           FOR UPDATE`,
          [input.slug, input.path],
        );
        if (quotaRows.length === 0) return;
        const usedBytes = finiteBytes(quotaRows[0]?.used_bytes);
        if (usedBytes === null) {
          throw new Error("workspace storage quota state is invalid");
        }
        const removedBytes = finiteBytes(entryRows[0]?.size_bytes) ?? input.removedBytes;
        const nextUsedBytes = Math.max(0, usedBytes - removedBytes);
        await tx.write(
          OP_RELEASE,
          quotaKey(input.slug),
          "UPDATE $schema.workspace_storage_accounting SET used_bytes = $1::bigint WHERE workspace_slug = $2::text",
          [nextUsedBytes, input.slug],
        );
        await tx.write(
          OP_RELEASE,
          entryKey(input.slug, input.path),
          "DELETE FROM $schema.workspace_storage_accounting_entries WHERE workspace_slug = $1::text AND path = $2::text",
          [input.slug, input.path],
        );
      });
    },
  };
}
