import express, { type RequestHandler } from "express";
import type { AgentImportRecord, PlatformStateStore, Stored } from "@octogee/core/platform-state";
import type { BlobStore } from "@octogee/core/workspace/blob-store";
import { logger } from "@octogee/core/http/logging";
import { runtimeBlobStore } from "../lib/runtime-blob-store.js";

export const AGENT_IMPORT_REAP_BATCH = 100;

export interface AgentImportReaperDeps {
  store: Pick<PlatformStateStore, "jobs">;
  blobs?: () => Pick<BlobStore, "deletePrefix">;
  deleteBlobs?(prefix: string): Promise<void>;
  deleteExportBlobs?(prefix: string): Promise<void>;
  requireBearer: RequestHandler;
  now?: () => number;
}

const IMPORT_ID_PATTERN = /^[A-Za-z0-9_-]{1,160}$/;
const COMMIT_PATTERN = /^[0-9a-f]{40}$/;
const SLUG_PATTERN = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;

function validSlug(slug: string | null): slug is string {
  return slug !== null && slug.length >= 2 && slug.length <= 24 && SLUG_PATTERN.test(slug);
}

function assertReapable(record: AgentImportRecord): asserts record is AgentImportRecord & { slug: string } {
  const validCommit = record.importCommit === null || COMMIT_PATTERN.test(record.importCommit);
  if (record.uid.length === 0 || !IMPORT_ID_PATTERN.test(record.importId) || !validSlug(record.slug) || !validCommit) {
    throw new Error(`invalid expired agent import record: ${record.uid}/${record.importId}`);
  }
}

function ownsUserBlobs(record: AgentImportRecord): boolean {
  return record.kind !== "export" && (record.importCommit === null || record.status === "rolled_back");
}

function defaultDeleteBlobs(blobs?: () => Pick<BlobStore, "deletePrefix">): (prefix: string) => Promise<void> {
  const resolveBlobs = blobs ?? runtimeBlobStore;
  return (prefix: string) => resolveBlobs().deletePrefix(prefix);
}

async function reap(
  record: Stored<AgentImportRecord>,
  deps: AgentImportReaperDeps,
  deleteBlobs: (prefix: string) => Promise<void>,
): Promise<void> {
  assertReapable(record);
  const prefix = `agent-imports/${record.uid}/${record.importId}/`;
  if (record.kind === "export" && deps.deleteExportBlobs) await deps.deleteExportBlobs(prefix);
  else await deleteBlobs(prefix);
  if (ownsUserBlobs(record)) await deleteBlobs(`customers/${record.slug}/agent-imports/${record.importId}/`);
  await deps.store.jobs.agentImports.delete(record.uid, record.importId);
}

export function createAgentImportReaperRoutes(deps: AgentImportReaperDeps): express.Router {
  const router = express.Router();
  const deleteBlobs = deps.deleteBlobs ?? defaultDeleteBlobs(deps.blobs);
  const now = deps.now ?? Date.now;
  router.post("/", deps.requireBearer, async (_req, res, next) => {
    try {
      const expired = await deps.store.jobs.agentImports.listExpired(now(), AGENT_IMPORT_REAP_BATCH);
      for (const record of expired) await reap(record, deps, deleteBlobs);
      logger.info("reaped expired agent imports", { cleaned: expired.length });
      res.json({ cleaned: expired.length, more: expired.length === AGENT_IMPORT_REAP_BATCH });
    } catch (error) {
      next(error);
    }
  });
  return router;
}
