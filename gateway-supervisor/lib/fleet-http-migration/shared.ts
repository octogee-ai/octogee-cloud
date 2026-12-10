import type { HeldNativeSourceKeeper } from "../held-native-source-reconcile.js";
import type { CleanWorkspaceAnchor } from "@octogee/core/fleet-migration-client";
import type { FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import { updateVoiceMigration, type VoiceMigrationInput } from '../voice-migration.js';
import type { MigrationStagingIdentity } from "../migration-staging.js";
import { setLogContext, type LogContext } from "@octogee/shared/server/service-logger";
import type { Request, Response } from "express";
import * as path from "node:path";
import {
  type ScheduleCheckResult,
  type ScheduleRemoveResult,
  type ScheduleRestoreResult,
  type ScheduleSnapshotResult,
  type ScheduleTransferRequestBody,
  type FlushGatewayResponse,
  type MigrationConfigTransferMode,
  type MigrationRequestBody,
  type MigrationTransferMode,
  type RsyncMigrationRpcPhase,
  SIGNATURE_HEADER,
} from "@octogee/shared/types/fleet-controller";
import { isValidUsername } from "@octogee/shared/types/identity";
import type { OpenMigrationTlsEndpoint } from "../migration-rsync-tls.js";
import type { OpenClawCommand } from "../openclaw-cli.js";
import { upgradeImportedAgentStores } from "../openclaw-import-upgrade.js";
import { gatewayScopedJobId, verifyFleetHttpRequest } from "../fleet-signature.js";
import { rejectMisaddressedGateway } from "../fleet-gateway-path.js";
import type { UserLifecycleAdapter } from "../user-lifecycle.js";
import { withUserRemoval } from "../user-removal-exclusion.js";
import {
  disableSystemConfigWatch,
  enableSystemConfigWatch,
  isConfiguredGatewayUser,
  readSystemConfigWatchFenceGeneration,
} from "../system-config-watch-state.js";
import { OPENCLAW_DIR } from "../config.js";
import type { SurgeOpenClawProcessGateState } from "@octogee/shared/server/surge-openclaw-process";
import { userClaimSlug } from "@octogee/shared/server/user-claim";

export const USER_SYSTEM_CONFIG_TRANSFER = "configured-builder-system-config" as const;
export const ACTIVATION_MANIFEST_TRANSFER = "activation-manifest" as const;

export interface SourceMountRefusal {
  reason: string;
  converged: boolean;
}

export interface MigrationHandlerDeps {
  getHeldSourceKeeper?: () => HeldNativeSourceKeeper | undefined;
  readHeldSourceSnapshot?: (uid: string) => Promise<FleetBrokerUserSnapshot | null>;
  voiceMigration?: (input: VoiceMigrationInput) => Promise<{ activeCalls: number }>;
  voiceDrainWaitMs?: number;
  voiceDrainSleep?: (ms: number) => Promise<void>;
  publicKey: string;
  gatewayId: string;
  adapter: UserLifecycleAdapter;
  readTargetImportPermit?: (slug: string) => Promise<"permitted" | "held">;
  scheduleTransfer?: (
    body: ScheduleTransferRequestBody,
  ) => Promise<ScheduleSnapshotResult | ScheduleRestoreResult | ScheduleRemoveResult | ScheduleCheckResult>;

  log?: (msg: string, fields?: LogContext) => void;

  now?: () => number;

getMountedUsers?: () => readonly string[];

userAttachPending?: (slug: string) => Promise<boolean>;

sourceMountRefusal?: (slug: string) => SourceMountRefusal | null;

fetch?: typeof globalThis.fetch;

pushStateTimeoutMs?: number;

migrationRsyncPort?: number;

waitForRsyncReady?: (port: number) => Promise<void>;

flushLocalState?: (input: {
  slug: string;
  reason: string;
  expectedSystemConfigCommit?: string;
}) => Promise<Omit<FlushGatewayResponse, "migrationId" | "slug">>;
prepareSurgeTarget?: (input: { migrationId: string; slug: string; targetPodUid: string }, signal?: AbortSignal) => Promise<void>;
releaseSurgeReadiness?: (input: { migrationId: string; targetPodUid: string; importSlug?: string }) => Promise<void>;
supportsFreshTargetResume?: (input: { slug: string; migrationId: string }) => boolean | Promise<boolean>;
freshTargetResume?: (input: { migrationId: string; slug: string; assignmentEpoch?: number; phase: "requires-explicit" | "ensure-process" | "continue-activation" | "publish" }) => Promise<boolean>;
permitFreshRestoreTarget?: (input: { migrationId: string; slug: string; targetPodUid: string }, restoredRevision?: string) => Promise<void>;
completeFreshBuilderProjection?: (uid: string, slug: string, revision: string) => void;
reserveSurgeTarget?: (input: { migrationId: string; slug: string }) => Promise<void>;
surgeTargetOpenClawHeld?: (input: {
  migrationId: string;
  slug: string;
  targetPodUid: string;
}) => Promise<boolean>;
surgeSourceOpenClawHeld?: (input: { migrationId: string; slug: string }) => Promise<boolean>;
surgeTargetLive?: (input: { migrationId: string; slug: string; targetPodUid: string }) => Promise<boolean>;
admitLiveSurgeTarget?: (input: { migrationId: string; slug: string; targetPodUid: string }) => Promise<void>;
liveSurgeTargetAssigned?: (input: { migrationId: string; slug: string; targetPodUid: string }) => Promise<boolean>;
unreserveSurgeTarget?: (input: {
  migrationId: string;
  slug: string;
  targetPodUid: string;
}, cleanup?: (assertCurrent: () => Promise<void>) => Promise<void>) => Promise<SurgeOpenClawProcessGateState>;
pauseSystemConfigWatch?: (slug: string) => Promise<string | void>;
readSystemConfigWatchFence?: (slug: string) => Promise<string | null>;
resumeSystemConfigWatch?: (
  slug: string,
  expectedGeneration?: string | null,
) => Promise<boolean | void>;
runOpenClaw?: OpenClawCommand;
upgradeImportedAgents?: typeof upgradeImportedAgentStores;
surgeReleaseInProgress?: () => boolean;
openMigrationTlsEndpoint?: OpenMigrationTlsEndpoint;
reserveLoopbackPort?: () => Promise<number>;
liveRosterAgentIds?: () => Promise<ReadonlySet<string>>;
procRoot?: string;
inspectCleanWorkspaceAnchor?: (slug: string) => Promise<CleanWorkspaceAnchor | null>;
readCleanSystemConfigCommit?: (slug: string) => Promise<string | null>;
verifyTargetWorkspaceAnchor?: (
  slug: string,
  importDir: string,
  commit: string,
  projectCommits: Record<string, string>,
) => Promise<boolean>;
}

export async function pauseSystemConfigWatchForUser(
  deps: MigrationHandlerDeps,
  slug: string,
): Promise<string | undefined> {
  if (deps.pauseSystemConfigWatch) {
    return (await deps.pauseSystemConfigWatch(slug)) ?? undefined;
  }
  const configuredBuilder = userClaimSlug();
  if (!configuredBuilder) return undefined;
  if (!isConfiguredGatewayUser(slug)) {
    throw new Error(
      `system config watcher belongs to ${configuredBuilder}, not migration user ${slug}`,
    );
  }
  return disableSystemConfigWatch(OPENCLAW_DIR, slug);
}

export async function readSystemConfigWatchFenceForUser(
  deps: MigrationHandlerDeps,
  slug: string,
): Promise<string | null | undefined> {
  if (deps.readSystemConfigWatchFence) {
    return deps.readSystemConfigWatchFence(slug);
  }
  const configuredBuilder = userClaimSlug();
  if (!configuredBuilder) return undefined;
  if (!isConfiguredGatewayUser(slug)) {
    throw new Error(
      `system config watcher belongs to ${configuredBuilder}, not migration user ${slug}`,
    );
  }
  return readSystemConfigWatchFenceGeneration(OPENCLAW_DIR, slug);
}

export async function resumeSystemConfigWatchForUser(
  deps: MigrationHandlerDeps,
  slug: string,
  expectedGeneration?: string | null,
): Promise<void> {
  if (deps.resumeSystemConfigWatch) {
    if (expectedGeneration === undefined) {
      await deps.resumeSystemConfigWatch(slug);
    } else {
      await deps.resumeSystemConfigWatch(slug, expectedGeneration);
    }
    return;
  }
  const configuredBuilder = userClaimSlug();
  if (!configuredBuilder) return;
  if (!isConfiguredGatewayUser(slug)) {
    throw new Error(
      `system config watcher belongs to ${configuredBuilder}, not migration user ${slug}`,
    );
  }
  await enableSystemConfigWatch(OPENCLAW_DIR, slug, expectedGeneration);
}

export async function ensureMigrationGiteaKey(
  deps: MigrationHandlerDeps,
  slug: string,
  phase: "source-flush" | "target-activation" | "source-resume",
): Promise<void> {
  if (deps.adapter.ensureGitHttpAuth) {
    await deps.adapter.ensureGitHttpAuth(slug);
    deps.log?.(`[migration-http] Gitea HTTP auth refreshed slug=${slug} phase=${phase}`);
    return;
  }
  const pubKey = deps.adapter.readLocalUserPubKey(slug);
  if (pubKey === null) {
    throw new Error(`[migration-http] local SSH public key is missing for ${slug}`);
  }
  await deps.adapter.gitHost.registerKey(slug, pubKey);
  deps.log?.(`[migration-http] Gitea SSH key claimed slug=${slug} phase=${phase}`);
}

export async function ensureMigrationSourceGiteaKey(
  deps: MigrationHandlerDeps,
  slug: string,
  reason: string,
): Promise<void> {
  if (reason === "migration-converge") {
    if (deps.adapter.ensureGitHttpAuth) {
      await ensureMigrationGiteaKey(deps, slug, "source-flush");
    }
    return;
  }
  if (reason !== "migration-final" && reason !== "shared-durable-rebuild" && reason !== "builder-durable-rebuild") return;
  await ensureMigrationGiteaKey(deps, slug, "source-flush");
}

export async function removeUserWithSystemConfigWatchPaused<T extends { wasMounted: boolean }>(input: {
  deps: MigrationHandlerDeps;
  slug: string;
  remove: () => Promise<T>;
}): Promise<T> {
  await pauseSystemConfigWatchForUser(input.deps, input.slug);
  return withUserRemoval(input.slug, input.remove);
}

export async function resumeSystemConfigWatchAfterConvergence(
  deps: MigrationHandlerDeps,
  slug: string,
  reason: string,
  flushSucceeded: boolean,
  expectedGeneration?: string | null,
): Promise<void> {
  if (reason !== "migration-converge" || !flushSucceeded) return;
  await resumeSystemConfigWatchForUser(deps, slug, expectedGeneration);
}

function rejectInvalidSlug(slug: string, res: Response): boolean {
  if (!isValidUsername(slug)) {
    res.status(400).json({ error: "invalid slug" });
    return true;
  }
  return false;
}

function requestPathForSignature(req: Request): string {
  return req.originalUrl ?? req.path ?? "";
}

export function parseAndVerifyJsonBody<T extends MigrationRequestBody>(
  req: Request,
  res: Response,
  deps: Pick<MigrationHandlerDeps, "publicKey" | "gatewayId">,
  log: (msg: string, fields?: LogContext) => void,
  scopeJobId = gatewayScopedJobId,
): T | null {
  const rawBody: string = (req as unknown as { rawBody?: string }).rawBody ?? "";
  let body: T;
  try {
    body = JSON.parse(rawBody) as T;
  } catch {
    res.status(400).json({ error: "invalid JSON body" });
    return null;
  }
  if (typeof body?.migrationId !== "string" || !body.migrationId || typeof body.slug !== "string" || !body.slug) {
    res.status(400).json({ error: "missing migrationId/slug" });
    return null;
  }
  if (rejectInvalidSlug(body.slug, res)) return null;

  const sigValid = verifyFleetHttpRequest(
    deps.publicKey,
    {
      method: req.method ?? "",
      path: requestPathForSignature(req),
      jobId: scopeJobId(body.migrationId, deps.gatewayId),
      rawBody,
    },
    req.header(SIGNATURE_HEADER) ?? undefined,
  );
  if (!sigValid) {
    log(`[migration-http] 🔴 bad signature migrationId=${body.migrationId} slug=${body.slug}`, { status: "failed" });
    res.status(401).json({ error: "invalid signature" });
    return null;
  }
  if (rejectMisaddressedGateway(req, res, deps.gatewayId, log)) return null;
  setLogContext({ builderSlug: body.slug, operationId: body.migrationId, category: "migration", gatewayId: deps.gatewayId });
  return body;
}


export function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export async function waitForVoiceDrain(deps: MigrationHandlerDeps, slug: string, operationId: string): Promise<{ activeCalls: number }> {
  const hold = () => (deps.voiceMigration ?? updateVoiceMigration)({ slug, operationId, phase: 'hold' });
  let voice = await hold();
  const waitMs = deps.voiceDrainWaitMs ?? 25_000;
  const sleep = deps.voiceDrainSleep ?? ((ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms)));
  const started = Date.now();
  for (let waited = 0; voice.activeCalls > 0 && waited < waitMs;) {
    const interval = Math.min(1_000, waitMs - waited);
    await sleep(interval);
    waited = Math.max(waited + interval, Date.now() - started);
    voice = await hold();
    waited = Math.max(waited, Date.now() - started);
  }
  return voice;
}

export function releaseVoiceHold(deps: MigrationHandlerDeps, slug: string, operationId: string): Promise<{ activeCalls: number }> {
  return (deps.voiceMigration ?? updateVoiceMigration)({ slug, operationId, phase: 'resume' });
}

export type MigrationImportMode = "keys" | "pre" | "final" | "default";

function isMigrationTransferMode(value: unknown): value is MigrationTransferMode {
  return value === "keys" || value === "pre" || value === "final";
}

export function isMigrationConfigTransferMode(value: unknown): value is MigrationConfigTransferMode {
  return value === ACTIVATION_MANIFEST_TRANSFER || value === USER_SYSTEM_CONFIG_TRANSFER;
}

export function validateTransferMode(
  mode: unknown,
  res: Response,
): MigrationTransferMode | null {
  if (isMigrationTransferMode(mode)) return mode;
  res.status(400).json({ error: "invalid migration mode" });
  return null;
}

function validateRsyncConfigTransferMode(
  value: unknown,
  mode: MigrationTransferMode,
  res: Response,
): MigrationConfigTransferMode | null {
  if (mode !== "final") {
    if (value === undefined) return ACTIVATION_MANIFEST_TRANSFER;
    res.status(400).json({ error: "configTransferMode is valid only for final imports" });
    return null;
  }
  if (value === undefined || value === ACTIVATION_MANIFEST_TRANSFER) return ACTIVATION_MANIFEST_TRANSFER;
  if (isMigrationConfigTransferMode(value)) return value;
  res.status(400).json({ error: "invalid configTransferMode" });
  return null;
}

export function requireConfiguredUserSystemConfigTransfer(
  slug: string,
  configTransferMode: MigrationConfigTransferMode,
  res: Response,
): boolean {
  if (
    configTransferMode !== USER_SYSTEM_CONFIG_TRANSFER ||
    isConfiguredGatewayUser(slug)
  ) {
    return true;
  }
  res.status(409).json({
    error: "configured user system config transfer requires the matching isolated gateway",
  });
  return false;
}

function validateRsyncRpcPhase(
  value: unknown,
  expected: RsyncMigrationRpcPhase,
  res: Response,
): boolean {
  if (value === expected) return true;
  res.status(400).json({ error: "invalid rsync RPC phase" });
  return false;
}

export function validateRsyncCredential(value: unknown, name: string, res: Response): string | null {
  if (typeof value !== "string" || !/^[A-Za-z0-9._-]{1,128}$/.test(value)) {
    res.status(400).json({ error: `invalid ${name}` });
    return null;
  }
  return value;
}

function validateTransferAttempt(value: unknown, res: Response): boolean {
  return value === undefined || validateRsyncCredential(value, "transferAttemptId", res) !== null;
}

export function stagingIdentity(deps: MigrationHandlerDeps, body: MigrationRequestBody, configTransferMode: MigrationConfigTransferMode): MigrationStagingIdentity {
  return { gatewayId: deps.gatewayId, instanceId: process.env.POD_UID?.trim() || `process-${process.pid}`, migrationId: body.migrationId, slug: body.slug, configTransferMode };
}

interface RsyncPhaseRequest<T extends MigrationRequestBody> {
  body: T;
  mode: MigrationTransferMode;
  configTransferMode: MigrationConfigTransferMode;
}

export function parseRsyncPhaseRequest<
  T extends MigrationRequestBody & {
    rpcPhase?: unknown;
    mode?: unknown;
    configTransferMode?: unknown;
    transferAttemptId?: unknown;
  },
>(
  req: Request,
  res: Response,
  deps: MigrationHandlerDeps,
  phase: RsyncMigrationRpcPhase,
  log: (msg: string, fields?: LogContext) => void,
): RsyncPhaseRequest<T> | null {
  const body = parseAndVerifyJsonBody<T>(req, res, deps, log);
  if (!body) return null;
  if (!validateRsyncRpcPhase(body.rpcPhase, phase, res)) return null;
  if (!validateTransferAttempt(body.transferAttemptId, res)) return null;
  const mode = validateTransferMode(body.mode, res);
  if (!mode) return null;
  const configTransferMode = validateRsyncConfigTransferMode(body.configTransferMode, mode, res);
  if (!configTransferMode) return null;
  if (!requireConfiguredUserSystemConfigTransfer(body.slug, configTransferMode, res)) return null;
  return { body, mode, configTransferMode };
}

export function attachImportDisconnectHandlers(
  res: Response,
  migrationId: string,
  slug: string,
  log: (msg: string, fields?: LogContext) => void,
  phase: "import" | "export" = "import",
): { controller: AbortController; detach: () => void } {

const controller = new AbortController();
  const onResClose = () => {
    if (res.writableEnded || controller.signal.aborted) return;
    log(
      `[migration-http] client closed connection before response sent migrationId=${migrationId} slug=${slug} — aborting`,
    );
    controller.abort(new Error(`client disconnected mid-${phase}`));
  };
  res.on("close", onResClose);
  return {
    controller,
    detach: () => {
      res.removeListener("close", onResClose);
    },
  };
}

export function userDefaultAgentId(slug: string): string {
  return `octogee-${slug}-coach`;
}

export function resolveOpenClawStateDir(): string {
  const fromEnv = process.env.OPENCLAW_STATE_DIR;
  if (fromEnv && fromEnv.length > 0) return fromEnv;
  const home = process.env.HOME ?? "/home/node";
  return path.join(home, ".openclaw");
}
