import { sourceTransferRsyncArgs } from "../source-transfer-rsync.js";
import { sourcesForPushMode } from "../source-transfer-plan.js";
import { log as provisionerLog } from "@octogee/core/config";
import { createServiceLogger, withLogContext, type LogContext } from "@octogee/shared/server/service-logger";
import type { Response, RequestHandler } from "express";
import * as fs from "node:fs/promises";
import * as net from "node:net";
import * as os from "node:os";
import * as path from "node:path";
import {
  type ImportResponse,
  type ActivationManifestExportRequestBody,
  type ActivationManifestExportResponse,
  type ExportPathsRequestBody,
  type ExportPathsResponse,
  type FlushGatewayRequestBody,
  type FlushGatewayResponse,
  type MigrationRequestBody,
  type MigrationTransferMode,
  type PushRsyncStateRequestBody,
  type QuiesceRequestBody,
  type QuiesceResponse,
  MIGRATION_TRANSFER_TIMEOUT_MS,
} from "@octogee/shared/types/fleet-controller";
import { planPostgresAgentExport, exportAgentStoreSnapshots } from "../agent-store-snapshot.js";
import { isMigrationCertificatePem, rsyncTlsConnectProgram } from "../migration-rsync-tls.js";
import { sourceActivationReadinessJobId } from "../fleet-signature.js";
import { readActivationManifest } from "../migration-activation-manifest.js";
import { dlog, OPENCLAW_DIR } from "../config.js";
import { sharedPersistenceIdle } from "../project-persistence.js";
import { checkpointColdTranscripts } from "../transcript-checkpoint.js";
import {
  USER_SYSTEM_CONFIG_TRANSFER,
  type MigrationHandlerDeps,
  readSystemConfigWatchFenceForUser,
  ensureMigrationSourceGiteaKey,
  resumeSystemConfigWatchAfterConvergence,
  parseAndVerifyJsonBody,
  waitForVoiceDrain,
  validateTransferMode,
  parseRsyncPhaseRequest,
  attachImportDisconnectHandlers,
  resolveOpenClawStateDir,
} from "./shared.js";
import {
  RSYNC_IMPORT_MODULE,
  RSYNC_BIN,
  runSpawnChecked,
  validateRsyncTransferCredentials,
} from "./rsync-transport.js";
import {
  authorityBelongsToUser,
  authorizedAgentSources,
  finalSourceAnchorReader,
  retainedSourceExport,
  maybeMaterializeActivationManifest,
} from "./retained-source.js";
import type { CleanWorkspaceAnchor } from "@octogee/core/fleet-migration-client";
import {
  resolveCleanWorkspaceAnchor,
  sameProjectCommits,
  SYSTEM_CONFIG_COMMIT,
  validProjectCommits,
} from "./workspace-anchor.js";

const migrationWarningLogger = createServiceLogger("provisioner");
const GIT_METADATA_DIR = "git-metadata";

function quiesceOptionsForRequest(
  body: QuiesceRequestBody,
): { stopMattermost: boolean; schedulerMigrationId?: string; retainNonportable?: boolean } | undefined {
  if (body.stopMattermost === false) return { stopMattermost: false };
  if (body.schedulerHandoff !== true) return undefined;
  return {
    stopMattermost: true,
    schedulerMigrationId: body.schedulerMigrationId ?? body.migrationId,
    ...(body.retainNonportable === true ? { retainNonportable: true } : {}),
  };
}

export function createQuiesceHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res, _next) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<QuiesceRequestBody>(req, res, deps, log);
    if (!body) return;

    try {
      const voice = await waitForVoiceDrain(deps, body.slug, body.migrationId);
      if (voice.activeCalls > 0) {
        log(`[migration-http] deferring quiesce slug=${body.slug}: ${voice.activeCalls} active voice call(s)`);
        res.status(200).json({ migrationId: body.migrationId, slug: body.slug, drained: false, runningCount: voice.activeCalls });
        return;
      }
      const options = quiesceOptionsForRequest(body);
      const result = options
        ? await deps.adapter.quiesceUser(body.slug, body.timeoutMs ?? 60_000, options)
        : await deps.adapter.quiesceUser(body.slug, body.timeoutMs ?? 60_000);
      const cleanWorkspaceAnchor = result.drained && body.stopMattermost !== false
        ? await resolveCleanWorkspaceAnchor(deps, body.slug)
        : null;
      const response: QuiesceResponse & { cleanWorkspaceAnchor?: CleanWorkspaceAnchor } = {
        migrationId: body.migrationId,
        slug: body.slug,
        drained: result.drained,
        runningCount: result.runningCount,
        ...(cleanWorkspaceAnchor ? { cleanWorkspaceAnchor } : {}),
      };
      (result.drained ? dlog : log)(
        `${result.drained ? "🟢" : "🟡"} [migration-http] quiesce migrationId=${body.migrationId} slug=${body.slug} → drained=${result.drained} runningCount=${result.runningCount}`,
      );
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-http] 🔴 quiesce migrationId=${body.migrationId} slug=${body.slug} failed: ${message}`, { status: "failed" });
      res.status(500).json({ error: "quiesce failed", message });
    }
  });
}

function logFlushResult(ok: boolean, log: (message: string, fields?: LogContext) => void, message: string): void {
  (ok ? dlog : log)(`${ok ? "🟢" : "🔴"} [migration-http] flush ${message}`);
}

type AnchorFlushRequestBody = FlushGatewayRequestBody & {
  anchorOnly?: boolean;
  expectedWorkspaceCommit?: string;
  expectedProjectCommits?: Record<string, string>;
};

function matchAnchorForFlush(
  anchor: CleanWorkspaceAnchor | null,
  body: AnchorFlushRequestBody,
): { commit: string; projectCommits: Record<string, string> } | null {
  if (!anchor) return null;
  const expectedProjects = validProjectCommits(body.expectedProjectCommits);
  const actualProjects = validProjectCommits(anchor.projectCommits);
  if (expectedProjects === undefined || actualProjects === undefined) return null;
  if (body.expectedWorkspaceCommit !== undefined && anchor.commit !== body.expectedWorkspaceCommit) return null;
  if (body.expectedProjectCommits !== undefined && !sameProjectCommits(actualProjects, expectedProjects)) return null;
  return { commit: anchor.commit, projectCommits: actualProjects };
}

async function tryAnchorOnlyFlush(
  deps: MigrationHandlerDeps,
  body: AnchorFlushRequestBody,
  checkIdle: (slug: string) => Promise<boolean>,
): Promise<(FlushGatewayResponse & { anchorOnly: true; workspaceAnchorCommit: string; workspaceAnchorProjectCommits?: Record<string, string> }) | null> {
  const startedAt = Date.now();
  const isShared = deps.adapter.isIsolatedGateway?.() === false;
  // Once quiescing blocks new autosaves, drain earlier ticks via the regular flush if the queue is busy.
  // A matching workspace HEAD alone cannot attest the separate project-agent saves.
  if (isShared && !await checkIdle(body.slug)) return null;
  const matched = matchAnchorForFlush(await resolveCleanWorkspaceAnchor(deps, body.slug), body);
  if (!matched) return null;
  const cleanSystemCommit = !isShared && deps.readCleanSystemConfigCommit
    ? await deps.readCleanSystemConfigCommit(body.slug)
    : null;
  if (!isShared && (typeof cleanSystemCommit !== "string" || !SYSTEM_CONFIG_COMMIT.test(cleanSystemCommit))) {
    return null;
  }
  const durationMs = Math.max(0, Date.now() - startedAt);
  return {
    migrationId: body.migrationId,
    slug: body.slug,
    ok: true,
    durationMs,
    steps: [{ name: "anchor-only-workspace", status: "done", durationMs }],
    ...(cleanSystemCommit ? { systemConfigCommit: cleanSystemCommit } : {}),
    anchorOnly: true,
    workspaceAnchorCommit: matched.commit,
    ...(Object.keys(matched.projectCommits).length > 0 ? { workspaceAnchorProjectCommits: matched.projectCommits } : {}),
  };
}

function validateFlushSystemConfigCommit(reason: string, expectedSystemConfigCommit: unknown): string | null {
  if (reason === "migration-converge") {
    return typeof expectedSystemConfigCommit === "string" && SYSTEM_CONFIG_COMMIT.test(expectedSystemConfigCommit)
      ? null
      : "invalid expectedSystemConfigCommit";
  }
  return expectedSystemConfigCommit !== undefined ? "unexpected expectedSystemConfigCommit" : null;
}

export function createFlushHandler(deps: MigrationHandlerDeps, checkIdle = sharedPersistenceIdle): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res, _next) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<AnchorFlushRequestBody>(req, res, deps, log);
    if (!body) return;
    if (!deps.flushLocalState) {
      res.status(501).json({ error: "flush not configured" });
      return;
    }

    const reason = typeof body.reason === "string" && body.reason ? body.reason : "controller";
    const commitError = validateFlushSystemConfigCommit(reason, body.expectedSystemConfigCommit);
    if (commitError) {
      res.status(400).json({ error: commitError });
      return;
    }

    try {
      if (reason === "migration-final" && body.anchorOnly === true) {
        const anchorResponse = await tryAnchorOnlyFlush(deps, body, checkIdle);
        if (anchorResponse) {
          logFlushResult(true, log, `migrationId=${body.migrationId} slug=${body.slug} ok=true anchorOnly=true durationMs=${anchorResponse.durationMs}`);
          res.status(200).json(anchorResponse);
          return;
        }
      }
      const fenceGeneration = reason === "migration-converge"
        ? await readSystemConfigWatchFenceForUser(deps, body.slug)
        : undefined;
      await ensureMigrationSourceGiteaKey(deps, body.slug, reason);
      await checkpointColdTranscripts(resolveOpenClawStateDir(), body.slug, reason);
      const result = await deps.flushLocalState({
        slug: body.slug,
        reason,
        ...(body.expectedSystemConfigCommit ? { expectedSystemConfigCommit: body.expectedSystemConfigCommit } : {}),
      });
      await resumeSystemConfigWatchAfterConvergence(deps, body.slug, reason, result.ok, fenceGeneration);
      const response: FlushGatewayResponse & { anchorOnly?: boolean } = {
        migrationId: body.migrationId,
        slug: body.slug,
        ...result,
        ...(body.anchorOnly === true ? { anchorOnly: false } : {}),
      };
      logFlushResult(result.ok, log,
        `migrationId=${body.migrationId} slug=${body.slug} ok=${result.ok} durationMs=${result.durationMs}`,
      );
      res.status(result.ok ? 200 : 500).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-http] 🔴 flush migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({ error: "flush failed", message });
    }
  });
}

export function createExportPathsHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res, _next) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<ExportPathsRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;
    const mode = validateTransferMode(body.mode, res);
    if (!mode) return;

    try {
      const allSources = await deps.adapter.listExportPaths(body.slug);
      const sources = sourcesForPushMode(allSources, body.slug, mode);
      if (sources.length === 0) {
        res.status(404).json({
          error: "no export paths",
          message: `nothing to export for slug=${body.slug} mode=${mode}`,
        });
        return;
      }
      const response: ExportPathsResponse = {
        migrationId: body.migrationId,
        slug: body.slug,
        sources,
      };
      dlog(
        `[migration-http] export-paths mode=${mode} migrationId=${body.migrationId} slug=${body.slug} paths=${sources.length}`,
      );
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(
        `[migration-http] 🔴 export-paths migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" },
      );
      res.status(500).json({ error: "export-paths failed", message });
    }
  });
}

export function createSourceActivationReadinessHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res, _next) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<MigrationRequestBody>(req, res, deps, log, sourceActivationReadinessJobId);
    if (!body) return;

    const exportable = await deps.adapter.exportOpenClawActivationManifest?.(body.slug).then(
      () => true,
      () => false,
    ) ?? false;
    res.status(200).json({ migrationId: body.migrationId, slug: body.slug, exportable });
  });
}

export function createActivationManifestExportHandler(
  deps: MigrationHandlerDeps,
): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res, _next) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<ActivationManifestExportRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;

    try {
      if (!deps.adapter.exportOpenClawActivationManifest) {
        throw new Error("source gateway cannot export an OpenClaw activation manifest");
      }
      const manifest = await deps.adapter.exportOpenClawActivationManifest(body.slug);
      const response: ActivationManifestExportResponse = {
        migrationId: body.migrationId,
        slug: body.slug,
        manifest: manifest as unknown as Record<string, unknown>,
      };
      dlog(
        `[migration-http] activation-manifest migrationId=${body.migrationId} slug=${body.slug} exported`,
      );
      res.status(200).json(response);
    } catch (err) {
      if (deps.adapter.isIsolatedGateway?.() === true) {
        const response: ActivationManifestExportResponse = {
          migrationId: body.migrationId,
          slug: body.slug,
          manifest: null,
        };
        const message = err instanceof Error ? err.message : String(err);
        log(
          `[migration-http] activation-manifest migrationId=${body.migrationId} slug=${body.slug} unavailable on user source: ${message}`,
        );
        res.status(200).json(response);
        return;
      }
      const message = err instanceof Error ? err.message : String(err);
      log(
        `[migration-http] 🔴 activation-manifest migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" },
      );
      res.status(500).json({ error: "activation-manifest failed", message });
    }
  });
}

async function sharedSourceExportPaths(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody) {
  const readAnchors = deps.adapter.sourceMigrationAgentAnchors;
  if (!readAnchors) throw new Error("Shared source export requires current migration anchor authority");
  const listed = await deps.adapter.listExportPaths(body.slug);
  const authority = await readAnchors(body.slug, body.migrationId);
  if (!authorityBelongsToUser(authority, body.slug)) throw new Error("Shared source migration anchor authority does not belong to the user");
  const stateDir = resolveOpenClawStateDir();
  const agentId = (source: { cwd: string; path: string }) => source.cwd === stateDir && source.path.split(path.sep)[0] === "agents"
    ? source.path.split(path.sep)[1] ?? null : null;
  const files = listed.filter(source => agentId(source) === null);
  const agents = await authorizedAgentSources(stateDir, authority, files);
  const carried = new Set(agents.map(agentId));
  for (const id of new Set(listed.map(agentId))) {
    if (id === null || carried.has(id)) continue;
    migrationWarningLogger.warn(`[migration-rsync] push-state migrationId=${body.migrationId} slug=${body.slug} leaves agent ${id} on the source: the migration authority does not name it`,
      { migrationId: body.migrationId, builderSlug: body.slug, agentId: id });
  }
  return [...files, ...agents];
}

async function isolatedSourceExportPaths(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, sourceHeld: boolean) {
  const readAnchors = finalSourceAnchorReader(deps, body, sourceHeld);
  if (!readAnchors) throw new Error("Isolated source export requires current migration anchor authority");
  const listed = await deps.adapter.listExportPaths(body.slug);
  const authority = await readAnchors(body.slug, body.migrationId);
  if (!authorityBelongsToUser(authority, body.slug)) throw new Error("Isolated source migration anchor authority does not belong to the user");
  return [...listed, ...await authorizedAgentSources(resolveOpenClawStateDir(), authority, listed)];
}

function preSyncAnchorAuthority(deps: MigrationHandlerDeps) {
  const isolated = deps.adapter.isIsolatedGateway?.();
  if (isolated === undefined) return null;
  const label = isolated ? "isolated" : "shared";
  const read = isolated ? deps.adapter.sourceMigrationAgentAnchors : deps.adapter.sourceAssignedAgentAnchors;
  if (!read) throw new Error(`${label} source pre-sync requires the user's agent anchor authority`);
  return { label, read };
}

async function assertSourceHoldsAuthorizedAgents(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, mode: MigrationTransferMode): Promise<void> {
  const authorityReader = mode === "pre" ? preSyncAnchorAuthority(deps) : null;
  if (!authorityReader) return;
  const { label, read } = authorityReader;
  const authority = await read(body.slug, body.migrationId);
  if (!authorityBelongsToUser(authority, body.slug)) throw new Error(`${label} source migration anchor authority does not belong to the user`);
  const stateDir = resolveOpenClawStateDir();
  const held = await authorizedAgentSources(stateDir, authority, []);
  const missing = authority.map(anchor => anchor.agentId).filter(agentId => !held.some(source => source.path === path.join("agents", agentId)));
  if (missing.length > 0) {
    throw new Error(`${label} source holds no agent store for authorized agents: [${missing.sort().join(", ")}]`);
  }
}

function finalSourceExportPaths(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, sourceHeld: boolean) {
  const isolated = deps.adapter.isIsolatedGateway?.();
  if (isolated === false) return sharedSourceExportPaths(deps, body);
  if (isolated === true) return isolatedSourceExportPaths(deps, body, sourceHeld);
  return deps.adapter.listExportPaths(body.slug);
}

async function sourceExportInventory(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, mode: MigrationTransferMode, signal: AbortSignal) {
  await assertSourceHoldsAuthorizedAgents(deps, body, mode);
  const sourceHeld = mode === "final" && await deps.surgeSourceOpenClawHeld?.({ migrationId: body.migrationId, slug: body.slug }) === true;
  const retainedManifest = mode === "final" ? await readActivationManifest(OPENCLAW_DIR, body.slug).catch((error: NodeJS.ErrnoException) => {
    if (error.code === "ENOENT") return null;
    throw error;
  }) : null;
  const retained = retainedManifest?.sourceWorkspaceIdentities ? await retainedSourceExport(deps, body, signal, sourceHeld) : null;
  const allSources = retained?.sources ?? (mode === "final"
    ? await finalSourceExportPaths(deps, body, sourceHeld)
    : await deps.adapter.listExportPaths(body.slug));
  const sources = sourcesForPushMode(allSources, body.slug, mode);
  const postgres = mode === "final" ? retained?.postgres ?? await planPostgresAgentExport(sources, signal) : [];
  return { sourceHeld, retained, sources, postgres };
}

function validateRsyncTargetHost(value: unknown, res: Response): string | null {
  if (
    typeof value !== "string" ||
    value.length === 0 ||
    value.length > 253 ||
    (!net.isIP(value) && !/^[A-Za-z0-9.-]+$/.test(value))
  ) {
    res.status(400).json({ error: "invalid targetHost" });
    return null;
  }
  return value;
}

function validateRsyncPort(value: unknown, res: Response): number | null {
  if (typeof value !== "number" || !Number.isInteger(value) || value < 1 || value > 65_535) {
    res.status(400).json({ error: "invalid targetPort" });
    return null;
  }
  return value;
}

function validateRsyncPushTarget(body: PushRsyncStateRequestBody, res: Response): {
  targetHost: string;
  targetPort: number;
  targetCertificatePem: string;
  transferUser: string;
  transferKey: string;
} | null {
  const targetHost = validateRsyncTargetHost(body.targetHost, res);
  if (!targetHost) return null;
  const targetPort = validateRsyncPort(body.targetPort, res);
  if (targetPort === null) return null;
  if (!isMigrationCertificatePem(body.targetCertificatePem)) {
    res.status(400).json({ error: "invalid targetCertificatePem" });
    return null;
  }
  const credentials = validateRsyncTransferCredentials(body, res);
  if (!credentials) return null;
  return { targetHost, targetPort, targetCertificatePem: body.targetCertificatePem, ...credentials };
}

function sourcePushConvergence(
  deps: MigrationHandlerDeps,
  body: PushRsyncStateRequestBody,
  mode: MigrationTransferMode,
  log: (msg: string, fields?: LogContext) => void,
): { convergeSource: boolean; refused?: string } {
  if (mode !== "pre") return { convergeSource: false };
  const refusal = deps.sourceMountRefusal?.(body.slug) ?? null;
  if (!refusal) return { convergeSource: true };
  if (refusal.converged) {
    log(`[migration-activation:${body.slug}] exporting the converged configuration; the pending configuration is permanently refused: ${refusal.reason}`);
    return { convergeSource: false };
  }
  const refused = `[migration-activation:${body.slug}] source has no converged configuration for ${body.slug}: its configuration was permanently refused (${refusal.reason}); ` +
    "nothing converged to carry; park and release the user so placement mounts it fresh, or erase it";
  log(`[migration-rsync] 🔴 push-state migrationId=${body.migrationId} slug=${body.slug}: ${refused}`, { status: "failed" });
  return { convergeSource: false, refused };
}

type AnchorPushRequestBody = PushRsyncStateRequestBody & {
  anchorOnly?: boolean;
  workspaceAnchorCommit?: string;
  workspaceAnchorProjectCommits?: Record<string, string>;
};

async function applyAnchorPushFilter<S extends { path: string }>(
  deps: MigrationHandlerDeps,
  body: AnchorPushRequestBody,
  sources: S[],
  retainedPresent: boolean,
  mode: MigrationTransferMode,
): Promise<{
  pushSources: S[];
  anchorRequested: boolean;
  anchorCommitUsed?: string;
  anchorProjectCommitsUsed?: Record<string, string>;
}> {
  const anchorRequested = mode === "final" && body.anchorOnly === true;
  const expectedProjectCommits = validProjectCommits(body.workspaceAnchorProjectCommits);
  if (
    !anchorRequested ||
    retainedPresent ||
    typeof body.workspaceAnchorCommit !== "string" ||
    !SYSTEM_CONFIG_COMMIT.test(body.workspaceAnchorCommit) ||
    expectedProjectCommits === undefined
  ) {
    return { pushSources: sources, anchorRequested };
  }
  const verifiedAnchor = await resolveCleanWorkspaceAnchor(deps, body.slug);
  const verifiedProjects = verifiedAnchor ? validProjectCommits(verifiedAnchor.projectCommits) : undefined;
  if (
    !verifiedAnchor ||
    verifiedAnchor.commit !== body.workspaceAnchorCommit ||
    verifiedProjects === undefined ||
    !sameProjectCommits(verifiedProjects, expectedProjectCommits)
  ) {
    return { pushSources: sources, anchorRequested };
  }
  const customerPath = path.join("customers", body.slug);
  const gitMetaPath = path.join(GIT_METADATA_DIR, body.slug);
  return {
    pushSources: sources.filter((source) => source.path !== customerPath && source.path !== gitMetaPath),
    anchorRequested,
    anchorCommitUsed: verifiedAnchor.commit,
    anchorProjectCommitsUsed: verifiedProjects,
  };
}

function buildPushStateResponse(
  body: AnchorPushRequestBody,
  filtered: { anchorRequested: boolean; anchorCommitUsed?: string; anchorProjectCommitsUsed?: Record<string, string> },
): ImportResponse & { anchorOnly?: boolean; workspaceAnchorCommit?: string; workspaceAnchorProjectCommits?: Record<string, string> } {
  const base: ImportResponse & {
    anchorOnly?: boolean;
    workspaceAnchorCommit?: string;
    workspaceAnchorProjectCommits?: Record<string, string>;
  } = {
    migrationId: body.migrationId,
    slug: body.slug,
    imported: true,
  };
  if (filtered.anchorCommitUsed) {
    base.anchorOnly = true;
    base.workspaceAnchorCommit = filtered.anchorCommitUsed;
    if (filtered.anchorProjectCommitsUsed && Object.keys(filtered.anchorProjectCommitsUsed).length > 0) {
      base.workspaceAnchorProjectCommits = filtered.anchorProjectCommitsUsed;
    }
  } else if (filtered.anchorRequested) {
    base.anchorOnly = false;
  }
  return base;
}

function respondEmptyPushSources(
  res: Response,
  body: AnchorPushRequestBody,
  mode: MigrationTransferMode,
  target: { targetHost: string; targetPort: number },
): void {
  if (mode === "keys") {
    dlog(
      `[migration-rsync] 🟢 push-state mode=keys migrationId=${body.migrationId} slug=${body.slug} target=${target.targetHost}:${target.targetPort} skipped (no export paths)`,
    );
    res.status(200).json(buildPushStateResponse(body, { anchorRequested: false }));
    return;
  }
  res
    .status(404)
    .json({ error: "no export paths", message: `nothing to push for slug=${body.slug}` });
}

export function createPushRsyncStateHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  const timeoutMs = deps.pushStateTimeoutMs ?? MIGRATION_TRANSFER_TIMEOUT_MS;
  return (req, res, _next) => withLogContext({}, async () => {
    const parsed = parseRsyncPhaseRequest<AnchorPushRequestBody>(
      req,
      res,
      deps,
      "push-rsync-state",
      log,
    );
    if (!parsed) return;
    const { body, mode, configTransferMode } = parsed;
    if (
      configTransferMode === USER_SYSTEM_CONFIG_TRANSFER &&
      body.includeActivationManifest === true
    ) {
      res.status(400).json({ error: "configured user system config transfer cannot include activation manifest" });
      return;
    }
    const target = validateRsyncPushTarget(body, res);
    if (!target) return;
    const convergence = sourcePushConvergence(deps, body, mode, log);
    if (convergence.refused) {
      res.status(409).json({ error: "source mount refused", message: convergence.refused });
      return;
    }
    const { targetHost, targetPort, targetCertificatePem, transferUser, transferKey } = target;
    const deadline = Date.now() + timeoutMs;

    let cleanupActivationManifest: () => Promise<void> = async () => {};
    const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), `migration-rsync-push-${body.migrationId}-`));
    const { controller, detach } = attachImportDisconnectHandlers(res, body.migrationId, body.slug, log, "export");
    const transferTimer = setTimeout(() => controller.abort(new Error("rsync push-state transfer deadline exceeded")), Math.max(0, deadline - Date.now()));
    try {
      const { sourceHeld, retained, sources, postgres } = await sourceExportInventory(deps, body, mode, controller.signal);
      if (sources.length === 0) {
        respondEmptyPushSources(res, body, mode, target);
        return;
      }
      const manifestRequest = configTransferMode === USER_SYSTEM_CONFIG_TRANSFER ? { ...body, includeActivationManifest: false } : body;
      const activationManifest = mode === "keys"
        ? { source: null, cleanup: async () => {} }
        : await maybeMaterializeActivationManifest(deps, manifestRequest, {
            signal: controller.signal,
            timeoutMs: remainingTransferTimeout(deadline, controller.signal),
            preserveForRollback: postgres.length > 0,
            sourceHeld,
            convergeSource: convergence.convergeSource,
          });
      cleanupActivationManifest = activationManifest.cleanup;
      if (mode === "final") {
        sources.push(...await exportAgentStoreSnapshots({
          sources,
          postgres,
          exportRoot: path.join(tmpDir, "snapshots"),
          signal: controller.signal,
          log,
          detachAgents: async (agentIds) => {
            if (sourceHeld) {
              await retained?.assertCurrent();
              log(`[migration-rsync] OpenClaw is held for migration ${body.migrationId}; carrying ${agentIds.length} closed anchors without detach`);
              return;
            }
            if (agentIds.length === 1) {
              controller.signal.throwIfAborted();
              if (!deps.adapter.releaseAgent) throw new Error("Gateway cannot detach PostgreSQL agents");
              await deps.adapter.releaseAgent(body.slug, agentIds[0]!, controller.signal);
              return;
            }
            await retained?.assertCurrent();
            if (!deps.adapter.detachSourceAgents) throw new Error("Gateway cannot detach PostgreSQL agents");
            await deps.adapter.detachSourceAgents(body.slug, agentIds, controller.signal);
          },
        }));
      }

      if (activationManifest.source) sources.push(activationManifest.source);
      await retained?.assertCurrent();

      const filtered = await applyAnchorPushFilter(deps, body, sources, retained !== null, mode);
      if (filtered.pushSources.length > 0) {
        const passwordFile = path.join(tmpDir, "rsync.pass");
        await fs.writeFile(passwordFile, `${transferKey}\n`, { encoding: "utf-8", mode: 0o600 });
        const certificatePath = path.join(tmpDir, "target.crt");
        await fs.writeFile(certificatePath, targetCertificatePem, { encoding: "utf-8", mode: 0o600 });
        const destination = `rsync://${transferUser}@${targetHost}/${RSYNC_IMPORT_MODULE}/`;
        dlog(
          `[migration-rsync] push-state mode=${mode} migrationId=${body.migrationId} slug=${body.slug} paths=${filtered.pushSources.length} anchorOnly=${Boolean(filtered.anchorCommitUsed)} target=${targetHost}:${targetPort}`,
        );
        await runSpawnChecked(
          RSYNC_BIN,
          sourceTransferRsyncArgs(filtered.pushSources, passwordFile, destination, mode),
          {
            timeoutMs: remainingTransferTimeout(deadline, controller.signal),
            signal: controller.signal,
            label: "rsync push-state",
            env: {
              ...process.env,
              RSYNC_CONNECT_PROG: rsyncTlsConnectProgram({ certificatePath, host: targetHost, port: targetPort }),
            },
          },
        );
      }
      const response = buildPushStateResponse(body, filtered);
      dlog(
        `[migration-rsync] 🟢 push-state migrationId=${body.migrationId} slug=${body.slug} target=${targetHost}:${targetPort} done`,
      );
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-rsync] 🔴 push-state migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({ error: "push-rsync-state failed", message });
    } finally {
      clearTimeout(transferTimer);
      detach();
      await cleanupActivationManifest();
      await fs.rm(tmpDir, { recursive: true, force: true }).catch(() => undefined);
    }
  });
}

function remainingTransferTimeout(deadline: number, signal: AbortSignal): number {
  signal.throwIfAborted();
  const remaining = deadline - Date.now();
  if (remaining <= 0) throw new Error("rsync push-state preparation exhausted its transfer deadline");
  return remaining;
}
