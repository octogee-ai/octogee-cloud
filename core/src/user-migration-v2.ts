import { createHash } from "node:crypto";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { FleetBrokerProjectCheckoutScope } from "@octogee/shared/types/fleet-broker";
import type {
  BuilderHandoffAcknowledgment,
  ScheduleRecord,
  ScheduleRestoreFailureRecord,
  ScheduleRestoreResult,
  ScheduleTransferDoc,
} from "@octogee/shared/types/fleet-controller";
import type { WorkspaceMigrationPhase } from "@octogee/shared/types/workspace-migration";
import type {
  UserMigrationV2GatewayRootFence,
  UserMigrationV2Phase,
  UserMigrationV2State,
} from "@octogee/shared/types/glm";
import {
  projectGatewayDesiredRootForGateway,
} from "@octogee/shared/types/gateway-releases";
import {
  type GatewayMutableConfig,
} from "@octogee/shared/types/gateway-mutable-config";
import { assertSameAgentStoreCell, isCrossCellMigrationError } from "@octogee/shared/types/agent-store-cells";
import {
  isDefinitiveConfigRpcRejection,
  isNoExportPathsError,
  MigrationDrainPendingError,
  MigrationRpcError,
  MigrationTransportError,
  type CleanWorkspaceAnchor,
  type MigrationClient,
  type TransferImportResponse,
} from "./fleet-migration-client.js";
import { isPermanentSchedulerRefusal } from "./scheduler-custody.js";

const SYSTEM_CONFIG_COMMIT = /^[0-9a-f]{40,64}$/;
const RELEASE_ATTEMPTS = 3;
const RELEASE_RETRY_DELAY_MS = 2_000;
const RELEASED_TARGET_SCHEDULER_READY_TIMEOUT_MS = 300_000;
const TARGET_SCHEDULER_READY_POLL_MS = 5_000;
const TARGET_SCHEDULER_NOT_READY = /workspace identities are not initialized for this boot/;
const ANCHOR_MISMATCH_ERROR = /anchor mismatch|workspace anchor/i;

export function isTargetSchedulerNotReady(error: unknown): boolean {
  return TARGET_SCHEDULER_NOT_READY.test(error instanceof Error ? error.message : String(error));
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function validProjectCommits(value: unknown): Record<string, string> | undefined {
  if (value === undefined) return {};
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const out: Record<string, string> = {};
  for (const [name, commit] of Object.entries(value as Record<string, unknown>)) {
    if (!name || name === "." || name === ".." || name.includes("/") || name.includes("\\")) return undefined;
    if (typeof commit !== "string" || !SYSTEM_CONFIG_COMMIT.test(commit)) return undefined;
    out[name] = commit;
  }
  return out;
}

function sameProjectCommits(left: Record<string, string>, right: Record<string, string>): boolean {
  const leftKeys = Object.keys(left);
  const rightKeys = Object.keys(right);
  if (leftKeys.length !== rightKeys.length) return false;
  return leftKeys.every((key) => left[key] === right[key]);
}

export function verifiedCleanWorkspaceAnchor(anchor: CleanWorkspaceAnchor | undefined): string | undefined {
  if (!anchor || anchor.clean !== true) return undefined;
  if (!SYSTEM_CONFIG_COMMIT.test(anchor.commit) || anchor.commit !== anchor.remoteCommit) return undefined;
  if (!validProjectCommits(anchor.projectCommits)) return undefined;
  return anchor.commit;
}

function verifiedCleanWorkspaceAnchorDetails(
  anchor: CleanWorkspaceAnchor | undefined,
): { commit: string; projectCommits: Record<string, string> } | undefined {
  const commit = verifiedCleanWorkspaceAnchor(anchor);
  if (!commit) return undefined;
  const projectCommits = validProjectCommits(anchor?.projectCommits);
  if (!projectCommits) return undefined;
  return { commit, projectCommits };
}

function isAnchorMismatchFallbackError(error: unknown): boolean {
  if (error instanceof MigrationRpcError && error.status === 409 && ANCHOR_MISMATCH_ERROR.test(error.message)) {
    return true;
  }
  return error instanceof Error && /409\b/.test(error.message) && ANCHOR_MISMATCH_ERROR.test(error.message);
}

function acceptedSystemConfigCommit(value: unknown): string {
  if (typeof value !== "string" || !SYSTEM_CONFIG_COMMIT.test(value)) {
    throw new Error("user migration V2 source flush did not prove an accepted system-config commit");
  }
  return value;
}

class TargetSchedulerNotReadyError extends Error {
  readonly retryable = true;
}

type SchedulerRequest = Parameters<MigrationClient["scheduler"]>[0];

export async function callReleasedTargetScheduler(
  deps: {
    client: MigrationClient;
    log: (msg: string) => void;
    now?: () => number;
    wait?: (delayMs: number) => Promise<void>;
  },
  request: SchedulerRequest,
): Promise<void> {
  const clock = deps.now ?? Date.now;
  const wait = deps.wait ?? ((delayMs: number) => new Promise<void>((resolve) => setTimeout(resolve, delayMs)));
  const deadline = clock() + RELEASED_TARGET_SCHEDULER_READY_TIMEOUT_MS;
  while (true) {
    try {
      await deps.client.scheduler(request);
      return;
    } catch (error) {
      if (!isTargetSchedulerNotReady(error)) throw error;
      const message = errorText(error);
      if (clock() >= deadline) {
        throw new TargetSchedulerNotReadyError(
          `target gateway ${request.gatewayId} scheduler did not become ready within ${RELEASED_TARGET_SCHEDULER_READY_TIMEOUT_MS}ms: ${message}`,
        );
      }
      deps.log(`[user-migration-v2] ⏳ target gateway ${request.gatewayId} scheduler not ready for ${request.phase}; retrying: ${message}`);
      await wait(TARGET_SCHEDULER_READY_POLL_MS);
    }
  }
}

export type ScheduleRestoreRecord = Pick<ScheduleTransferDoc, "restoredTo" | "restoredAt"> &
  Required<Pick<ScheduleTransferDoc, "restoreAttemptedTo" | "restoreAttemptedAt" | "restoreFailures">>;

export interface ScheduleRestoreFailure {
  name: string;
  agentId: string | null;
  sourceJobId: string | null;
  error: string;
  transient: boolean;
}

interface ScheduleTransferScope {
  migrationId: string;
  slug: string;
}

interface ScheduleTransferState {
  doc?: ScheduleTransferDoc;
}

export interface ScheduleRestoreDeps {
  client: MigrationClient;
  log: (msg: string) => void;
  now?: () => number;
  readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
  recordScheduleRestore: (migrationId: string, restore: ScheduleRestoreRecord) => Promise<void>;
}

function scheduleName(record: ScheduleRecord): string {
  return typeof record.job.name === "string" ? record.job.name : record.sourceJobId;
}

function attributeRestoreFailures(records: readonly ScheduleRecord[], failed: ScheduleRestoreResult["failed"]): ScheduleRestoreFailure[] {
  return failed.map(({ name, agentId, sourceJobId, error, retryable }) => {
    const record = records.find((candidate) => candidate.agentId === agentId && candidate.sourceJobId === sourceJobId);
    return { name, agentId: record?.agentId ?? null, sourceJobId: record?.sourceJobId ?? null, error, transient: retryable };
  });
}

function storedRestoreFailure({ name, agentId, sourceJobId, error }: ScheduleRestoreFailure): ScheduleRestoreFailureRecord {
  return { name, ...(agentId === null ? {} : { agentId }), ...(sourceJobId === null ? {} : { sourceJobId }), error };
}

function logRestoreFailures(deps: Pick<ScheduleRestoreDeps, "log">, input: ScheduleTransferScope & { gatewayId: string }, failures: readonly ScheduleRestoreFailure[]): void {
  for (const failure of failures) {
    deps.log(
      `[user-migration-v2] ⚠ schedule "${failure.name}" of ${failure.agentId ?? "an unknown agent"} was not restored on ${input.gatewayId} ` +
      `migrationId=${input.migrationId} slug=${input.slug}: ${failure.error}`,
    );
  }
}

export function scheduleRestoreRecord(
  gatewayId: string,
  at: number,
  failures: readonly ScheduleRestoreFailureRecord[],
  custodyReleased: boolean,
): ScheduleRestoreRecord {
  return {
    restoreAttemptedTo: gatewayId,
    restoreAttemptedAt: at,
    restoreFailures: [...failures],
    ...(failures.length === 0 && custodyReleased ? { restoredTo: gatewayId, restoredAt: at } : {}),
  };
}

export function awaitsOnlyCustodyRelease(doc: ScheduleTransferDoc): boolean {
  return doc.restoredTo === undefined && doc.restoreAttemptedTo !== undefined && (doc.restoreFailures ?? []).length === 0;
}

export async function restoreScheduleTransfer(
  deps: ScheduleRestoreDeps,
  input: ScheduleTransferScope & { gatewayId: string; doc?: ScheduleTransferDoc; custodyReleased?: boolean },
): Promise<ScheduleRestoreFailure[]> {
  const { migrationId, slug, gatewayId } = input;
  const doc = input.doc ?? await deps.readScheduleTransfer(migrationId);
  if (!doc) {
    deps.log(`[user-migration-v2] ⚠ no schedule transfer record migrationId=${migrationId} slug=${slug} to restore on ${gatewayId}`);
    return [];
  }
  if (doc.restoredTo !== undefined) return [];
  const custodyReleased = input.custodyReleased !== false;
  const now = deps.now ?? Date.now;
  const record = async (restore: ScheduleRestoreRecord) => {
    try {
      await deps.recordScheduleRestore(migrationId, restore);
    } catch (error) {
      deps.log(`[user-migration-v2] ⚠ could not record the schedule restore on ${gatewayId} migrationId=${migrationId} slug=${slug}: ${errorText(error)}`);
    }
  };
  const held = () => deps.log(
    `[user-migration-v2] schedule transfer migrationId=${migrationId} slug=${slug} stays unrestored until the scheduler custody on ${gatewayId} is released`,
  );
  if (awaitsOnlyCustodyRelease(doc)) {
    if (custodyReleased) await record(scheduleRestoreRecord(gatewayId, now(), [], true));
    else held();
    return [];
  }
  let failures: ScheduleRestoreFailure[];
  try {
    const result = await deps.client.schedules({ migrationId, slug, gatewayId, op: "restore", records: doc.records });
    deps.log(
      `[user-migration-v2] schedules restored on ${gatewayId} migrationId=${migrationId} slug=${slug}: ` +
      `${result.created} created, ${result.existing} existing, ${result.failed.length} failed`,
    );
    failures = attributeRestoreFailures(doc.records, result.failed);
  } catch (error) {
    deps.log(`[user-migration-v2] ⚠ schedule restore on ${gatewayId} failed migrationId=${migrationId} slug=${slug}: ${errorText(error)}`);
    const cause = { error: errorText(error), transient: !isPermanentSchedulerRefusal(error) };
    failures = doc.records.length > 0
      ? doc.records.map((record) => ({ name: scheduleName(record), agentId: record.agentId, sourceJobId: record.sourceJobId, ...cause }))
      : [{ name: `schedule transfer ${migrationId}`, agentId: null, sourceJobId: null, ...cause }];
  }
  logRestoreFailures(deps, input, failures);
  if (failures.length === 0 && !custodyReleased) held();
  await record(scheduleRestoreRecord(gatewayId, now(), failures.map(storedRestoreFailure), custodyReleased));
  return failures;
}

export interface UserMigrationV2CutoverFence {
  operationId: string;
  migrationId: string;
  sourceGatewayId: string;
  sourceEpoch: number;
  sourceRelease: number;
  sourceAssignmentMode: "assigned" | "unassigned-live";
  sourceRootFence: UserMigrationV2GatewayRootFence;
  targetGatewayId: string;
  targetRelease: number;
  targetRootFence: UserMigrationV2GatewayRootFence;
}

export type UserMigrationV2ExecutionState = UserMigrationV2State & {
  cleanWorkspaceAnchorCommit?: string;
  cleanWorkspaceAnchorProjectCommits?: Record<string, string>;
};

function canonicalJsonValue(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonicalJsonValue);
  if (!value || typeof value !== "object") return value;
  return Object.fromEntries(
    Object.entries(value as Record<string, unknown>)
      .sort(([left], [right]) => left.localeCompare(right))
      .map(([key, entry]) => [key, canonicalJsonValue(entry)]),
  );
}

function mutableConfigHash(config: GatewayMutableConfig): string {
  const canonical = canonicalJsonValue({
    configSchemaVersion: config.configSchemaVersion,
    profile: config.profile,
    gatewayClass: config.gatewayClass,
    imageProfile: config.imageProfile,
    sizingTier: config.sizingTier,
    gcpProject: config.gcpProject,
    gatewayContainerSecurityContext: config.gatewayContainerSecurityContext,
    serviceAccountName: config.serviceAccountName,
    serviceAccount: config.serviceAccount,
    builderAccess: config.builderAccess,
    ownerUid: config.ownerUid,
    builderSlug: config.builderSlug,
    modelBrokerLimits: config.modelBrokerLimits,
  });
  return createHash("sha256").update(JSON.stringify(canonical)).digest("hex");
}

export function userMigrationV2GatewayRootFence(
  value: unknown,
  gatewayId: string,
): UserMigrationV2GatewayRootFence | null {
  const root = projectGatewayDesiredRootForGateway(value, gatewayId);
  if (root === null) return null;
  const valid = [
    root.desiredStatus === "running",
    root.retireAfter == null,
    (root as { retirementClaim?: unknown }).retirementClaim == null,
    typeof root.liveRelease === "number",
    root.desiredRelease === root.liveRelease,
    typeof root.updatedAt === "number" && Number.isFinite(root.updatedAt),
    root.gatewayClass === "isolated",
    typeof root.ownerUid === "string" && root.ownerUid.length > 0,
    typeof root.builderSlug === "string" && root.builderSlug.length > 0,
  ].every(Boolean);
  if (!valid) return null;
  const fenced = root as typeof root & {
    updatedAt: number;
    liveRelease: number;
    gatewayClass: "isolated";
    ownerUid: string;
    builderSlug: string;
  };
  return {
    gatewayId,
    updatedAt: fenced.updatedAt,
    latestRelease: fenced.latestRelease,
    desiredRelease: fenced.desiredRelease,
    liveRelease: fenced.liveRelease,
    gatewayClass: fenced.gatewayClass,
    ownerUid: fenced.ownerUid,
    builderSlug: fenced.builderSlug,
    configHash: mutableConfigHash(fenced),
  };
}

export function userMigrationV2GatewayRootFenceEqual(
  left: UserMigrationV2GatewayRootFence | null | undefined,
  right: UserMigrationV2GatewayRootFence | null | undefined,
): boolean {
  return !!left && !!right &&
    left.gatewayId === right.gatewayId &&
    left.updatedAt === right.updatedAt &&
    left.latestRelease === right.latestRelease &&
    left.desiredRelease === right.desiredRelease &&
    left.liveRelease === right.liveRelease &&
    left.gatewayClass === right.gatewayClass &&
    left.ownerUid === right.ownerUid &&
    left.builderSlug === right.builderSlug &&
    left.configHash === right.configHash;
}

export function userMigrationV2GatewayRootFenceMatches(
  value: unknown,
  fence: UserMigrationV2GatewayRootFence,
): boolean {
  const current = userMigrationV2GatewayRootFence(value, fence.gatewayId);
  return current !== null && userMigrationV2GatewayRootFenceEqual(current, fence);
}

export interface UserMigrationV2Deps {
  client: MigrationClient;
  setSourceAssignmentState: (state: "serving" | "quiescing") => Promise<void>;
  commitCutover: (fence: UserMigrationV2CutoverFence) => Promise<void>;
  now: () => number;
  log: (message: string) => void;
  wait?: (delayMs: number) => Promise<void>;
  setMigrationPhase?: (phase: WorkspaceMigrationPhase) => Promise<void>;
  readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
  saveScheduleTransfer: (transfer: ScheduleTransferDoc) => Promise<void>;
}

export async function advanceUserMigrationV2(
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2ExecutionState> {
  return ADVANCE_HANDLERS[state.phase](state, deps);
}

type AdvanceHandler = (
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
) => Promise<UserMigrationV2ExecutionState>;

async function transferFinalWithAnchorFallback(
  client: MigrationClient,
  request: Parameters<MigrationClient["transferState"]>[0],
  log: (message: string) => void,
): Promise<TransferImportResponse> {
  if (!request.anchorOnly || !request.workspaceAnchorCommit) {
    return client.transferState(request);
  }
  try {
    return await client.transferState(request);
  } catch (error) {
    if (!isAnchorMismatchFallbackError(error)) throw error;
    log(`[user-migration-v2] anchor-only final transfer fell back to full delta migrationId=${request.migrationId} slug=${request.slug}: ${errorText(error)}`);
    const {
      anchorOnly: _anchorOnly,
      workspaceAnchorCommit: _commit,
      workspaceAnchorProjectCommits: _projectCommits,
      ...fullDelta
    } = request;
    return client.transferState(fullDelta);
  }
}

async function transferKeysAllowEmpty(
  client: MigrationClient,
  request: Omit<Parameters<MigrationClient["transferState"]>[0], "mode">,
  log: (message: string) => void,
): Promise<void> {
  try {
    await client.transferState({ ...request, mode: "keys" });
  } catch (error) {
    if (!isNoExportPathsError(error)) throw error;
    log(
      `[user-migration-v2] keys-sync-state skipped: source ${request.fromGatewayId} has no SSH key export paths migrationId=${request.migrationId} slug=${request.slug}`,
    );
  }
}

async function advancePreparation(
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2ExecutionState> {
  switch (state.phase) {
    case "initialized":
      await deps.setMigrationPhase?.("preparing");
      await transferKeysAllowEmpty(deps.client, {
        migrationId: state.migrationId,
        fromGatewayId: state.sourceGatewayId,
        fromTransportId: state.sourceGatewayId,
        toGatewayId: state.targetGatewayId,
        toTransportId: state.targetGatewayId,
        slug: state.slug,
        includeActivationManifest: false,
      }, deps.log);
      return { ...state, phase: "keysSynced" };
    case "keysSynced":
      await deps.client.transferState({
        migrationId: state.migrationId,
        fromGatewayId: state.sourceGatewayId,
        fromTransportId: state.sourceGatewayId,
        toGatewayId: state.targetGatewayId,
        toTransportId: state.targetGatewayId,
        slug: state.slug,
        mode: "pre",
        includeActivationManifest: true,
      });
      return { ...state, phase: "preSynced" };
    default:
      throw new Error(`user migration V2 preparation cannot advance ${state.phase}`);
  }
}

function buildAnchorFlushRequest(anchor: { commit: string; projectCommits: Record<string, string> } | null | undefined) {
  if (!anchor) return {};
  return {
    anchorOnly: true as const,
    expectedWorkspaceCommit: anchor.commit,
    ...(Object.keys(anchor.projectCommits).length > 0 ? { expectedProjectCommits: anchor.projectCommits } : {}),
  };
}

function confirmFlushedAnchor(
  anchor: { commit: string; projectCommits: Record<string, string> } | null | undefined,
  flush: { anchorOnly?: boolean; workspaceAnchorCommit?: string; workspaceAnchorProjectCommits?: Record<string, string> },
): { commit: string; projectCommits: Record<string, string> } | undefined {
  if (!anchor || flush.anchorOnly !== true || flush.workspaceAnchorCommit !== anchor.commit) return undefined;
  const flushedProjects = validProjectCommits(flush.workspaceAnchorProjectCommits);
  if (flushedProjects === undefined || !sameProjectCommits(flushedProjects, anchor.projectCommits)) return undefined;
  return anchor;
}

async function advanceSourceQuiescence(
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2ExecutionState> {
  await deps.setMigrationPhase?.("waiting");
  let fenced = false;
  let quiesced;
  try {
    await deps.client.quiesce({ migrationId: state.migrationId, gatewayId: state.sourceGatewayId, transportId: state.sourceGatewayId, slug: state.slug, timeoutMs: 30_000, stopMattermost: false });
    await deps.setMigrationPhase?.("transferring");
    await deps.setSourceAssignmentState("quiescing");
    fenced = true;
    quiesced = await deps.client.quiesce({ migrationId: state.migrationId, gatewayId: state.sourceGatewayId, transportId: state.sourceGatewayId, slug: state.slug, schedulerHandoff: true, timeoutMs: 30_000 });
  } catch (error) {
    if (error instanceof MigrationDrainPendingError) {
      if (fenced) await deps.client.scheduler({ migrationId: state.migrationId, slug: state.slug, gatewayId: state.sourceGatewayId, phase: "resume" });
      await deps.client.resume({ migrationId: state.migrationId, gatewayId: state.sourceGatewayId, slug: state.slug });
      if (fenced) await deps.setSourceAssignmentState("serving");
      await deps.setMigrationPhase?.("waiting");
    }
    throw error;
  }
  const anchor = verifiedCleanWorkspaceAnchorDetails(quiesced.cleanWorkspaceAnchor);
  const flush = await deps.client.flushGateway({
    migrationId: state.migrationId,
    gatewayId: state.sourceGatewayId,
    transportId: state.sourceGatewayId,
    slug: state.slug,
    reason: "migration-final",
    ...buildAnchorFlushRequest(anchor),
  });
  const confirmedAnchor = confirmFlushedAnchor(anchor, flush);
  return {
    ...state,
    phase: "sourceQuiesced",
    sourceSystemConfigCommit: acceptedSystemConfigCommit(flush.systemConfigCommit),
    ...(confirmedAnchor
      ? {
        cleanWorkspaceAnchorCommit: confirmedAnchor.commit,
        ...(Object.keys(confirmedAnchor.projectCommits).length > 0
          ? { cleanWorkspaceAnchorProjectCommits: confirmedAnchor.projectCommits }
          : {}),
      }
      : {}),
  };
}

async function advanceForward(
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2ExecutionState> {
  switch (state.phase) {
    case "preSynced":
      return advanceSourceQuiescence(state, deps);
    case "sourceQuiesced": {
      await readOrPublishSchedulerExport(state, deps);
      const expectedSystemConfigCommit = acceptedSystemConfigCommit(
        state.sourceSystemConfigCommit,
      );
      await transferFinalWithAnchorFallback(deps.client, {
        migrationId: state.migrationId,
        fromGatewayId: state.sourceGatewayId,
        toGatewayId: state.targetGatewayId,
        fromTransportId: state.sourceGatewayId,
        toTransportId: state.targetGatewayId,
        slug: state.slug,
        mode: "final",
        includeActivationManifest: true,
        ...(state.cleanWorkspaceAnchorCommit
          ? {
            anchorOnly: true,
            workspaceAnchorCommit: state.cleanWorkspaceAnchorCommit,
            ...(state.cleanWorkspaceAnchorProjectCommits
              ? { workspaceAnchorProjectCommits: state.cleanWorkspaceAnchorProjectCommits }
              : {}),
          }
          : {}),
      }, deps.log);
      await deps.setMigrationPhase?.("activating");
      await deps.client.flushGateway({
        migrationId: state.migrationId,
        gatewayId: state.targetGatewayId,
        transportId: state.targetGatewayId,
        slug: state.slug,
        reason: "migration-converge",
        expectedSystemConfigCommit,
      });
      return { ...state, phase: "finalSynced" };
    }
    case "finalSynced":
      await deps.setMigrationPhase?.("connecting");
      await deps.client.verifyTarget({
        migrationId: state.migrationId,
        gatewayId: state.targetGatewayId,
        transportId: state.targetGatewayId,
        slug: state.slug,
      });
      return { ...state, phase: "targetVerified" };
    case "targetVerified":
      await deps.commitCutover({
        operationId: state.operationId,
        migrationId: state.migrationId,
        sourceGatewayId: state.sourceGatewayId,
        sourceEpoch: state.sourceEpoch,
        sourceRelease: state.sourceRelease,
        sourceAssignmentMode: state.sourceAssignmentMode,
        sourceRootFence: state.sourceRootFence,
        targetGatewayId: state.targetGatewayId,
        targetRelease: state.targetRelease,
        targetRootFence: state.targetRootFence,
      });
      return { ...state, phase: "cutover", cutoverAt: deps.now() };
    case "cutover":
      if (state.schedulerStagedAt === undefined) return stageSchedulesOnReleasedTarget(state, deps);
      await deps.client.scheduler({ migrationId: state.migrationId, slug: state.slug, gatewayId: state.sourceGatewayId, phase: "retire" });
      await deps.client.scheduler({ migrationId: state.migrationId, slug: state.slug, gatewayId: state.targetGatewayId, phase: "activate" });
      await deps.client.unmount({
        migrationId: state.migrationId,
        gatewayId: state.sourceGatewayId,
        transportId: state.sourceGatewayId,
        slug: state.slug,
      });
      return { ...state, phase: "sourceRetired", sourceRetiredAt: deps.now() };
    case "sourceRetired":
      return { ...state, phase: "complete", completedAt: deps.now() };
    default:
      throw new Error(`user migration V2 forward path cannot advance ${state.phase}`);
  }
}

async function readOrPublishSchedulerExport(
  state: UserMigrationV2State,
  deps: UserMigrationV2Deps,
): Promise<NonNullable<ScheduleTransferDoc["nativeExport"]>> {
  const { migrationId, slug, sourceGatewayId, targetGatewayId } = state;
  const transfer = await deps.readScheduleTransfer(migrationId);
  if (transfer) {
    if (transfer.slug !== slug || transfer.sourceGatewayId !== sourceGatewayId || transfer.targetGatewayId !== targetGatewayId ||
        transfer.migrationId !== migrationId || !transfer.nativeExport) {
      throw new Error("user migration V2 scheduler export scope changed");
    }
    return transfer.nativeExport;
  }
  const result = await deps.client.scheduler({ migrationId, slug, gatewayId: sourceGatewayId, phase: "export" });
  if (!result.drained || !result.snapshot) throw new MigrationDrainPendingError("source scheduler export is pending");
  const nativeExport = { agentIds: result.agentIds, snapshot: result.snapshot };
  await deps.saveScheduleTransfer({
    migrationId, slug, sourceGatewayId, targetGatewayId, nativeExport,
    records: [], skipped: [], snapshotAt: deps.now(),
  });
  return nativeExport;
}

async function stageSchedulesOnReleasedTarget(
  state: UserMigrationV2State,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2State> {
  const request = { migrationId: state.migrationId, slug: state.slug };
  const exported = await readOrPublishSchedulerExport(state, deps);
  await callReleasedTargetScheduler(deps, {
    ...request, gatewayId: state.targetGatewayId, phase: "stage", agentIds: exported.agentIds, snapshot: exported.snapshot,
  });
  return { ...state, schedulerStagedAt: deps.now() };
}

async function advanceAbort(
  state: UserMigrationV2ExecutionState,
  deps: UserMigrationV2Deps,
): Promise<UserMigrationV2ExecutionState> {
  switch (state.phase) {
    case "abortIntent":
      await deps.setSourceAssignmentState("serving");
      await deps.client.scheduler({ migrationId: state.migrationId, slug: state.slug, gatewayId: state.sourceGatewayId, phase: "resume" });
      await deps.client.resume({ migrationId: state.migrationId, gatewayId: state.sourceGatewayId, slug: state.slug });
      await deps.client.unmount({
        migrationId: state.migrationId,
        gatewayId: state.targetGatewayId,
        transportId: state.targetGatewayId,
        slug: state.slug,
      });
      return { ...state, phase: "abortTargetUnmounted" };
    case "abortTargetUnmounted":
      return { ...state, phase: "aborted", abortedAt: deps.now() };
    default:
      throw new Error(`user migration V2 abort path cannot advance ${state.phase}`);
  }
}

async function terminalState(
  state: UserMigrationV2ExecutionState,
): Promise<UserMigrationV2ExecutionState> {
  return state;
}

const ADVANCE_HANDLERS: Record<UserMigrationV2Phase, AdvanceHandler> = {
  initialized: advancePreparation,
  keysSynced: advancePreparation,
  preSynced: advanceForward,
  sourceQuiesced: advanceForward,
  finalSynced: advanceForward,
  targetVerified: advanceForward,
  cutover: advanceForward,
  sourceRetired: advanceForward,
  abortIntent: advanceAbort,
  abortTargetUnmounted: advanceAbort,
  complete: terminalState,
  aborted: terminalState,
};

const POST_INTENT_PHASES: ReadonlySet<UserMigrationV2Phase> = new Set([
  "cutover",
  "sourceRetired",
  "complete",
]);

export function isUserMigrationV2ForwardOnly(state: UserMigrationV2State): boolean {
  return ["sourceQuiesced", "finalSynced", "targetVerified"].includes(state.phase) || POST_INTENT_PHASES.has(state.phase);
}

export function isUserMigrationV2PostIntent(state: UserMigrationV2State): boolean {
  return POST_INTENT_PHASES.has(state.phase);
}

const NEXT_PHASES: Readonly<Partial<Record<UserMigrationV2Phase, readonly UserMigrationV2Phase[]>>> = {
  initialized: ["keysSynced", "aborted"],
  keysSynced: ["preSynced"],
  preSynced: ["sourceQuiesced"],
  sourceQuiesced: ["finalSynced"],
  finalSynced: ["targetVerified"],
  targetVerified: ["cutover"],
  cutover: ["sourceRetired"],
  sourceRetired: ["complete"],
  abortIntent: ["abortTargetUnmounted"],
  abortTargetUnmounted: ["aborted"],
};

export function isUserMigrationV2Transition(
  from: UserMigrationV2Phase,
  to: UserMigrationV2Phase,
): boolean {
  if (from === to) return true;
  if (NEXT_PHASES[from]?.includes(to)) return true;
  return to === "abortIntent" &&
    from !== "initialized" &&
    !["sourceQuiesced", "finalSynced", "targetVerified"].includes(from) &&
    !POST_INTENT_PHASES.has(from) &&
    !isAbortPhaseName(from);
}

function isAbortPhaseName(phase: UserMigrationV2Phase): boolean {
  return phase === "abortIntent" ||
    phase === "abortTargetUnmounted" ||
    phase === "aborted";
}

export function beginUserMigrationV2Abort(
  state: UserMigrationV2State,
  reason: string,
  now: number,
): UserMigrationV2State {
  if (isUserMigrationV2ForwardOnly(state)) {
    throw new Error(
      `user migration V2 phase ${state.phase} crossed the final transfer boundary and must roll forward`,
    );
  }
  if (state.phase === "initialized") {
    throw new Error("user migration V2 has no durable target footprint to abort");
  }
  if (isAbortPhaseName(state.phase)) {
    return state;
  }
  return {
    ...state,
    phase: "abortIntent",
    abortFromPhase: state.phase,
    abortReason: reason,
    abortIntentAt: now,
  };
}

export type UserMigrationV2ErrorClass = "retry" | "terminal";

interface UserMigrationErrorRecord {
  status?: unknown;
  code?: unknown;
  name?: unknown;
  retryable?: unknown;
  message?: unknown;
}

const RETRYABLE_ERROR_NAMES = new Set<unknown>(["AbortError", "TimeoutError"]);
const RETRYABLE_ERROR_CODES = new Set<unknown>([
  4,
  8,
  10,
  14,
  "ECONNRESET",
  "ECONNREFUSED",
  "ETIMEDOUT",
  "EAI_AGAIN",
  "UND_ERR_SOCKET",
]);

function userMigrationErrorRecord(error: unknown): UserMigrationErrorRecord {
  if (!error || typeof error !== "object") return {};
  return error as UserMigrationErrorRecord;
}

function statusErrorClass(status: unknown): UserMigrationV2ErrorClass | null {
  if (typeof status !== "number") return null;
  return status === 408 || status === 429 || status >= 500 ? "retry" : "terminal";
}

function errorMessageIsRetryable(error: unknown, record: UserMigrationErrorRecord): boolean {
  const message = error instanceof Error ? error.message : String(record.message ?? error);
  return /response lost|fetch failed|terminated|premature close|unexpected end|truncated|network|socket|ECONN|timed? out|timeout|unavailable|temporar|stale|restarted/i.test(message);
}

export function classifyUserMigrationV2Error(
  error: unknown,
): UserMigrationV2ErrorClass {
  if (isDefinitiveConfigRpcRejection(error)) return "terminal";
  if (error instanceof MigrationTransportError) return "retry";
  const record = userMigrationErrorRecord(error);
  if (record.retryable === true) return "retry";
  if (RETRYABLE_ERROR_NAMES.has(record.name)) return "retry";
  if (RETRYABLE_ERROR_CODES.has(record.code)) return "retry";
  const statusClass = statusErrorClass(record.status);
  if (statusClass) return statusClass;
  return errorMessageIsRetryable(error, record) ? "retry" : "terminal";
}

export interface ReportedStep {
  name: string;
  status: "running" | "done" | "failed" | "skipped";
  error?: string;
}

export interface CutoverCommit {
  uid: string;
  slug: string;
  toGatewayId: string;
  fromGatewayId: string;
  flipMirror: boolean;
  builderHandoff?: { operationId: string; acknowledgment: BuilderHandoffAcknowledgment };
}

export interface UserMigrationV2RunDeps {
  client: MigrationClient;
  commitCutover: (commit: CutoverCommit) => Promise<void>;
  readCurrentGateway?: () => Promise<string | null>;
  prepareRollbackTarget?: (gatewayId: string, slug: string) => Promise<void>;
  prepareRollbackSource?: (gatewayId: string, slug: string) => Promise<void>;
  setAssignmentState?: (input: {
    gatewayId: string;
    uid: string;
    state: "serving" | "quiescing" | "migrating";
  }) => Promise<void>;
  readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
  saveScheduleTransfer: (doc: ScheduleTransferDoc) => Promise<void>;
  recordScheduleRestore: (migrationId: string, restore: ScheduleRestoreRecord) => Promise<void>;
  finishSchedulerHandoff?: () => Promise<void>;
  log: (msg: string) => void;
  reportStep?: (step: ReportedStep) => Promise<void> | void;
  setMigrationPhase?: (phase: WorkspaceMigrationPhase) => Promise<void>;
  persistForwardRecovery?: (state: { sourceSystemConfigCommit?: string }) => Promise<void>;
  now?: () => number;
  wait?: (delayMs: number) => Promise<void>;
}

export interface UserMigrationV2RunInput {
  resumeForwardRecovery?: { sourceSystemConfigCommit?: string };
  operationId?: string;
  migrationId: string;
  uid: string;
  slug: string;
  fromGatewayId: string;
  toGatewayId: string;
  crossGateway?: boolean;
  gateAssignment?: boolean;
  projectCheckoutScope?: FleetBrokerProjectCheckoutScope;
  includeActivationManifest?: boolean;
  preserveSource?: true;
  verifyPreparedTarget?: true;
  convergeTargetSystemConfig?: "source-commit";
  builderHandoff?: { sourceEpoch: number; claimStartedAt: number };
  userAgentStoreShardId?: string | null;
  sourceAgentStoreShardId?: string | null;
  targetAgentStoreShardId?: string | null;
}

export interface UserMigrationV2RunResult {
  waitingForUserIdle?: boolean;
  success: boolean;
  finalPhase: UserMigrationV2Phase;
  errorAt?: { phase: UserMigrationV2Phase; error: string };
  rolledBack: boolean;
}

type StepTimings = Readonly<Record<string, number>>;

interface SystemConfigConvergence {
  convergeTarget?: "source-commit";
  sourceCommit?: string;
}

interface UnifiedExecution {
  input: UserMigrationV2RunInput;
  deps: UserMigrationV2RunDeps;
  crossGateway: boolean;
  quiescingMarked: boolean;
  quiesceStarted: boolean;
  preDrainStarted: boolean;
  schedules: ScheduleTransferState;
  systemConfig: SystemConfigConvergence;
  builderHandoff?: NonNullable<CutoverCommit["builderHandoff"]>;
  cleanWorkspaceAnchorCommit?: string;
  cleanWorkspaceAnchorProjectCommits?: Record<string, string>;
  phase: UserMigrationV2Phase;
  sourceFlushed: boolean;
  forwardOnly: boolean;
}

const WAIT_FOR_ACTIVE_WORK = "wait-for-active-work";
const QUIESCE_SOURCE = "quiesce-source";
const FLUSH_SOURCE = "flush-source";
const RETURN_SOURCE_STORES = "rollback:return-source-stores";

async function reportUnifiedStep(deps: UserMigrationV2RunDeps, step: ReportedStep): Promise<void> {
  if (!deps.reportStep) return;
  try {
    await deps.reportStep(step);
  } catch (err) {
    deps.log(`[user-migration-v2] ⚠ reportStep threw — ignoring: ${errorText(err)}`);
  }
}

async function takeScheduleSnapshot(
  deps: UserMigrationV2RunDeps,
  scope: ScheduleTransferScope & { sourceGatewayId: string; targetGatewayId: string },
): Promise<ScheduleTransferDoc> {
  const { migrationId, slug, sourceGatewayId } = scope;
  const snapshot = await deps.client.schedules({ migrationId, slug, gatewayId: sourceGatewayId, op: "snapshot" });
  const skipped = snapshot.skipped.map((skip) => ` ${skip.name} (${skip.reason})`).join(",");
  deps.log(
    `[user-migration-v2] schedules snapshotted on ${sourceGatewayId} migrationId=${migrationId} slug=${slug}: ` +
    `${snapshot.records.length} captured, ${snapshot.skipped.length} skipped${skipped}`,
  );
  return {
    migrationId, slug, sourceGatewayId, targetGatewayId: scope.targetGatewayId,
    records: snapshot.records, skipped: snapshot.skipped, snapshotAt: (deps.now ?? Date.now)(),
  };
}

async function removeSnapshottedSchedules(
  deps: UserMigrationV2RunDeps,
  scope: ScheduleTransferScope & { sourceGatewayId: string },
  records: readonly ScheduleRecord[],
): Promise<void> {
  const { migrationId, slug, sourceGatewayId } = scope;
  if (records.length === 0) return;
  try {
    const result = await deps.client.schedules({ migrationId, slug, gatewayId: sourceGatewayId, op: "remove", jobIds: records.map((record) => record.sourceJobId) });
    if (result.failed.length > 0) {
      deps.log(
        `[user-migration-v2] ⚠ source ${sourceGatewayId} kept ${result.failed.length} of ${records.length} snapshotted schedule(s) ` +
        `migrationId=${migrationId} slug=${slug}; they stay disabled there until the source is unmounted`,
      );
    }
  } catch (error) {
    deps.log(`[user-migration-v2] ⚠ could not remove ${records.length} snapshotted schedule(s) from ${sourceGatewayId} migrationId=${migrationId} slug=${slug}: ${errorText(error)}; they stay disabled there`);
  }
}

async function snapshotSchedules(
  deps: UserMigrationV2RunDeps,
  scope: ScheduleTransferScope & { sourceGatewayId: string; targetGatewayId: string },
  state: ScheduleTransferState,
): Promise<void> {
  const { migrationId, slug, sourceGatewayId } = scope;
  let pending: ScheduleTransferDoc | null;
  let doc: ScheduleTransferDoc;
  try {
    pending = await deps.readScheduleTransfer(migrationId);
    doc = pending && pending.restoredTo === undefined ? pending : await takeScheduleSnapshot(deps, scope);
  } catch (error) {
    throw new Error(`Schedule snapshot failed on ${sourceGatewayId}; source retained: ${errorText(error)}`, { cause: error });
  }
  state.doc = doc;
  if (doc === pending) {
    deps.log(`[user-migration-v2] carrying ${doc.records.length} schedule(s) an earlier attempt snapshotted migrationId=${migrationId} slug=${slug}`);
  } else {
    try {
      await deps.saveScheduleTransfer(doc);
    } catch (error) {
      throw new Error(`Could not persist schedules for ${slug}; source retained: ${errorText(error)}`, { cause: error });
    }
  }
  await removeSnapshottedSchedules(deps, { migrationId, slug, sourceGatewayId }, doc.records);
}

async function convergeTargetSystemConfig(input: {
  deps: UserMigrationV2RunDeps;
  migrationId: string;
  slug: string;
  targetGatewayId: string;
  systemConfig: SystemConfigConvergence;
}): Promise<void> {
  const { deps } = input;
  const expectedSystemConfigCommit = input.systemConfig.sourceCommit;
  if (!expectedSystemConfigCommit) {
    throw new Error(`source has no accepted system config commit to converge ${input.slug} on`);
  }
  const converge = await deps.client.flushGateway({
    migrationId: input.migrationId,
    gatewayId: input.targetGatewayId,
    slug: input.slug,
    reason: "migration-converge",
    expectedSystemConfigCommit,
  });
  if (!converge.ok) {
    throw new Error(`target ${input.targetGatewayId} did not converge system config for ${input.slug}`);
  }
}

function formatTimings(timings: StepTimings | undefined): string {
  if (!timings) return "";
  return Object.entries(timings).map(([key, value]) => ` ${key}=${value}`).join("");
}

async function awaitActiveWorkDrained(execution: UnifiedExecution): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  await reportUnifiedStep(deps, { name: WAIT_FOR_ACTIVE_WORK, status: "running" });
  try {
    await deps.setMigrationPhase?.("waiting");
    execution.preDrainStarted = true;
    await deps.client.quiesce({
      migrationId: input.migrationId,
      gatewayId: input.fromGatewayId,
      slug: input.slug,
      timeoutMs: 30_000,
      stopMattermost: false,
    });
  } catch (error) {
    return handleUnifiedFailure(execution, WAIT_FOR_ACTIVE_WORK, execution.phase, error);
  }
  await reportUnifiedStep(deps, { name: WAIT_FOR_ACTIVE_WORK, status: "done" });
  return null;
}

async function markSourceQuiescing(execution: UnifiedExecution): Promise<void> {
  if (execution.input.gateAssignment !== true) return;
  const { input, deps } = execution;
  if (!deps.setAssignmentState) {
    throw new Error("assignment-gated migration requires deps.setAssignmentState");
  }
  await deps.setMigrationPhase?.("transferring");
  await deps.setAssignmentState({
    gatewayId: input.fromGatewayId,
    uid: input.uid,
    state: "quiescing",
  });
  execution.quiescingMarked = true;
}

async function runUnifiedStep(
  execution: UnifiedExecution,
  name: string,
  nextPhase: UserMigrationV2Phase,
  work: () => Promise<StepTimings | void>,
): Promise<UserMigrationV2RunResult | null> {
  const phaseAtStart = execution.phase;
  await reportUnifiedStep(execution.deps, { name, status: "running" });
  try {
    const timings = await work() ?? undefined;
    await reportUnifiedStep(execution.deps, { name, status: "done" });
    withLogContext({ phase: name, status: "done", ...timings }, () => execution.deps.log(
      `[user-migration-v2] ${name} ok migrationId=${execution.input.migrationId} slug=${execution.input.slug} (phase ${phaseAtStart} → ${nextPhase})${formatTimings(timings)}`,
    ));
    execution.phase = nextPhase;
    return null;
  } catch (error) {
    return handleUnifiedFailure(execution, name, phaseAtStart, error);
  }
}

async function resyncForwardRecoveryKeys(execution: UnifiedExecution): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  if (input.resumeForwardRecovery === undefined) return null;
  return runUnifiedStep(execution, "keys-sync-state", execution.phase, async () => {
    const clock = deps.now ?? Date.now;
    const startedAt = clock();
    await transferKeysAllowEmpty(deps.client, {
      migrationId: input.migrationId,
      fromGatewayId: input.fromGatewayId,
      toGatewayId: input.toGatewayId,
      slug: input.slug,
      includeActivationManifest: false,
      projectCheckoutScope: input.projectCheckoutScope,
    }, deps.log);
    return { transferAndImportMs: clock() - startedAt };
  });
}

async function runUnifiedPreSyncedPhase(execution: UnifiedExecution): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  if (!execution.quiesceStarted) {
    const deferred = await awaitActiveWorkDrained(execution);
    if (deferred) return deferred;
    const quiesceFailed = await runUnifiedStep(execution, QUIESCE_SOURCE, "preSynced", async () => {
      await markSourceQuiescing(execution);
      execution.quiesceStarted = true;
      const quiesced = await deps.client.quiesce({
        migrationId: input.migrationId,
        gatewayId: input.fromGatewayId,
        slug: input.slug,
      });
      const anchor = verifiedCleanWorkspaceAnchorDetails(quiesced.cleanWorkspaceAnchor);
      execution.cleanWorkspaceAnchorCommit = anchor?.commit;
      execution.cleanWorkspaceAnchorProjectCommits = anchor && Object.keys(anchor.projectCommits).length > 0
        ? anchor.projectCommits
        : undefined;
      if (execution.crossGateway) {
        await snapshotSchedules(deps, {
          migrationId: input.migrationId,
          slug: input.slug,
          sourceGatewayId: input.fromGatewayId,
          targetGatewayId: input.toGatewayId,
        }, execution.schedules);
      }
    });
    if (quiesceFailed) return quiesceFailed;
  }
  return runUnifiedStep(execution, FLUSH_SOURCE, "sourceQuiesced", async () => {
    const anchor = execution.cleanWorkspaceAnchorCommit
      ? { commit: execution.cleanWorkspaceAnchorCommit, projectCommits: execution.cleanWorkspaceAnchorProjectCommits ?? {} }
      : undefined;
    const flush = await deps.client.flushGateway({
      migrationId: input.migrationId,
      gatewayId: input.fromGatewayId,
      slug: input.slug,
      reason: "migration-final",
      ...buildAnchorFlushRequest(anchor),
    });
    execution.systemConfig.sourceCommit = flush.systemConfigCommit;
    const confirmed = confirmFlushedAnchor(anchor, flush);
    execution.cleanWorkspaceAnchorCommit = confirmed?.commit;
    execution.cleanWorkspaceAnchorProjectCommits = confirmed && Object.keys(confirmed.projectCommits).length > 0
      ? confirmed.projectCommits
      : undefined;
    execution.sourceFlushed = true;
  });
}

function acceptedBuilderHandoff(
  input: UserMigrationV2RunInput,
  imported: TransferImportResponse,
): CutoverCommit["builderHandoff"] {
  if (!input.builderHandoff) return undefined;
  const { builderHandoff: acknowledgment } = imported;
  if (!input.operationId || !acknowledgment || ![
    imported.imported === true, !imported.verificationPending,
    acknowledgment.migrationId === input.migrationId, acknowledgment.uid === input.uid,
    acknowledgment.slug === input.slug, acknowledgment.gatewayId === input.toGatewayId,
    acknowledgment.sourceGatewayId === input.fromGatewayId,
    acknowledgment.sourceEpoch === input.builderHandoff.sourceEpoch,
    acknowledgment.claimStartedAt === input.builderHandoff.claimStartedAt,
    typeof acknowledgment.systemConfigCommit === "string" && SYSTEM_CONFIG_COMMIT.test(acknowledgment.systemConfigCommit),
  ].every(Boolean)) {
    throw new Error(`Builder ${input.toGatewayId} did not acknowledge the current handoff`);
  }
  return { operationId: input.operationId, acknowledgment };
}

async function runUnifiedSourceQuiescedPhase(
  execution: UnifiedExecution,
  clock: () => number,
): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  return runUnifiedStep(execution, "final-sync-state", "finalSynced", async () => {
    if (deps.persistForwardRecovery) {
      execution.forwardOnly = true;
      await deps.persistForwardRecovery({
        ...(execution.systemConfig.sourceCommit ? { sourceSystemConfigCommit: execution.systemConfig.sourceCommit } : {}),
      });
    }
    const startedAt = clock();
    const imported = await transferFinalWithAnchorFallback(deps.client, {
      migrationId: input.migrationId,
      fromGatewayId: input.fromGatewayId,
      toGatewayId: input.toGatewayId,
      slug: input.slug,
      mode: "final",
      includeActivationManifest: input.includeActivationManifest,
      ...(input.builderHandoff ? { acknowledgeBuilderHandoff: true as const } : {}),
      projectCheckoutScope: input.projectCheckoutScope,
      ...(input.preserveSource ? { preserveSource: true as const } : {}),
      ...(execution.cleanWorkspaceAnchorCommit
        ? {
          anchorOnly: true,
          workspaceAnchorCommit: execution.cleanWorkspaceAnchorCommit,
          ...(execution.cleanWorkspaceAnchorProjectCommits
            ? { workspaceAnchorProjectCommits: execution.cleanWorkspaceAnchorProjectCommits }
            : {}),
        }
        : {}),
    }, deps.log);
    const transferAndImportMs = clock() - startedAt;
    execution.builderHandoff = acceptedBuilderHandoff(input, imported);
    if (!input.preserveSource && execution.systemConfig.convergeTarget) {
      await deps.setMigrationPhase?.("activating");
      await convergeTargetSystemConfig({
        deps,
        migrationId: input.migrationId,
        slug: input.slug,
        targetGatewayId: input.toGatewayId,
        systemConfig: execution.systemConfig,
      });
    }
    return { transferAndImportMs };
  });
}

async function runUnifiedTargetVerifiedPhase(
  execution: UnifiedExecution,
  clock: () => number,
): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  return runUnifiedStep(execution, "cutover-firestore", "cutover", async () => {
    await deps.commitCutover({
      uid: input.uid,
      slug: input.slug,
      toGatewayId: input.toGatewayId,
      fromGatewayId: input.fromGatewayId,
      flipMirror: execution.crossGateway,
      ...(execution.builderHandoff ? { builderHandoff: execution.builderHandoff } : {}),
    });
    if (!input.preserveSource && !execution.builderHandoff) return;
    const startedAt = clock();
    await deps.client.resume({ migrationId: input.migrationId, gatewayId: input.toGatewayId, slug: input.slug, role: "target" });
    if (execution.systemConfig.convergeTarget) {
      await convergeTargetSystemConfig({
        deps,
        migrationId: input.migrationId,
        slug: input.slug,
        targetGatewayId: input.toGatewayId,
        systemConfig: execution.systemConfig,
      });
    }
    if (input.verifyPreparedTarget) {
      await deps.client.verifyTarget({ migrationId: input.migrationId, gatewayId: input.toGatewayId, slug: input.slug });
    }
    return { targetActivationMs: clock() - startedAt };
  });
}

async function runUnifiedCutoverPhase(execution: UnifiedExecution): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  await reportUnifiedStep(deps, { name: "unmount-source", status: "running" });
  if (execution.crossGateway) {
    try {
      if (deps.finishSchedulerHandoff) await deps.finishSchedulerHandoff();
      else await restoreScheduleTransfer(deps, { migrationId: input.migrationId, slug: input.slug, gatewayId: input.toGatewayId, doc: execution.schedules.doc });
    } catch (error) {
      const message = `migration cutover committed; destination recovery pending: status 503: ${errorText(error)}`;
      await reportUnifiedStep(deps, { name: "unmount-source", status: "failed", error: message });
      deps.log(`[user-migration-v2] ${message} migrationId=${input.migrationId} slug=${input.slug}`);
      return { success: false, finalPhase: execution.phase, rolledBack: false, errorAt: { phase: execution.phase, error: message } };
    }
  }
  try {
    await deps.client.unmount({ migrationId: input.migrationId, gatewayId: input.fromGatewayId, slug: input.slug });
    await reportUnifiedStep(deps, { name: "unmount-source", status: "done" });
  } catch (error) {
    const message = errorText(error);
    await reportUnifiedStep(deps, { name: "unmount-source", status: "skipped", error: message });
    deps.log(
      `[user-migration-v2] ⚠ unmount-source cleanup failed after durable cutover migrationId=${input.migrationId} slug=${input.slug}: ${message} — target remains serving`,
    );
  }
  execution.phase = "sourceRetired";
  return null;
}

async function runNextUnifiedPhase(execution: UnifiedExecution): Promise<UserMigrationV2RunResult | null> {
  const { input, deps } = execution;
  const clock = deps.now ?? Date.now;
  switch (execution.phase) {
    case "initialized":
      return runUnifiedStep(execution, "keys-sync-state", "keysSynced", async () => {
        await deps.setMigrationPhase?.("preparing");
        const startedAt = clock();
        await transferKeysAllowEmpty(deps.client, {
          migrationId: input.migrationId,
          fromGatewayId: input.fromGatewayId,
          toGatewayId: input.toGatewayId,
          slug: input.slug,
          includeActivationManifest: false,
          projectCheckoutScope: input.projectCheckoutScope,
        }, deps.log);
        return { transferAndImportMs: clock() - startedAt };
      });
    case "keysSynced":
      return runUnifiedStep(execution, "pre-sync-state", "preSynced", async () => {
        const startedAt = clock();
        await deps.client.transferState({
          migrationId: input.migrationId,
          fromGatewayId: input.fromGatewayId,
          toGatewayId: input.toGatewayId,
          slug: input.slug,
          mode: "pre",
          includeActivationManifest: input.includeActivationManifest,
          projectCheckoutScope: input.projectCheckoutScope,
          ...(input.preserveSource ? { preserveSource: true as const } : {}),
        });
        return { transferAndImportMs: clock() - startedAt };
      });
    case "preSynced":
      return runUnifiedPreSyncedPhase(execution);
    case "sourceQuiesced":
      return runUnifiedSourceQuiescedPhase(execution, clock);
    case "finalSynced":
      if (execution.builderHandoff || (input.preserveSource && !input.verifyPreparedTarget)) {
        await reportUnifiedStep(deps, { name: "verify-target", status: "skipped" });
        execution.phase = "targetVerified";
        return null;
      }
      return runUnifiedStep(execution, "verify-target", "targetVerified", async () => {
        await deps.setMigrationPhase?.("connecting");
        await deps.client.verifyTarget({
          migrationId: input.migrationId,
          gatewayId: input.toGatewayId,
          slug: input.slug,
        });
      });
    case "targetVerified":
      return runUnifiedTargetVerifiedPhase(execution, clock);
    case "cutover":
      return runUnifiedCutoverPhase(execution);
    case "sourceRetired":
      execution.phase = "complete";
      deps.log(
        `[user-migration-v2] ✅ migration complete migrationId=${input.migrationId} slug=${input.slug} ${input.fromGatewayId} → ${input.toGatewayId}`,
      );
      return { success: true, finalPhase: "complete", rolledBack: false };
    default:
      return { success: true, finalPhase: execution.phase, rolledBack: false };
  }
}

async function readRecoveryOwner(execution: UnifiedExecution, phase: UserMigrationV2Phase): Promise<
  { owner: string | null | undefined } | { pending: UserMigrationV2RunResult }
> {
  try {
    return { owner: await execution.deps.readCurrentGateway?.() };
  } catch (error) {
    const message = `migration ownership lookup pending: status 503: ${errorText(error)}`;
    execution.deps.log(`[user-migration-v2] ${message}`);
    return {
      pending: {
        success: false,
        finalPhase: execution.phase,
        rolledBack: false,
        errorAt: { phase, error: message },
      },
    };
  }
}

async function confirmRelease(
  deps: UserMigrationV2RunDeps,
  name: string,
  release: () => Promise<unknown>,
): Promise<string | null> {
  const wait = deps.wait ?? ((delayMs: number) => new Promise<void>((resolve) => setTimeout(resolve, delayMs)));
  await reportUnifiedStep(deps, { name, status: "running" });
  let lastError = "";
  for (let attempt = 1; attempt <= RELEASE_ATTEMPTS; attempt++) {
    try {
      await release();
      await reportUnifiedStep(deps, { name, status: "done" });
      return null;
    } catch (error) {
      lastError = errorText(error);
      deps.log(`[user-migration-v2] ⚠ ${name} attempt ${attempt}/${RELEASE_ATTEMPTS} failed: ${lastError}`);
      if (attempt < RELEASE_ATTEMPTS) await wait(RELEASE_RETRY_DELAY_MS);
    }
  }
  await reportUnifiedStep(deps, { name, status: "failed", error: lastError });
  return lastError;
}

async function restoreSourceServing(
  deps: UserMigrationV2RunDeps,
  target: { gatewayId: string; uid: string } | null,
): Promise<void> {
  if (!target || !deps.setAssignmentState) return;
  try {
    await deps.setAssignmentState({ ...target, state: "serving" });
  } catch (err) {
    const msg = errorText(err);
    deps.log(
      `[user-migration-v2] ❌ FAILED to restore assignment serving for uid=${target.uid} on ${target.gatewayId}: ${msg} — ` +
      "the user stays quiescing (edge answers 503) until the next retry or an operator repair",
    );
    throw err;
  }
}

const TARGET_HOLDS_STORES_DURING_ROLLBACK: ReadonlySet<UserMigrationV2Phase> =
  new Set(["sourceQuiesced", "finalSynced", "targetVerified"]);

async function rollbackUnifiedExecution(execution: UnifiedExecution): Promise<{ rolledBack: boolean; error?: string }> {
  const { input, deps, phase } = execution;
  const restoreServing = execution.quiescingMarked
    ? { gatewayId: input.fromGatewayId, uid: input.uid }
    : null;
  if (phase === "initialized") {
    await restoreSourceServing(deps, restoreServing);
    deps.log(`[user-migration-v2] no rollback needed at phase=${phase} (source still owns)`);
    return { rolledBack: false };
  }
  const hasTargetFootprint = phase === "keysSynced" || phase === "preSynced" || TARGET_HOLDS_STORES_DURING_ROLLBACK.has(phase);
  if (!hasTargetFootprint) {
    deps.log(`[user-migration-v2] ⚠ cannot rollback from phase=${phase} — operator must intervene`);
    return { rolledBack: false };
  }
  const failures: string[] = [];
  await reportUnifiedStep(deps, { name: "rollback:unmount-target", status: "running" });
  try {
    if (TARGET_HOLDS_STORES_DURING_ROLLBACK.has(phase)) {
      await deps.prepareRollbackTarget?.(input.toGatewayId, input.slug);
    }
    await deps.client.unmount({ migrationId: input.migrationId, gatewayId: input.toGatewayId, slug: input.slug });
    await reportUnifiedStep(deps, { name: "rollback:unmount-target", status: "done" });
    deps.log("[user-migration-v2] rollback unmount-gateway ok");
  } catch (rbErr) {
    const msg = errorText(rbErr);
    failures.push(`rollback:unmount-target: ${msg}`);
    await reportUnifiedStep(deps, { name: "rollback:unmount-target", status: "failed", error: msg });
    deps.log(`[user-migration-v2] ⚠ rollback warn: unmount-gateway failed: ${msg}`);
  }
  if (failures.length > 0) return { rolledBack: false, error: failures.join("; ") };
  if (TARGET_HOLDS_STORES_DURING_ROLLBACK.has(phase) && deps.prepareRollbackSource) {
    await reportUnifiedStep(deps, { name: RETURN_SOURCE_STORES, status: "running" });
    try {
      await deps.prepareRollbackSource(input.fromGatewayId, input.slug);
      await reportUnifiedStep(deps, { name: RETURN_SOURCE_STORES, status: "done" });
    } catch (error) {
      const msg = errorText(error);
      await reportUnifiedStep(deps, { name: RETURN_SOURCE_STORES, status: "failed", error: msg });
      deps.log(`[user-migration-v2] ⚠ rollback warn: agent stores not returned to ${input.fromGatewayId}: ${msg}`);
      return { rolledBack: false, error: `${RETURN_SOURCE_STORES}: ${msg}` };
    }
  }
  if (execution.quiesceStarted) {
    const unreleased = await confirmRelease(deps, "rollback:resume-ingress", () =>
      deps.client.resume({ migrationId: input.migrationId, gatewayId: input.fromGatewayId, slug: input.slug }),
    );
    if (unreleased) {
      return { rolledBack: false, error: `source ingress on ${input.fromGatewayId} not resumed: ${unreleased}` };
    }
  }
  await restoreSourceServing(deps, restoreServing);
  return { rolledBack: true };
}

async function deferOnDrainPending(
  execution: UnifiedExecution,
  name: string,
  message: string,
): Promise<UserMigrationV2RunResult> {
  const { input, deps } = execution;
  await deps.client.resume({ migrationId: input.migrationId, gatewayId: input.fromGatewayId, slug: input.slug });
  if (execution.quiescingMarked) {
    await deps.setAssignmentState!({ gatewayId: input.fromGatewayId, uid: input.uid, state: "serving" });
  }
  await deps.setMigrationPhase?.("waiting");
  await reportUnifiedStep(deps, { name, status: "skipped", error: message });
  return { success: false, finalPhase: execution.phase, rolledBack: false, waitingForUserIdle: true };
}

async function handleUnifiedFailure(
  execution: UnifiedExecution,
  name: string,
  phaseAtStart: UserMigrationV2Phase,
  error: unknown,
): Promise<UserMigrationV2RunResult> {
  const { input, deps } = execution;
  const message = errorText(error);
  if ((name === WAIT_FOR_ACTIVE_WORK || name === QUIESCE_SOURCE) && error instanceof MigrationDrainPendingError) {
    return deferOnDrainPending(execution, name, message);
  }
  const ownership = await readRecoveryOwner(execution, phaseAtStart);
  if ("pending" in ownership) return ownership.pending;
  const { owner } = ownership;
  if (owner !== undefined && owner !== input.fromGatewayId) {
    await reportUnifiedStep(deps, { name, status: "failed", error: message });
    return {
      success: false,
      finalPhase: execution.phase,
      rolledBack: false,
      errorAt: {
        phase: phaseAtStart,
        error: owner === input.toGatewayId
          ? `migration cutover committed; destination recovery pending: status 503: ${message}`
          : "migration owner changed; recovery left to the current assignment",
      },
    };
  }
  if (execution.forwardOnly) {
    await reportUnifiedStep(deps, { name, status: "failed", error: message });
    deps.log(`[user-migration-v2] forward recovery pending migrationId=${input.migrationId}: ${message}`);
    return {
      success: false,
      finalPhase: execution.phase,
      rolledBack: false,
      errorAt: { phase: phaseAtStart, error: `migration forward recovery pending: status 503: ${message}` },
    };
  }
  if (execution.preDrainStarted && !execution.quiesceStarted) {
    await deps.client.resume({ migrationId: input.migrationId, gatewayId: input.fromGatewayId, slug: input.slug });
  }
  await reportUnifiedStep(deps, { name, status: "failed", error: message });
  deps.log(`[user-migration-v2] ❌ ${name} failed at phase=${phaseAtStart}: ${message}`);
  if (execution.schedules.doc) {
    await restoreScheduleTransfer(deps, {
      migrationId: input.migrationId,
      slug: input.slug,
      gatewayId: input.fromGatewayId,
      doc: execution.schedules.doc,
    });
  }
  const rollback = await rollbackUnifiedExecution(execution);
  if (rollback.error) {
    deps.log(`[user-migration-v2] ❌ rollback incomplete migrationId=${input.migrationId} slug=${input.slug}: ${rollback.error}`);
  }
  return {
    success: false,
    finalPhase: execution.phase,
    errorAt: {
      phase: phaseAtStart,
      error: rollback.error ? `${message} — ${rollback.error}` : message,
    },
    rolledBack: rollback.rolledBack,
  };
}

export async function runUserMigrationV2(
  input: UserMigrationV2RunInput,
  deps: UserMigrationV2RunDeps,
): Promise<UserMigrationV2RunResult> {
  return withLogContext({
    builderSlug: input.slug,
    ...(input.operationId ? { operationId: input.operationId } : {}),
    migrationId: input.migrationId,
    category: "migration",
    gatewayId: input.toGatewayId,
    sourceGateway: input.fromGatewayId,
    targetGateway: input.toGatewayId,
  }, async () => {
    const resuming = input.resumeForwardRecovery !== undefined;
    if (
      !resuming &&
      (input.userAgentStoreShardId !== undefined ||
        input.sourceAgentStoreShardId !== undefined ||
        input.targetAgentStoreShardId !== undefined)
    ) {
      try {
        assertSameAgentStoreCell({
          uid: input.uid,
          userShardId: input.userAgentStoreShardId,
          sourceGatewayId: input.fromGatewayId,
          sourceShardId: input.sourceAgentStoreShardId,
          targetGatewayId: input.toGatewayId,
          targetShardId: input.targetAgentStoreShardId,
        });
      } catch (error) {
        if (isCrossCellMigrationError(error)) {
          deps.log(`[user-migration-v2] ❌ ${error.message} migrationId=${input.migrationId} slug=${input.slug}`);
          return {
            success: false,
            finalPhase: "initialized",
            errorAt: { phase: "initialized", error: error.message },
            rolledBack: false,
          };
        }
        throw error;
      }
    }
    const execution: UnifiedExecution = {
      input,
      deps,
      crossGateway: input.crossGateway ?? input.fromGatewayId !== input.toGatewayId,
      forwardOnly: resuming,
      quiescingMarked: resuming,
      quiesceStarted: resuming,
      preDrainStarted: false,
      schedules: {},
      systemConfig: {
        convergeTarget: input.convergeTargetSystemConfig,
        sourceCommit: input.resumeForwardRecovery?.sourceSystemConfigCommit,
      },
      phase: resuming ? "sourceQuiesced" : "initialized",
      sourceFlushed: resuming,
    };
    const keysPending = await resyncForwardRecoveryKeys(execution);
    if (keysPending) return keysPending;
    while (true) {
      const result = await runNextUnifiedPhase(execution);
      if (result) return result;
    }
  });
}
