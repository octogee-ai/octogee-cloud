import { randomBytes } from "node:crypto";
import type { IsolatedConfigPreflightScope } from "@octogee/shared/types/fleet-broker";
import { heldNativeSourceReconcileJobId, gatewayScopedJobId, sendSignedFleetHttpWithLegacyFallback, sourceActivationReadinessJobId } from "./fleet-signature.js";
import {
  SIGNATURE_HEADER,
  MIGRATION_QUIESCE_TIMEOUT_MS,
  MIGRATION_TRANSFER_TIMEOUT_MS,
  MIGRATION_UNMOUNT_TIMEOUT_MS,
  MIGRATION_VERIFY_TIMEOUT_MS,
  isSchedulerMigrationResult,
  type ScheduleCheckRequestBody,
  type ScheduleCheckResult,
  type ScheduleRemoveRequestBody,
  type ScheduleRemoveResult,
  type ScheduleRestoreRequestBody,
  type ScheduleRestoreResult,
  type ScheduleSnapshotRequestBody,
  type ScheduleSnapshotResult,
  type ScheduleTransferRequestBody,
  type SchedulerMigrationRequestBody,
  type SchedulerMigrationResult,
  type ExportPathsResponse,
  type FlushGatewayResponse,
  type HeldNativeSourceBinding,
  type HeldNativeSourceReconcileProof,
  type ImportResponse,
  type MigrationProgressRequestBody,
  type MigrationTransferMode,
  type QuiesceResponse,
  type RestoreMigrationResponse,
  type UnmountResponse,
  type VerifyMigrationResponse,
} from "@octogee/shared/types/fleet-controller";
import type {
  FleetBrokerProjectCheckoutScope,
  FleetBrokerUserSnapshot,
} from "@octogee/shared/types/fleet-broker";
import type { MigrationSyncMode } from "./fleet-migration.js";

export interface MigrationClientTimeouts {
  quiesceMs?: number;
  transferMs?: number;
  unmountMs?: number;
  verifyMs?: number;
}

export interface MigrationClientDeps {
  privateKey: string;

  resolveGatewayUrl: (gatewayId: string) => string;

  fetch?: typeof globalThis.fetch;

  log?: (msg: string) => void;

  timeouts?: MigrationClientTimeouts;

  prepareAgentStores?: (gatewayId: string, slug: string) => Promise<void>;
  prepareFreshAgentStores?: (authority: NonNullable<FleetBrokerUserSnapshot["restoreAuthority"]>) => Promise<void>;
  resolveTransferAttemptForCleanup?: (input: Parameters<MigrationClient["abortImport"]>[0]) => Promise<string | undefined>;
  transferState: MigrationClient["transferState"];
}

interface GatewayAddress {
  gatewayId: string;
  transportId?: string;
}

export interface CleanWorkspaceAnchor {
  commit: string;
  remoteCommit: string;
  clean: true;
  projectCommits?: Record<string, string>;
}

export type QuiesceMigrationResponse = QuiesceResponse & {
  cleanWorkspaceAnchor?: CleanWorkspaceAnchor;
};

export type FlushMigrationResponse = FlushGatewayResponse & {
  anchorOnly?: boolean;
  workspaceAnchorCommit?: string;
  workspaceAnchorProjectCommits?: Record<string, string>;
};

export type TransferImportResponse = ImportResponse & {
  anchorOnly?: boolean;
  workspaceAnchorCommit?: string;
  workspaceAnchorProjectCommits?: Record<string, string>;
};

export interface MigrationClient {
  abortImport(opts: { migrationId: string; gatewayId: string; slug: string; mode: MigrationSyncMode }): Promise<void>;
  scheduler(opts: SchedulerMigrationRequestBody & { gatewayId: string; transportId?: string }): Promise<SchedulerMigrationResult>;
  schedules(opts: ScheduleSnapshotRequestBody & GatewayAddress): Promise<ScheduleSnapshotResult>;
  schedules(opts: ScheduleRestoreRequestBody & GatewayAddress): Promise<ScheduleRestoreResult>;
  schedules(opts: ScheduleRemoveRequestBody & GatewayAddress): Promise<ScheduleRemoveResult>;
  schedules(opts: ScheduleCheckRequestBody & GatewayAddress): Promise<ScheduleCheckResult>;
  schedules(opts: ScheduleTransferRequestBody & GatewayAddress): Promise<ScheduleTransferResult>;
  sourceActivationReadiness(opts: GatewayAddress & { migrationId: string; slug: string }): Promise<"ready" | "unavailable" | "unsupported">;
  resume(opts: { migrationId: string; gatewayId: string; transportId?: string; slug: string; role?: "target"; requireExactAcknowledgement?: boolean }): Promise<void>;
  resumeFreshTarget(opts: GatewayAddress & { migrationId: string; slug: string; assignmentEpoch: number; phase: "check-support" | "ensure-process" | "activate" }): Promise<void>;
  listExportPaths(opts: GatewayAddress & { migrationId: string; slug: string; mode: MigrationTransferMode }): Promise<ExportPathsResponse["sources"]>;
  quiesce(opts: {
    stopMattermost?: boolean;
    schedulerHandoff?: boolean;
    schedulerMigrationId?: string;
    retainNonportable?: boolean;
    migrationId: string;
    gatewayId: string;
    transportId?: string;
    slug: string;
    timeoutMs?: number;
  }): Promise<QuiesceMigrationResponse>;

  flushGateway(opts: {
    migrationId: string;
    gatewayId: string;
    transportId?: string;
    slug: string;
    reason: string;
    expectedSystemConfigCommit?: string;
    anchorOnly?: boolean;
    expectedWorkspaceCommit?: string;
    expectedProjectCommits?: Record<string, string>;
  }): Promise<FlushMigrationResponse>;

  restoreTarget(opts: {
    resume?: boolean;
    migrationId: string;
    gatewayId: string;
    transportId?: string;
    uid: string;
    slug: string;
    snapshot: FleetBrokerUserSnapshot;
    workspaceCommits?: Readonly<Record<string, string>>;
    expectedSystemConfigCommit?: string;
    freshRuntimeStores?: true;
  }): Promise<RestoreMigrationResponse>;

  transferState(opts: {
    migrationId: string;
    fromGatewayId: string;
    toGatewayId: string;
    fromTransportId?: string;
    toTransportId?: string;
    slug: string;
    mode?: MigrationSyncMode;
    includeActivationManifest?: boolean;
    preserveSource?: true;
    acknowledgeBuilderHandoff?: true;
    projectCheckoutScope?: FleetBrokerProjectCheckoutScope;
    anchorOnly?: boolean;
    workspaceAnchorCommit?: string;
    workspaceAnchorProjectCommits?: Record<string, string>;
    reportImport?: (status: "running" | "done" | "failed", at: number) => Promise<void>;
  }): Promise<TransferImportResponse>;

  verifyTarget(opts: {
    migrationId: string;
    gatewayId: string;
    transportId?: string;
    slug: string;
  }): Promise<VerifyMigrationResponse>;

  unmount(opts: {
    migrationId: string;
    gatewayId: string;
    transportId?: string;
    slug: string;
  }): Promise<UnmountResponse>;
}

export interface MigrationRpcErrorOptions {
  details?: unknown;
  status?: number;
  code?: string;
  retryable?: boolean;
}

export class MigrationRpcError extends Error {
  readonly details?: unknown;
  readonly status?: number;
  readonly code?: string;
  readonly retryable: boolean | undefined;

  constructor(message: string, options: MigrationRpcErrorOptions = {}) {
    super(message);
    this.name = "MigrationRpcError";
    this.details = options.details;
    this.status = options.status;
    this.code = options.code;
    this.retryable = options.retryable;
  }
}

export class MigrationDrainPendingError extends Error {
  readonly retryable = true;
}

export class MigrationTransportError extends Error {
  readonly retryable = true;

  constructor(message: string, options: { cause?: unknown } = {}) {
    super(message, options);
    this.name = "MigrationTransportError";
  }
}

export function isNoExportPathsError(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const record = error as { status?: unknown; details?: unknown; body?: unknown };
  if (record.status === 404) {
    const payload = record.details ?? record.body;
    return typeof payload === "object" && payload !== null && (payload as { error?: unknown }).error === "no export paths";
  }
  if (!(error instanceof Error)) return false;
  const marker = ": 404 {";
  const markerIndex = error.message.indexOf(marker);
  if (markerIndex === -1) return false;
  try {
    const parsed = JSON.parse(error.message.slice(markerIndex + marker.length - 1)) as unknown;
    return typeof parsed === "object" && parsed !== null && (parsed as { error?: unknown }).error === "no export paths";
  } catch {
    return false;
  }
}

export function isDefinitiveConfigRpcRejection(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const rpc = error as { status?: unknown };
  return typeof rpc.status === "number" &&
    (rpc.status === 501 ||
      rpc.status >= 400 &&
      rpc.status < 500 &&
      rpc.status !== 408 &&
      rpc.status !== 429);
}

type FetchWithTimeout = (
  label: string,
  url: string,
  init: RequestInit,
  timeoutMs: number,
) => Promise<Response>;

const RESTORE_TRANSPORT_CODES = new Set([
  "ECONNREFUSED", "ECONNRESET", "EHOSTUNREACH", "ENETUNREACH", "ETIMEDOUT",
  "UND_ERR_BODY_TIMEOUT", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_SOCKET",
]);

function safeRestoreTransportError(error: unknown): string {
  const direct = error instanceof Error && "code" in error ? error.code : null;
  const cause = error instanceof Error ? error.cause : null;
  const nested = cause instanceof Error && "code" in cause ? cause.code : null;
  const code = [nested, direct].find(value => typeof value === "string" && RESTORE_TRANSPORT_CODES.has(value));
  return code === undefined ? "fetch failed" : `fetch failed (${code})`;
}

function createFetchWithTimeout(fetchImpl: typeof globalThis.fetch): FetchWithTimeout {
  return async (label, url, init, timeoutMs) => {
    const resumeRestore = label.startsWith("/resume-restore/");
    const controller = new AbortController();
    let didTimeout = false;
    const timer = setTimeout(() => {
      didTimeout = true;
      controller.abort();
    }, timeoutMs);
    try {
      const signal = init.signal ? AbortSignal.any([init.signal, controller.signal]) : controller.signal;
      const response = await fetchImpl(url, { ...init, signal });
      if (!resumeRestore || response.body === null) return response;
      return new Response(await response.arrayBuffer(), {
        status: response.status,
        statusText: response.statusText,
        headers: response.headers,
      });
    } catch (err) {
      if (didTimeout) {
        const timeout = `${label} timed out after ${timeoutMs}ms`;
        throw new MigrationTransportError(resumeRestore ? timeout : `${timeout} (${url})`, { cause: err });
      }
      const detail = err instanceof Error ? err.message : String(err);
      const message = resumeRestore ? safeRestoreTransportError(err) : detail;
      throw new MigrationTransportError(`${label} transport failed: ${message}`, { cause: err });
    } finally {
      clearTimeout(timer);
    }
  };
}

// gatewayId is the pod the call addresses: the signature is scoped to it so a pod
// cannot relay a call it received to a sibling gateway. transportId addresses the
// K8s Service (a revision), which is why the two are separate.
interface SignedGatewayPost {
  transportId: string;
  path: string;
  gatewayId: string;
  migrationId: string;
  body: Record<string, unknown>;
  timeoutMs: number;
  jobId?: string;
  signal?: AbortSignal;
}

function createSignedGatewayPoster(deps: {
  privateKey: string;
  resolveGatewayUrl: (transportId: string) => string;
  fetchWithTimeout: FetchWithTimeout;
}): (request: SignedGatewayPost) => Promise<Response> {
  return async request => {
    const { path, timeoutMs } = request;
    const rawBody = JSON.stringify(request.body);
    const jobId = request.jobId ?? gatewayScopedJobId(request.migrationId, request.gatewayId);
    const url = `${deps.resolveGatewayUrl(request.transportId)}${path}`;
    const deadline = Date.now() + timeoutMs;
    let attempt = 0;
    return sendSignedFleetHttpWithLegacyFallback(
      deps.privateKey,
      { method: "POST", path, jobId, rawBody },
      async (signature) => {
        const attemptTimeoutMs = attempt === 0 ? timeoutMs : Math.max(1, deadline - Date.now());
        attempt += 1;
        const response = await deps.fetchWithTimeout(
          path,
          url,
          {
            method: "POST",
            headers: {
              "content-type": "application/json",
              [SIGNATURE_HEADER]: signature,
            },
            body: rawBody,
            ...(request.signal ? { signal: request.signal, redirect: "error" } : {}),
          },
          attemptTimeoutMs,
        );
        return {
          status: response.status,
          result: response,
          drain: async () => { await response.body?.cancel().catch(() => {}); },
        };
      },
    );
  };
}

async function readSignedJsonResponse<Resp>(response: Response, path: string): Promise<Resp> {
  if (!response.ok) throw await migrationRpcError(path, response);
  try {
    return (await response.json()) as Resp;
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    throw new MigrationTransportError(`${path} response body was incomplete: ${message}`, { cause: err });
  }
}

function isActivationReadinessAcknowledgement(value: unknown, migrationId: string, slug: string): boolean {
  if (typeof value !== "object" || value === null || Object.keys(value).length !== 3) return false;
  const reply = value as Record<string, unknown>;
  return reply.migrationId === migrationId && reply.slug === slug && reply.exportable === true;
}

async function isUnregisteredActivationReadinessRoute(response: Response, path: string): Promise<boolean> {
  if (response.status !== 404 || response.headers.get("content-type") !== "text/html; charset=utf-8" ||
      response.headers.get("x-content-type-options") !== "nosniff" ||
      response.headers.get("content-security-policy") !== "default-src 'none'") return false;
  return (await response.text()) === [
    "<!DOCTYPE html>", '<html lang="en">', "<head>", '<meta charset="utf-8">', "<title>Error</title>", "</head>",
    "<body>", `<pre>Cannot POST ${path}</pre>`, "</body>", "</html>", "",
  ].join("\n");
}

export interface DurableRebuildPreflightReply {
  configRevision: string;
  skippedSettings: { path: string; reason: "target_rejected" }[];
}

export class SharedRuntimeReentryUnavailableError extends Error {
  override name = "SharedRuntimeReentryUnavailableError";
}

type DurablePreflightAddress = {
  migrationId: string; gatewayUrl: string; privateKey: string; gatewayId: string; fetch?: typeof globalThis.fetch;
};

async function postDurableRebuildPreflight(input: DurablePreflightAddress, body: Record<string, unknown>) {
  const { migrationId, gatewayId } = input;
  const path = `/durable-rebuild-preflight/${encodeURIComponent(gatewayId)}`;
  const post = createSignedGatewayPoster({
    privateKey: input.privateKey,
    resolveGatewayUrl: () => input.gatewayUrl,
    fetchWithTimeout: createFetchWithTimeout(input.fetch ?? globalThis.fetch),
  });
  const response = await post({
    gatewayId, transportId: gatewayId, migrationId, path,
    jobId: gatewayScopedJobId(`durable-rebuild-preflight/${migrationId}`, gatewayId),
    timeoutMs: MIGRATION_VERIFY_TIMEOUT_MS, signal: AbortSignal.timeout(MIGRATION_VERIFY_TIMEOUT_MS), body,
  });
  if (!response.ok) {
    if (response.status === 409) {
      const failure = await migrationRpcError(path, response);
      if ((failure.details as { error?: unknown } | undefined)?.error === "shared_runtime_reentry_unavailable") {
        throw new SharedRuntimeReentryUnavailableError("Shared destination already released this tenant's local runtime");
      }
    } else {
      await response.body?.cancel();
    }
    throw new Error(`Target native durable rebuild preflight returned HTTP ${response.status}`);
  }
  return readSignedJsonResponse<Record<string, unknown>>(response, path);
}

export async function assertSharedDurableSourceCapability(input: DurablePreflightAddress & {
  uid: string; slug: string; sourcePodUid: string; sourceOpenClawSourceSha: string;
}): Promise<void> {
  const { migrationId, gatewayId, uid, slug, sourcePodUid, sourceOpenClawSourceSha } = input;
  const error = "Shared source does not attest durable exclusion receipt support";
  const reply = await postDurableRebuildPreflight(input, {
    migrationId, uid, slug, gatewayId, sharedSource: { sourcePodUid, sourceOpenClawSourceSha },
  }).catch((cause: unknown) => { throw new Error(error, { cause }); });
  if (reply?.durableExclusionReceipts !== true || reply.sourcePodUid !== sourcePodUid || reply.sourceOpenClawSourceSha !== sourceOpenClawSourceSha) {
    throw new Error(error);
  }
}

export async function assertSharedFreshRuntimeEligibility(input: DurablePreflightAddress & {
  uid: string; slug: string; targetPodUid: string; targetOpenClawSourceSha: string;
}): Promise<void> {
  const { migrationId, gatewayId, uid, slug, targetPodUid, targetOpenClawSourceSha } = input;
  const reply = await postDurableRebuildPreflight(input, {
    migrationId, uid, slug, gatewayId, targetOpenClawSourceSha, sharedEligibility: { targetPodUid },
  });
  if (reply?.eligible !== true || reply.targetPodUid !== targetPodUid || reply.targetOpenClawSourceSha !== targetOpenClawSourceSha) {
    throw new Error("Target native Shared eligibility did not attest the expected destination pod and build");
  }
}

export async function requestDurableRebuildPreflight(input: {
  migrationId: string;
  gatewayUrl: string;
  privateKey: string;
  gatewayId: string;
  uid: string;
  slug: string;
  expectedSystemConfigCommit: string;
  targetOpenClawSourceSha: string;
  isolatedCandidate?: IsolatedConfigPreflightScope;
  disklessShared?: { fromGatewayId: string; claimStartedAt: number; targetRelease: { release: number; openclawSourceSha: string; payloadHash: string } };
  plannedShared?: { fromGatewayId: string; claimStartedAt: number; targetPodUid: string; targetRelease: { release: number; openclawSourceSha: string; payloadHash: string } };
  fetch?: typeof globalThis.fetch;
}): Promise<DurableRebuildPreflightReply> {
  const { migrationId, gatewayId, uid, slug, expectedSystemConfigCommit, targetOpenClawSourceSha } = input;
  const reply = await postDurableRebuildPreflight(input, { migrationId, uid, slug, gatewayId, expectedSystemConfigCommit, targetOpenClawSourceSha,
    ...(input.disklessShared ? { disklessShared: input.disklessShared } : {}),
    ...(input.plannedShared ? { plannedShared: input.plannedShared } : {}),
    ...(input.isolatedCandidate ? { isolatedCandidate: input.isolatedCandidate } : {}),
  });
  if (reply?.configRevision !== expectedSystemConfigCommit || !Array.isArray(reply.skippedSettings) ||
      reply.skippedSettings.length > 1_000 || !reply.skippedSettings.every(item => item && typeof item.path === "string" &&
        item.path.length > 0 && item.path.length <= 512 && item.reason === "target_rejected")) {
    throw new Error("Target native durable rebuild preflight did not verify the accepted configuration");
  }
  return {
    configRevision: expectedSystemConfigCommit,
    skippedSettings: reply.skippedSettings.map(({ path, reason }) => ({ path, reason })),
  };
}

export { reconcileHeldNativeSource } from "./held-native-source-reconcile.js";

export async function requestHeldNativeSourceReconcile(input: {
  binding: HeldNativeSourceBinding;
  sourceUrl: string;
  privateKey: string;
  fetch?: typeof globalThis.fetch;
}): Promise<HeldNativeSourceReconcileProof> {
  const { binding } = input;
  const { gatewayId, slug } = binding;
  const migrationId = `mig-${binding.operationId}`;
  const path = `/held-native-source-reconcile/${encodeURIComponent(gatewayId)}`;
  const nonce = randomBytes(32).toString("hex");
  const post = createSignedGatewayPoster({
    privateKey: input.privateKey,
    resolveGatewayUrl: () => input.sourceUrl,
    fetchWithTimeout: createFetchWithTimeout((url, init) => (input.fetch ?? globalThis.fetch)(url, { ...init, redirect: "error" })),
  });
  const response = await post({ path, transportId: gatewayId, gatewayId, migrationId, timeoutMs: MIGRATION_TRANSFER_TIMEOUT_MS,
    jobId: heldNativeSourceReconcileJobId(migrationId, gatewayId),
    body: { migrationId, slug, binding, nonce, expiresAt: Date.now() + 60_000 },
  });
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`Held source reconciliation returned HTTP ${response.status}`);
  }
  return readHeldSourceProof(await response.json() as Record<string, unknown>, binding, nonce);
}

function readHeldSourceProof(
  reply: Record<string, unknown>, binding: HeldNativeSourceBinding, nonce: string,
): HeldNativeSourceReconcileProof {
  if (!reply) throw new Error("Held source returned an empty reconciliation proof");
  const proof = reply.proof as Partial<HeldNativeSourceReconcileProof> | undefined;
  if (reply.nonce !== nonce || reply.requestId !== binding.requestId || reply.holdGeneration !== binding.holdGeneration ||
      typeof proof?.verifiedAt !== "number" || !Number.isSafeInteger(proof.verifiedAt) || proof.verifiedAt < binding.claimStartedAt ||
      typeof proof.appliedFingerprint !== "string" || !/^[0-9a-f]{16}$/.test(proof.appliedFingerprint) ||
      typeof proof.activationManifestSha256 !== "string" || !/^[0-9a-f]{64}$/.test(proof.activationManifestSha256)) {
    throw new Error("Held source returned a mismatched reconciliation proof");
  }
  return { verifiedAt: proof.verifiedAt, appliedFingerprint: proof.appliedFingerprint, activationManifestSha256: proof.activationManifestSha256 };
}

async function prepareRestoreStores(deps: MigrationClientDeps, request: Parameters<MigrationClient["restoreTarget"]>[0]) {
  const { resume, uid, slug, gatewayId, migrationId, freshRuntimeStores, workspaceCommits, expectedSystemConfigCommit, snapshot } = request;
  if (freshRuntimeStores === true) {
    const authority = snapshot.restoreAuthority;
    if (resume !== true || !workspaceCommits || !expectedSystemConfigCommit || !authority || authority.uid !== uid ||
        authority.slug !== slug || authority.gatewayId !== gatewayId || authority.migrationId !== migrationId || !deps.prepareFreshAgentStores) {
      throw new Error("Fresh runtime restore requires authorized credential-only preparation");
    }
    await deps.prepareFreshAgentStores(authority);
  } else {
    await deps.prepareAgentStores?.(gatewayId, slug);
  }
}

function createFreshTargetResumer(
  postSignedJson: <Response>(request: SignedGatewayPost) => Promise<Response>, timeoutMs: number,
): MigrationClient["resumeFreshTarget"] {
  return async ({ migrationId, gatewayId, transportId, slug, phase, assignmentEpoch }) => {
    const response = await postSignedJson<{ resumed?: boolean; supported?: boolean; migrationId?: string; slug?: string; phase?: string; assignmentEpoch?: number }>({
      transportId: transportId ?? gatewayId, path: `/resume-fresh-target/${gatewayId}`,
      gatewayId, migrationId, body: { migrationId, slug, phase, assignmentEpoch }, timeoutMs,
      jobId: gatewayScopedJobId(`resume-fresh-target/${migrationId}`, gatewayId),
    });
    const acknowledged = phase === "check-support" ? response.supported === true : response.resumed === true;
    if (!acknowledged || response.migrationId !== migrationId || response.slug !== slug ||
        response.phase !== phase || response.assignmentEpoch !== assignmentEpoch) {
      throw new Error("Fresh Builder resume acknowledgement did not match");
    }
  };
}

function createRestoreTargetMethod(
  deps: MigrationClientDeps,
  postSignedJson: <Resp>(request: SignedGatewayPost) => Promise<Resp>,
  transferMs: number,
  log: (msg: string) => void,
): MigrationClient["restoreTarget"] {
  return async (request) => {
    await prepareRestoreStores(deps, request);
    const { migrationId, gatewayId, transportId, uid, slug, snapshot, resume, workspaceCommits, expectedSystemConfigCommit, freshRuntimeStores } = request;
    const res = await postSignedJson<RestoreMigrationResponse>({
      transportId: transportId ?? gatewayId,
      path: `/${resume === true ? "resume-restore" : "restore"}/${gatewayId}`,
      gatewayId,
      migrationId,
      body: {
        migrationId, uid, slug, snapshot,
        ...(workspaceCommits === undefined ? {} : { workspaceCommits }),
        ...(expectedSystemConfigCommit === undefined ? {} : { expectedSystemConfigCommit }),
        ...(freshRuntimeStores === true ? { freshRuntimeStores } : {}),
      },
      timeoutMs: transferMs,
    });
    log(
      `[migration-client] ✅ restoreTarget migrationId=${migrationId} slug=${slug} gateway=${gatewayId} steps=${res.steps.join(",")}`,
    );
    return res;
  };
}

export function createMigrationClient(deps: MigrationClientDeps): MigrationClient {
  const log = deps.log ?? (() => undefined);
  const quiesceMs = deps.timeouts?.quiesceMs ?? MIGRATION_QUIESCE_TIMEOUT_MS;
  const transferMs = deps.timeouts?.transferMs ?? MIGRATION_TRANSFER_TIMEOUT_MS;
  const unmountMs = deps.timeouts?.unmountMs ?? MIGRATION_UNMOUNT_TIMEOUT_MS;
  const verifyMs = deps.timeouts?.verifyMs ?? MIGRATION_VERIFY_TIMEOUT_MS;
  const postSigned = createSignedGatewayPoster({
    privateKey: deps.privateKey,
    resolveGatewayUrl: deps.resolveGatewayUrl,
    fetchWithTimeout: createFetchWithTimeout(deps.fetch ?? globalThis.fetch),
  });
  const postSignedJson = async <Resp>(request: SignedGatewayPost): Promise<Resp> =>
    readSignedJsonResponse(await postSigned(request), request.path);

  return {
    async abortImport({ migrationId, gatewayId, slug, mode }) {
      const transferAttemptId = await deps.resolveTransferAttemptForCleanup?.({ migrationId, gatewayId, slug, mode });
      const result = await postSignedJson<ImportResponse>({
        transportId: gatewayId, path: `/abort-rsync-import/${gatewayId}`, gatewayId, migrationId,
        body: { migrationId, slug, mode, rpcPhase: "abort-rsync-import", ...(transferAttemptId ? { transferAttemptId } : {}) }, timeoutMs: unmountMs,
      });
      if (result.migrationId !== migrationId || result.slug !== slug || result.imported !== false) {
        throw new Error("import cleanup acknowledgement mismatch");
      }
    },
    async scheduler({ gatewayId, transportId, ...body }) {
      const result = await postSignedJson<unknown>({
        transportId: transportId ?? gatewayId,
        path: `/scheduler/${gatewayId}`,
        gatewayId,
        migrationId: body.migrationId,
        body,
        timeoutMs: quiesceMs,
      });
      if (!isSchedulerMigrationResult(result, body.migrationId, body.phase) || !result.drained) {
        throw new Error(`scheduler ${body.phase} did not prove a drained matching operation`);
      }
      return result;
    },
    schedules: (async ({ gatewayId, transportId, ...body }: ScheduleTransferRequestBody & GatewayAddress) => {
      const result = await postSignedJson<ScheduleTransferResult>({
        transportId: transportId ?? gatewayId,
        path: `/schedules/${gatewayId}`,
        gatewayId,
        migrationId: body.migrationId,
        body,
        timeoutMs: quiesceMs,
      });
      if (!scheduleTransferAcknowledged(body, result)) {
        throw new Error(`schedules ${body.op} acknowledgement mismatch`);
      }
      return result;
    }) as MigrationClient["schedules"],
    restoreTarget: createRestoreTargetMethod(deps, postSignedJson, transferMs, log),

    async sourceActivationReadiness({ gatewayId, transportId, migrationId, slug }) {
      const path = `/source-activation-ready/${gatewayId}`;
      try {
        const response = await postSigned({
          transportId: transportId ?? gatewayId, path, gatewayId, migrationId,
          jobId: sourceActivationReadinessJobId(migrationId, gatewayId),
          body: { migrationId, slug }, timeoutMs: verifyMs, signal: AbortSignal.timeout(verifyMs),
        });
        if (await isUnregisteredActivationReadinessRoute(response, path)) return "unsupported";
        if (response.status !== 200 || !/^application\/json(?:; charset=utf-8)?$/i.test(response.headers.get("content-type") ?? "")) {
          return "unavailable";
        }
        return isActivationReadinessAcknowledgement(await response.json(), migrationId, slug) ? "ready" : "unavailable";
      } catch {
        return "unavailable";
      }
    },

    async resume({ migrationId, gatewayId, transportId, slug, role, requireExactAcknowledgement }) {
      await deps.prepareAgentStores?.(gatewayId, slug);
      const response = await postSignedJson<{ resumed: boolean; migrationId?: string; slug?: string }>({
        transportId: transportId ?? gatewayId, path: `/resume/${gatewayId}`,
        gatewayId, migrationId, body: { migrationId, slug, ...(role ? { role } : {}) }, timeoutMs: quiesceMs,
      });
      if (response.resumed !== true) throw new Error(`source ingress did not resume for ${slug}`);
      if (requireExactAcknowledgement && (response.migrationId !== migrationId || response.slug !== slug))
        throw new Error("source ingress resume acknowledgement did not match");

    },

    resumeFreshTarget: createFreshTargetResumer(postSignedJson, quiesceMs),

    async listExportPaths({ migrationId, gatewayId, transportId, slug, mode }) {
      const path = `/export-paths/${gatewayId}`;
      const response = await postSigned({
        transportId: transportId ?? gatewayId, path, gatewayId, migrationId, body: { migrationId, slug, mode }, timeoutMs: quiesceMs,
      });
      if (!response.ok) {
        const error = await migrationRpcError(path, response);
        if (isNoExportPathsError(error)) return [];
        throw error;
      }
      const result = await readSignedJsonResponse<ExportPathsResponse>(response, path);
      if (result.migrationId !== migrationId || result.slug !== slug || !Array.isArray(result.sources)) {
        throw new Error("export paths acknowledgement mismatch");
      }
      return result.sources;
    },

    async quiesce({ migrationId, gatewayId, transportId, slug, timeoutMs, stopMattermost, schedulerHandoff, schedulerMigrationId, retainNonportable }) {
      const handoff = schedulerHandoff
        ? { schedulerHandoff: true, schedulerMigrationId: schedulerMigrationId ?? migrationId, ...(retainNonportable ? { retainNonportable: true } : {}) }
        : {};
      const res = await postSignedJson<QuiesceMigrationResponse>({
        transportId: transportId ?? gatewayId,
        path: `/quiesce/${gatewayId}`,
        gatewayId,
        migrationId,
        body: { migrationId, slug, ...(timeoutMs == null ? {} : { timeoutMs }), ...(stopMattermost === undefined ? {} : { stopMattermost }), ...handoff },
        timeoutMs: Math.max(quiesceMs, (timeoutMs ?? MIGRATION_QUIESCE_TIMEOUT_MS) + 30_000),
      });
      if (!res.drained) {
        throw new MigrationDrainPendingError(
          `quiesce did not drain: ${res.runningCount} still running on ${gatewayId} for slug=${slug}`,
        );
      }
      log(`[migration-client] ✅ quiesce ok migrationId=${migrationId} slug=${slug}`);
      return res;
    },

    async flushGateway({
      migrationId,
      gatewayId,
      transportId,
      slug,
      reason,
      expectedSystemConfigCommit,
      anchorOnly,
      expectedWorkspaceCommit,
      expectedProjectCommits,
    }) {
      const res = await postSignedJson<FlushMigrationResponse>({
        transportId: transportId ?? gatewayId,
        path: `/flush/${gatewayId}`,
        gatewayId,
        migrationId,
        body: {
          migrationId,
          slug,
          reason,
          ...(expectedSystemConfigCommit ? { expectedSystemConfigCommit } : {}),
          ...(anchorOnly ? { anchorOnly: true } : {}),
          ...(expectedWorkspaceCommit ? { expectedWorkspaceCommit } : {}),
          ...(expectedProjectCommits !== undefined ? { expectedProjectCommits } : {}),
        },
        timeoutMs: transferMs,
      });
      log(
        `[migration-client] ✅ flushGateway migrationId=${migrationId} slug=${slug} gateway=${gatewayId} ok=${res.ok}`,
      );
      return res;
    },

    async unmount({ migrationId, gatewayId, transportId, slug }) {
      const res = await postSignedJson<UnmountResponse>({
        transportId: transportId ?? gatewayId,
        path: `/unmount/${gatewayId}`,
        gatewayId,
        migrationId,
        body: { migrationId, slug },
        timeoutMs: unmountMs,
      });
      if (res.migrationId !== migrationId || res.slug !== slug || typeof res.unmounted !== "boolean") {
        throw new Error("unmount cleanup acknowledgement mismatch");
      }
      log(
        `[migration-client] ✅ unmount migrationId=${migrationId} slug=${slug} wasMounted=${res.unmounted}`,
      );
      return res;
    },


    transferState: deps.transferState,

    async verifyTarget({ migrationId, gatewayId, transportId, slug }) {
      const res = await postSignedJson<VerifyMigrationResponse>({
        transportId: transportId ?? gatewayId,
        path: `/verify/${gatewayId}`,
        gatewayId,
        migrationId,
        body: { migrationId, slug },
        timeoutMs: verifyMs,
      });
      if (!res.ready) {
        throw new Error(
          `target verify failed on ${gatewayId} for slug=${slug}: ${JSON.stringify(res.checks)}`,
        );
      }
      log(
        `[migration-client] ✅ verifyTarget migrationId=${migrationId} slug=${slug} gateway=${gatewayId}`,
      );
      return res;
    },
  };
}

type ScheduleTransferResult = ScheduleSnapshotResult | ScheduleRestoreResult | ScheduleRemoveResult | ScheduleCheckResult;

function scheduleTransferAcknowledged(request: ScheduleTransferRequestBody, result: ScheduleTransferResult): boolean {
  if (result.migrationId !== request.migrationId || result.slug !== request.slug || result.op !== request.op) return false;
  if (result.op === "snapshot") return Array.isArray(result.records) && Array.isArray(result.skipped);
  if (result.op === "remove") return typeof result.removed === "number" && Array.isArray(result.failed);
  if (result.op === "check") return Array.isArray(result.conflicts);
  return Array.isArray(result.failed);
}

async function migrationRpcError(path: string, response: Response): Promise<MigrationRpcError> {
  const text = await response.text().catch(() => "<no body>");
  let details: Record<string, unknown> = {};
  try {
    const parsed = JSON.parse(text) as unknown;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      details = parsed as Record<string, unknown>;
    }
  } catch {
    details = {};
  }
  const options: MigrationRpcErrorOptions = { status: response.status, details };
  if (typeof details.retryable === "boolean") options.retryable = details.retryable;
  if (typeof details.code === "string") options.code = details.code;
  return new MigrationRpcError(`${path}: ${response.status} ${text}`, options);
}

export async function reportMigrationProgress(
  deps: Pick<MigrationClientDeps, "privateKey" | "resolveGatewayUrl" | "fetch">,
  gatewayId: string,
  body: MigrationProgressRequestBody,
): Promise<void> {
  const post = createSignedGatewayPoster({
    privateKey: deps.privateKey,
    resolveGatewayUrl: deps.resolveGatewayUrl,
    fetchWithTimeout: createFetchWithTimeout(deps.fetch ?? globalThis.fetch),
  });
  const path = `/migration-progress/${gatewayId}`;
  const response = await post({
    transportId: gatewayId,
    path,
    gatewayId,
    migrationId: body.migrationId,
    body: { ...body },
    timeoutMs: 2_000,
  });
  await readSignedJsonResponse(response, path);
}
