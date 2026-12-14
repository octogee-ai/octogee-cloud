import { clearMigrationStaging } from "../migration-staging.js";
import { deferredProjectPlaceholderPaths } from "../deferred-project-workspace.js";
import { log as provisionerLog } from "@octogee/core/config";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { Request, Response, RequestHandler } from "express";
import * as fs from "node:fs/promises";
import * as net from "node:net";
import * as os from "node:os";
import * as path from "node:path";
import type {
  AbortRsyncImportRequestBody,
  ImportResponse,
  ActivateImportRequestBody,
  FinishRsyncImportRequestBody,
  MigrationConfigTransferMode,
  MigrationLoadStrategy,
  MigrationRequestBody,
  PrepareRsyncImportRequestBody,
  PrepareRsyncImportResponse,
  PrepareImportRequestBody,
} from "@octogee/shared/types/fleet-controller";
import {
  ACTIVATION_MANIFEST_TRANSFER,
  USER_SYSTEM_CONFIG_TRANSFER,
  type MigrationHandlerDeps,
  removeUserWithSystemConfigWatchPaused,
  parseAndVerifyJsonBody,
  validateTransferMode,
  stagingIdentity,
  parseRsyncPhaseRequest,
  attachImportDisconnectHandlers,
} from "./shared.js";
import {
  RSYNC_IMPORT_MODULE,
  requestLocalAddress,
  rsyncPortFromDeps,
  writeRsyncDaemonConfig,
  validateRsyncTransferCredentials,
  startRsyncTransport,
} from "./rsync-transport.js";
import {
  assertTargetImportAllowed,
  hasQuietTargetImportState,
  type RSyncImportSession,
  rsyncImportSessions,
  rsyncImportFlags,
  finishingRsyncImports,
  trackRsyncImportSession,
  rsyncSessionKey,
  ownsRsyncSession,
  admitRsyncPrepareAttempt,
  ownsRsyncCleanup,
  stopRsyncTransfer,
  stopRsyncSession,
  stopConflictingRsyncSession,
  migrationImportBusy,
} from "./import-sessions.js";
import { prepareRsyncImportDirectories, validateStagedRsyncImport } from "./import-staging.js";
import {
  activateImportedUserForMigration,
  type ConfiguredUserActivation,
  configuredUserActivationRequest,
  systemConfigImportTarget,
  liveImportAdmission,
  admitLiveConfiguredUserImport,
  sharedTargetWorkspaceRestore,
  activateFinishedRsyncImport,
  assertLiveUserUnassigned,
} from "./target-activation.js";
import { deliverStagedImport } from "./staged-import.js";
import { readBuilderHandoff, recordBuilderHandoff } from "./builder-handoff.js";
import {
  SYSTEM_CONFIG_COMMIT,
  validProjectCommits,
  verifyTargetWorkspaceAtAnchor,
} from "./workspace-anchor.js";

export function createTargetImportHoldWitnessHandler(deps: MigrationHandlerDeps) {
  const log = deps.log ?? provisionerLog;
  return (req: Request, res: Response) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<MigrationRequestBody & { nonce: string }>(req, res, deps, log);
    if (!body) return;
    if (typeof body.nonce !== "string" || !/^[a-f0-9]{32}$/.test(body.nonce)) {
      res.status(400).json({ error: "Invalid target hold nonce" });
      return;
    }
    try {
      if (await deps.readTargetImportPermit?.(body.slug) === "held" && hasQuietTargetImportState(deps, body.slug)) {
        res.status(200).json({ migrationId: body.migrationId, slug: body.slug, nonce: body.nonce, held: true });
        return;
      }
      res.status(409).json({ error: "Migration target import is not held" });
    } catch {
      res.status(503).json({ error: "Migration target import hold unavailable" });
    }
  });
}

export function createPrepareImportHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<PrepareImportRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;
    const mode = validateTransferMode(body.mode, res);
    if (!mode) return;

    try {
      await assertTargetImportAllowed(deps, body.slug);
      const importDir = mode === "keys"
        ? await deps.adapter.prepareKeyImportDir(body.slug)
        : await deps.adapter.prepareImportDir(body.slug, mode);
      if (mode !== "keys") deps.adapter.markUserMigratingIn?.(body.slug);
      log(
        `[migration-http] prepare-import mode=${mode} migrationId=${body.migrationId} slug=${body.slug} dir=${importDir}`,
      );
      const response: ImportResponse = {
        migrationId: body.migrationId,
        slug: body.slug,
        imported: true,
      };
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(
        `[migration-http] 🔴 prepare-import migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" },
      );
      res.status(500).json({ error: "prepare-import failed", message });
    }
  });
}

export function createActivateImportHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<ActivateImportRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;

    try {
      await assertTargetImportAllowed(deps, body.slug);
      deps.adapter.markUserMigratingIn?.(body.slug);
      const verificationPending = await activateImportedUserForMigration({
        deps,
        slug: body.slug,
        migrationId: body.migrationId,
        mode: "default",
      });
      deps.adapter.writeMountMarker?.(body.slug);
      deps.adapter.onMounted?.(body.slug);
      const response: ImportResponse = {
        migrationId: body.migrationId,
        slug: body.slug,
        imported: true,
        ...(verificationPending ? { verificationPending } : {}),
      };
      log(
        `${verificationPending ? "🟡" : "🟢"} [migration-http] activate-import migrationId=${body.migrationId} slug=${body.slug}` +
        (verificationPending ? ` (verification pending: ${verificationPending})` : ""),
      );
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(
        `[migration-http] 🔴 activate-import migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" },
      );
      res.status(500).json({ error: "activate-import failed", message });
    }
  });
}

function validateMigrationLoadStrategy(
  value: unknown,
  res: Response,
): MigrationLoadStrategy | null {
  if (value === undefined || value === "standard") return "standard";
  if (value === "expedited") return value;
  res.status(400).json({ error: "invalid loadStrategy" });
  return null;
}

function validateRsyncSourceAddress(sourcePodIp: string | undefined, res: Response): boolean {
  if (sourcePodIp === undefined || net.isIP(sourcePodIp)) return true;
  res.status(400).json({ error: "invalid sourcePodIp" });
  return false;
}

export function createPrepareRsyncImportHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const parsed = parseRsyncPhaseRequest<PrepareRsyncImportRequestBody>(
      req,
      res,
      deps,
      "prepare-rsync-import",
      log,
    );
    if (!parsed) return;
    const { body, mode, configTransferMode } = parsed;
    const credentials = validateRsyncTransferCredentials(body, res);
    if (!credentials) return;
    const { transferUser, transferKey } = credentials;
    if (!validateRsyncSourceAddress(body.sourcePodIp, res)) return;

    if (migrationImportBusy()) {
      res.status(409).json({ error: "migration import preparation is already in progress" });
      return;
    }
    const port = rsyncPortFromDeps(deps);
    const key = rsyncSessionKey(body.migrationId, body.slug, mode);
    if (!admitRsyncPrepareAttempt(key, body, res)) return;
    rsyncImportFlags.preparing = true;
    let activation: ConfiguredUserActivation | null = null;
    try {
      await assertTargetImportAllowed(deps, body.slug);
      activation = await configuredUserActivationRequest(deps, body, mode, configTransferMode);
      if (activation?.live) {
        await admitLiveConfiguredUserImport(deps, activation);
      } else if (activation) {
        await deps.reserveSurgeTarget!(activation.request);
      } else if (configTransferMode === USER_SYSTEM_CONFIG_TRANSFER) {
        await deps.reserveSurgeTarget?.({ migrationId: body.migrationId, slug: body.slug });
      }
      await stopConflictingRsyncSession(body.migrationId, port);
      const { tmpDir, stageDir, importDir, baselineEntries } = await prepareRsyncImportDirectories(deps, body, mode, configTransferMode);
      const { configPath, secretsPath } = await writeRsyncDaemonConfig({
        dir: tmpDir,
        stageDir,
        transferUser,
        transferKey,
      });
      const { child, transport, publicPort } = await startRsyncTransport({
        deps,
        tmpDir,
        configPath,
        publicPort: port,
        sourcePodIp: body.sourcePodIp,
        log,
      });
      const session: RSyncImportSession = {
        key,
        transferAttemptId: body.transferAttemptId,
        migrationId: body.migrationId,
        slug: body.slug,
        mode,
        configTransferMode,
        stageDir,
        importDir,
        configPath,
        secretsPath,
        child,
        transport,
        baselineEntries,
      };
      trackRsyncImportSession(session);
      child.on("exit", (code, signal) => {
        if (rsyncImportSessions.get(key) === session) rsyncImportSessions.delete(key);
        if (session.transportClosing) return;
        session.transportClosing = true;
        log(
          `[migration-rsync] 🔴 rsync daemon exited before its import finished code=${code} signal=${signal} migrationId=${body.migrationId} slug=${body.slug}; closing import port ${publicPort}`,
          { status: "failed" },
        );
        session.transport.close().catch((error: unknown) => {
          log(
            `[migration-rsync] 🔴 import port ${publicPort} did not close migrationId=${body.migrationId} slug=${body.slug}: ${error instanceof Error ? error.message : String(error)}`,
            { status: "failed" },
          );
        });
      });
      child.on("error", (err) => {
        log(
          `[migration-rsync] 🔴 rsync daemon error migrationId=${body.migrationId} slug=${body.slug}: ${err.message}`, { status: "failed" },
        );
      });
      const response: PrepareRsyncImportResponse = {
        migrationId: body.migrationId,
        slug: body.slug,
        imported: true,
        host: requestLocalAddress(req),
        port: publicPort,
        module: RSYNC_IMPORT_MODULE,
        certificatePem: transport.certificatePem,
      };
      log(
        `🟡 [migration-rsync] prepare-import mode=${mode} migrationId=${body.migrationId} slug=${body.slug} port=${publicPort}`,
      );
      res.status(200).json(response);
    } catch (err) {
      await stopRsyncSession(rsyncImportSessions.get(key)).catch(() => undefined);
      if (activation && !activation.live) {
        await deps.unreserveSurgeTarget!(activation.request).catch((error: unknown) => {
          log(`[migration-rsync] failed to cancel user preparation migrationId=${body.migrationId} slug=${body.slug}: ${String(error)}`);
        });
      }
      const message = err instanceof Error ? err.message : String(err);
      log(
        `[migration-rsync] 🔴 prepare-import migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" },
      );
      res.status(500).json({ error: "prepare-rsync-import failed", message });
    } finally {
      rsyncImportFlags.preparing = false;
    }
  });
}

async function finishTargetPreparation(
  deps: MigrationHandlerDeps,
  stage: { directory: string; entries: ReadonlySet<string> },
  body: FinishRsyncImportRequestBody,
  configTransferMode: MigrationConfigTransferMode,
  signal: AbortSignal,
): Promise<void> {
  const activation = await configuredUserActivationRequest(deps, body, "pre", configTransferMode);
  const placeholders = new Set(activation ? deferredProjectPlaceholderPaths(stage.directory, body.slug) : []);
  const sourceEntries = [...stage.entries].filter(entry => !placeholders.has(entry));
  await fs.writeFile(path.join(path.dirname(stage.directory), "source-entries.json"), JSON.stringify(sourceEntries), { mode: 0o600 });
  if (!activation || activation.live) return;
  if (!deps.prepareSurgeTarget) throw new Error("Isolated target preparation is unavailable");
  await deps.prepareSurgeTarget(activation.request, signal);
}

function validateRsyncImportSessionPolicy(session: RSyncImportSession, body: FinishRsyncImportRequestBody, configTransferMode: MigrationConfigTransferMode, res: Response): boolean {
  if (session.configTransferMode !== configTransferMode) {
    res.status(409).json({ error: "rsync import config transfer mode does not match prepared session" });
    return false;
  }
  return true;
}

function completedImportResponse(body: MigrationRequestBody, verificationPending: string | undefined): ImportResponse {
  return { migrationId: body.migrationId, slug: body.slug, imported: true,
    ...(verificationPending ? { verificationPending } : {}) };
}

function finishedImportLog(body: MigrationRequestBody, mode: string, verificationPending: string | undefined, stageMs: number, activateMs: number): string {
  return `${verificationPending ? "🟡" : "🟢"} [migration-rsync] finish-import mode=${mode} migrationId=${body.migrationId} slug=${body.slug} ${verificationPending ? "verification-pending" : "done"}` +
    ` stageMs=${stageMs} activateMs=${activateMs}` +
    (verificationPending ? ` (verification pending: ${verificationPending})` : "");
}

function importCompletionBlocker(deps: MigrationHandlerDeps): string | null {
  if (migrationImportBusy()) return "migration import completion is already in progress";
  if (deps.adapter.isIsolatedGateway?.() === true && deps.surgeReleaseInProgress?.()) return "User surge release is already in progress";
  return null;
}

async function verifyFinishedImportAnchor(
  deps: MigrationHandlerDeps,
  slug: string,
  importDir: string,
  expectedCommit: unknown,
  rawProjectCommits: unknown,
): Promise<boolean> {
  const expectedProjectCommits = validProjectCommits(rawProjectCommits);
  if (typeof expectedCommit !== "string" || !SYSTEM_CONFIG_COMMIT.test(expectedCommit) || expectedProjectCommits === undefined) {
    return false;
  }
  const verifier = deps.verifyTargetWorkspaceAnchor ?? verifyTargetWorkspaceAtAnchor;
  return verifier(slug, importDir, expectedCommit, expectedProjectCommits);
}

type FinishAnchorRequestBody = FinishRsyncImportRequestBody & {
  anchorOnly?: boolean;
  workspaceAnchorCommit?: string;
  workspaceAnchorProjectCommits?: Record<string, string>;
};

function acquireFinishImportContext(
  parsed: NonNullable<ReturnType<typeof parseRsyncPhaseRequest<FinishAnchorRequestBody>>>,
  res: Response,
  deps: MigrationHandlerDeps,
) {
  const { body, mode, configTransferMode } = parsed;
  const loadStrategy = validateMigrationLoadStrategy(body.loadStrategy, res);
  if (!loadStrategy) return null;
  const key = rsyncSessionKey(body.migrationId, body.slug, mode);
  const session = rsyncImportSessions.get(key);
  if (!ownsRsyncSession(session, body.transferAttemptId, res)) return null;
  if (!session) {
    res.status(404).json({ error: "rsync import session not found" });
    return null;
  }
  if (!validateRsyncImportSessionPolicy(session, body, configTransferMode, res)) return null;
  const blocker = importCompletionBlocker(deps);
  if (blocker) {
    res.status(409).json({ error: blocker });
    return null;
  }
  return { body, mode, configTransferMode, loadStrategy, key, session };
}

async function handleBuilderHandoffControlRequest(
  deps: MigrationHandlerDeps,
  { body, mode, configTransferMode }: NonNullable<ReturnType<typeof parseRsyncPhaseRequest<FinishAnchorRequestBody>>>,
  res: Response,
  log: typeof provisionerLog,
): Promise<boolean> {
  if (body.acknowledgeBuilderHandoff === undefined && body.readBuilderHandoffOnly === undefined) return false;
  if (![
    body.acknowledgeBuilderHandoff === true,
    body.readBuilderHandoffOnly === undefined || body.readBuilderHandoffOnly === true,
    mode === "final", configTransferMode === ACTIVATION_MANIFEST_TRANSFER,
    deps.adapter.isIsolatedGateway?.() === true, deps.adapter.isConfiguredUser?.(body.slug) === true,
    typeof body.transferAttemptId === "string" && body.transferAttemptId.length > 0,
  ].every(Boolean)) {
    res.status(400).json({ error: "invalid Builder handoff request" });
    return true;
  }
  if (!body.readBuilderHandoffOnly) return false;
  try {
    const builderHandoff = await readBuilderHandoff(deps, body);
    if (builderHandoff) res.status(200).json({ ...completedImportResponse(body, undefined), builderHandoff });
    else res.status(404).json({ error: "Builder handoff acknowledgment unavailable" });
  } catch (error) {
    log(`[migration-rsync] Builder handoff replay failed migrationId=${body.migrationId}: ${error instanceof Error ? error.message : String(error)}`);
    res.status(409).json({ error: "Builder handoff acknowledgment unavailable" });
  }
  return true;
}

async function finishImportResponse(
  deps: MigrationHandlerDeps,
  body: FinishAnchorRequestBody,
  importedAuthority: Awaited<ReturnType<typeof deliverStagedImport>>,
  verificationPending: string | undefined,
  signal: AbortSignal,
): Promise<ImportResponse> {
  const response = completedImportResponse(body, verificationPending);
  if (body.acknowledgeBuilderHandoff) {
    if (verificationPending) throw new Error("Builder config application is still pending");
    response.builderHandoff = await recordBuilderHandoff(deps, body, importedAuthority, signal);
  }
  return response;
}

export function createFinishRsyncImportHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const parsed = parseRsyncPhaseRequest<FinishAnchorRequestBody>(req, res, deps, "finish-rsync-import", log);
    if (!parsed) return;
    if (await handleBuilderHandoffControlRequest(deps, parsed, res, log)) return;
    const acquired = acquireFinishImportContext(parsed, res, deps);
    if (!acquired) return;
    const { body, mode, configTransferMode, loadStrategy, key, session } = acquired;
    finishingRsyncImports.add(key);
    const { controller, detach } = attachImportDisconnectHandlers(
      res,
      body.migrationId,
      body.slug,
      log,
    );
    let preserveStage = false;
    let sessionReleased = false;
    try {
      await assertTargetImportAllowed(deps, body.slug);
      const startedAt = Date.now();
      await stopRsyncTransfer(session);
      const stagedEntries = await validateStagedRsyncImport(session, body.slug, mode, configTransferMode, log);
      if (typeof stagedEntries === "string") {
        log(
          `[migration-rsync] 🔴 finish-import migrationId=${body.migrationId} slug=${body.slug} rejected: ${stagedEntries}`, { status: "failed" },
        );
        res.status(400).json({ error: "rsync import failed validation", message: stagedEntries });
        return;
      }
      const anchorOnly = mode === "final" && body.anchorOnly === true;
      if (anchorOnly && !await verifyFinishedImportAnchor(deps, body.slug, session.importDir, body.workspaceAnchorCommit, body.workspaceAnchorProjectCommits)) {
        log(`[migration-rsync] 🔴 finish-import migrationId=${body.migrationId} slug=${body.slug}: workspace anchor mismatch`, { status: "failed" });
        res.status(409).json({ error: "workspace anchor mismatch", message: "target workspace does not match attested clean anchor commit" });
        return;
      }
      const activation = await configuredUserActivationRequest(deps, body, mode, configTransferMode);
      const beforeRuntimePublish = mode === "final" ? await sharedTargetWorkspaceRestore(deps, body, session.importDir, controller.signal, session.stageDir) : undefined;
      const importedAuthority = await deliverStagedImport({
        preserveSource: body.preserveSource,
        ...(anchorOnly ? { preserveWorkspaceEntries: true } : {}),
        deps,
        session,
        stagedEntries,
        slug: body.slug,
        mode,
        activation,
        heldTarget: await systemConfigImportTarget(deps, body, configTransferMode),
        signal: controller.signal,
        log,
      });
      const stagedAt = Date.now();
      if (mode === "pre") {
        await finishTargetPreparation(deps, { directory: session.stageDir, entries: stagedEntries }, body, configTransferMode, controller.signal);
        preserveStage = true;
      }
      const verificationPending = mode === "final"
        ? await activateFinishedRsyncImport({
          deps,
          body,
          configTransferMode,
          loadStrategy,
          signal: controller.signal,
          beforeRuntimePublish,
        })
        : undefined;
      const activatedAt = Date.now();
      const response = await finishImportResponse(deps, body, importedAuthority, verificationPending, controller.signal);
      await stopRsyncSession(session, preserveStage);
      sessionReleased = true;
      finishingRsyncImports.delete(key);
      controller.signal.throwIfAborted();
      log(finishedImportLog(body, mode, verificationPending, stagedAt - startedAt, activatedAt - stagedAt));
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-rsync] 🔴 finish-import migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      respondImportFailure(res, controller.signal, err);
    } finally {
      detach();
      if (!sessionReleased) {
        try { await stopRsyncSession(session, preserveStage); } finally { finishingRsyncImports.delete(key); }
      }
    }
  });
}

export function createAbortRsyncImportHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const parsed = parseRsyncPhaseRequest<AbortRsyncImportRequestBody>(req, res, deps, "abort-rsync-import", log);
    if (!parsed) return;
    const { body, mode, configTransferMode } = parsed;
    const key = rsyncSessionKey(body.migrationId, body.slug, mode);
    if (migrationImportBusy()) {
      res.status(409).json({ error: "migration import is still in progress" });
      return;
    }
    if (!ownsRsyncCleanup(key, body.transferAttemptId, res)) return;
    if (!rsyncImportSessions.has(key) && rsyncImportSessions.size > 0) {
      res.status(200).json({ migrationId: body.migrationId, slug: body.slug, imported: false });
      return;
    }
    rsyncImportFlags.aborting = true;
    try {
      await stopRsyncSession(rsyncImportSessions.get(key));
      await clearMigrationStaging(os.tmpdir(), stagingIdentity(deps, body, configTransferMode));
      let activation: ConfiguredUserActivation | null = null;
      try {
        activation = await configuredUserActivationRequest(deps, body, mode, configTransferMode);
        if (activation && !await releaseAbortedUserImport(deps, activation)) {
          log(`[migration-rsync] abort-import left the live user untouched: import was never admitted migrationId=${body.migrationId} slug=${body.slug}`);
          res.status(200).json({ migrationId: body.migrationId, slug: body.slug, imported: false });
          return;
        }
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        log(`🔴 [migration-rsync] abort-import failed migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
        res.status(500).json({ error: "abort-import failed", message });
        return;
      }
      if (activation || configTransferMode === USER_SYSTEM_CONFIG_TRANSFER) {
        deps.adapter.clearMountMarker?.(body.slug);
        deps.adapter.clearUserMigratingIn?.(body.slug);
        deps.adapter.onUnmounted?.(body.slug);
      }
      log(`🟢 [migration-rsync] abort-import migrationId=${body.migrationId} slug=${body.slug}`);
      res.status(200).json({ migrationId: body.migrationId, slug: body.slug, imported: false });
    } finally {
      rsyncImportFlags.aborting = false;
    }
  });
}

async function releaseAbortedUserImport(deps: MigrationHandlerDeps, activation: ConfiguredUserActivation): Promise<boolean> {
  if (!activation.live) {
    let cleaned = false;
    const state = await deps.unreserveSurgeTarget!(activation.request, async assertCurrent => {
      const remove = deps.adapter.removeImportedUserBySlug;
      if (!remove) throw new Error("held user import cannot be returned without imported-user removal");
      await removeUserWithSystemConfigWatchPaused({ deps, slug: activation.request.slug,
        remove: () => remove(activation.request.slug, undefined, undefined, { ...activation.request, assertCurrent }) });
      cleaned = true;
    });
    if (!cleaned) throw new Error("User import cleanup was not executed before unreserve");
    if (state.mode !== "held") throw new Error("cannot clear an import while its user process is permitted");
    return true;
  }
  if (await liveImportAdmission(deps, activation) !== "admitted") return false;
  const remove = deps.adapter.removeImportedUserBySlug;
  if (!remove) throw new Error("live user import cannot be returned without imported-user removal");
  await assertLiveUserUnassigned(deps, activation);
  const { slug } = activation.request;
  await removeUserWithSystemConfigWatchPaused({ deps, slug, remove: () => remove(slug) });
  return true;
}

function respondImportFailure(
  res: Response,
  controllerSignal: AbortSignal,
  err: unknown,
): void {
  if (res.writableEnded) return;
  const message = err instanceof Error ? err.message : String(err);
  if (controllerSignal.aborted && !res.headersSent) {

res.status(499).json({ error: "client disconnected", message });
    return;
  }
  if (!res.headersSent) {
    res.status(500).json({ error: "import failed", message });
    return;
  }
  res.destroy(err instanceof Error ? err : new Error(message));
}
