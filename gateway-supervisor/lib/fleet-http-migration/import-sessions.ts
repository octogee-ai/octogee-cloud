import type { Response } from "express";
import { spawn } from "node:child_process";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import type {
  MigrationConfigTransferMode,
  MigrationTransferMode,
  PrepareRsyncImportRequestBody,
} from "@octogee/shared/types/fleet-controller";
import type { MigrationTlsEndpoint } from "../migration-rsync-tls.js";
import type { MigrationHandlerDeps } from "./shared.js";
import { stopRsyncDaemon } from "./rsync-transport.js";

export async function assertTargetImportAllowed(deps: MigrationHandlerDeps, slug: string): Promise<void> {
  if (await deps.readTargetImportPermit?.(slug) === "held") throw new Error("Migration target import is held");
}

export function hasQuietTargetImportState(deps: MigrationHandlerDeps, slug: string): boolean {
  return deps.getMountedUsers?.().includes(slug) === false &&
    !migrationImportBusy() && !Array.from(rsyncImportSessions.values()).some(session => session.slug === slug);
}

export interface RSyncImportSession {
  key: string;
  transferAttemptId?: string;
  migrationId: string;
  slug: string;
  mode: MigrationTransferMode;
  configTransferMode: MigrationConfigTransferMode;
  stageDir: string;
  importDir: string;
  configPath: string;
  secretsPath: string;
  child: ReturnType<typeof spawn>;
  transport: MigrationTlsEndpoint;
  transportClosing?: boolean;
  baselineEntries?: string[];
}

export const rsyncImportSessions = new Map<string, RSyncImportSession>();
const rsyncImportAttempts = new Map<string, { attempt: number; id: string }>();
export const rsyncImportFlags = { preparing: false, aborting: false };
export const finishingRsyncImports = new Set<string>();

export function trackRsyncImportSession(session: RSyncImportSession): void {
  rsyncImportSessions.set(session.key, session);
}

export function rsyncSessionKey(
  migrationId: string,
  slug: string,
  mode: MigrationTransferMode,
): string {
  return `${migrationId}:${slug}:${mode}`;
}

export function ownsRsyncSession(session: RSyncImportSession | undefined, attemptId: string | undefined, res: Response): boolean {
  if (session?.transferAttemptId === attemptId) return true;
  res.status(409).json({ error: "rsync transfer attempt does not own the import session" });
  return false;
}

export function admitRsyncPrepareAttempt(key: string, body: PrepareRsyncImportRequestBody, res: Response): boolean {
  const prior = rsyncImportAttempts.get(key);
  if (body.transferAttemptId === undefined && body.transferAttempt === undefined && !prior) return true;
  if (prior && body.transferAttemptId === undefined) {
    res.status(409).json({ error: "transfer attempt has already been superseded or admitted" });
    return false;
  }
  if (!body.transferAttemptId || !Number.isSafeInteger(body.transferAttempt) || body.transferAttempt! < 1) {
    res.status(400).json({ error: "transfer attempt requires a positive sequence and ID" });
    return false;
  }
  if (prior && body.transferAttempt! <= prior.attempt) {
    res.status(409).json({ error: "transfer attempt has already been superseded or admitted" });
    return false;
  }
  rsyncImportAttempts.set(key, { attempt: body.transferAttempt!, id: body.transferAttemptId });
  return true;
}

export function ownsRsyncCleanup(key: string, attemptId: string | undefined, res: Response): boolean {
  const id = rsyncImportAttempts.get(key)?.id ?? rsyncImportSessions.get(key)?.transferAttemptId;
  if (id === undefined || id === attemptId) return true;
  res.status(409).json({ error: "rsync transfer attempt does not own the import session" });
  return false;
}

export async function stopRsyncTransfer(session: RSyncImportSession): Promise<void> {
  session.transportClosing = true;
  await session.transport.close();
  await stopRsyncDaemon(session.child);
}

export async function stopRsyncSession(session: RSyncImportSession | undefined, preserveStage = false): Promise<void> {
  if (!session) return;
  await stopRsyncTransfer(session);
  rsyncImportSessions.delete(session.key);
  if (!preserveStage) await fs.rm(session.mode === "keys" ? session.stageDir : path.dirname(session.stageDir), { recursive: true, force: true });
  await fs.rm(path.dirname(session.configPath), { recursive: true, force: true }).catch(() => undefined);
}

export async function stopConflictingRsyncSession(migrationId: string, port: number): Promise<void> {
  const sessions = [...rsyncImportSessions.values()];
  const conflictingSession = sessions.find((session) => session.migrationId !== migrationId);
  if (conflictingSession) {
    throw new Error(
      `rsync import port ${port} is already serving migrationId=${conflictingSession.migrationId} slug=${conflictingSession.slug}`,
    );
  }
  for (const session of sessions) {
    await stopRsyncSession(session, true);
  }
}

export function migrationImportBusy(): boolean {
  return rsyncImportFlags.preparing || rsyncImportFlags.aborting || finishingRsyncImports.size > 0;
}

export function ownsFinalMigrationImport(migrationId: string, slug: string): boolean {
  return !rsyncImportFlags.preparing && finishingRsyncImports.size === 1 && finishingRsyncImports.has(rsyncSessionKey(migrationId, slug, "final"));
}
