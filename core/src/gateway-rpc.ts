import { isSchedulerMigrationResult, type SchedulerMigrationRequest, type SchedulerMigrationResult } from "@octogee/shared/types/fleet-controller";
import { assertWorkspaceIdentityReady } from "./openclaw-workspace-bootstrap.js";
import { randomUUID } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { WebSocket } from "ws";
import { OPENCLAW_PROTOCOL_VERSION } from "@octogee/shared/types/openclaw-wire";
import {
  OpenclawWireError,
  type OpenclawWireErrorCode,
  startConnectChallengeTracker,
  waitForWsOpen,
  sendWsRequest,
} from "@octogee/shared/types/openclaw-wire-core";
import {
  OPENCLAW_CONTROL_UI_CLIENT_ID,
  OPENCLAW_PROVISIONER_SERVICE_IDENTITY,
  isPerUserControlIdentity,
  openClawProxyIdentityHeaders,
  openClawProxyOrigin,
} from "@octogee/shared/types/openclaw-proxy-identity";
import { log as defaultLog } from "./config.js";
import {
  loadOrCreateDeviceIdentity,
  signConnectDevice,
  type DeviceIdentity,
} from "./gateway-device-identity.js";

export {
  OpenclawWireError,
  type OpenclawWireErrorCode,
} from "@octogee/shared/types/openclaw-wire-core";

const INVALID_RESPONSE = "invalid-response" as const;

export interface ConnectTrace {
  url: string;
  stage: "ws-open" | "challenge" | "connect" | "done";
  success: boolean;
  wsOpenMs?: number;
  challengeMs?: number;
  connectMs?: number;
  totalMs: number;
  errorCode?: OpenclawWireErrorCode;
  errorMessage?: string;
}

export interface GatewayRpcClientOptions {
  url?: string;
  token?: string;
  deviceToken?: string;
  openclawConfigPath?: string;
  allowLegacyGatewayTokenFallback?: boolean;
  onConnectTrace?: (trace: ConnectTrace) => void;
  connectTimeoutMs?: number;
  callTimeoutMs?: number;
  identity?: DeviceIdentity;
  scopes?: string[];
}

export interface ConfigGetResult {
  config: unknown;
  hash: string;
  configRevisionHash: string;
  appliedConfigHash: string | null;
}

export interface ConfigPatchResult {
  ok: true;
  noop?: boolean;
  path?: string;
  config?: unknown;

hash?: string;
}

export interface DegradedSecretOwner {
  ownerKind: string;
  ownerId: string;
  state: "unavailable";
  degradationState?: "cold" | "stale";
  paths: string[];
  reason: string;
}

function parseDegradedSecretOwners(payload: unknown): DegradedSecretOwner[] {
  const owners = (payload as { degradedSecretOwners?: unknown } | null)?.degradedSecretOwners;
  if (!Array.isArray(owners) || owners.some((owner) =>
    !owner || typeof owner !== "object" || typeof owner.ownerKind !== "string" ||
    typeof owner.ownerId !== "string" || owner.state !== "unavailable" ||
    (owner.degradationState !== undefined && owner.degradationState !== "cold" && owner.degradationState !== "stale") ||
    !Array.isArray(owner.paths) || owner.paths.some((p: unknown) => typeof p !== "string") ||
    typeof owner.reason !== "string"
  )) {
    throw new OpenclawWireError(INVALID_RESPONSE, "status payload missing valid degradedSecretOwners");
  }
  return owners.map(({ ownerKind, ownerId, state, degradationState, paths, reason }) => ({
    ownerKind, ownerId, state, ...(degradationState ? { degradationState } : {}), paths, reason,
  }));
}

export interface SecretsReloadResult {
  warningCount?: number;
  ok?: boolean;
}

function parseSecretsReloadPayload(payload: unknown): SecretsReloadResult {
  if (!payload || typeof payload !== "object") {
    throw new OpenclawWireError(INVALID_RESPONSE, "secrets.reload returned non-object payload");
  }
  const p = payload as { ok?: unknown; warningCount?: unknown };
  if (p.warningCount !== undefined && typeof p.warningCount !== "number") {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      `secrets.reload payload.warningCount must be a number when present (got ${typeof p.warningCount})`,
    );
  }
  if (p.ok !== undefined && typeof p.ok !== "boolean") {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      `secrets.reload payload.ok must be a boolean when present (got ${typeof p.ok})`,
    );
  }
  return p as SecretsReloadResult;
}

function parseBrokerProfileMaterializationPayload(payload: unknown): { ok: true } {
  if (!payload || typeof payload !== "object" || (payload as { ok?: unknown }).ok !== true) {
    throw new OpenclawWireError(INVALID_RESPONSE, "broker profile materialization was not acknowledged");
  }
  return { ok: true };
}

export interface GatewayRestartRequestResult {
  ok: true;
  status: "scheduled" | "deferred" | "coalesced";
  restart: {
    ok: true;
    pid: number;
    signal: "SIGUSR2";
    coalesced: boolean;
    [extra: string]: unknown;
  };
  [extra: string]: unknown;
}

export interface GatewayChannelOperationParams {
  channel: string;
  accountId: string;
}

export interface GatewayChannelStopResult {
  channel: string;
  accountId: string;
  stopped: true;
  [extra: string]: unknown;
}

export interface GatewayChannelStartResult {
  channel: string;
  accountId: string;
  started: boolean;
  [extra: string]: unknown;
}

export interface GatewaySessionSummary {
  key: string;
  agentId?: string;
  hasActiveRun?: boolean;
  status?: string;
  updatedAt?: number;
  lastActivityAt?: number;
}

export interface GatewaySessionsListResult {
  sessions: GatewaySessionSummary[];
  hasMore?: boolean;
  nextOffset?: number | null;
  [extra: string]: unknown;
}

export interface GatewaySessionsResetResult {
  ok: true;
  [extra: string]: unknown;
}

export interface GatewaySessionsAbortResult {
  ok: true;
  abortedRunId: string | null;
  status: "aborted" | "no-active-run";
  [extra: string]: unknown;
}

export interface GatewayToolsCatalogResult {
  agentId: string;
  groups: unknown[];
  [extra: string]: unknown;
}

export interface CronAddSpec {
  name: string;
  description?: string;
  declarationKey?: string;
  idleOnly?: boolean;
  enabled: boolean;
  deleteAfterRun?: boolean;
  agentId?: string;
  sessionKey?: string;
  schedule: { kind: "at"; at: string } | { kind: "every"; everyMs: number } | { kind: "cron"; expr: string; tz?: string };
  sessionTarget: "main" | "isolated" | "current" | `session:${string}`;
  wakeMode: "now" | "next-heartbeat";
  payload:
    | { kind: "systemEvent"; text: string }
    | {
        kind: "agentTurn";
        message: string;
        model?: string;
        thinking?: string;
        timeoutSeconds?: number;
        lightContext?: boolean;
        skipIfScratchEmpty?: boolean;
        toolsAllow?: string[];
      };
  delivery?: {
    mode: "none" | "announce" | "webhook";
    target?: "owner";
    channel?: string;
    accountId?: string;
    to?: string;
    threadId?: string | number;
    bestEffort?: boolean;
  };
}

export interface CronAddResult {
  id: string;
  [extra: string]: unknown;
}

export interface GatewayAgentsDeleteParams {
  agentId: string;
  deleteFiles?: boolean;
}

export interface GatewayAgentsDeleteResult {
  ok: true;
  agentId: string;
  removedBindings?: number;
  removed?: Array<{ path: string; method: "trash" | "missing" }>;
  failed?: unknown[];
  purgeFailed?: boolean;
  [extra: string]: unknown;
}

export interface GatewayAgentsCreateParams {
  name: string;
  workspace: string;
  model?: string;
  emoji?: string;
  avatar?: string;
}

export interface GatewayAgentsCreateResult {
  ok: true;
  agentId: string;
  name?: string;
  workspace?: string;
  [extra: string]: unknown;
}

export interface GatewayRetainedAgentSpec {
  agentId: string;
  name: string;
  workspace: string;
  storeId: string;
  schema: string;
}

export interface GatewayAgentsRestoreManyReceipt {
  ok: true;
  reloadApplied: true;
  agents: Array<GatewayRetainedAgentSpec & { agentDir: string }>;
}

const AGENT_NOT_FOUND_MESSAGE = /^agent "[^"]*" not found$/;
const AGENT_ALREADY_EXISTS_MESSAGE = /^agent "[^"]*" already exists$/;
const AGENT_DELETION_PENDING_MESSAGE = /^agent "([^"]*)" deletion cleanup is still pending$/;
const GATEWAY_RESTART_REQUIRED_MESSAGE = /recovery restart is required|\(applied-restart-required\)/;
const RECOVERY_RESTART_REASON = "octogee.recovery-restart-required";
const RECOVERY_RESTART_INTERVAL_MS = 10 * 60_000;
const recoveryRestartRequestedAt = new Map<string, number>();
const recoveryRestartInFlight = new Map<string, Promise<void>>();

/**
 * openclaw refuses `agents.create` for an id already in the roster with
 * `errorShape(INVALID_REQUEST, 'agent "<id>" already exists')`. An ensure that
 * raced another writer has to treat that as already-done; every other refusal —
 * an unwritable workspace, a transport failure — must still fail the mount.
 * A pending deletion journal is the one refusal with a native remedy; see
 * `isAgentDeletionPendingRpcError`.
 */
export function isAgentAlreadyExistsRpcError(err: unknown): boolean {
  return (
    err instanceof OpenclawWireError &&
    err.code === "rpc-error" &&
    AGENT_ALREADY_EXISTS_MESSAGE.test(err.message)
  );
}

/**
 * openclaw refuses `agents.create` while an earlier `agents.delete` of the same
 * id is journaled with its cleanup incomplete:
 * `errorShape(INVALID_REQUEST, 'agent "<id>" deletion cleanup is still pending')`
 * (agent-create.ts "deletion-pending"). A fresh `agents.delete` resumes that
 * cleanup; the create is retryable once it completes. The refusal must name
 * the agent being created, since the remedy deletes it.
 */
export function isAgentDeletionPendingRpcError(err: unknown, agentId: string): boolean {
  return (
    err instanceof OpenclawWireError &&
    err.code === "rpc-error" &&
    AGENT_DELETION_PENDING_MESSAGE.exec(err.message)?.[1] === agentId
  );
}

/**
 * openclaw refuses `agents.delete` for an id that is neither rostered nor
 * mid-deletion with `errorShape(INVALID_REQUEST, 'agent "<id>" not found')`
 * (server-methods/agents.ts respondAgentNotFound). An eviction has to treat
 * that as already-done; every other refusal — the default agent, a wedged
 * deletion journal, a transport failure — must still fail the eviction.
 */
export function isAgentNotFoundRpcError(err: unknown): boolean {
  return (
    err instanceof OpenclawWireError &&
    err.code === "rpc-error" &&
    AGENT_NOT_FOUND_MESSAGE.test(err.message)
  );
}

export function isGatewayRestartRequiredRpcError(err: unknown): boolean {
  return (
    err instanceof OpenclawWireError &&
    err.code === "rpc-error" &&
    (err.details as { serverCode?: unknown } | undefined)?.serverCode === "UNAVAILABLE" &&
    GATEWAY_RESTART_REQUIRED_MESSAGE.test(err.message)
  );
}

const AGENT_DELETION_DRAINING_MESSAGE = /timed out waiting for agent "[^"]+" (?:to drain|deletion preparation)/i;

export function isAgentDeletionDrainingRpcError(err: unknown): boolean {
  return (
    err instanceof OpenclawWireError &&
    err.code === "rpc-error" &&
    (err.details as { serverCode?: unknown } | undefined)?.serverCode === "UNAVAILABLE" &&
    AGENT_DELETION_DRAINING_MESSAGE.test(err.message)
  );
}

export interface GatewayRpcClient {
  configGet(): Promise<ConfigGetResult>;
  configApply(config: object, baseHash: string): Promise<ConfigPatchResult>;
  configPatch(
    patch: object,
    baseHash: string,
    opts?: { replacePaths?: readonly string[] },
  ): Promise<ConfigPatchResult>;
  configPatchAndWaitForChange(
    patch: object,
    baseHash: string,
    opts?: { replacePaths?: readonly string[] },
  ): Promise<ConfigPatchResult>;
  channelsStatus(): Promise<unknown>;
  channelsStatusConnectionGeneration(): number;
  channelsStop(params: GatewayChannelOperationParams): Promise<GatewayChannelStopResult>;
  channelsStart(params: GatewayChannelOperationParams): Promise<GatewayChannelStartResult>;
  secretsReload(): Promise<SecretsReloadResult>;
  modelsAuthRefresh(params: { agentId: string }): Promise<{ refreshed: true }>;
  brokerProfilesMaterialize(params: { agentIds: string[] }): Promise<{ ok: true }>;
  degradedSecretsStatus?(): Promise<DegradedSecretOwner[]>;
  gatewayRestartRequest(params: { reason: string; skipDeferral?: boolean }): Promise<GatewayRestartRequestResult>;
  sessionsList(params: { agentId: string; includeGlobal?: boolean; includeUnknown?: boolean; archived?: "all"; offset?: number }): Promise<GatewaySessionsListResult>;
  sessionsReset(params: {
    key: string;
    agentId: string;
    reason: "new" | "reset";
  }): Promise<GatewaySessionsResetResult>;
  sessionsAbort(params: {
    key: string;
    agentId: string;
    clearQueued: true;
  }): Promise<GatewaySessionsAbortResult>;
  toolsCatalog(
    params: { agentId: string; includePlugins: true },
    timeoutMs?: number,
  ): Promise<GatewayToolsCatalogResult>;
  schedulerMigration(params: SchedulerMigrationRequest): Promise<SchedulerMigrationResult>;
  cronRequest(method: ScheduleTransferCronMethod, params: Record<string, unknown>): Promise<unknown>;
  watchScheduleInventory?(onChange: (event: GatewayInventoryEvent) => void, signal: AbortSignal): Promise<void>;
  cronJobCount(agentId: string, opts?: { includeDisabled?: boolean }): Promise<number>;
  cronAdd(spec: CronAddSpec): Promise<CronAddResult>;
  agentsCreate(params: GatewayAgentsCreateParams): Promise<GatewayAgentsCreateResult>;
  agentsRestoreMany(params: { agents: GatewayRetainedAgentSpec[] }): Promise<GatewayAgentsRestoreManyReceipt>;
  agentsDelete(params: GatewayAgentsDeleteParams): Promise<GatewayAgentsDeleteResult>;
  agentsDetach(params: { agentId: string }): Promise<GatewayAgentsDeleteResult>;
  agentsDetachMany(params: { agentIds: readonly string[] }): Promise<void>;
  isGatewayUp(timeoutMs?: number): Promise<boolean>;
  close(): Promise<void>;
}

export type GatewayInventoryEvent = "connected" | "config.changed" | "cron.inventory.changed";

type GatewayRpcCall = (method: string, params: unknown) => Promise<unknown>;

const SCHEDULE_TRANSFER_CRON_METHODS = ["cron.list", "cron.add", "cron.remove", "cron.scratch.get", "cron.scratch.set", "cron.update"] as const;
export type ScheduleTransferCronMethod = (typeof SCHEDULE_TRANSFER_CRON_METHODS)[number];

function parseGatewayEventFrame(data: unknown): { event?: unknown; payload?: unknown } | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(
      typeof data === "string"
        ? data
        : (data as { toString: (encoding?: string) => string }).toString("utf-8"),
    );
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== "object" || (parsed as { type?: unknown }).type !== "event") {
    return null;
  }
  return parsed as { event?: unknown; payload?: unknown };
}

function configChangedHash(data: unknown): string | null {
  const frame = parseGatewayEventFrame(data);
  if (frame?.event !== "config.changed") return null;
  const hash = (frame.payload as { hash?: unknown } | undefined)?.hash;
  return typeof hash === "string" && hash.length > 0 ? hash : null;
}

function trackConfigRevisionWakeups(ws: WebSocket): {
  waitFor: (hash: string, timeoutMs: number) => Promise<void>;
  close: () => void;
} {
  const changedHashes = new Set<string>();
  const waiters = new Map<string, Set<() => void>>();
  const onMessage = (data: unknown) => {
    const hash = configChangedHash(data);
    if (!hash) return;
    changedHashes.add(hash);
    for (const resolve of waiters.get(hash) ?? []) resolve();
    waiters.delete(hash);
  };
  ws.on("message", onMessage);
  return {
    waitFor(hash, timeoutMs) {
      if (ws.readyState !== WebSocket.OPEN) {
        return Promise.reject(new OpenclawWireError(
          "connect-failed",
          "socket closed before config revision was applied",
        ));
      }
      if (changedHashes.delete(hash)) return Promise.resolve();
      return new Promise<void>((resolve, reject) => {
        const timer = setTimeout(() => {
          cleanup();
          resolve();
        }, timeoutMs);
        const onClose = () => {
          cleanup();
          reject(
            new OpenclawWireError(
              "connect-failed",
              "socket closed before config revision was applied",
            ),
          );
        };
        const wake = () => {
          cleanup();
          changedHashes.delete(hash);
          resolve();
        };
        function cleanup() {
          clearTimeout(timer);
          ws.removeListener("close", onClose);
          waiters.get(hash)?.delete(wake);
        }
        const hashWaiters = waiters.get(hash) ?? new Set();
        hashWaiters.add(wake);
        waiters.set(hash, hashWaiters);
        ws.on("close", onClose);
        if (changedHashes.delete(hash)) wake();
      });
    },
    close() {
      ws.removeListener("message", onMessage);
      waiters.clear();
    },
  };
}

function parseConfigGetResult(payload: unknown): ConfigGetResult {
  const snap = payload as {
    hash?: unknown;
    config?: unknown;
    configRevisionHash?: unknown;
    appliedConfigHash?: unknown;
  } | undefined;
  if (!snap || typeof snap !== "object") {
    throw new OpenclawWireError(INVALID_RESPONSE, "config.get returned non-object payload");
  }
  if (typeof snap.hash !== "string" || snap.hash.length === 0) {
    throw new OpenclawWireError(INVALID_RESPONSE, "config.get payload missing `hash`");
  }
  if (typeof snap.configRevisionHash !== "string" || snap.configRevisionHash.length === 0) {
    throw new OpenclawWireError(INVALID_RESPONSE, "config.get payload missing `configRevisionHash`");
  }
  if (
    snap.appliedConfigHash !== null &&
    (typeof snap.appliedConfigHash !== "string" || snap.appliedConfigHash.length === 0)
  ) {
    throw new OpenclawWireError(INVALID_RESPONSE, "config.get payload has invalid `appliedConfigHash`");
  }
  return {
    config: snap.config,
    hash: snap.hash,
    configRevisionHash: snap.configRevisionHash,
    appliedConfigHash: snap.appliedConfigHash,
  };
}

async function writeConfig(
  call: GatewayRpcCall,
  method: "config.apply" | "config.patch",
  config: object,
  baseHash: string,
  replacePaths?: readonly string[],
): Promise<ConfigPatchResult> {
  try {
    const payload = await call(method, {
      raw: JSON.stringify(config),
      baseHash,
      ...(replacePaths && replacePaths.length > 0
        ? { replacePaths: [...replacePaths] }
        : {}),
    });
    if (!payload || typeof payload !== "object") {
      throw new OpenclawWireError(INVALID_RESPONSE, `${method} returned non-object payload`);
    }
    const result = payload as ConfigPatchResult;
    if (result.ok !== true) {
      throw new OpenclawWireError(INVALID_RESPONSE, `${method} payload missing \`ok: true\``);
    }
    return result;
  } catch (err) {
    if (err instanceof OpenclawWireError && err.code === "rpc-error") {
      const message = err.message.toLowerCase();
      if (message.includes("config changed since last load") || message.includes("base hash")) {
        throw new OpenclawWireError("hash-mismatch", err.message, err.details);
      }
      if (message.includes("invalid config")) {
        throw new OpenclawWireError("invalid-patch", err.message, err.details);
      }
    }
    throw err;
  }
}

function formatConnectTrace(trace: ConnectTrace): string {
  const phases = [
    trace.wsOpenMs !== undefined ? `wsOpen=${trace.wsOpenMs}ms` : null,
    trace.challengeMs !== undefined ? `challenge=${trace.challengeMs}ms` : null,
    trace.connectMs !== undefined ? `connect=${trace.connectMs}ms` : null,
  ]
    .filter(Boolean)
    .join(" ");
  const outcome = trace.success
    ? "OK"
    : `FAIL stage=${trace.stage} ${trace.errorCode}: ${trace.errorMessage}`;
  return `[rpc-trace] ${outcome} total=${trace.totalMs}ms ${phases} url=${trace.url}`;
}

function parseToolsCatalogResult(
  payload: unknown,
  agentId: string,
): GatewayToolsCatalogResult {
  if (!payload || typeof payload !== "object") {
    throw new OpenclawWireError(INVALID_RESPONSE, "tools.catalog returned non-object payload");
  }
  const result = payload as { agentId?: unknown; groups?: unknown };
  if (result.agentId !== agentId || !Array.isArray(result.groups)) {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      "tools.catalog payload missing the requested agentId or groups array",
    );
  }
  return payload as GatewayToolsCatalogResult;
}

async function fetchToolsCatalog(
  call: (method: string, params: unknown, timeoutMs?: number) => Promise<unknown>,
  params: { agentId: string; includePlugins: true },
  timeoutMs?: number,
): Promise<GatewayToolsCatalogResult> {
  return parseToolsCatalogResult(
    await call("tools.catalog", params, timeoutMs),
    params.agentId,
  );
}

function createDefaultConnectTraceHandler(
  traceVerbose: boolean,
  slowTraceMs: number,
  failureSampleMs: number,
): (trace: ConnectTrace) => void {
  let lastFailureKey = "";
  let lastFailureLogAt = 0;
  let suppressedFailures = 0;

  return (trace: ConnectTrace) => {
    if (traceVerbose) {
      defaultLog(formatConnectTrace(trace));
      return;
    }

    if (trace.success) {
      if (suppressedFailures > 0) {
        defaultLog(`${formatConnectTrace(trace)} (recovered after ${suppressedFailures} suppressed failures)`);
        suppressedFailures = 0;
        lastFailureKey = "";
      } else if (trace.totalMs >= slowTraceMs) {
        defaultLog(formatConnectTrace(trace));
      }
      return;
    }

    const now = Date.now();
    const failureKey = `${trace.stage}:${trace.errorCode}:${trace.errorMessage ?? ""}`;
    const shouldLog =
      failureKey !== lastFailureKey ||
      lastFailureLogAt === 0 ||
      now - lastFailureLogAt >= failureSampleMs;

    if (shouldLog) {
      const suffix = suppressedFailures > 0 ? ` (suppressed ${suppressedFailures} similar failures)` : "";
      defaultLog(`${formatConnectTrace(trace)}${suffix}`);
      lastFailureKey = failureKey;
      lastFailureLogAt = now;
      suppressedFailures = 0;
    } else {
      suppressedFailures++;
    }
  };
}

interface ConfigPatchConnectionOptions {
  url: string;
  auth: GatewayRpcAuth;
  connectTimeoutMs: number;
  callTimeoutMs: number;
  identity: DeviceIdentity;
  scopes: string[];
  onConnectTrace: (trace: ConnectTrace) => void;
}

async function patchConfigAndWaitForChange(
  connection: ConfigPatchConnectionOptions,
  patch: object,
  baseHash: string,
  replacePaths?: readonly string[],
): Promise<ConfigPatchResult> {
  const deadline = Date.now() + connection.callTimeoutMs;
  const remainingMs = () => {
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      throw new OpenclawWireError(
        "timeout",
        `config.patch applied revision timed out after ${connection.callTimeoutMs}ms`,
      );
    }
    return remaining;
  };
  const ws = await openAndConnect({
    url: connection.url,
    ...connection.auth,
    connectTimeoutMs: connection.connectTimeoutMs,
    deadlineAtMs: deadline,
    identity: connection.identity,
    scopes: connection.scopes,
    onConnectTrace: connection.onConnectTrace,
  });
  const change = trackConfigRevisionWakeups(ws);
  const connectedCall: GatewayRpcCall = async (method, params) =>
    await sendWsRequest({
      ws,
      id: randomUUID(),
      method,
      params,
      timeoutMs: remainingMs(),
    });
  try {
    const result = await writeConfig(
      connectedCall,
      "config.patch",
      patch,
      baseHash,
      replacePaths,
    );
    remainingMs();
    if (result.noop === true) return result;
    if (typeof result.hash !== "string" || result.hash.length === 0) {
      throw new OpenclawWireError(
        INVALID_RESPONSE,
        "config.patch payload missing `hash` required for applied revision confirmation",
      );
    }
    while (true) {
      const current = parseConfigGetResult(await connectedCall("config.get", {}));
      remainingMs();
      if (current.hash !== result.hash) {
        throw new OpenclawWireError(
          "hash-mismatch",
          "config changed before confirming the accepted revision was applied; rebuild the patch",
        );
      }
      if (current.appliedConfigHash === current.configRevisionHash) return result;
      await change.waitFor(result.hash, Math.min(1_000, remainingMs()));
    }
  } finally {
    change.close();
    try {
      ws.close();
    } catch { /* */ }
  }
}

interface PersistentRpcConnectionOptions {
  url: string;
  auth: GatewayRpcAuth;
  connectTimeoutMs: number;
  callTimeoutMs: number;
  identity: () => DeviceIdentity;
  scopes: string[];
  onConnectTrace: (trace: ConnectTrace) => void;
}

interface SocketHandle {
  unref?: () => void;
  ref?: () => void;
}

interface PersistentSocketState {
  ws: WebSocket;
  inFlight: number;
  cleanupListeners: () => void;
}

function setSocketRef(ws: WebSocket, active: boolean): void {
  const socket = (ws as unknown as { _socket?: SocketHandle })._socket;
  if (active) socket?.ref?.();
  else socket?.unref?.();
}

function isGatewayRestartEvent(data: unknown): boolean {
  const frame = parseGatewayEventFrame(data);
  return frame?.event === "gateway.restart" || frame?.event === "shutdown";
}

function createPersistentRpcConnection(connection: PersistentRpcConnectionOptions): {
  call: (method: string, params: unknown, requestTimeoutMs?: number) => Promise<unknown>;
  connectionGeneration: () => number;
  close: () => Promise<void>;
} {
  let current: PersistentSocketState | null = null;
  let connecting: Promise<PersistentSocketState> | null = null;
  let generation = 0;
  let connectionGeneration = 0;

  function disconnect(state: PersistentSocketState): void {
    if (current === state) current = null;
    state.cleanupListeners();
    try {
      state.ws.close();
    } catch { /* */ }
  }

  async function getConnection(): Promise<PersistentSocketState> {
    if (current && current.ws.readyState === WebSocket.OPEN) return current;
    if (connecting) return await connecting;

    const activeGeneration = generation;
    const pending = (async () => {
      const activeWs = await openAndConnect({
        url: connection.url,
        ...connection.auth,
        connectTimeoutMs: connection.connectTimeoutMs,
        identity: connection.identity(),
        scopes: connection.scopes,
        onConnectTrace: connection.onConnectTrace,
      });
      if (generation !== activeGeneration) {
        try {
          activeWs.close();
        } catch { /* */ }
        throw new OpenclawWireError(
          "connect-failed",
          "gateway RPC client closed while connecting",
        );
      }
      if (typeof activeWs.setMaxListeners === "function") {
        activeWs.setMaxListeners(0);
      }
      const onClose = () => {
        if (current === state) current = null;
        state.cleanupListeners();
      };
      const onError = () => {
        disconnect(state);
      };
      const onMessage = (data: unknown) => {
        if (isGatewayRestartEvent(data)) disconnect(state);
      };
      const state: PersistentSocketState = {
        ws: activeWs,
        inFlight: 0,
        cleanupListeners() {
          activeWs.removeListener("close", onClose);
          activeWs.removeListener("error", onError);
          activeWs.removeListener("message", onMessage);
        },
      };
      activeWs.once("close", onClose);
      activeWs.once("error", onError);
      activeWs.on("message", onMessage);
      current = state;
      connectionGeneration += 1;
      return state;
    })();
    connecting = pending;
    try {
      return await pending;
    } finally {
      if (connecting === pending) connecting = null;
    }
  }

  return {
    async call(method, params, requestTimeoutMs = connection.callTimeoutMs) {
      const state = await getConnection();
      if (state.ws.readyState !== WebSocket.OPEN) {
        disconnect(state);
        throw new OpenclawWireError(
          "connect-failed",
          `socket closed before ${method} request`,
        );
      }
      state.inFlight += 1;
      setSocketRef(state.ws, true);
      try {
        return await sendWsRequest({
          ws: state.ws,
          id: randomUUID(),
          method,
          params,
          timeoutMs: requestTimeoutMs,
        });
      } catch (err) {
        if (!(err instanceof OpenclawWireError) || err.code !== "rpc-error") {
          disconnect(state);
        }
        throw err;
      } finally {
        state.inFlight -= 1;
        if (state.inFlight === 0 && current === state) {
          setSocketRef(state.ws, false);
        }
      }
    },
    connectionGeneration: () => connectionGeneration,
    async close() {
      generation++;
      const activeState = current;
      current = null;
      if (activeState) disconnect(activeState);

      const pending = connecting;
      connecting = null;
      if (pending) {
        try {
          disconnect(await pending);
        } catch { /* */ }
      }
    },
  };
}

function createIdentityResolver(initialIdentity?: DeviceIdentity): () => DeviceIdentity {
  let identity = initialIdentity ?? null;
  return () => {
    if (identity) return identity;
    identity = loadOrCreateDeviceIdentity();
    return identity;
  };
}

function resolveRpcTraceSettings(): {
  traceVerbose: boolean;
  slowTraceMs: number;
  failureSampleMs: number;
} {
  return {
    traceVerbose: /^(1|true|yes|debug)$/i.test(process.env.OCTOGEE_RPC_TRACE_VERBOSE ?? ""),
    slowTraceMs: Number.parseInt(process.env.OCTOGEE_RPC_TRACE_SLOW_MS ?? "5000", 10),
    failureSampleMs: Number.parseInt(
      process.env.OCTOGEE_RPC_TRACE_FAILURE_SAMPLE_MS ?? "30000",
      10,
    ),
  };
}

type GatewayCall = (
  method: string,
  params: unknown,
  requestTimeoutMs?: number,
) => Promise<unknown>;

function createRecoveryRestart(
  url: string,
  call: GatewayCall,
): <T>(method: string, work: () => Promise<T>) => Promise<T> {
  async function requestRecoveryRestart(method: string): Promise<void> {
    const inFlight = recoveryRestartInFlight.get(url);
    if (inFlight) return inFlight;
    const last = recoveryRestartRequestedAt.get(url);
    if (last !== undefined && Date.now() - last < RECOVERY_RESTART_INTERVAL_MS) return;
    const request = (async () => {
      try {
        const result = await requestGatewayRestart(call, { reason: RECOVERY_RESTART_REASON });
        recoveryRestartRequestedAt.set(url, Date.now());
        defaultLog(`[gateway-rpc] ${method} needs a Gateway recovery restart — restart ${result.status}`);
      } catch (err) {
        defaultLog(`⚠ [gateway-rpc] ${method} needs a Gateway recovery restart — restart request failed: ${(err as Error).message}`);
      }
    })();
    recoveryRestartInFlight.set(url, request);
    try {
      await request;
    } finally {
      recoveryRestartInFlight.delete(url);
    }
  }

  return async (method, work) => {
    try {
      return await work();
    } catch (err) {
      if (method !== "gateway.restart.request" && isGatewayRestartRequiredRpcError(err)) {
        await requestRecoveryRestart(method);
      }
      throw err;
    }
  };
}

async function abortSession(
  call: GatewayCall,
  params: Parameters<GatewayRpcClient["sessionsAbort"]>[0],
): Promise<GatewaySessionsAbortResult> {
  const payload = await call("sessions.abort", params);
  const value = payload as { ok?: unknown; status?: unknown; abortedRunId?: unknown } | null;
  if (
    !value || typeof value !== "object" || value.ok !== true ||
    (value.status !== "aborted" && value.status !== "no-active-run") ||
    (value.abortedRunId !== null && typeof value.abortedRunId !== "string")
  ) {
    throw new OpenclawWireError(INVALID_RESPONSE, "sessions.abort payload missing `ok: true` with an abort status");
  }
  return value as GatewaySessionsAbortResult;
}

async function stopChannels(
  call: GatewayCall,
  params: Parameters<GatewayRpcClient["channelsStop"]>[0],
): Promise<GatewayChannelStopResult> {
  const payload = await call("channels.stop", params);
  if (!payload || typeof payload !== "object" ||
      (payload as { stopped?: unknown }).stopped !== true) {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      "channels.stop payload missing `stopped: true`",
    );
  }
  return payload as GatewayChannelStopResult;
}

async function startChannels(
  call: GatewayCall,
  params: Parameters<GatewayRpcClient["channelsStart"]>[0],
): Promise<GatewayChannelStartResult> {
  const payload = await call("channels.start", params);
  if (!payload || typeof payload !== "object" ||
      typeof (payload as { started?: unknown }).started !== "boolean") {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      "channels.start payload missing boolean `started`",
    );
  }
  return payload as GatewayChannelStartResult;
}

async function requestGatewayRestart(
  call: GatewayCall,
  params: Parameters<GatewayRpcClient["gatewayRestartRequest"]>[0],
): Promise<GatewayRestartRequestResult> {
  const payload = await call("gateway.restart.request", params);
  const result = payload as Partial<GatewayRestartRequestResult> | undefined;
  const restart = result?.restart;
  if (
    !result ||
    typeof result !== "object" ||
    result.ok !== true ||
    !["scheduled", "deferred", "coalesced"].includes(String(result.status)) ||
    !restart ||
    typeof restart !== "object" ||
    restart.ok !== true ||
    !Number.isSafeInteger(restart.pid) ||
    restart.pid <= 0 ||
    restart.signal !== "SIGUSR2" ||
    typeof restart.coalesced !== "boolean" ||
    (result.status === "coalesced") !== restart.coalesced
  ) {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      "gateway.restart.request returned malformed restart acknowledgement",
    );
  }
  return result as GatewayRestartRequestResult;
}

async function callOkPayload(
  call: GatewayCall,
  method: string,
  params: object,
  requestTimeoutMs?: number,
): Promise<Record<string, unknown>> {
  const payload = await call(method, params, requestTimeoutMs);
  if (!payload || typeof payload !== "object" || (payload as { ok?: unknown }).ok !== true) {
    throw new OpenclawWireError(INVALID_RESPONSE, `${method} payload missing \`ok: true\``);
  }
  return payload as Record<string, unknown>;
}

async function callAgentsDetachMany(
  call: GatewayCall,
  params: { agentIds: readonly string[] },
): Promise<void> {
  const payload = await callOkPayload(call, "agents.detachMany", params);
  if (!Array.isArray(payload.results) || payload.results.length !== params.agentIds.length ||
      !payload.results.every((result: unknown, index: number) => {
        if (!result || typeof result !== "object") return false;
        const receipt = result as Record<string, unknown>;
        return receipt.ok === true && receipt.agentId === params.agentIds[index] &&
          receipt.purgeFailed === undefined && Array.isArray(receipt.failed) && receipt.failed.length === 0 &&
          Array.isArray(receipt.removed) && receipt.removed.length === 0;
      })) {
    throw new OpenclawWireError(INVALID_RESPONSE, "agents.detachMany did not confirm completed store-preserving cleanup for every agent");
  }
}

async function callAgentsCreate(
  call: GatewayCall,
  params: GatewayAgentsCreateParams,
): Promise<GatewayAgentsCreateResult> {
  const payload = await callOkPayload(call, "agents.create", params);
  if (typeof payload.agentId !== "string" || payload.agentId.length === 0) {
    throw new OpenclawWireError(
      INVALID_RESPONSE,
      "agents.create payload missing string `agentId`",
    );
  }
  return payload as GatewayAgentsCreateResult;
}

function matchesRetainedAgentReceipt(value: unknown, requested: GatewayRetainedAgentSpec): boolean {
  if (value === null || typeof value !== "object") return false;
  const receipt = value as Partial<GatewayRetainedAgentSpec & { agentDir: string }>;
  return receipt.agentId === requested.agentId && receipt.name === requested.name &&
    receipt.workspace === requested.workspace && receipt.storeId === requested.storeId &&
    receipt.schema === requested.schema && typeof receipt.agentDir === "string" && path.isAbsolute(receipt.agentDir);
}

async function callAgentsRestoreMany(
  call: GatewayCall,
  params: { agents: GatewayRetainedAgentSpec[] },
): Promise<GatewayAgentsRestoreManyReceipt> {
  const payload = await callOkPayload(call, "agents.restoreMany", params, 120_000);
  const receipts = payload.agents;
  const requestedIds = new Set(params.agents.map(agent => agent.agentId));
  if (requestedIds.size === 0 || requestedIds.size !== params.agents.length ||
      payload.reloadApplied !== true || !Array.isArray(receipts) || receipts.length !== params.agents.length ||
      !params.agents.every(expected => receipts.filter(receipt => matchesRetainedAgentReceipt(receipt, expected)).length === 1)) {
    throw new OpenclawWireError(INVALID_RESPONSE, "agents.restoreMany did not acknowledge the exact applied retained roster");
  }
  return payload as unknown as GatewayAgentsRestoreManyReceipt;
}

async function callAgentsDelete(
  call: GatewayCall,
  params: GatewayAgentsDeleteParams,
): Promise<GatewayAgentsDeleteResult> {
  const payload = await callOkPayload(call, "agents.delete", params);
  if (payload.purgeFailed !== undefined && typeof payload.purgeFailed !== "boolean") {
    throw new OpenclawWireError(INVALID_RESPONSE, "agents.delete payload has invalid `purgeFailed`");
  }
  if (payload.failed !== undefined && !Array.isArray(payload.failed)) {
    throw new OpenclawWireError(INVALID_RESPONSE, "agents.delete payload has invalid `failed` array");
  }
  return payload as GatewayAgentsDeleteResult;
}

export function createGatewayRpc(opts: GatewayRpcClientOptions = {}): GatewayRpcClient {
  const url =
    opts.url ??
    `ws://127.0.0.1:${process.env.OPENCLAW_GATEWAY_PORT || process.env.GATEWAY_PORT || 18789}`;
  const auth = resolveGatewayAuth(opts);
  const connectTimeoutMs = opts.connectTimeoutMs ?? 30_000;
  const callTimeoutMs = opts.callTimeoutMs ?? 30_000;
  const scopes = opts.scopes ?? ["operator.admin"];
  const { traceVerbose, slowTraceMs, failureSampleMs } = resolveRpcTraceSettings();

  const onConnectTrace =
    opts.onConnectTrace ??
    createDefaultConnectTraceHandler(traceVerbose, slowTraceMs, failureSampleMs);

  const resolveIdentity = createIdentityResolver(opts.identity);
  const persistentConnection = createPersistentRpcConnection({
    url,
    auth,
    connectTimeoutMs,
    callTimeoutMs,
    identity: resolveIdentity,
    scopes,
    onConnectTrace,
  });
  const withRecoveryRestart = createRecoveryRestart(url, (method, params) => call(method, params));

  async function call(
    method: string,
    params: unknown,
    requestTimeoutMs = callTimeoutMs,
  ): Promise<unknown> {
    return await withRecoveryRestart(method, () =>
      persistentConnection.call(method, params, requestTimeoutMs),
    );
  }

  return {
    async watchScheduleInventory(onChange, signal) {
      if (signal.aborted) return;
      const ws = await openAndConnect({
        url, ...auth, connectTimeoutMs, identity: resolveIdentity(), scopes, onConnectTrace,
      });
      await observeScheduleInventory(ws, onChange, signal);
    },

    async configGet() {
      return parseConfigGetResult(await call("config.get", {}));
    },

    async configApply(config, baseHash) {
      return await writeConfig(call, "config.apply", config, baseHash);
    },

    async configPatch(patch, baseHash, opts) {
      return await writeConfig(call, "config.patch", patch, baseHash, opts?.replacePaths);
    },

    async configPatchAndWaitForChange(patch, baseHash, opts) {
      return await withRecoveryRestart("config.patch", () => patchConfigAndWaitForChange(
        {
          url,
          auth,
          connectTimeoutMs,
          callTimeoutMs,
          identity: resolveIdentity(),
          scopes,
          onConnectTrace,
        },
        patch,
        baseHash,
        opts?.replacePaths,
      ));
    },

    channelsStatus: () => persistentConnection.call("channels.status", {}),
    channelsStatusConnectionGeneration: persistentConnection.connectionGeneration,

    channelsStop: (params) => stopChannels(call, params),
    channelsStart: (params) => startChannels(call, params),
    async modelsAuthRefresh(params) {
      const payload = await call("models.authRefresh", params);
      if (!payload || typeof payload !== "object" || (payload as { refreshed?: unknown }).refreshed !== true) {
        throw new OpenclawWireError(INVALID_RESPONSE, "models.authRefresh did not acknowledge refreshed credentials");
      }
      return { refreshed: true };
    },
    gatewayRestartRequest: (params) => requestGatewayRestart(call, params),

    async sessionsList(params) {
      const payload = await call("sessions.list", params);
      if (!payload || typeof payload !== "object") {
        throw new OpenclawWireError(INVALID_RESPONSE, "sessions.list returned non-object payload");
      }
      const sessions = (payload as { sessions?: unknown }).sessions;
      if (!Array.isArray(sessions)) {
        throw new OpenclawWireError(INVALID_RESPONSE, "sessions.list payload missing `sessions` array");
      }
      for (const session of sessions) {
        if (!session || typeof session !== "object" || typeof (session as { key?: unknown }).key !== "string") {
          throw new OpenclawWireError(INVALID_RESPONSE, "sessions.list returned a session without string `key`");
        }
      }
      return payload as GatewaySessionsListResult;
    },

    async sessionsReset(params) {
      const payload = await call("sessions.reset", params);
      if (!payload || typeof payload !== "object" || (payload as { ok?: unknown }).ok !== true) {
        throw new OpenclawWireError(INVALID_RESPONSE, "sessions.reset payload missing `ok: true`");
      }
      return payload as GatewaySessionsResetResult;
    },

    sessionsAbort: (params) => abortSession(call, params),

    toolsCatalog: (params, timeoutMs) => fetchToolsCatalog(call, params, timeoutMs),

    async schedulerMigration(params) {
      const result = await call("cron.migration", params);
      if (!result || typeof result !== "object") throw new OpenclawWireError(INVALID_RESPONSE, "cron.migration returned non-object payload");
      if (!isSchedulerMigrationResult(result, params.operationId, params.phase)) {
        throw new OpenclawWireError(INVALID_RESPONSE, "cron.migration returned a mismatched operation or invalid scheduler state");
      }
      return result;
    },

    async cronRequest(method, params) {
      if (!SCHEDULE_TRANSFER_CRON_METHODS.includes(method)) throw new Error(`cronRequest does not allow ${String(method)}`);
      return call(method, params);
    },

    async cronJobCount(agentId, opts) {
      const payload = await call("cron.list", {
        agentId, enabled: opts?.includeDisabled ? "all" : "enabled", compact: true, limit: 1,
      });
      const total = (payload as { total?: unknown } | null)?.total;
      if (!Number.isSafeInteger(total) || (total as number) < 0) {
        throw new OpenclawWireError(INVALID_RESPONSE, "cron.list payload missing nonnegative total");
      }
      return total as number;
    },

    async cronAdd(spec) {
      const payload = await call("cron.add", spec);
      if (!payload || typeof payload !== "object") {
        throw new OpenclawWireError(INVALID_RESPONSE, "cron.add returned non-object payload");
      }
      const result = payload as { created?: unknown; job?: unknown };
      const job = typeof result.created === "boolean" ? result.job : payload;
      const id = job && typeof job === "object" ? (job as { id?: unknown }).id : undefined;
      if (typeof id !== "string" || id.length === 0) {
        throw new OpenclawWireError(INVALID_RESPONSE, "cron.add payload missing string `id`");
      }
      return { ...payload, id };
    },

    agentsCreate: (params) => callAgentsCreate(call, params),
    agentsRestoreMany: (params) => callAgentsRestoreMany(call, params),

    agentsDelete: (params) => callAgentsDelete(call, params),
    agentsDetach: async (params) => {
      const payload = await callOkPayload(call, "agents.detach", params);
      if (payload.agentId !== params.agentId || (payload.purgeFailed !== undefined && payload.purgeFailed !== false) ||
          payload.failed !== undefined && (!Array.isArray(payload.failed) || payload.failed.length > 0)) {
        throw new OpenclawWireError(INVALID_RESPONSE, "agents.detach did not confirm completed store-preserving cleanup");
      }
      return payload as GatewayAgentsDeleteResult;
    },

    agentsDetachMany: (params) => callAgentsDetachMany(call, params),

    async secretsReload() {
      return parseSecretsReloadPayload(await call("secrets.reload", {}));
    },

    brokerProfilesMaterialize: async (params) =>
      parseBrokerProfileMaterializationPayload(await call("octogee.brokerProfiles.materialize", params)),

    async degradedSecretsStatus() {
      return parseDegradedSecretOwners(await call("status", { includeChannelSummary: false }));
    },

    async isGatewayUp(timeoutMs) {
      const t = timeoutMs ?? connectTimeoutMs;
      try {
        const ws = await openAndConnect({
          url,
          ...auth,
          connectTimeoutMs: t,
          identity: resolveIdentity(),
          scopes,
          onConnectTrace,
        });
        try {
          ws.close();
        } catch { /* */ }
        return true;
      } catch {
        return false;
      }
    },

    close: persistentConnection.close,
  };
}

async function observeScheduleInventory(ws: WebSocket, onChange: (event: GatewayInventoryEvent) => void, signal: AbortSignal): Promise<void> {
  const onEvent = (data: Buffer) => {
    let message: { type?: unknown; event?: unknown } | null;
    try {
      message = JSON.parse(data.toString("utf8"));
    } catch {
      return;
    }
    if (message?.type === "event" && (message.event === "cron.inventory.changed" || message.event === "config.changed")) {
      onChange(message.event);
    }
  };
  const abort = () => ws.close();
  try {
    if (signal.aborted || ws.readyState !== WebSocket.OPEN) return;
    await new Promise<void>((resolve, reject) => {
      ws.on("message", onEvent);
      ws.once("close", resolve);
      ws.once("error", reject);
      signal.addEventListener("abort", abort, { once: true });
      onChange("connected");
    });
  } finally {
    signal.removeEventListener("abort", abort);
    ws.off("message", onEvent);
    ws.close();
  }
}

interface GatewayRpcAuth {
  token?: string;
  deviceToken?: string;
  proxyIdentity?: Record<string, string>;
}

const IN_POD_SERVICE_IDENTITY = OPENCLAW_PROVISIONER_SERVICE_IDENTITY;

function inPodProxyClientAddress(): string {
  const address = Object.values(os.networkInterfaces())
    .flatMap((entries) => entries ?? [])
    .find((entry) => !entry.internal && entry.family === "IPv4")?.address;
  if (!address) throw new Error("per-user service RPC requires a non-loopback IPv4 address");
  return address;
}

function resolveGatewayAuth(opts: GatewayRpcClientOptions): GatewayRpcAuth {
  if (typeof opts.deviceToken === "string" && opts.deviceToken.length > 0) {
    return { deviceToken: opts.deviceToken };
  }
  if (typeof opts.token === "string" && opts.token.length > 0) return { token: opts.token };
  if (!opts.allowLegacyGatewayTokenFallback) return {};
  if (isPerUserControlIdentity()) {
    return { proxyIdentity: {
      ...openClawProxyIdentityHeaders({
        user: IN_POD_SERVICE_IDENTITY,
        clientAddress: inPodProxyClientAddress(),
      }),
      origin: openClawProxyOrigin(),
    } };
  }
  const fromEnv = process.env.OPENCLAW_GATEWAY_TOKEN;
  if (typeof fromEnv === "string" && fromEnv.length > 0) return { token: fromEnv };
  const fromFile = readTokenFromOpenClawJson(opts.openclawConfigPath);
  return fromFile ? { token: fromFile } : {};
}

function readTokenFromOpenClawJson(configPath?: string): string {
  const activeConfigPath = process.env.OPENCLAW_CONFIG_PATH?.trim();
  const resolved = configPath
    ?? activeConfigPath
    ?? path.join(os.homedir(), ".openclaw", "openclaw.json");
  try {
    const raw = fs.readFileSync(resolved, "utf8");
    const parsed = JSON.parse(raw) as {
      gateway?: { auth?: { token?: unknown } };
    };
    const token = parsed?.gateway?.auth?.token;
    if (typeof token === "string" && token.length > 0) return token;
  } catch { /* */ }
  return "";
}

const PROTOCOL_VERSION = OPENCLAW_PROTOCOL_VERSION;

interface OpenAndConnectParams {
  url: string;
  token?: string;
  deviceToken?: string;
  proxyIdentity?: Record<string, string>;
  connectTimeoutMs: number;
  deadlineAtMs?: number;
  identity: DeviceIdentity;
  scopes: string[];
  onConnectTrace?: (trace: ConnectTrace) => void;
}

function proxyIdentityConnectParams(): Record<string, unknown> {
  return {
    minProtocol: PROTOCOL_VERSION,
    maxProtocol: PROTOCOL_VERSION,
    client: {
      id: OPENCLAW_CONTROL_UI_CLIENT_ID,
      displayName: "octogee-provisioner",
      version: "1.0.0",
      platform: process.platform,
      mode: "backend",
    },
    role: "operator",
  };
}

function deviceConnectParams(params: OpenAndConnectParams, nonce: string): Record<string, unknown> {
  const clientInfo = {
    id: "gateway-client" as const,
    displayName: "octogee-provisioner" as const,
    version: "1.0.0" as const,
    platform: process.platform,
    mode: "backend" as const,
  };
  const device = signConnectDevice({
    identity: params.identity,
    clientId: clientInfo.id,
    clientMode: clientInfo.mode,
    role: "operator",
    scopes: params.scopes,
    nonce,
    token: params.deviceToken || params.token || null,
    platform: clientInfo.platform,
  });
  let auth: { deviceToken: string } | { token: string } | undefined;
  if (params.deviceToken) auth = { deviceToken: params.deviceToken };
  else if (params.token) auth = { token: params.token };
  else auth = undefined;
  return {
    minProtocol: PROTOCOL_VERSION,
    maxProtocol: PROTOCOL_VERSION,
    client: clientInfo,
    role: "operator",
    scopes: params.scopes,
    device,
    ...(auth ? { auth } : {}),
  };
}

async function openAndConnect(params: OpenAndConnectParams): Promise<WebSocket> {
  if (params.proxyIdentity) assertWorkspaceIdentityReady();
  const t0 = Date.now();
  let wsOpenMs: number | undefined;
  let challengeMs: number | undefined;
  let connectMs: number | undefined;
  let stage: ConnectTrace["stage"] = "ws-open";

  const emitTrace = (success: boolean, err?: OpenclawWireError) => {
    if (!params.onConnectTrace) return;
    params.onConnectTrace({
      url: params.url,
      stage: success ? "done" : stage,
      success,
      wsOpenMs,
      challengeMs,
      connectMs,
      totalMs: Date.now() - t0,
      errorCode: err?.code,
      errorMessage: err?.message,
    });
  };

  const ws = params.proxyIdentity
    ? new WebSocket(params.url, { headers: params.proxyIdentity })
    : new WebSocket(params.url);

  ws.on("error", () => {});

  const nonceTracker = startConnectChallengeTracker(ws);
  const phaseTimeoutMs = () => {
    if (params.deadlineAtMs === undefined) return params.connectTimeoutMs;
    const remaining = params.deadlineAtMs - Date.now();
    if (remaining <= 0) {
      throw new OpenclawWireError("timeout", "gateway connection deadline exceeded");
    }
    return Math.min(params.connectTimeoutMs, remaining);
  };

  try {
    const wsOpenStart = Date.now();
    await waitForWsOpen(ws, phaseTimeoutMs());
    wsOpenMs = Date.now() - wsOpenStart;

    stage = "challenge";
    const challengeStart = Date.now();
    const nonce = await nonceTracker.wait(phaseTimeoutMs());
    challengeMs = Date.now() - challengeStart;

    stage = "connect";
    const connectStart = Date.now();
    await sendWsRequest({
      ws,
      id: randomUUID(),
      method: "connect",
      params: params.proxyIdentity
        ? proxyIdentityConnectParams()
        : deviceConnectParams(params, nonce),
      timeoutMs: phaseTimeoutMs(),
      mapConnectErrors: true,
    });
    connectMs = Date.now() - connectStart;
    phaseTimeoutMs();

    emitTrace(true);
  } catch (err) {
    try {
      ws.terminate();
    } catch { /* */ }
    emitTrace(false, err instanceof OpenclawWireError ? err : undefined);
    throw err;
  }

  return ws;
}

export async function provisionDefaultAgentAutomation(
  rpc: Pick<GatewayRpcClient, "cronAdd" | "cronRequest">,
  user: { slug: string; coachChannelId: string | null },
): Promise<CronAddResult> {
  const job = await rpc.cronAdd(defaultAgentAutomationDefinition(user));
  const written = await rpc.cronRequest("cron.scratch.set", { id: job.id, content: "", expectedRevision: 0 });
  const result = written && typeof written === "object" ? written as { ok?: unknown; reason?: unknown } : null;
  if (result?.ok === true) return job;
  if (job.created !== true && result?.ok === false && result.reason === "revision-conflict") return job;
  throw new OpenclawWireError(INVALID_RESPONSE, `cron.scratch.set did not seed an empty scratch for ${job.id}`);
}

export function defaultAgentAutomationDefinition(user: { slug: string; coachChannelId: string | null }): CronAddSpec {
  if (!user.coachChannelId || !/^[a-z0-9]{26}$/u.test(user.coachChannelId)) {
    throw new Error(`Agent automation for ${user.slug} requires its workspace's private agent channel ID`);
  }
  const agentId = `octogee-${user.slug}-coach`;
  return {
    declarationKey: `octogee:coach-monitor:${agentId}`,
    name: `Proactive check (${agentId})`,
    agentId,
    enabled: true,
    schedule: { kind: "every", everyMs: 30 * 60 * 1000 },
    sessionTarget: `session:agent:${agentId}:main`,
    sessionKey: `agent:${agentId}:main`,
    wakeMode: "now",
    idleOnly: true,
    payload: {
      kind: "agentTurn",
      message: "Review your automation scratch checklist and relevant session context. Do not infer or repeat old tasks from prior conversations. Take useful action only when needed. Use NO_REPLY when there is nothing to tell the user.",
      skipIfScratchEmpty: true,
    },
    delivery: {
      mode: "announce",
      channel: "mattermost",
      accountId: `${user.slug}-coach`,
      to: `channel:${user.coachChannelId}`,
    },
  };
}
