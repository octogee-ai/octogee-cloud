import { probeRestoreStartupReadiness } from "../lib/restore-startup-readiness.js";
import { readInitialSharedConfigSource } from "../lib/initial-shared-config.js";
import { isDeepStrictEqual } from "node:util";
import { armAutomaticSharedRebuild, beginAutomaticSharedExclusion, canRestoreAutomaticSharedSourceAgentStores, recordAutomaticSharedPreflight, recordAutomaticSharedSourceExclusion,
  reserveAutomaticSharedRebuild, saveAutomaticSharedRebuild, setAutomaticSharedSourceRollback, DurableRebuildApprovalChangedError, SharedRetirementJournalMissingError, SharedRebuildRetryRefused, normalizeDurableConfigOmissions, readDurableRebuildRequest, type DurableRebuildDisks, type DurableRebuildRequest, type DurableRebuildRestore, type DurableRebuildWriters } from "@octogee/core/durable-user-rebuild";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { compareVerifiedOpenClawBuilds, type CompareInstalledOpenClaw, type RebuildProof, type VerifiedOpenClawBuild } from "../lib/verified-openclaw-build.js";
import type { ComparePairedSharedRuntime } from "../lib/paired-shared-runtime-comparison.js";
import type { DisklessSharedRecoveryInput, DisklessSharedRestore, readDisklessActivationWriterExcluded } from "@octogee/core/fleet-state";
import type { FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { DISKLESS_ACTIVATION_WRITER_EXCLUDED } from "@octogee/shared/types/isolated-operation-ids";
import { sourceTransferBlocksRelease } from '../lib/source-transfer-execution.js';
import type { RetainedSourceContext } from '../lib/retained-source-transfer.js';
import { planDisklessScheduleRecovery, stageDisklessScheduleRecovery } from "../lib/diskless-schedule-recovery.js";
import type { MigrationProgressRecord, SourceTransferExecution } from '@octogee/shared/types/glm';
import type { PrepareMigrationAgentStores } from "../migration-agent-stores.js";
import { createMigrationProgress } from "../migration-progress.js";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { WorkspaceMigrationPhase } from "@octogee/shared/types/workspace-migration";
import { operationScopedLog, withOperationLogScope } from "../operation-log-scope.js";
import {
  attemptMayHoldSourceIngress,
  attemptNeverHeldSource,
  userActivationSourceRecoveryPending,
  releasedUserActivationSourceRecovery,
  legacyAttemptNeverQuiesced,
} from "../legacy-migration-recovery.js";
import { PendingUserRestoreError } from "../operation-context.js";
import {
  ADD_USER_DEADLINE_MS,
  MIGRATION_QUIESCE_TIMEOUT_MS,
  MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS,
  type MigrationProgressRequestBody,
  type ScheduleTransferDoc,
} from "@octogee/shared/types/fleet-controller";
import type { NativeVmReturn, NativeVmReturnInput, NativeReturnPark, NativeSourcePark } from "../lib/native-vm-return.js";
import type { NativeSchedulerRetirementInput } from "../lib/native-scheduler-retirement.js";
import { reportedAbandonedNativeScheduler, type RecoverAbandonedNativeScheduler } from "../lib/native-return-scheduler-recovery.js";
import {
  heldSchedulerMigration,
  releaseSchedulerCustody,
  type SchedulerCustodyOwner,
  type SchedulerFenceOutcome,
} from "@octogee/core/scheduler-custody";
import type {
  UserMigrationV2GatewayRootFence,
  UserMigrationV2State,
  GatewayClass,
  Operation,
  OperationStep,
  SchedulerHandoffState,
  StepStatus,
} from "@octogee/shared/types/glm";
import { resolveOperationOrigin, readSchedulerMigrationIdentity } from "@octogee/shared/types/glm";
import type {
  FleetBrokerProjectCheckoutScope,
  FleetBrokerUserSnapshot,
} from "@octogee/shared/types/fleet-broker";
import type { OperationContext, OperationHandler, OperationResult } from "../operation-router.js";
import { vmPreemptionError } from "../operation-retry.js";
import { MigrationDrainPendingError, MigrationRpcError, MigrationTransportError, SharedRuntimeReentryUnavailableError, type MigrationClient } from "@octogee/core/fleet-migration-client";
import { heldNativeReturnBlocksDestination, retiredTargetSourceRecovery, sharedRecoveryTargetCleaned, type WorkspaceMigrationPreparationParams, type WorkspaceMigrationRecoveryParams, type WorkspaceMigrationSourcePreparationParams } from "@octogee/core/fleet-state";
import {
  advanceUserMigrationV2,
  beginUserMigrationV2Abort,
  callReleasedTargetScheduler,
  classifyUserMigrationV2Error,
  isTargetSchedulerNotReady,
  isUserMigrationV2ForwardOnly,
  isUserMigrationV2PostIntent,
  restoreScheduleTransfer,
  runUserMigrationV2,
  userMigrationV2GatewayRootFenceEqual,
  type CutoverCommit,
  type ReportedStep,
  type ScheduleRestoreFailure,
  type ScheduleRestoreRecord,
  type TargetSystemConfigConvergence,
  type UserMigrationV2CutoverFence,
  type UserMigrationV2RunDeps,
  type UserMigrationV2RunResult,
} from "@octogee/core/user-migration-v2";
import { assertSameAgentStoreCell, isCrossCellMigrationError } from "@octogee/shared/types/agent-store-cells";

const RETAINED_POD = "retained-pod";
const SOURCE_QUIESCE_STEP = "quiesce-source";
const ACTIVATE_SCHEDULER_STEP = "activate-scheduler";
const TARGET_VERIFY_STEP = "verify-target";
const RELEASED_ISOLATED_TARGET_ERROR = "User activation target released before cutover; source recovery required";
const DEFAULT_AGENT_ATTACH_POLL_MS = 5_000;
const BUILDER_BUILD_OBSERVATION_TIMEOUT_MS = 90_000;
export const FRESH_TARGET_CONFIG_COMMIT_WAIT_MS = 120_000;
const TARGET_CONFIG_COMMIT_POLL_MS = 5_000;

// At most one migration per target gateway at a time. Enforced durably, before
// this handler ever runs, by the operation queue in index.ts (operation-queue.ts
// scopes migrate-customer exclusivity by toGatewayId); a conflicting request is
// queued there, not rejected here.

export interface UserGatewayInfo {
  slug: string;
  currentGatewayId: string;
  agentStoreShardId?: string | null;
}

export interface SourcePlacement {
  release: number;
  gatewayClass?: GatewayClass;
  epoch?: number;
  assignmentMode?: "assigned" | "unassigned-live";
  rootUpdatedAt?: number;
  agentStoreShardId?: string | null;
}

type PlacementResolution =
  | { ok: true; release: number | null; gatewayClass: GatewayClass; ephemeralHome?: true; agentStoreShardId?: string | null }
  | { ok: false; reason: string; blocker?: string };

interface PlannedRebuildDeps {
  sourceClient: (input: DurableRebuildRequest, source: DurableRebuildWriters["source"]) => Promise<MigrationClient>;
  readProgress: (input: DurableRebuildRequest, allowCancelled?: boolean) => Promise<{ saved: boolean; reserved: boolean; restorePending: boolean; writers: DurableRebuildWriters }>;
  setSourceAdmission: (input: DurableRebuildRequest, source: DurableRebuildWriters["source"], state: "quiescing" | "serving") => Promise<void>;
  verifyFreshCandidate: (input: DurableRebuildRequest, writers: DurableRebuildWriters) => Promise<DurableRebuildDisks>;
  releaseFailedCandidate: (input: DurableRebuildRequest) => Promise<void>;
  save: (input: DurableRebuildRequest, checkpoint: {
    writers: DurableRebuildWriters; disks: DurableRebuildDisks; flushStartedAt: number; systemConfigCommit: string; scheduleSnapshot: unknown;
  }) => Promise<void>;
  excludeAndReserve: (input: DurableRebuildRequest, source: DurableRebuildWriters["source"]) => Promise<DurableRebuildRestore>;
  verifyFreshStoreReceipt: (input: DurableRebuildRequest) => Promise<void>;
  recordTargetProgress: (input: DurableRebuildRequest, phase: "scheduler-activated" | "serving") => Promise<void>;
}

type AutomaticSharedSelection = {
  operation: Operation;
  sourceAssignmentEpoch: number;
  sourceBuild: VerifiedOpenClawBuild;
  targetBuild: VerifiedOpenClawBuild;
};

type AutomaticSharedRuntime = {
  store: PlatformStateStore;
  withRuntimeLock<T>(work: () => Promise<T>): Promise<T>;
  initializeSharedSystemConfig?: (uid: string, input: { slug: string; startedAt: number; gitCreatedAt: number }) => Promise<string | null>;
  assertSourceCapability(input: { gatewayUrl: string; gatewayId: string; migrationId: string; uid: string; slug: string;
    sourcePodUid: string; sourceOpenClawSourceSha: string }): Promise<void>;
  assertTargetEligibility(input: { gatewayUrl: string; gatewayId: string; migrationId: string; uid: string; slug: string;
    targetPodUid: string; targetOpenClawSourceSha: string }): Promise<void>;
  podUrl(gatewayId: string, pod: { uid: string; name: string }): Promise<string>;
  sourceRecoveryUrl(gatewayId: string, pod: { uid: string; name: string }, slug: string): Promise<string>;
  preflight(input: { gatewayUrl: string; gatewayId: string; fromGatewayId: string; migrationId: string; uid: string; slug: string;
    claimStartedAt: number; targetPodUid: string; targetRelease: DurableRebuildRequest["targetRelease"]; expectedSystemConfigCommit: string;
  }): Promise<{ configRevision: string; skippedSettings: unknown }>;
  exclude(input: { gatewayId: string; migrationId: string; slug: string; pod: { uid: string; name: string }; agentIds: string[] }): Promise<void>;
};

export interface MigrateUserDeps {
  automaticSharedRuntime?: AutomaticSharedRuntime;
  automaticSharedRebuild?: (selection: AutomaticSharedSelection, ctx: OperationContext) => Promise<OperationResult>;
  resumeAutomaticSharedRebuild?: OperationHandler;
  plannedRebuild?: PlannedRebuildDeps;
  preflightDisklessSharedRecovery?: (input: DisklessSharedRecoveryInput) => Promise<DisklessSharedRecoveryInput["freshPreflight"]>;
  commitDisklessSharedRecovery?: (input: DisklessSharedRecoveryInput) => Promise<DisklessSharedRestore>;
  readDisklessRestoreAuthority?: (scope: { uid: string; slug: string; gatewayId: string }) => Promise<FleetBrokerUserRestoreAuthority | undefined>;
  readExcludedDisklessActivation?: (scope: Parameters<typeof readDisklessActivationWriterExcluded>[1]) => Promise<boolean>;
  reportMigrationProgress: (gatewayId: string, event: MigrationProgressRequestBody) => Promise<void>;
  recordMigrationProgress: (input: { operation: Operation; event: MigrationProgressRecord }) => Promise<void>;
  recoverNativeReturnSource?: OperationHandler;
  recoverCompensatingNativeReturn?: OperationHandler;
  reconcileHeldNativeReturn?: (op: Operation, ctx: OperationContext) => Promise<SchedulerHandoffState>;
  reconcileHeldNativeOfflineReturn?: MigrateUserDeps["reconcileHeldNativeReturn"];
  recoverAbandonedNativeScheduler?: RecoverAbandonedNativeScheduler;
  prepareNativeVmReturn: (input: NativeVmReturnInput) => Promise<NativeVmReturn | null>;
  retireNativeSchedulerBeforeStage: (input: NativeSchedulerRetirementInput, scheduler: MigrationClient["scheduler"]) => Promise<void>;
  readOperation: (operationId: string) => Promise<SchedulerCustodyOwner | null>;
  readUserAgentIds: (uid: string) => Promise<readonly string[]>;

  readUser: (uid: string) => Promise<UserGatewayInfo | null>;

  readUserSnapshot: (
    uid: string,
    toGatewayId: string,
  ) => Promise<FleetBrokerUserSnapshot | null>;

  readPrivateProjectAgentWorkspace?: (gatewayId: string, slug: string) => Promise<boolean | undefined>;

  readGatewaySystemConfigCommit: (gatewayId: string) => Promise<string | null>;
  compareInstalledOpenClaw?: CompareInstalledOpenClaw;
  comparePairedSharedRuntime?: ComparePairedSharedRuntime;
  readSharedOpenClawLaunch?: (pod: NonNullable<VerifiedOpenClawBuild["observedSharedPod"]>) => Promise<string | null>;
  readOpenClawBuild: (gatewayId: string, release: number, allowHeldTarget?: boolean, rebuildTarget?: RebuildProof) => Promise<VerifiedOpenClawBuild | null>;

  commitCutover: (commit: CutoverCommit & { automatic?: boolean }) => Promise<void>;

  readScheduleTransfer: (uid: string, migrationId: string) => Promise<ScheduleTransferDoc | null>;
  saveScheduleTransfer: (uid: string, doc: ScheduleTransferDoc) => Promise<void>;
  recordScheduleRestore: (uid: string, migrationId: string, restore: ScheduleRestoreRecord) => Promise<void>;

  resolveGatewayUrl: (gatewayId: string, options?: { allowUnready: boolean }) => Promise<string>;

  buildClient: (resolveSync: (gatewayId: string) => string, retainedSource?: RetainedSourceContext) => MigrationClient;
  observeSourceTransfer?: (op: Operation) => Promise<SourceTransferExecution | undefined>;
  cleanupSourceTransfer?: (op:Operation,state:UserMigrationV2State) => Promise<void>;

  resolveSourcePlacement: (uid: string, currentGatewayId: string) => Promise<SourcePlacement | null>;
  resolveTargetPlacement: (toGatewayId: string) => Promise<PlacementResolution | null>;

  clearMigrationPreparation?: (input: WorkspaceMigrationPreparationParams) => Promise<void>;
  assertMigrationRecoveryAuthority?: (input: WorkspaceMigrationRecoveryParams) => Promise<void>;
  assertMigrationSourcePreparationAuthority?: (input: WorkspaceMigrationSourcePreparationParams) => Promise<void>;
  completeMigrationRecovery?: (input: WorkspaceMigrationRecoveryParams) => Promise<void>;
  prepareMigrationAgentStores?: PrepareMigrationAgentStores;
  prepareIsolatedRecoveryTarget?: (input: { recovery: WorkspaceMigrationRecoveryParams; targetGatewayId: string; migrationId: string; slug: string }) => Promise<void>;
  setMigrationPhase?: (input: { uid: string; sourceGatewayId: string; operationId: string; phase: WorkspaceMigrationPhase }) => Promise<void>;

  setAssignmentState: (input: {
    gatewayId: string;
    uid: string;
    state: "serving" | "quiescing" | "migrating";
    slug?: string;
    epoch?: number;
    updatedByOperationId?: string;
    createIfMissing?: boolean;
    automatic?: boolean;
  }) => Promise<void>;

  readGatewayRootFence: (
    gatewayId: string,
  ) => Promise<UserMigrationV2GatewayRootFence | null>;

  commitV2Cutover: (input: UserMigrationV2CutoverFence & {
    uid: string;
    slug: string;
    automatic?: boolean;
    claimStartedAt?: number;
  }) => Promise<void>;

  useDurableMigration: (
    fromGatewayId: string,
    toGatewayId: string,
    retainedNativeRelease?: number,
  ) => Promise<boolean>;

  findPreemptedVm: (gatewayId: string, sinceMs: number) => Promise<string | null>;

  genMigrationId: (operationId: string) => string;

  now: () => number;
  sleep: (ms: number) => Promise<void>;
  log: (msg: string) => void;
}

function isAbortPhase(phase: UserMigrationV2State["phase"]): boolean {
  return phase === "abortIntent" ||
    phase === "abortTargetUnmounted" ||
    phase === "aborted";
}

function v2RetryError(error: unknown): string {
  const message = error instanceof Error ? error.message : String(error);
  return `user migration V2 retry pending: status 503: ${message}`;
}

async function persistV2(
  ctx: OperationContext,
  state: UserMigrationV2State,
): Promise<void> {
  if (!ctx.persistUserMigrationV2) {
    throw new Error("user migration V2 requires durable operation state persistence");
  }
  await ctx.persistUserMigrationV2(state);
}

async function runOrdinaryMigrationV2(input: {
  op: Operation;
  ctx: OperationContext;
  deps: MigrateUserDeps;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
}): Promise<OperationResult> {
  const initialized = await initializeMigrationV2(input);
  if ("success" in initialized) return initialized;
  const execution = {
    input,
    state: initialized,
    scopeChanged: ordinaryV2ScopeChanged(input, initialized),
    progress: migrateUserProgress(input),
  };
  while (execution.state.phase !== "complete" && execution.state.phase !== "aborted") {
    const outcome = await runOrdinaryV2Iteration(execution);
    if (outcome === "stop") break;
    if (outcome !== "continue") return outcome;
  }
  if (execution.state.phase === "aborted") {
    return {
      steps: [],
      success: false,
      error: execution.state.abortReason ?? "user migration V2 aborted",
      rolledBack: true,
    };
  }
  return { steps: [], success: true, rolledBack: false };
}

interface OrdinaryV2Input {
  op: Operation;
  ctx: OperationContext;
  deps: MigrateUserDeps;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
}

interface OrdinaryV2Execution {
  progress: ReturnType<typeof createMigrationProgress>;
  input: OrdinaryV2Input;
  state: UserMigrationV2State;
  scopeChanged: boolean;
}

function assertRootOwner(
  root: UserMigrationV2GatewayRootFence | null,
  uid: string,
  slug: string,
  role: "source" | "target",
): asserts root is UserMigrationV2GatewayRootFence {
  if (!root || root.ownerUid !== uid || root.builderSlug !== slug) {
    throw new Error(
      `user migration V2 ${role} root ownership changed before initialization`,
    );
  }
}

async function initializeMigrationV2(
  input: OrdinaryV2Input,
): Promise<UserMigrationV2State | OperationResult> {
  const { op, ctx, deps, targets, uid, slug, migrationId } = input;
  if (targets.toRelease === null) {
    return { steps: [], success: false, error: "user migration V2 target has no release" };
  }
  if (op.userMigrationV2) return op.userMigrationV2;
  const [sourceRootFence, targetRootFence] = await Promise.all([
    deps.readGatewayRootFence(targets.fromGatewayId),
    deps.readGatewayRootFence(targets.toGatewayId),
  ]);
  assertRootOwner(sourceRootFence, uid, slug, "source");
  assertRootOwner(targetRootFence, uid, slug, "target");
  const state: UserMigrationV2State = {
    phase: "initialized",
    operationId: op.id,
    migrationId,
    uid,
    slug,
    sourceGatewayId: targets.fromGatewayId,
    sourceRelease: targets.fromRelease,
    sourceEpoch: targets.fromEpoch,
    sourceAssignmentMode: targets.sourceAssignmentMode,
    sourceRootFence,
    targetGatewayId: targets.toGatewayId,
    targetRelease: targets.toRelease,
    targetRootFence,
  };
  await persistV2(ctx, state);
  return state;
}

function ordinaryV2ScopeChanged(
  input: OrdinaryV2Input,
  state: UserMigrationV2State,
): boolean {
  const { op, targets, uid, slug, migrationId } = input;
  const declaredSourceGatewayId = typeof op.input.fromGatewayId === "string"
    ? op.input.fromGatewayId
    : null;
  return [
    state.operationId !== op.id,
    state.migrationId !== migrationId,
    state.uid !== uid,
    state.slug !== slug,
    state.sourceGatewayId !== targets.fromGatewayId,
    state.sourceRelease !== targets.fromRelease,
    state.sourceEpoch !== targets.fromEpoch,
    state.sourceAssignmentMode !== targets.sourceAssignmentMode,
    state.targetGatewayId !== targets.toGatewayId,
    state.targetRelease !== targets.toRelease,
    declaredSourceGatewayId !== null && declaredSourceGatewayId !== state.sourceGatewayId,
  ].some(Boolean);
}

async function cancellationResult(
  execution: OrdinaryV2Execution,
): Promise<OperationResult | null> {
  const { ctx, deps } = execution.input;
  const state = execution.state;
  if (sourceTransferBlocksRelease(await deps.observeSourceTransfer?.(execution.input.op))) return {steps:[],success:false,error:"source transfer observation pending: status 503",rolledBack:false};
  if (isAbortPhase(state.phase) || isUserMigrationV2ForwardOnly(state)) return null;
  if (!await ctx.cancellationRequested?.()) return null;
  if (state.phase === "initialized") {
    return { steps: [], success: false, error: "user migration cancelled before transfer" };
  }
  execution.state = beginUserMigrationV2Abort(
    state,
    "user migration superseded",
    deps.now(),
  );
  await persistV2(ctx, execution.state);
  return null;
}

async function ordinaryV2IterationFailure(
  execution: OrdinaryV2Execution,
  error: unknown,
): Promise<OperationResult | "continue"> {
  try {
    if (sourceTransferBlocksRelease(await execution.input.deps.observeSourceTransfer?.(execution.input.op))) return {steps:[],success:false,error:"source transfer observation pending: status 503",rolledBack:false};
  } catch {
    if (execution.input.op.input.sourceTransferMode === RETAINED_POD) return {steps:[],success:false,error:"source transfer observation unavailable: status 503",rolledBack:false};
  }
  if (error instanceof MigrationDrainPendingError) {
    return { steps: [], success: false, waitingForUserIdle: true, rolledBack: false };
  }
  const retryable = classifyUserMigrationV2Error(error) === "retry";
  if (retryable && !requiresSourceResumeBeforeRetry(execution.state.phase)) {
    return { steps: [], success: false, error: v2RetryError(error), rolledBack: false };
  }
  const message = error instanceof Error ? error.message : String(error);
  if (isAbortPhase(execution.state.phase)) {
    return {
      steps: [],
      success: false,
      error: `user migration V2 retry pending: status 503: abort cleanup blocked: ${message}`,
      rolledBack: false,
    };
  }
  if (isUserMigrationV2ForwardOnly(execution.state)) {
    return {
      steps: [],
      success: false,
      error: `user migration V2 retry pending: status 503: roll-forward blocked: ${message}`,
      rolledBack: false,
    };
  }
  if (execution.state.phase === "initialized") {
    return { steps: [], success: false, error: message, rolledBack: false };
  }
  execution.state = beginUserMigrationV2Abort(
    execution.state,
    message,
    execution.input.deps.now(),
  );
  await persistV2(execution.input.ctx, execution.state);
  return "continue";
}

function requiresSourceResumeBeforeRetry(
  phase: UserMigrationV2State["phase"],
): boolean {
  return phase === "keysSynced" ||
    phase === "preSynced" ||
    phase === "sourceQuiesced" ||
    phase === "finalSynced";
}

async function assertRetainedV2Claim({ input }: OrdinaryV2Execution): Promise<void> {
  if (input.op.input.sourceTransferMode !== RETAINED_POD) return;
  if (!input.ctx.assertActiveClaim) throw new Error("retained source requires active claim verification");
  await input.ctx.assertActiveClaim(true);
}

async function runOrdinaryV2Iteration(
  execution: OrdinaryV2Execution,
): Promise<OperationResult | "continue" | "stop"> {
  await assertRetainedV2Claim(execution);
  let phase = execution.state.phase;
  await execution.progress.report(phase, "running");
  try {
    const cancelled = await cancellationResult(execution);
    if (cancelled || execution.state.phase !== phase) {
      await execution.progress.report(phase, "skipped");
      if (cancelled) return cancelled;
      phase = execution.state.phase;
      await execution.progress.report(phase, "running");
    }
    if (execution.scopeChanged && !isAbortPhase(execution.state.phase)) {
      throw new Error("durable user migration V2 scope changed");
    }
    if (!isAbortPhase(execution.state.phase) && !isUserMigrationV2PostIntent(execution.state)) {
      await assertLiveHandoffOpenClawBuild(execution.input.deps, durableMigrationTargets(execution.state));
    }
    if (execution.state.phase === "initialized") {
      await assertV2InitialBindings(execution.state, execution.input.deps);
    }
    if (isAbortPhase(execution.state.phase) && execution.input.op.input.sourceTransferMode===RETAINED_POD) {
      if (!execution.input.deps.cleanupSourceTransfer) throw new Error('retained source cleanup unavailable');
      await execution.input.deps.cleanupSourceTransfer(execution.input.op,execution.state);
    }
    const driverDeps = await buildV2DriverDeps(
      execution.state,
      execution.input.deps,
      execution.input.op,
      resolveOperationOrigin(execution.input.op.origin) === "automatic",
    );
    const next = await advanceUserMigrationV2(execution.state, {
      ...driverDeps,
      client: withImportProgress(driverDeps.client, execution.progress),
    });
    if (next === execution.state) {
      await execution.progress.report(phase, "pending");
      return "stop";
    }
    execution.state = next;
    await persistV2(execution.input.ctx, execution.state);
    await execution.progress.report(phase, "done");
    return "continue";
  } catch (error) {
    await execution.progress.report(phase, error instanceof MigrationDrainPendingError ? "pending" : "failed");
    return ordinaryV2IterationFailure(execution, error);
  }
}

async function assertV2InitialBindings(
  state: UserMigrationV2State,
  deps: MigrateUserDeps,
): Promise<void> {
  const [source, target, sourceRootFence, targetRootFence] = await Promise.all([
    deps.resolveSourcePlacement(state.uid, state.sourceGatewayId),
    deps.resolveTargetPlacement(state.targetGatewayId),
    deps.readGatewayRootFence(state.sourceGatewayId),
    deps.readGatewayRootFence(state.targetGatewayId),
  ]);
  const sourceIsExact = source !== null && [
    source.release === state.sourceRelease,
    (source.epoch ?? 0) === state.sourceEpoch,
    (source.assignmentMode ?? "assigned") === state.sourceAssignmentMode,
  ].every(Boolean);
  if (!sourceIsExact) {
    throw new Error("user migration V2 source placement changed before transfer");
  }
  const targetIsExact = target?.ok === true && target.release === state.targetRelease;
  if (!targetIsExact) {
    throw new Error("user migration V2 target placement changed before transfer");
  }
  if (
    !sourceRootFence ||
    !userMigrationV2GatewayRootFenceEqual(sourceRootFence, state.sourceRootFence)
  ) {
    throw new Error("user migration V2 source root changed before transfer");
  }
  if (
    !targetRootFence ||
    !userMigrationV2GatewayRootFenceEqual(targetRootFence, state.targetRootFence)
  ) {
    throw new Error("user migration V2 target root changed before transfer");
  }
}

const V2_SOURCE_TRANSPORT_PHASES = new Set<UserMigrationV2State["phase"]>([
  "initialized", "keysSynced", "preSynced",
]);
const V2_BOTH_TRANSPORT_PHASES = new Set<UserMigrationV2State["phase"]>([
  "sourceQuiesced", "cutover", "abortIntent",
]);
const V2_TARGET_TRANSPORT_PHASES = new Set<UserMigrationV2State["phase"]>([
  "finalSynced", "targetVerified", "sourceRetired",
]);

function v2PhaseTransportIds(state: UserMigrationV2State): string[] {
  if (V2_SOURCE_TRANSPORT_PHASES.has(state.phase)) return [state.sourceGatewayId];
  if (V2_BOTH_TRANSPORT_PHASES.has(state.phase)) {
    return [state.sourceGatewayId, state.targetGatewayId];
  }
  return V2_TARGET_TRANSPORT_PHASES.has(state.phase) ? [state.targetGatewayId] : [];
}

function requiredClaimStartedAt(op: Operation): number {
  if (typeof op.startedAt !== 'number' || !Number.isSafeInteger(op.startedAt) || op.startedAt <= 0) throw new Error('migration requires a current claim timestamp');
  return op.startedAt;
}

function claimSchedulerMigrationId(migrationId: string, op: Operation): string {
  return `${migrationId}:scheduler:${(op.attempts ?? 0) + 1}:claim:${requiredClaimStartedAt(op)}`;
}

async function buildV2DriverDeps(
  state: UserMigrationV2State,
  deps: MigrateUserDeps,
  op: Operation,
  automatic: boolean,
) {
  const claimFence = op.input.sourceTransferMode === RETAINED_POD ? {claimStartedAt: requiredClaimStartedAt(op)} : {};
  const readScheduleTransfer = (migrationId: string) => deps.readScheduleTransfer(state.uid, migrationId);
  const schedulerTransfer = state.phase === "cutover" && state.schedulerStagedAt === undefined
    ? await readScheduleTransfer(state.migrationId)
    : undefined;
  const transportIds = new Set([
    ...v2PhaseTransportIds(state),
    // Every source-driven push resolves the target URL too.
    state.targetGatewayId,
  ]);
  if (schedulerTransfer?.nativeExport) transportIds.delete(state.sourceGatewayId);
  const urls = new Map<string, string>();
  await Promise.all([...transportIds].map(async (transportId) => {
    urls.set(transportId, await deps.resolveGatewayUrl(transportId));
  }));
  const client = schedulerRetirementClient(deps.buildClient((transportId) => {
    const url = urls.get(transportId);
    if (!url) {
      throw new Error(`migration client called with unexpected gatewayId: ${transportId}`);
    }
    return url;
  }, op.input.sourceTransferMode === RETAINED_POD ? {op,state} : undefined), deps,
  { uid: state.uid, slug: state.slug, gatewayId: state.targetGatewayId, operationId: op.id, claimedStartedAt: op.startedAt });
  return {
    client,
    readScheduleTransfer: schedulerTransfer === undefined ? readScheduleTransfer : async () => schedulerTransfer,
    saveScheduleTransfer: (transfer: ScheduleTransferDoc) => deps.saveScheduleTransfer(state.uid, transfer),
    setMigrationPhase: (phase: WorkspaceMigrationPhase) => deps.setMigrationPhase?.({ uid: state.uid, sourceGatewayId: state.sourceGatewayId, operationId: state.operationId, phase }) ?? Promise.resolve(),
    setSourceAssignmentState: (assignmentState: "serving" | "quiescing") =>
      deps.setAssignmentState({
        gatewayId: state.sourceGatewayId,
        uid: state.uid,
        state: assignmentState,
        slug: state.slug,
        epoch: state.sourceEpoch,
        updatedByOperationId: state.operationId,
        createIfMissing: state.sourceAssignmentMode === "unassigned-live",
        automatic,
      }),
    commitCutover: (fence: UserMigrationV2CutoverFence) =>
      deps.commitV2Cutover({ ...fence, uid: state.uid, slug: state.slug, automatic, ...claimFence }),
    now: deps.now,
    log: deps.log,
    wait: deps.sleep,
  };
}

interface MigrateUserInput {
  uid?: unknown;
  fromGatewayId?: unknown;
  toGatewayId?: unknown;
  source?: unknown;
}

function isControllerConvergenceSource(source: unknown): boolean {
  return source === "builder-activation-lease" ||
    source === "continuous-placement-policy";
}

function reportedStatusToStepStatus(reported: ReportedStep["status"]): StepStatus {
  if (reported === "running") return "running";
  if (reported === "done") return "done";
  if (reported === "skipped") return "skipped";
  return "failed";
}

function reportedToOperationStep(rep: ReportedStep, now: number): OperationStep {
  const status = reportedStatusToStepStatus(rep.status);
  const step: OperationStep = { name: rep.name, status };
  if (rep.status === "running") step.startedAt = now;
  else step.completedAt = now;
  if (rep.error) step.error = rep.error;
  return step;
}

interface MigrationTargets {
  toGatewayId: string;
  toGatewayClass: GatewayClass;
  toEphemeralHome?: true;
  fromGatewayId: string;
  fromGatewayClass?: GatewayClass;
  toRelease: number | null;
  fromRelease: number;
  fromEpoch: number;
  sourceAssignmentMode: "assigned" | "unassigned-live";
  sourceRootUpdatedAt?: number;
  sourceAgentStoreShardId?: string | null;
  targetAgentStoreShardId?: string | null;
}

function checkMigrationTargetsCell(
  uid: string,
  user: UserGatewayInfo,
  source: SourcePlacement,
  toGatewayId: string,
  targetAgentStoreShardId: string | null | undefined,
): { error: string; rolledBack: false } | null {
  if (
    user.agentStoreShardId === undefined &&
    source.agentStoreShardId === undefined &&
    targetAgentStoreShardId === undefined
  ) {
    return null;
  }
  try {
    assertSameAgentStoreCell({
      uid,
      userShardId: user.agentStoreShardId,
      sourceGatewayId: user.currentGatewayId,
      sourceShardId: source.agentStoreShardId,
      targetGatewayId: toGatewayId,
      targetShardId: targetAgentStoreShardId,
    });
    return null;
  } catch (error) {
    if (isCrossCellMigrationError(error)) {
      return { error: `${error.code}: ${error.message}`, rolledBack: false };
    }
    throw error;
  }
}

function migrationV2ShardFields(prepared: PreparedMigration) {
  return {
    ...(prepared.user.agentStoreShardId !== undefined ? { userAgentStoreShardId: prepared.user.agentStoreShardId } : {}),
    ...(prepared.targets.sourceAgentStoreShardId !== undefined ? { sourceAgentStoreShardId: prepared.targets.sourceAgentStoreShardId } : {}),
    ...(prepared.targets.targetAgentStoreShardId !== undefined ? { targetAgentStoreShardId: prepared.targets.targetAgentStoreShardId } : {}),
  };
}

async function resolveMigrationTargets(
  deps: MigrateUserDeps,
  uid: string,
  user: UserGatewayInfo,
  toGatewayId: string,
): Promise<{ targets: MigrationTargets } | { error: string; rolledBack?: false }> {
  if (user.currentGatewayId === toGatewayId) {
    return { error: `user already on ${toGatewayId}` };
  }
  const source = await deps.resolveSourcePlacement(uid, user.currentGatewayId);
  if (!source) {
    return {
      error: `source gateway ${user.currentGatewayId} has no durable placement`,
    };
  }
  const placement = await deps.resolveTargetPlacement(toGatewayId);
  if (placement === null) {
    return { error: `target gateway ${toGatewayId} has no durable placement` };
  }
  if (placement.ok === false) {
    const blocker = placement.blocker ? ` (${placement.blocker})` : "";
    return { error: `placement rejected for ${toGatewayId}: ${placement.reason}${blocker}` };
  }
  const cellError = checkMigrationTargetsCell(uid, user, source, toGatewayId, placement.agentStoreShardId);
  if (cellError !== null) return cellError;

  return {
    targets: {
      toGatewayId,
      toGatewayClass: placement.gatewayClass,
      ...(placement.ephemeralHome ? { toEphemeralHome: true as const } : {}),
      fromGatewayId: user.currentGatewayId,
      ...(source.gatewayClass ? { fromGatewayClass: source.gatewayClass } : {}),
      toRelease: placement.release,
      fromRelease: source.release,
      fromEpoch: source.epoch ?? 0,
      sourceAssignmentMode: source.assignmentMode ?? "assigned",
      ...(source.rootUpdatedAt !== undefined ? { sourceRootUpdatedAt: source.rootUpdatedAt } : {}),
      ...(source.agentStoreShardId !== undefined ? { sourceAgentStoreShardId: source.agentStoreShardId } : {}),
      ...(placement.agentStoreShardId !== undefined ? { targetAgentStoreShardId: placement.agentStoreShardId } : {}),
    },
  };
}

async function recordCutoverCommitted(
  deps: MigrateUserDeps,
  ctx: OperationContext,
): Promise<void> {
  if (!ctx.persistCutoverCommitted) return;
  try {
    await ctx.persistCutoverCommitted(deps.now());
  } catch (error) {
    deps.log(
      `[migrate-customer] ❌ cutover committed but could not be recorded — the serial lock stays held ` +
      `until this operation completes: ${errorMessage(error)}`,
    );
  }
}

function targetConvergence(sourceClass: GatewayClass | undefined): TargetSystemConfigConvergence {
  return sourceClass === "shared" ? "target-commit" : "source-commit";
}

function scheduleTransferDeps(
  deps: MigrateUserDeps,
  uid: string,
): Pick<UserMigrationV2RunDeps, "readScheduleTransfer" | "saveScheduleTransfer" | "recordScheduleRestore"> {
  return {
    readScheduleTransfer: (migrationId) => deps.readScheduleTransfer(uid, migrationId),
    saveScheduleTransfer: (doc) => deps.saveScheduleTransfer(uid, doc),
    recordScheduleRestore: (migrationId, restore) => deps.recordScheduleRestore(uid, migrationId, restore),
  };
}

async function readClaimedTargetSystemConfigCommit(
  deps: MigrateUserDeps,
  gatewayId: string,
  assertCurrent?: () => Promise<void>,
): Promise<string | null> {
  const commit = await deps.readGatewaySystemConfigCommit(gatewayId);
  await assertCurrent?.();
  return commit;
}

async function awaitTargetSystemConfigCommit(
  deps: MigrateUserDeps,
  gatewayId: string,
  assertCurrent?: () => Promise<void>,
): Promise<string | null> {
  const deadline = deps.now() + FRESH_TARGET_CONFIG_COMMIT_WAIT_MS;
  let commit = await readClaimedTargetSystemConfigCommit(deps, gatewayId, assertCurrent);
  if (commit) return commit;
  deps.log(`[migrate-customer] target ${gatewayId} has not accepted a system config commit yet; waiting up to ${FRESH_TARGET_CONFIG_COMMIT_WAIT_MS / 1000}s for its heartbeat`);
  while (deps.now() < deadline) {
    await deps.sleep(Math.min(TARGET_CONFIG_COMMIT_POLL_MS, deadline - deps.now()));
    commit = await readClaimedTargetSystemConfigCommit(deps, gatewayId, assertCurrent);
    if (commit) return commit;
  }
  return null;
}

function buildV2RunDeps(
  input: {
    deps: MigrateUserDeps;
    client: MigrationClient;
    ctx: OperationContext;
    automatic: boolean;
    operationId: string;
    uid: string;
    sourceGatewayId: string;
  },
): UserMigrationV2RunDeps {
  const { deps, client, ctx } = input;
  return {
    client,
    readCurrentGateway: async () => (await deps.readUser(input.uid))?.currentGatewayId ?? null,
    prepareRollbackTarget: async (gatewayId, slug) => {
      if (!deps.prepareMigrationAgentStores || !ctx.assertActiveClaim) throw new Error("Target cleanup requires claimed agent-store ownership preparation");
      await ctx.assertActiveClaim();
      await deps.prepareMigrationAgentStores(gatewayId, slug, { expectedUserUid: input.uid, assertCurrent: ctx.assertActiveClaim });
    },
    prepareRollbackSource: async (gatewayId, slug) => {
      if (!deps.prepareMigrationAgentStores || !ctx.assertActiveClaim) throw new Error("Source resume requires claimed agent-store ownership preparation");
      await ctx.assertActiveClaim();
      await deps.prepareMigrationAgentStores(gatewayId, slug, { expectedUserUid: input.uid, assertCurrent: ctx.assertActiveClaim });
    },
    ...scheduleTransferDeps(deps, input.uid),
    setMigrationPhase: (phase) => deps.setMigrationPhase?.({ uid: input.uid, sourceGatewayId: input.sourceGatewayId, operationId: input.operationId, phase }) ?? Promise.resolve(),
    readTargetSystemConfigCommit: (gatewayId) => awaitTargetSystemConfigCommit(deps, gatewayId, ctx.assertActiveClaim),
    commitCutover: async (commit) => {
      await deps.commitCutover({ ...commit, automatic: input.automatic });
      await recordCutoverCommitted(deps, ctx);
    },
    setAssignmentState: (assignment) =>
      deps.setAssignmentState({
        ...assignment,
        updatedByOperationId: input.operationId,
        automatic: input.automatic,
      }),
    log: deps.log,
    reportStep: async (rep: ReportedStep) => {
      await ctx.reportStep(reportedToOperationStep(rep, deps.now()));
    },
  };
}

interface PreparedMigration {
  uid: string;
  toGatewayId: string;
  user: UserGatewayInfo;
  migrationId: string;
  targets: MigrationTargets;
  projectCheckoutScope?: FleetBrokerProjectCheckoutScope;
  urls: Map<string, string>;
  sourcePreparationFenced?: true;
}

interface NativeReturnProvision {
  deps: MigrateUserDeps;
  ctx: OperationContext;
  op: Operation;
  operationId: string;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
  automatic: boolean;
  nativeReturn: NativeVmReturn;
}

type SourceAssignment = Omit<Parameters<MigrateUserDeps["setAssignmentState"]>[0], "state" | "createIfMissing">;

const NATIVE_RETURN_ACTIVATION_UNAVAILABLE = "native return source activation export unavailable: status 503";

async function nativeSourceActivationAvailable(input: NativeReturnProvision, client: MigrationClient): Promise<boolean> {
  if (input.op.schedulerHandoff?.forwardRecovery || input.nativeReturn.checkpointRequested) return true;
  const readiness = await client.sourceActivationReadiness({
    migrationId: input.migrationId, gatewayId: input.targets.fromGatewayId, slug: input.slug,
  });
  if (readiness === "unsupported") {
    input.deps.log(`[migrate-customer] ${input.targets.fromGatewayId} migrationId=${input.migrationId}: legacy guest lacks source activation readiness`);
  }
  return readiness === "ready";
}

async function runNativeReturn(input: NativeReturnProvision): Promise<OperationResult> {
  const { deps, targets, uid, slug, migrationId, automatic } = input;
  const baseClient = await gatewayClient(deps, [targets.fromGatewayId, targets.toGatewayId]);
  if (!await nativeSourceActivationAvailable(input, baseClient)) {
    const result = failure(NATIVE_RETURN_ACTIVATION_UNAVAILABLE, false);
    return input.op.schedulerHandoff === undefined
      ? { ...result, output: { gatewayCompatibilityPending: true } }
      : result;
  }
  const handoff = await persistNativeReturnHandoff(input);
  const assertClaim = input.ctx.assertActiveClaim;
  input = { ...input, ctx: { ...input.ctx, ...(assertClaim ? {
    assertActiveClaim: (allowCancelled = false) => assertClaim(allowCancelled || handoff.forwardRecovery !== undefined),
  } : {}) } };
  const progress = migrateUserProgress(input);
  const ctx = destinationProgressContext(input.ctx, progress);
  deps.log(
    `[migrate-customer] ${targets.fromGatewayId} → ${targets.toGatewayId} slug=${slug}: ` +
    "native-return",
  );
  const client = withImportProgress(baseClient, progress);
  const step = async (name: string, action: () => Promise<unknown>): Promise<void> => {
    await reportNativeReturnStep(deps, ctx, name, action);
  };
  const sourceAssignment: SourceAssignment = {
    gatewayId: targets.fromGatewayId,
    uid,
    slug,
    epoch: targets.fromEpoch,
    updatedByOperationId: input.operationId,
    automatic,
  };
  let sourceFenced = false;
  try {
    if (!handoff.forwardRecovery) {
      await deps.setMigrationPhase?.({ uid, sourceGatewayId: targets.fromGatewayId, operationId: input.operationId, phase: "preparing" });
      await step("keys-sync-state", () => client.transferState({
        migrationId, slug, fromGatewayId: targets.fromGatewayId, toGatewayId: targets.toGatewayId, mode: "keys",
      }));
      await deps.setMigrationPhase?.({ uid, sourceGatewayId: targets.fromGatewayId, operationId: input.operationId, phase: "waiting" });
      await step("wait-for-active-work", () => client.quiesce({ migrationId, gatewayId: targets.fromGatewayId, slug, timeoutMs: 30_000, stopMattermost: false }));
      await deps.setMigrationPhase?.({ uid, sourceGatewayId: targets.fromGatewayId, operationId: input.operationId, phase: "transferring" });
      await deps.setAssignmentState({
        ...sourceAssignment,
        state: "quiescing",
        createIfMissing: targets.sourceAssignmentMode === "unassigned-live",
      });
      sourceFenced = true;
    } else {
      await input.ctx.assertActiveClaim!(true);
      await step("keys-sync-state", () => client.transferState({
        migrationId, slug, fromGatewayId: targets.fromGatewayId, toGatewayId: targets.toGatewayId, mode: "keys",
      }));
    }
    await closeSourceForNativeReturnProvision(input, client, step, handoff);
    await step("cutover-firestore", async () => {
      await assertLiveHandoffOpenClawBuild(deps, targets);
      await deps.commitCutover({
        uid,
        slug,
        toGatewayId: targets.toGatewayId,
        fromGatewayId: targets.fromGatewayId,
        flipMirror: targets.fromGatewayId !== targets.toGatewayId,
        automatic,
      });
      await recordCutoverCommitted(deps, ctx);
    });
  } catch (error) {
    if (handoff.forwardRecovery) {
      const current = await deps.readUser(uid);
      if (current?.currentGatewayId === targets.toGatewayId) {
        return completeNativeReturn(deps, ctx, input.nativeReturn, { ...targets, uid, migrationId, slug, handoff, operation: input.op });
      }
      return failure(`migration forward recovery pending: status 503: ${errorMessage(error)}`, false);
    }
    if (error instanceof MigrationDrainPendingError) {
      return deferNativeReturnProvision(input, client, sourceAssignment, handoff, sourceFenced);
    }
    const settled = await settleNativeReturnAfterFailure(input, ctx, input.nativeReturn, handoff);
    if (settled) return settled;
    return rollbackNativeReturnProvision({ deps, ctx, client, handoff, sourceAssignment, migrationId, slug, error, toGatewayId: targets.toGatewayId });
  }
  return completeNativeReturn(deps, ctx, input.nativeReturn, { ...targets, uid, migrationId, slug, handoff, operation: input.op });
}

async function deferNativeReturnProvision(
  input: NativeReturnProvision,
  client: MigrationClient,
  sourceAssignment: SourceAssignment,
  handoff: SchedulerHandoffState | null,
  sourceFenced: boolean,
): Promise<OperationResult> {
  const { deps, targets, uid, slug, migrationId, operationId } = input;
  await input.nativeReturn.release();
  if (sourceFenced && handoff) {
    const failure = await reopenSourceScheduler(deps, client, handoff, input.ctx);
    if (failure) return { steps: [], success: false, rolledBack: false, error: failure };
  }
  try {
    await runReleasedNativeSource(deps, input.ctx, targets.fromGatewayId, slug,
      () => client.resume({ migrationId, gatewayId: targets.fromGatewayId, slug }));
  } catch (error) {
    return failure(`native return deferral pending: ${errorMessage(error)}`, false);
  }
  if (sourceFenced) await restoreSourceServing(deps, { ...sourceAssignment, state: "serving", createIfMissing: false });
  await deps.setMigrationPhase?.({ uid, sourceGatewayId: targets.fromGatewayId, operationId, phase: "waiting" });
  return { steps: [], success: false, waitingForUserIdle: true, rolledBack: false };
}

function nativeSourceFlushedCheckpoint(handoff: SchedulerHandoffState, sourceEpoch: number): NonNullable<SchedulerHandoffState["forwardRecovery"]> {
  const { sourceReconcile, offlineSourceRecovery } = handoff.forwardRecovery ?? {};
  return { schemaVersion: 1, phase: "source-flushed", sourceEpoch,
    ...(sourceReconcile && { sourceReconcile }), ...(offlineSourceRecovery && { offlineSourceRecovery }) };
}

async function closeSourceForNativeReturnProvision(
  input: NativeReturnProvision,
  client: MigrationClient,
  step: (name: string, action: () => Promise<unknown>) => Promise<void>,
  handoff: SchedulerHandoffState | null,
): Promise<void> {
  const { targets, slug, migrationId } = input;
  if (!handoff) throw new Error("native return requires a durable scheduler handoff");
  if (!input.ctx.assertActiveClaim || !input.ctx.persistSchedulerHandoff) {
    throw new Error("native return forward recovery requires strict claimed persistence");
  }
  const recovering = handoff.forwardRecovery !== undefined;
  const stageScheduler = () => step("stage-scheduler", () => stagePortableSchedules(input.deps, client, handoff));
  if (!recovering) {
    await quiesceNativeReturnSource(input, client, step, handoff);
    await input.ctx.assertActiveClaim();
    await stageScheduler();
    if (!input.nativeReturn.checkpointRequested) {
      await step("flush-source", () => client.flushGateway({
        migrationId,
        gatewayId: targets.fromGatewayId,
        slug,
        reason: "native-return",
      }));
    }
    if (!await nativeSourceActivationAvailable(input, client)) {
      throw new Error(NATIVE_RETURN_ACTIVATION_UNAVAILABLE);
    }
  }
  await input.ctx.assertActiveClaim(recovering);
  const placement = await input.deps.resolveSourcePlacement(input.uid, targets.fromGatewayId);
  const owner = await input.deps.readUser(input.uid);
  if (!placement || (placement.epoch ?? 0) !== targets.fromEpoch ||
      owner?.currentGatewayId !== targets.fromGatewayId || owner.slug !== slug) {
    throw new Error("native return forward recovery placement changed; source remains fenced");
  }
  assertForwardRecoveryScope(targets);
  handoff.forwardRecovery = nativeSourceFlushedCheckpoint(handoff, targets.fromEpoch);
  await input.ctx.persistSchedulerHandoff(handoff);
  await step("transfer-agent-store", async () => {
    await assertLiveHandoffOpenClawBuild(input.deps, targets);
    const transferred = await client.transferState({
      migrationId, slug, fromGatewayId: targets.fromGatewayId, toGatewayId: targets.toGatewayId,
      mode: "final", includeActivationManifest: true,
    });
    if (transferred.imported !== true || transferred.migrationId !== migrationId || transferred.slug !== slug) {
      throw new Error("Native PostgreSQL agent-store handoff was not confirmed");
    }
  });
  if (recovering) await stageScheduler();
  await input.deps.setMigrationPhase?.({
    uid: input.uid, sourceGatewayId: targets.fromGatewayId, operationId: input.operationId, phase: "checkpointing",
  });
  await step("request-native-checkpoint", input.nativeReturn.requestCheckpoint);
}

async function quiesceNativeReturnSource(
  input: NativeReturnProvision,
  client: MigrationClient,
  step: (name: string, action: () => Promise<unknown>) => Promise<void>,
  handoff: SchedulerHandoffState,
): Promise<void> {
  const { targets, slug, migrationId, uid, operationId, op, ctx } = input;
  const gatewayId = targets.fromGatewayId;
  const quiesce = () => client.quiesce({
    migrationId, gatewayId, slug, schedulerHandoff: true, schedulerMigrationId: handoff.migrationId, retainNonportable: true,
  });
  try {
    await step(SOURCE_QUIESCE_STEP, quiesce);
  } catch (error) {
    const hold = reportedAbandonedNativeScheduler(error, { gatewayId, slug, operationId });
    const recover = input.deps.recoverAbandonedNativeScheduler;
    const assertActiveClaim = ctx.assertActiveClaim;
    if (!hold || !recover || !assertActiveClaim) throw error;
    await step("recover-abandoned-native-scheduler", () => recover({
      fromGatewayId: gatewayId, toGatewayId: targets.toGatewayId, uid, slug, operationId,
      claimedStartedAt: op.startedAt, sourceEpoch: targets.fromEpoch, hold,
    }, client.scheduler, assertActiveClaim));
    await step(SOURCE_QUIESCE_STEP, quiesce);
  }
}

async function settleNativeReturnAfterFailure(
  input: NativeReturnProvision,
  ctx: OperationContext,
  native: NativeVmReturn,
  handoff: SchedulerHandoffState | null,
): Promise<OperationResult | null> {
  const { deps, targets, uid, slug, migrationId } = input;
  const current = await deps.readUser(uid);
  if (current?.currentGatewayId === targets.toGatewayId) {
    return completeNativeReturn(deps, ctx, native, { ...targets, uid, migrationId, slug, handoff, operation: input.op });
  }
  if (current?.currentGatewayId !== targets.fromGatewayId) {
    throw new Error("native return ownership changed; checkpoint retained");
  }
  await native.release();
  return null;
}

async function rollbackNativeReturnProvision(input: {
  deps: MigrateUserDeps;
  ctx: OperationContext;
  client: MigrationClient;
  handoff: SchedulerHandoffState | null;
  sourceAssignment: SourceAssignment;
  migrationId: string;
  slug: string;
  error: unknown;
  toGatewayId: string;
}): Promise<OperationResult> {
  const { deps, client, handoff, migrationId, slug } = input;
  try {
    await input.ctx.assertActiveClaim?.();
    await client.abortImport({ migrationId, gatewayId: input.toGatewayId, slug, mode: "final" });
    await client.unmount({ migrationId, gatewayId: input.toGatewayId, slug });
  } catch (error) {
    return failure(`${errorMessage(input.error)}; Target agent-store cleanup pending: ${errorMessage(error)}`, false);
  }
  const cause = errorMessage(input.error);
  if (handoff) {
    const abortFailed = await abortStagedSchedules(deps, client, handoff);
    if (abortFailed) return failure(`${cause}; ${abortFailed}`, false);
  }
  try {
    if (handoff) {
      const unreleased = await reopenSourceScheduler(deps, client, handoff, input.ctx);
      if (unreleased) return failure(`${cause}; ${unreleased}`, false);
    }
    await runReleasedNativeSource(deps, input.ctx, input.sourceAssignment.gatewayId, slug,
      () => client.resume({ migrationId, gatewayId: input.sourceAssignment.gatewayId, slug }));
    await restoreSourceServing(deps, { ...input.sourceAssignment, state: "serving", createIfMissing: false });
    return { steps: [], success: false, error: cause, rolledBack: true };
  } catch (error) {
    return failure(`${cause}; native return source recovery pending: ${errorMessage(error)}`, false);
  }
}

async function persistNativeReturnHandoff(input: {
  deps: MigrateUserDeps;
  ctx: OperationContext;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
  op: Operation;
}): Promise<SchedulerHandoffState> {
  if (!input.ctx.persistSchedulerHandoff) throw new Error("scheduler handoff persistence is required");
  const handoff: SchedulerHandoffState = input.op.schedulerHandoff?.forwardRecovery !== undefined ? input.op.schedulerHandoff : {
    migrationId: claimSchedulerMigrationId(input.migrationId, input.op),
    fromGatewayId: input.targets.fromGatewayId,
    toGatewayId: input.targets.toGatewayId,
    uid: input.uid,
    slug: input.slug,
  };
  await input.ctx.persistSchedulerHandoff({ ...handoff });
  return handoff;
}

async function gatewayClient(deps: MigrateUserDeps, gatewayIds: string[], allowUnready = false): Promise<MigrationClient> {
  const urls = new Map(await Promise.all(
    gatewayIds.map(async (gatewayId) => [gatewayId, (allowUnready ? await deps.resolveGatewayUrl(gatewayId, { allowUnready }) : await deps.resolveGatewayUrl(gatewayId))] as const),
  ));
  return clientForResolvedGateways(deps, urls);
}

function clientForResolvedGateways(deps: MigrateUserDeps, urls: ReadonlyMap<string, string>): MigrationClient {
  return deps.buildClient((transportId) => {
    const url = urls.get(transportId);
    if (!url) throw new Error(`migration client called with unexpected gatewayId: ${transportId}`);
    return url;
  });
}

function schedulerRetirementClient(client: MigrationClient, deps: MigrateUserDeps, target: NativeSchedulerRetirementInput): MigrationClient {
  const scheduler: MigrationClient["scheduler"] = async request => {
    if (request.phase === "stage" && request.gatewayId === target.gatewayId) await retireTargetNativeScheduler(deps, client, target);
    return client.scheduler(request);
  };
  return { ...client, scheduler };
}

async function retireTargetNativeScheduler(deps: MigrateUserDeps, client: MigrationClient, input: NativeSchedulerRetirementInput): Promise<void> {
  await deps.retireNativeSchedulerBeforeStage(input, params => client.scheduler(params));
}

function retainedJobIds(snapshot: unknown): string[] {
  const ids = (snapshot as { retainedJobIds?: unknown } | null | undefined)?.retainedJobIds;
  if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) {
    throw new Error("partial scheduler export did not report which jobs it retained");
  }
  return ids as string[];
}

async function stagePortableSchedules(
  deps: MigrateUserDeps,
  client: MigrationClient,
  handoff: SchedulerHandoffState,
): Promise<void> {
  const { migrationId, slug } = handoff;
  let targetRequesterProfileId: string | null | undefined;
  if (!handoff.forwardRecovery) {
    try {
      const requester = await client.scheduler({ migrationId, slug, gatewayId: handoff.toGatewayId, phase: "stage-requester" });
      targetRequesterProfileId = requester.stageRequesterProfileId;
    } catch (error) {
      if (!(error instanceof MigrationRpcError) || error.status !== 400 ||
          (error.details as { error?: unknown } | undefined)?.error !== "invalid scheduler migration request") throw error;
      deps.log(`[migrate-customer] native return ${slug}: ${handoff.toGatewayId} does not report the scheduler requester`);
    }
  }
  const exported = await client.scheduler({
    migrationId, slug, gatewayId: handoff.fromGatewayId, phase: "export", retainNonportable: true,
    ...(targetRequesterProfileId === undefined ? {} : { targetRequesterProfileId }),
  });
  const retained = retainedJobIds(exported.snapshot);
  await client.scheduler({
    migrationId, slug, gatewayId: handoff.toGatewayId, phase: "stage", agentIds: exported.agentIds, snapshot: exported.snapshot,
  });
  deps.log(
    `[migrate-customer] native return ${slug}: portable schedules of ${exported.agentIds.join(", ")} staged on ${handoff.toGatewayId}; ` +
    `nonportable jobs left dormant on ${handoff.fromGatewayId}: ${retained.length ? retained.join(", ") : "none"}`,
  );
}

async function abortStagedSchedules(
  deps: MigrateUserDeps,
  client: MigrationClient,
  handoff: SchedulerHandoffState,
): Promise<string | null> {
  try {
    await client.scheduler({ migrationId: handoff.migrationId, slug: handoff.slug, gatewayId: handoff.toGatewayId, phase: "abort" });
    return null;
  } catch (abortError) {
    const message = `target scheduler abort unconfirmed on ${handoff.toGatewayId}, source left closed: ${errorMessage(abortError)}`;
    deps.log(`[migrate-customer] ⚠ native return ${handoff.slug}: ${message}`);
    return message;
  }
}

async function reopenSourceScheduler(
  deps: MigrateUserDeps,
  client: MigrationClient,
  handoff: SchedulerHandoffState,
  ctx: OperationContext,
): Promise<string | null> {
  try {
    const resume = () => client.scheduler({ migrationId: handoff.migrationId, slug: handoff.slug, gatewayId: handoff.fromGatewayId, phase: "resume" });
    await runReleasedNativeSource(deps, ctx, handoff.fromGatewayId, handoff.slug, resume);
    return null;
  } catch (resumeError) {
    const message = `scheduler fence ${handoff.migrationId} on ${handoff.fromGatewayId} not released: ${errorMessage(resumeError)}`;
    deps.log(`[migrate-customer] ⚠ native return ${handoff.slug}: ${message}`);
    return message;
  }
}

async function activateSharedSchedules(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  handoff: SchedulerHandoffState,
): Promise<void> {
  await ctx.assertActiveClaim?.();
  const target = await gatewayClient(deps, [handoff.toGatewayId]);
  await target.scheduler({ migrationId: handoff.migrationId, slug: handoff.slug, gatewayId: handoff.toGatewayId, phase: "activate" });
}

function logFencedSchedulerRetirement(deps: MigrateUserDeps, handoff: SchedulerHandoffState, cause: string): void {
  deps.log(
    `[migrate-customer] ⚠ native return ${handoff.slug}: the VM's schedules were not retired before it parked; ` +
    `its exported copies stay fenced under ${handoff.migrationId} on ${handoff.fromGatewayId} for automatic retirement on the next native activation: ${cause}`,
  );
}

interface MigrationExecutionInput {
  deps: MigrateUserDeps;
  ctx: OperationContext;
  op: Operation;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
  automatic: boolean;
}

function migrateUserProgress(input: Pick<MigrationExecutionInput, "deps" | "op" | "slug" | "migrationId"> & {
  targets: Pick<MigrationTargets, "fromGatewayId" | "toGatewayId">;
}) {
  const { deps, op, targets, slug, migrationId } = input;
  const attempt = (op.attempts ?? 0) + 1;
  const scope = { operationId: op.id, migrationId, attempt, builderSlug: slug, category: "migration",
    gatewayId: targets.toGatewayId, sourceGateway: targets.fromGatewayId, targetGateway: targets.toGatewayId };
  return createMigrationProgress({
    now: deps.now,
    log: (message) => withLogContext(scope, () => deps.log(message)),
    send: (event) => deps.reportMigrationProgress(targets.toGatewayId, {
      ...event, migrationId, slug, source: targets.fromGatewayId,
    }),
    persist: (event) => deps.recordMigrationProgress({
      operation: op,
      event: { ...event, migrationId, slug, source: targets.fromGatewayId, attempt },
    }),
  });
}

function destinationProgressContext(ctx: OperationContext, progress: ReturnType<typeof createMigrationProgress>): OperationContext {
  return {
    ...ctx,
    reportStep: async (step) => {
      await ctx.reportStep(step);
      await progress.report(step.name, step.status, step.status === "running" ? step.startedAt : step.completedAt);
    },
  };
}

function withImportProgress(client: MigrationClient, progress: ReturnType<typeof createMigrationProgress>): MigrationClient {
  return {
    ...client,
    transferState: input => client.transferState(input.mode === "final" ? {
      ...input,
      reportImport: (status, at) => progress.report("target-import-and-activation", status, at),
    } : input),
  };
}

async function reportNativeReturnStep<T>(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  name: string,
  action: () => Promise<T>,
): Promise<T> {
  await ctx.reportStep(reportedToOperationStep({ name, status: "running" }, deps.now()));
  let result: T;
  try {
    result = await action();
  } catch (error) {
    await ctx.reportStep(reportedToOperationStep(
      { name, status: error instanceof MigrationDrainPendingError ? "skipped" : "failed", error: errorMessage(error) },
      deps.now(),
    ));
    throw error;
  }
  await ctx.reportStep(reportedToOperationStep({ name, status: "done" }, deps.now()));
  return result;
}

// The user stays quiescing (the edge answers 503) until a retry re-drives
// the migration, so a failure here is loud.
async function restoreSourceServing(
  deps: MigrateUserDeps,
  assignment: Parameters<MigrateUserDeps["setAssignmentState"]>[0],
): Promise<void> {
  try {
    await deps.setAssignmentState(assignment);
  } catch (error) {
    deps.log(
      `[migrate-customer] ❌ FAILED to restore assignment serving for uid=${assignment.uid} ` +
      `on ${assignment.gatewayId}: ${errorMessage(error)} — the user stays quiescing`,
    );
    throw error;
  }
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function failure(error: string, rolledBack?: false): OperationResult {
  return {
    steps: [],
    success: false,
    error,
    ...(rolledBack === false ? { rolledBack } : {}),
  };
}

function migrationRequest(input: MigrateUserInput):
  | { uid: string; toGatewayId: string }
  | { error: string } {
  if (typeof input.uid !== "string" || input.uid.length === 0) {
    return { error: "missing uid in op.input" };
  }
  if (typeof input.toGatewayId !== "string" || input.toGatewayId.length === 0) {
    return { error: "missing toGatewayId in op.input" };
  }
  return { uid: input.uid, toGatewayId: input.toGatewayId };
}

function durableMigrationTargets(state: UserMigrationV2State): MigrationTargets {
  return {
    toGatewayId: state.targetGatewayId,
    toGatewayClass: state.targetRootFence.gatewayClass,
    fromGatewayId: state.sourceGatewayId,
    toRelease: state.targetRelease,
    fromRelease: state.sourceRelease,
    fromEpoch: state.sourceEpoch,
    sourceAssignmentMode: state.sourceAssignmentMode,
  };
}

function terminalDurableMigrationResult(
  deps: MigrateUserDeps,
  op: Operation,
  input: MigrateUserInput,
  request: { uid: string; toGatewayId: string },
): OperationResult | null {
  const state = op.userMigrationV2;
  if (state?.phase !== "complete" && state?.phase !== "aborted") return null;
  const scopeChanged = [
    state.operationId !== op.id,
    state.migrationId !== deps.genMigrationId(op.id),
    state.uid !== request.uid,
    state.targetGatewayId !== request.toGatewayId,
    typeof input.fromGatewayId === "string" &&
      input.fromGatewayId !== state.sourceGatewayId,
  ].some(Boolean);
  if (scopeChanged) return failure("durable user migration V2 input changed");
  return state.phase === "complete"
    ? { steps: [], success: true, rolledBack: false }
    : {
        steps: [],
        success: false,
        error: state.abortReason ?? "user migration V2 aborted",
        rolledBack: true,
      };
}

function resumeDurableMigration(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
): Promise<OperationResult> | null {
  const state = op.userMigrationV2;
  if (!state) return null;
  return runOrdinaryMigrationV2({
    op,
    ctx,
    deps,
    targets: durableMigrationTargets(state),
    uid: state.uid,
    slug: state.slug,
    migrationId: state.migrationId,
  });
}

async function executeNativeReturn(input: MigrationExecutionInput & {
  durable: boolean;
  nativeReturn: NativeVmReturn;
}): Promise<OperationResult> {
  if (input.durable) throw new Error("native VM returns require a Shared target");
  return runNativeReturn({
    deps: input.deps,
    ctx: input.ctx,
    op: input.op,
    operationId: input.op.id,
    targets: input.targets,
    uid: input.uid,
    slug: input.slug,
    migrationId: input.migrationId,
    automatic: input.automatic,
    nativeReturn: input.nativeReturn,
  });
}

async function runReleasedNativeSource(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  gatewayId: string,
  slug: string,
  call: () => Promise<unknown>,
): Promise<void> {
  const deadline = deps.now() + MIGRATION_QUIESCE_TIMEOUT_MS;
  while (true) {
    await ctx.assertActiveClaim?.();
    try {
      await call();
    } catch (error) {
      const unavailable = error instanceof MigrationTransportError ||
        (error instanceof MigrationRpcError && [502, 503, 504].includes(error.status ?? 0)) ||
        (error instanceof MigrationRpcError && error.status === 500 && /WS open failed|socket closed before connect response/i.test(error.message)) ||
        isTargetSchedulerNotReady(error);
      if (!unavailable) throw error;
      if (deps.now() >= deadline) {
        throw new Error(`native source ${gatewayId} did not resume after checkpoint release (timed out): ${errorMessage(error)}`);
      }
      deps.log(`native return ${slug}: waiting for released source ${gatewayId}: ${errorMessage(error)}`);
      await deps.sleep(Math.min(DEFAULT_AGENT_ATTACH_POLL_MS, deadline - deps.now()));
      continue;
    }
    await ctx.assertActiveClaim?.();
    return;
  }
}

async function completeNativeReturn(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  native: NativeVmReturn,
  input: NativeReturnTarget & { handoff: SchedulerHandoffState | null; operation: Operation },
): Promise<OperationResult> {
  try {
    await reportNativeReturnStep(deps, ctx, "checkpoint-native-computer", native.awaitCheckpoint);
    try {
      await ctx.assertUserRestoreSettled?.();
    } catch (error) {
      if (!(error instanceof PendingUserRestoreError)) throw error;
      await resumeDispatchedSharedRestore(deps, ctx, input);
      await ctx.assertUserRestoreSettled?.();
    }
    await reportNativeReturnStep(deps, ctx, "release-native-writers", native.releaseWriterHold);
    const park = await closeLiveNativeSource(deps, ctx, native, input);
    const parked = await reportNativeReturnStep(deps, ctx, "park-native-computer", () => native.park(park));
    logNativePark(deps, input, parked);
    if (input.handoff) {
      const handoff = input.handoff;
      await reportNativeReturnStep(deps, ctx, ACTIVATE_SCHEDULER_STEP, () => activateSharedSchedules(deps, ctx, handoff));
    }
    await reportNativeReturnStep(deps, ctx, TARGET_VERIFY_STEP, () => verifyNativeReturnTarget(deps, input));
    await native.acknowledgeCompletedSchedulerHandoff();
    return { steps: [], success: true, rolledBack: false, output: { nativeSourcePark: { ...parked } } };
  } catch (error) {
    return failure(`native return completion pending: status 503: ${errorMessage(error)}`, false);
  }
}

async function closeLiveNativeSource(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  native: NativeVmReturn,
  input: NativeReturnTarget & { handoff: SchedulerHandoffState | null },
): Promise<NativeSourcePark> {
  const { handoff, slug, fromGatewayId } = input;
  const status = await native.sourceVmStatus();
  if (status !== "RUNNING") {
    const reason = `source VM is ${status ?? "absent"}`;
    deps.log(`native return ${slug}: ${reason}; scheduler retire and unmount RPCs skipped`);
    if (handoff) logFencedSchedulerRetirement(deps, handoff, reason);
    return { mode: "stop", reason };
  }
  let schedulesRetired = false;
  try {
    const live = await gatewayClient(deps, [fromGatewayId]);
    if (handoff) {
      await reportNativeReturnStep(deps, ctx, "retire-source-scheduler", () => runReleasedNativeSource(deps, ctx, fromGatewayId, slug,
        () => live.scheduler({ migrationId: handoff.migrationId, slug, gatewayId: fromGatewayId, phase: "retire" })));
      schedulesRetired = true;
    }
    await reportNativeReturnStep(deps, ctx, "unmount-source", () => runReleasedNativeSource(deps, ctx, fromGatewayId, slug,
      () => live.unmount({ migrationId: input.migrationId, gatewayId: fromGatewayId, slug })));
    return { mode: "suspend" };
  } catch (error) {
    await ctx.assertActiveClaim?.();
    const reason = `live source cleanup failed: ${errorMessage(error)}`;
    deps.log(`[migrate-customer] ⚠ native return ${slug}: ${reason}; stopping ${fromGatewayId} instead of suspending it`);
    if (handoff && !schedulesRetired) logFencedSchedulerRetirement(deps, handoff, reason);
    return { mode: "stop", reason };
  }
}

function logNativePark(deps: MigrateUserDeps, input: NativeReturnTarget, parked: NativeReturnPark): void {
  deps.log(parked.stopReason === undefined
    ? `native return ${input.slug}: source ${input.fromGatewayId} ${parked.parked} for reuse`
    : `[migrate-customer] ⚠ native return ${input.slug}: source ${input.fromGatewayId} ${parked.parked} instead of suspended: ${parked.stopReason}`);
}

interface NativeReturnTarget {
  uid: string;
  fromGatewayId: string;
  toGatewayId: string;
  slug: string;
  migrationId: string;
}

async function withAssignedSharedRestoreFence(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  input: NativeReturnTarget,
  work: () => Promise<void>,
): Promise<void> {
  if (!ctx.assertActiveClaim) throw new Error("Shared restore requires an active operation claim check");
  if (!ctx.withUserRestoreFence) throw new Error("Shared restore requires durable assignment coordination");
  const placement = await deps.resolveSourcePlacement(input.uid, input.toGatewayId);
  if (placement?.epoch === undefined) throw new Error("Shared restore requires an assigned epoch");
  await ctx.assertActiveClaim();
  await ctx.withUserRestoreFence({
    uid: input.uid, slug: input.slug, gatewayId: input.toGatewayId,
    fromGatewayId: input.fromGatewayId, assignmentEpoch: placement.epoch, resume: true,
  }, work);
  await ctx.assertActiveClaim();
  const owner = await deps.readUser(input.uid);
  if (owner?.slug !== input.slug || owner.currentGatewayId !== input.toGatewayId) {
    throw new Error("Shared restore owner changed before verification");
  }
}

async function resumeDispatchedSharedRestore(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  input: NativeReturnTarget,
): Promise<void> {
  const url = await deps.resolveGatewayUrl(input.toGatewayId);
  const snapshot = await deps.readUserSnapshot(input.uid, input.toGatewayId);
  if (!snapshot || snapshot.uid !== input.uid || snapshot.slug !== input.slug ||
      snapshot.gatewayId !== input.toGatewayId || snapshot.status !== "complete") {
    throw new Error("Shared restore snapshot no longer proves the assigned complete owner");
  }
  await withAssignedSharedRestoreFence(deps, ctx, input, () => reportNativeReturnStep(deps, ctx, "restore-target", async () => {
    const result = await deps.buildClient(() => url).restoreTarget({
      migrationId: input.migrationId, gatewayId: input.toGatewayId,
      uid: input.uid, slug: input.slug, snapshot, resume: true,
    });
    if (result.restored !== true || result.migrationId !== input.migrationId || result.slug !== input.slug) {
      throw new Error("Shared restore did not confirm the matching migration");
    }
  }));
}

function defaultAgentAttachInProgress(error: unknown): boolean {
  return error instanceof MigrationRpcError && error.code === MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS;
}

async function verifyNativeReturnTarget(
  deps: MigrateUserDeps,
  input: { toGatewayId: string; slug: string; migrationId: string; allowUnready?: true },
): Promise<void> {
  const url = input.allowUnready
    ? await deps.resolveGatewayUrl(input.toGatewayId, { allowUnready: true }) : await deps.resolveGatewayUrl(input.toGatewayId);
  const client = deps.buildClient(() => url);
  const deadline = deps.now() + ADD_USER_DEADLINE_MS;
  for (;;) {
    try {
      const result = await client.verifyTarget({
        migrationId: input.migrationId, gatewayId: input.toGatewayId, slug: input.slug,
      });
      if (!result.ready) throw new Error(`Shared agent ${input.slug} is not ready`);
      return;
    } catch (error) {
      if (!defaultAgentAttachInProgress(error) || deps.now() >= deadline) throw error;
      deps.log(`native return ${input.slug}: ${input.toGatewayId} is still attaching the agent; verifying again`);
      await deps.sleep(DEFAULT_AGENT_ATTACH_POLL_MS);
    }
  }
}

async function finishNativeReturnAfterCutover(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  user: UserGatewayInfo,
  request: { uid: string; toGatewayId: string },
): Promise<OperationResult | null> {
  if (typeof op.input.fromGatewayId !== "string") return null;
  const fromGatewayId = op.input.fromGatewayId;
  const native = await deps.prepareNativeVmReturn({
    fromGatewayId, toGatewayId: user.currentGatewayId, uid: request.uid, slug: user.slug, operationId: op.id, claimedStartedAt: op.startedAt,
  });
  if (!native) return null;
  const handoff = op.schedulerHandoff ?? null;
  if (handoff && (
    handoff.uid !== request.uid || handoff.slug !== user.slug ||
    handoff.fromGatewayId !== fromGatewayId || handoff.toGatewayId !== user.currentGatewayId
  )) {
    return failure("scheduler handoff scope changed after cutover", false);
  }
  const migrationId = deps.genMigrationId(op.id);
  const targets = { fromGatewayId, toGatewayId: user.currentGatewayId };
  const progressCtx = destinationProgressContext(ctx, migrateUserProgress({ deps, op, targets, slug: user.slug, migrationId }));
  return completeNativeReturn(deps, progressCtx, native, {
    uid: request.uid, ...targets, slug: user.slug, migrationId, handoff, operation: op,
  });
}

async function completeSchedulerHandoff(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  user: UserGatewayInfo,
  request: { uid: string; toGatewayId: string },
): Promise<OperationResult> {
  const handoff = op.schedulerHandoff!;
  if (handoff.uid !== request.uid || handoff.slug !== user.slug || handoff.toGatewayId !== request.toGatewayId) {
    return failure("scheduler handoff scope changed after cutover", false);
  }
  const migrationId = deps.genMigrationId(op.id);
  if (handoff.stageAfterCutover && !handoff.forwardRecovery && handoff.fromGatewayId.startsWith("shared-")) {
    try {
      if (typeof op.startedAt === "number" && await deps.readExcludedDisklessActivation?.({
        uid: request.uid, slug: user.slug, gatewayId: request.toGatewayId,
        claim: { operationId: op.id, startedAt: op.startedAt },
      })) return { ...failure(DISKLESS_ACTIVATION_WRITER_EXCLUDED, false), failedAfterCutover: true };
      const client = await gatewayClient(deps, [handoff.toGatewayId]);
      await client.resume({ migrationId, gatewayId: handoff.toGatewayId, slug: handoff.slug, role: "target" });
      const expectedSystemConfigCommit = await awaitTargetSystemConfigCommit(deps, handoff.toGatewayId, ctx.assertActiveClaim);
      if (!expectedSystemConfigCommit) throw new Error(`target ${handoff.toGatewayId} has no accepted system config commit to converge ${handoff.slug} on`);
      await client.flushGateway({ migrationId, gatewayId: handoff.toGatewayId, slug: handoff.slug, reason: "migration-converge", expectedSystemConfigCommit });
    } catch (error) {
      return failure(`migration cutover committed; destination recovery pending: status 503: ${errorMessage(error)}`, false);
    }
  }
  const restored: ScheduleRestoreOutcome[] = [];
  try {
    if (handoff.scheduleTransfer) restored.push(await restoreSchedulesAfterCutover(deps, op, ctx, handoff, migrationId));
    else await finishLegacySchedulerHandoff(deps, op, handoff);
  } catch (error) {
    return failure(`migration cutover committed; destination recovery pending: status 503: ${errorMessage(error)}`, false);
  }
  await unmountSourceAfterCutover(deps, { migrationId, slug: handoff.slug, gatewayId: handoff.fromGatewayId });
  return scheduleRestoreResult(deps, op, handoff, restored);
}

type UnreleasedSchedulerFence = Extract<SchedulerFenceOutcome, { outcome: "kept" | "failed" }>;

interface ScheduleRestoreOutcome {
  unrestored: ScheduleRestoreFailure[];
  unreleased: UnreleasedSchedulerFence[];
}

function scheduleRestoreResult(
  deps: MigrateUserDeps, op: Operation, handoff: SchedulerHandoffState, restored: readonly ScheduleRestoreOutcome[],
): OperationResult {
  const gatewayId = handoff.toGatewayId;
  const unrestored = restored.flatMap(outcome => outcome.unrestored);
  const unreleased = restored.flatMap(outcome => outcome.unreleased);
  if (unrestored.length === 0 && unreleased.length === 0) return { steps: [], success: true, rolledBack: false };
  const output = {
    ...(unrestored.length > 0 ? { scheduleRestoreFailures: unrestored.map(({ name, agentId, sourceJobId, error }) =>
      ({ gatewayId, agentId, sourceJobId, job: name, error })) } : {}),
    ...(unreleased.length > 0
      ? { unreleasedSchedulerFences: unreleased.map(fence => ({ gatewayId, agentId: fence.agentId, holder: fence.holder, reason: fenceReason(fence) })) } : {}),
  };
  if (handoff.stageAfterCutover !== true) return { steps: [], success: true, rolledBack: false, output };
  const error = `schedules were not restored after the cutover onto ${gatewayId}: ` +
    `${unrestored.length} ${unrestored.length === 1 ? "schedule" : "schedules"} not restored, ` +
    `${unreleased.length} scheduler ${unreleased.length === 1 ? "fence" : "fences"} kept`;
  deps.log(`[migrate-customer] ❌ ${handoff.slug}: ${error} op=${op.id}`);
  return { steps: [], success: false, rolledBack: false, failedAfterCutover: true, error, output };
}

function fenceReason(fence: UnreleasedSchedulerFence): string {
  return fence.outcome === "kept" ? fence.reason : fence.error;
}

function schedulerHandoffDeps(
  deps: MigrateUserDeps, op: Operation, ctx: OperationContext, handoff: SchedulerHandoffState, restored: ScheduleRestoreOutcome[],
): Pick<UserMigrationV2RunDeps, "finishSchedulerHandoff"> {
  return { finishSchedulerHandoff: async () => {
    if (handoff.scheduleTransfer) restored.push(await restoreSchedulesAfterCutover(deps, op, ctx, handoff, deps.genMigrationId(op.id)));
    else await finishLegacySchedulerHandoff(deps, op, handoff);
  } };
}

async function finishLegacySchedulerHandoff(deps: MigrateUserDeps, op: Operation, handoff: SchedulerHandoffState): Promise<void> {
  const { migrationId, slug, uid, fromGatewayId, toGatewayId } = handoff;
  const client = await gatewayClient(deps, [fromGatewayId, toGatewayId]);
  await retireTargetNativeScheduler(deps, client, { uid, slug, gatewayId: toGatewayId, operationId: op.id, claimedStartedAt: op.startedAt });
  try {
    if (handoff.stageAfterCutover && handoff.stagedAt === undefined) {
      const exported = await client.scheduler({ migrationId, slug, gatewayId: fromGatewayId, phase: "export" });
      await client.scheduler({ migrationId, slug, gatewayId: toGatewayId, phase: "stage",
        agentIds: exported.agentIds, snapshot: exported.snapshot, retainNonportable: true });
    }
    await client.scheduler({ migrationId, slug, gatewayId: fromGatewayId, phase: "retire" });
    await client.scheduler({ migrationId, slug, gatewayId: toGatewayId, phase: "activate" });
  } catch (error) {
    deps.log(`[migrate-customer] ⚠ legacy schedule transfer failed migrationId=${migrationId} slug=${slug}: ${errorMessage(error)} — target remains serving`);
  }
}

async function restoreSchedulesAfterCutover(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  handoff: SchedulerHandoffState,
  migrationId: string,
): Promise<ScheduleRestoreOutcome> {
  const { uid, slug, toGatewayId } = handoff;
  const client = await gatewayClient(deps, [toGatewayId]);
  await retireTargetNativeScheduler(deps, client, { uid, slug, gatewayId: toGatewayId, operationId: op.id, claimedStartedAt: op.startedAt });
  const unreleased = handoff.stageAfterCutover ? await releaseTargetSchedulerCustody(deps, op, ctx, client, handoff) : [];
  const unrestored = await restoreScheduleTransfer({ client, log: deps.log, now: deps.now, ...scheduleTransferDeps(deps, uid) },
    { migrationId, slug, gatewayId: toGatewayId, custodyReleased: unreleased.length === 0 });
  const retryable = unrestored.filter(failure => failure.transient);
  if (handoff.stageAfterCutover && retryable.length > 0) {
    throw new Error(`${retryable.length} of ${unrestored.length} unrestored schedules on ${toGatewayId} may yet be restored: ${retryable[0].error}`);
  }
  return { unrestored: unrestored.map(failure => ({ ...failure, error: withUnreleasedFence(failure.error, unreleased) })), unreleased };
}

async function releaseTargetSchedulerCustody(
  deps: MigrateUserDeps, op: Operation, ctx: OperationContext, client: MigrationClient, handoff: SchedulerHandoffState,
): Promise<UnreleasedSchedulerFence[]> {
  const { uid, slug, toGatewayId } = handoff;
  const outcomes = await releaseSchedulerCustody({
    scheduler: params => client.scheduler(params),
    readOperation: deps.readOperation,
    assertOwner: async () => {
      await ctx.assertActiveClaim?.(true);
      const owner = await deps.readUser(uid);
      if (owner?.currentGatewayId !== toGatewayId) throw new Error(`${slug} is no longer assigned to ${toGatewayId}`);
    },
    log: deps.log,
  }, { uid, slug, gatewayId: toGatewayId, operationId: op.id, ownedSince: op.cutoverCommittedAt ?? deps.now() }, await deps.readUserAgentIds(uid));
  const unreleased = outcomes.filter((outcome): outcome is UnreleasedSchedulerFence => outcome.outcome === "kept" || outcome.outcome === "failed");
  const failed = unreleased.filter(fence => fence.outcome === "failed");
  const retryable = failed.filter(fence => fence.transient);
  if (retryable.length > 0) {
    throw new Error(retryable.map(fence => `scheduler fence of ${fence.agentId} on ${toGatewayId} was not released: ${fence.error}`).join("; "));
  }
  for (const fence of failed) {
    const heldBy = fence.holder ? ` held by ${fence.holder}` : "";
    deps.log(`[migrate-customer] ❌ ${slug}: could not release the scheduler fence of ${fence.agentId} on ${toGatewayId}${heldBy}: ${fence.error} op=${op.id}`);
  }
  return unreleased;
}

function withUnreleasedFence(error: string, unreleased: readonly UnreleasedSchedulerFence[]): string {
  const held = heldSchedulerMigration(error);
  const fence = held === null ? undefined : unreleased.find(candidate => candidate.agentId === held.agentId);
  if (fence === undefined) return error;
  return fence.outcome === "kept" ? `${error} (fence kept: ${fence.reason})` : `${error} (fence release failed: ${fence.error})`;
}

async function unmountSourceAfterCutover(
  deps: MigrateUserDeps,
  source: { migrationId: string; slug: string; gatewayId: string },
): Promise<void> {
  try {
    const client = await gatewayClient(deps, [source.gatewayId]);
    await client.unmount(source);
  } catch (error) {
    deps.log(
      `[migrate-customer] ⚠ unmount-source cleanup failed after durable cutover migrationId=${source.migrationId} ` +
      `slug=${source.slug} source=${source.gatewayId}: ${errorMessage(error)} — target remains serving`,
    );
  }
}

async function sharedRecoveryAuthority(deps: MigrateUserDeps, op: Operation, user: UserGatewayInfo, uid: string): Promise<WorkspaceMigrationRecoveryParams> {
  if (!deps.assertMigrationRecoveryAuthority || !deps.completeMigrationRecovery || typeof op.startedAt !== "number" || op.schedulerHandoff?.toGatewayId !== op.input.toGatewayId) {
    throw new Error("Shared migration recovery requires exact claimed authority");
  }
  const source = await deps.resolveSourcePlacement(uid, user.currentGatewayId);
  if (!source || source.assignmentMode !== "assigned" || source.epoch === undefined) throw new Error("Shared migration recovery source assignment disappeared");
  const handoff = op.schedulerHandoff!;
  const intent = handoff.sourceRecovery;
  if (op.input.recoverSourceOnly === true && (!intent || intent.migrationId !== handoff.migrationId || intent.sourceEpoch !== source.epoch || !Array.isArray(intent.steps))) {
    throw new Error("Shared migration recovery intent missing or changed");
  }
  const recovery = { uid, sourceGatewayId: user.currentGatewayId, operationId: op.id, sourceEpoch: source.epoch, claimStartedAt: op.startedAt };
  await deps.assertMigrationRecoveryAuthority(recovery);
  return recovery;
}

function ownershipCheckedSourceRecovery(op: Operation, previous: SchedulerHandoffState): boolean {
  return !op.userMigrationV2 && previous.fromGatewayId.startsWith("shared-") &&
    (previous.toGatewayId.startsWith("shared-") || userActivationSourceRecoveryPending(op) || retiredTargetSourceRecovery(op.input, previous));
}

async function cleanupPreviousSchedulerTarget(deps: MigrateUserDeps, op: Operation, ctx: OperationContext, previous: SchedulerHandoffState, input: {
  sharedScope: boolean; recovery?: WorkspaceMigrationRecoveryParams; assertNativeReturnCurrent?: () => Promise<void>;
}): Promise<void> {
  const { sharedScope, recovery, assertNativeReturnCurrent } = input;
  if (sharedScope && (sharedRecoveryTargetCleaned(op.input, previous) || retiredTargetSourceRecovery(op.input, previous))) return;
  await assertNativeReturnCurrent?.();
  if (!previous.stageAfterCutover) await abortPreviousTargetAttempt(deps, previous, assertNativeReturnCurrent);
  if (userActivationSourceRecoveryPending(op) || op.input.recoverSourceOnly === true && op.input.source === "builder-activation-lease") {
    if (!recovery || !deps.prepareIsolatedRecoveryTarget) throw new Error("User source recovery target preparation is unavailable");
    await deps.assertMigrationRecoveryAuthority!(recovery);
    await deps.prepareIsolatedRecoveryTarget({ recovery, targetGatewayId: previous.toGatewayId, migrationId: deps.genMigrationId(op.id), slug: previous.slug });
    await deps.assertMigrationRecoveryAuthority!(recovery);
    if (previous.forwardRecovery || !attemptNeverHeldSource(op)) await prepareRecoveryAgentStores(deps, ctx, recovery, previous.toGatewayId, previous.slug);
    const targetUrl = await deps.resolveGatewayUrl(previous.toGatewayId, { allowUnready: true });
    const assertCurrent = activeRecoveryAuthority(deps, ctx, recovery);
    await assertCurrent();
    await deps.buildClient(() => targetUrl).unmount({ migrationId: deps.genMigrationId(op.id), slug: previous.slug, gatewayId: previous.toGatewayId });
    await assertCurrent();
    return;
  }
  if (sharedScope || assertNativeReturnCurrent) await abortSharedTargetLeftovers(deps, op, previous.slug, previous.toGatewayId, assertNativeReturnCurrent);
}

function activeRecoveryAuthority(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  recovery: WorkspaceMigrationRecoveryParams,
): () => Promise<void> {
  const assertActiveClaim = ctx.assertActiveClaim;
  if (!assertActiveClaim) throw new Error("Shared migration recovery requires an active operation claim");
  return async () => {
    await assertActiveClaim();
    await deps.assertMigrationRecoveryAuthority!(recovery);
  };
}

async function prepareRecoveryAgentStores(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  recovery: WorkspaceMigrationRecoveryParams,
  gatewayId: string,
  slug: string,
): Promise<void> {
  if (!deps.prepareMigrationAgentStores) throw new Error("Agent-store recovery requires ownership preparation");
  const assertCurrent = activeRecoveryAuthority(deps, ctx, recovery);
  await assertCurrent();
  await deps.prepareMigrationAgentStores(gatewayId, slug, { expectedUserUid: recovery.uid, assertCurrent });
  await assertCurrent();
}

async function previousNativeReturnCleanupAuthority(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  previous: SchedulerHandoffState,
): Promise<(() => Promise<void>) | undefined> {
  if (ownershipCheckedSourceRecovery(op, previous)) return undefined;
  const request = { fromGatewayId: previous.fromGatewayId, toGatewayId: previous.toGatewayId,
    uid: previous.uid, slug: previous.slug, operationId: op.id, claimedStartedAt: op.startedAt };
  if (!await deps.prepareNativeVmReturn(request)) return undefined;
  const assertActiveClaim = ctx.assertActiveClaim;
  if (!assertActiveClaim) throw new Error("native return cleanup requires an active operation claim");
  return async () => {
    await assertActiveClaim();
    const owner = await deps.readUser(previous.uid);
    if (owner?.currentGatewayId !== previous.fromGatewayId || owner.slug !== previous.slug ||
        !await deps.prepareNativeVmReturn(request)) throw new Error("native return cleanup authority changed");
    await assertActiveClaim();
  };
}

async function preparePreviousSourceAgentStores(deps: MigrateUserDeps, ctx: OperationContext, previous: SchedulerHandoffState, input: {
  resumeSourceScheduler: boolean; recovery?: WorkspaceMigrationRecoveryParams; assertNativeReturnCurrent?: () => Promise<void>;
}): Promise<void> {
  if (!input.resumeSourceScheduler) return;
  if (input.recovery) await prepareRecoveryAgentStores(deps, ctx, input.recovery, input.recovery.sourceGatewayId, previous.slug);
  const assertCurrent = input.assertNativeReturnCurrent;
  if (!assertCurrent) return;
  if (!deps.prepareMigrationAgentStores) throw new Error("native return source ownership preparation is unavailable");
  await assertCurrent();
  await deps.prepareMigrationAgentStores(previous.fromGatewayId, previous.slug, {
    expectedUserUid: previous.uid, assertCurrent,
  });
  await assertCurrent();
}

function previousSchedulerNeedsRecovery(op: Operation, previous: SchedulerHandoffState, migrationId: string): boolean {
  return (previous.forwardRecovery === undefined || op.input.recoverSourceOnly === true && releasedUserActivationSourceRecovery(op)) && op.schedulerHandoffReleased !== true &&
    previous.migrationId !== claimSchedulerMigrationId(migrationId, op);
}

function userActivationDeferredForIdle(op: Operation, previous: SchedulerHandoffState): boolean {
  const lastStep = op.steps?.at(-1);
  return op.input.recoverSourceOnly !== true && userActivationSourceRecoveryPending(op) &&
    previous.toGatewayId === op.input.toGatewayId &&
    lastStep?.status === "skipped" &&
    (lastStep.name === "wait-for-active-work" || lastStep.name === SOURCE_QUIESCE_STEP);
}

async function resumePreviousSource(
  deps: MigrateUserDeps,
  previous: SchedulerHandoffState,
  input: {
    migrationId: string;
    resumeSourceScheduler: boolean;
    releaseSourceIngress: boolean;
    assertRecoveryCurrent?: () => Promise<void>;
    assertNativeReturnCurrent?: () => Promise<void>;
  },
): Promise<void> {
  const { fromGatewayId: gatewayId, slug } = previous;
  await input.assertRecoveryCurrent?.();
  const url = input.assertRecoveryCurrent
    ? await deps.resolveGatewayUrl(gatewayId, { allowUnready: true })
    : await deps.resolveGatewayUrl(gatewayId);
  const client = deps.buildClient(() => url);
  const assertCurrent = input.assertRecoveryCurrent ?? input.assertNativeReturnCurrent;
  await assertCurrent?.();
  if (input.resumeSourceScheduler) {
    await client.scheduler({ migrationId: previous.migrationId, slug, gatewayId, phase: "resume" });
    await assertCurrent?.();
  }
  if (input.releaseSourceIngress) {
    await client.resume({ migrationId: input.migrationId, slug, gatewayId });
    await assertCurrent?.();
  }
}

async function resumePreviousSchedulerAttempt(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  user: UserGatewayInfo,
  uid: string,
): Promise<boolean> {
  const previous = op.schedulerHandoff;
  if (!previous || !previousSchedulerNeedsRecovery(op, previous, deps.genMigrationId(op.id))) return false;
  if (previous.fromGatewayId !== user.currentGatewayId || previous.uid !== uid || previous.slug !== user.slug) {
    throw new Error("scheduler rollback scope changed");
  }
  if (userActivationDeferredForIdle(op, previous)) return false;
  const scope = previousAttemptScope(op, previous);
  const recovery = scope.recoveryRequired ? await sharedRecoveryAuthority(deps, op, user, uid) : undefined;
  const assertNativeReturnCurrent = await previousNativeReturnCleanupAuthority(deps, op, ctx, previous);
  await cleanupPreviousSchedulerTarget(deps, op, ctx, previous, { sharedScope: scope.sharedScope, recovery, assertNativeReturnCurrent });
  await preparePreviousSourceAgentStores(deps, ctx, previous, { resumeSourceScheduler: scope.resumeSourceScheduler, recovery, assertNativeReturnCurrent });
  await resumePreviousSource(deps, previous, {
    ...scope,
    migrationId: deps.genMigrationId(op.id),
    assertRecoveryCurrent: recovery ? activeRecoveryAuthority(deps, ctx, recovery) : undefined,
    assertNativeReturnCurrent,
  });
  if (recovery) await deps.completeMigrationRecovery!(recovery);
  return recovery !== undefined;
}

function previousAttemptScope(
  op: Operation,
  previous: SchedulerHandoffState,
): { sharedScope: boolean; recoveryRequired: boolean; resumeSourceScheduler: boolean; releaseSourceIngress: boolean } {
  const sharedScope = ownershipCheckedSourceRecovery(op, previous);
  const sourceNeverHeld = op.input.recoverSourceOnly !== true && attemptNeverHeldSource(op);
  return {
    sharedScope,
    recoveryRequired: sharedScope && (!sourceNeverHeld || userActivationSourceRecoveryPending(op)),
    resumeSourceScheduler: !sourceNeverHeld,
    releaseSourceIngress: !legacyAttemptNeverQuiesced(op) && (!sourceNeverHeld || attemptMayHoldSourceIngress(op)),
  };
}

async function abortSharedTargetLeftovers(
  deps: MigrateUserDeps,
  op: Operation,
  slug: string,
  targetGatewayId: string,
  assertCurrent?: () => Promise<void>,
): Promise<void> {
  await assertCurrent?.();
  const targetUrl = await deps.resolveGatewayUrl(targetGatewayId, { allowUnready: true });
  const target = deps.buildClient(() => targetUrl);
  for (const mode of ["keys", "pre", "final"] as const) {
    await assertCurrent?.();
    await target.abortImport({ migrationId: deps.genMigrationId(op.id), slug, gatewayId: targetGatewayId, mode });
  }
  await assertCurrent?.();
  await target.unmount({ migrationId: deps.genMigrationId(op.id), slug, gatewayId: targetGatewayId });
  await assertCurrent?.();
}

async function abortPreviousTargetAttempt(deps: MigrateUserDeps, previous: SchedulerHandoffState, assertCurrent?: () => Promise<void>): Promise<void> {
  const url = await deps.resolveGatewayUrl(previous.toGatewayId, assertCurrent ? { allowUnready: true } : undefined);
  await assertCurrent?.();
  try {
    await deps.buildClient(() => url).scheduler({
      migrationId: previous.migrationId, slug: previous.slug, gatewayId: previous.toGatewayId, phase: "abort",
    });
  } catch (error) {
    if (!isTargetSchedulerNotReady(error)) throw error;
    throw new Error(
      `target gateway ${previous.toGatewayId} scheduler did not become ready to abort ${previous.migrationId}: ${errorMessage(error)}`,
    );
  }
}

async function recoverCommittedMigration(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  user: UserGatewayInfo,
  request: { uid: string; toGatewayId: string },
): Promise<OperationResult | null> {
  if (user.currentGatewayId !== request.toGatewayId) return null;
  const nativeReturn = await finishNativeReturnAfterCutover(deps, op, ctx, user, request);
  if (nativeReturn) return nativeReturn;
  if (op.schedulerHandoff) return completeSchedulerHandoff(deps, op, ctx, user, request);
  return isControllerConvergenceSource(op.input.source) ? { steps: [], success: true, rolledBack: false } : null;
}

function assertRetainedMigrationStrategy(op: Operation, durable: boolean, nativeReturn: NativeVmReturn | null): void {
  if (op.input.sourceTransferMode === RETAINED_POD && (!durable || nativeReturn)) throw new Error('retained source transfer requires an ordinary durable migration');
}

function sourceRecoveryOwnershipChanged(op: Operation, user: UserGatewayInfo): boolean {
  return op.input.recoverSourceOnly === true && (op.schedulerHandoff?.forwardRecovery !== undefined && !releasedUserActivationSourceRecovery(op) ||
    op.cutoverCommittedAt !== undefined || user.currentGatewayId !== op.input.fromGatewayId);
}

async function sourceOnlyRecoveryResult(op: Operation, sourceRecovered: boolean, ctx: OperationContext, now: number): Promise<OperationResult | null> {
  if (op.input.recoverSourceOnly !== true && !(sourceRecovered && userActivationSourceRecoveryPending(op))) return null;
  if (!sourceRecovered) throw new Error("source-only recovery requires an abandoned Shared migration");
  await ctx.reportStep(reportedToOperationStep({ name: "recover-source", status: "done" }, now));
  return { steps: [], success: false, rolledBack: true, error: "abandoned Shared migration rolled back; native source recovery completed" };
}

function declaredMigrationSourceChanged(input: MigrateUserInput, resolvedSource: string): boolean {
  return typeof input.fromGatewayId === "string" && input.fromGatewayId !== resolvedSource;
}

async function prepareSharedSourceAgentStores(input: {
  deps: MigrateUserDeps; op: Operation; ctx: OperationContext;
  targets: MigrationTargets; uid: string; slug: string;
}): Promise<boolean> {
  const { deps, op, ctx, targets, uid, slug } = input;
  if (targets.fromGatewayClass !== "shared" || targets.sourceAssignmentMode !== "assigned" ||
      op.input.fromGatewayId !== targets.fromGatewayId || op.steps.length !== 0 ||
      op.schedulerHandoff && op.schedulerHandoffReleased !== true) return false;
  if (!ctx.assertActiveClaim || !deps.setMigrationPhase || !deps.assertMigrationSourcePreparationAuthority || !deps.prepareMigrationAgentStores) {
    throw new Error("Shared source preparation requires ownership preparation and claimed placement authority");
  }
  const authority: WorkspaceMigrationSourcePreparationParams = {
    uid, slug, sourceGatewayId: targets.fromGatewayId, targetGatewayId: targets.toGatewayId,
    operationId: op.id, sourceEpoch: targets.fromEpoch, claimStartedAt: requiredClaimStartedAt(op),
  };
  const assertCurrent = async () => {
    await Promise.all([
      ctx.assertActiveClaim!(),
      deps.assertMigrationSourcePreparationAuthority!(authority),
    ]);
  };
  await ctx.assertActiveClaim();
  await deps.setMigrationPhase({ uid, sourceGatewayId: targets.fromGatewayId, operationId: op.id, phase: "preparing" });
  try {
    await deps.prepareMigrationAgentStores(targets.fromGatewayId, slug, { expectedUserUid: uid, assertCurrent });
    await assertCurrent();
  } catch (error) {
    await clearFailedSourcePreparation({ deps, op, ctx, targets, uid }, error);
    throw error;
  }
  return true;
}

async function clearFailedSourcePreparation(input: {
  deps: MigrateUserDeps; op: Operation; ctx: OperationContext; targets: MigrationTargets; uid: string;
}, cause: unknown): Promise<void> {
  const { deps, op, ctx, targets, uid } = input;
  if (op.input.source === "builder-activation-lease" || !deps.clearMigrationPreparation) return;
  try {
    await ctx.assertActiveClaim!();
  } catch {
    return;
  }
  try {
    await deps.clearMigrationPreparation({
      uid,
      sourceGatewayId: targets.fromGatewayId,
      operationId: op.id,
      sourceAssignmentMode: targets.sourceAssignmentMode,
      sourceRelease: targets.fromRelease,
      sourceEpoch: targets.fromEpoch,
      ...(targets.sourceRootUpdatedAt !== undefined ? { sourceRootUpdatedAt: targets.sourceRootUpdatedAt } : {}),
    });
  } catch (cleanupError) {
    throw new Error(`${errorMessage(cause)}; the preparation fence could not be cleared: ${errorMessage(cleanupError)}`);
  }
}

function migrationPlacementFailure(op: Operation, failure: { error: string; rolledBack?: false }): { error: string; rolledBack?: false } {
  if (failure.rolledBack !== false && op.schedulerHandoff?.forwardRecovery && /: revision-not-ready(?: \(.+\))?$/u.test(failure.error)) {
    return { error: `migration forward recovery pending: status 503: ${failure.error}`, rolledBack: false };
  }
  return failure;
}

function terminalMigrationPreparationError(
  op: Operation,
  user: UserGatewayInfo,
  toGatewayId: string,
): { error: string; rolledBack: false } | null {
  if (op.cutoverCommittedAt !== undefined) {
    return {
      error:
        `migration cutover already committed to ${toGatewayId}; customer now owned by ${user.currentGatewayId} — ` +
        "source cleanup left to the eviction sweep",
      rolledBack: false,
    };
  }
  if (op.input.recoverSourceOnly !== true && releasedUserActivationSourceRecovery(op)) {
    return { error: RELEASED_ISOLATED_TARGET_ERROR, rolledBack: false };
  }
  return null;
}

class GatewayCompatibilityPendingError extends Error {}

async function sourceCanAdoptPrivateProjectAgent(deps: MigrateUserDeps, uid: string, slug: string, targets: MigrationTargets): Promise<boolean> {
  const user = await deps.readUserSnapshot(uid, targets.toGatewayId);
  if (!user || user.uid !== uid || user.slug !== slug || user.gatewayId !== targets.fromGatewayId) {
    throw new Error("Could not verify project agent eligibility on the current source");
  }
  return user.projectAgents?.some(agent => agent.githubBacked && agent.enabled && agent.status !== "error" && Boolean(agent.token)) ?? false;
}

async function assertPrivateProjectAgentCompatibility(deps: MigrateUserDeps, op: Operation, targets: MigrationTargets, user: { uid: string; slug: string }): Promise<void> {
  const readWorkspace = deps.readPrivateProjectAgentWorkspace;
  if (!readWorkspace || op.schedulerHandoff?.forwardRecovery) return;
  const { uid, slug } = user;
  let reason = `gateway ${targets.toGatewayId} has not reported private project agent workspace support`;
  try {
    const sourceWorkspace = await readWorkspace(targets.fromGatewayId, slug);
    if (sourceWorkspace === undefined) return;
    if (!sourceWorkspace && !await sourceCanAdoptPrivateProjectAgent(deps, uid, slug, targets)) return;
    if (await readWorkspace(targets.toGatewayId, slug) !== undefined) return;
  } catch (error) {
    reason = errorMessage(error);
  }
  throw new GatewayCompatibilityPendingError(`gateway compatibility pending: status 503: ${reason}`);
}

async function compareSharedPlacementBuilds(
  deps: MigrateUserDeps, targets: MigrationTargets, source: VerifiedOpenClawBuild | null, target: VerifiedOpenClawBuild | null,
) {
  const comparison = await compareVerifiedOpenClawBuilds(source, target, deps.compareInstalledOpenClaw);
  if (comparison !== "budget-exceeded") return comparison;
  if (targets.fromGatewayClass !== "shared" || targets.toGatewayClass !== "shared" || !source || !target) return "unknown";
  return await deps.comparePairedSharedRuntime?.({ fromGatewayId: targets.fromGatewayId, toGatewayId: targets.toGatewayId, source, target }) ?? "unknown";
}

async function confirmMeasuredOpenClawPair(
  readPair: () => Promise<[VerifiedOpenClawBuild | null, VerifiedOpenClawBuild | null]>,
  source: VerifiedOpenClawBuild | null,
  target: VerifiedOpenClawBuild | null,
  deps: MigrateUserDeps, targets: MigrationTargets,
): Promise<"same" | "changed" | "unproven" | "unavailable"> {
  const { readSharedOpenClawLaunch } = deps;
  if (!source?.observedSharedPod || !target?.observedSharedPod || !deps.compareInstalledOpenClaw || !readSharedOpenClawLaunch) return "unproven";
  const comparison = await compareSharedPlacementBuilds(deps, targets, source, target);
  if (comparison === "unavailable") return "unavailable";
  if (comparison !== "same") return "unproven";
  const [sourceLaunch, targetLaunch] = await Promise.all([
    readSharedOpenClawLaunch(source.observedSharedPod), readSharedOpenClawLaunch(target.observedSharedPod),
  ]);
  if (!sourceLaunch || sourceLaunch !== targetLaunch) return "unproven";
  const [currentSource, currentTarget] = await readPair();
  return measuredPeerMatches(source, currentSource) && measuredPeerMatches(target, currentTarget) ? "same" : "changed";
}

function measuredPeerMatches(before: VerifiedOpenClawBuild, after: VerifiedOpenClawBuild | null): boolean {
  return after !== null && before.observedSharedPod?.uid === after.observedSharedPod?.uid &&
    before.observedSharedContainerId === after.observedSharedContainerId &&
    before.observedImageReference === after.observedImageReference;
}

async function assertLiveHandoffOpenClawBuild(
  deps: MigrateUserDeps, targets: MigrationTargets, unproven: "refuse" | "wait" = "refuse",
): Promise<void> {
  const readPair = () => Promise.all([
    deps.readOpenClawBuild(targets.fromGatewayId, targets.fromRelease),
    targets.toRelease === null ? null : deps.readOpenClawBuild(targets.toGatewayId, targets.toRelease, targets.toGatewayClass === "isolated"),
  ]);
  const [source, target] = await readPair();
  if (unproven === "wait" && targets.toRelease !== null && (!source || !target)) {
    const pending = source ? targets.toGatewayId : targets.fromGatewayId;
    throw new GatewayCompatibilityPendingError(
      `gateway compatibility pending: status 503: live handoff waits for ${pending} to report a verified OpenClaw build`,
    );
  }
  if (await compareVerifiedOpenClawBuilds(source, target) === "same") return;
  const comparison = await confirmMeasuredOpenClawPair(readPair, source, target, deps, targets);
  if (comparison === "same") return;
  if (comparison === "unavailable" && unproven === "wait") {
    throw new GatewayCompatibilityPendingError("gateway compatibility pending: status 503: installed OpenClaw runtime verification is temporarily unavailable");
  }
  if (comparison === "changed" && unproven === "wait") {
    throw new GatewayCompatibilityPendingError("gateway compatibility pending: status 503: observed OpenClaw runtime changed during verification");
  }
  throw new Error("Live handoff requires the same verified OpenClaw build on source and target. Placement otherwise requires durable rebuild.");
}

async function assertPreparationOpenClawBuild(deps: MigrateUserDeps, op: Operation, targets: MigrationTargets): Promise<void> {
  await assertLiveHandoffOpenClawBuild(deps, targets, op.schedulerHandoff === undefined ? "wait" : "refuse");
}

async function selectAutomaticSharedRebuild(deps: MigrateUserDeps, operation: Operation, targets: MigrationTargets,
): Promise<AutomaticSharedSelection | null> {
  if (targets.toRelease === null || ![
    deps.automaticSharedRebuild, operation.origin === "automatic", operation.input.source === "continuous-placement-policy",
    !operation.schedulerHandoff, !operation.userMigrationV2, !operation.sourceTransferExecution, !operation.progress?.length,
    operation.cutoverCommittedAt === undefined, targets.fromGatewayClass === "shared", targets.toGatewayClass === "shared",
    targets.sourceAssignmentMode === "assigned",
  ].every(Boolean)) return null;
  const targetRelease = targets.toRelease;
  const readPair = () => Promise.all([
    deps.readOpenClawBuild(targets.fromGatewayId, targets.fromRelease),
    deps.readOpenClawBuild(targets.toGatewayId, targetRelease),
  ]);
  const [sourceBuild, targetBuild] = await readPair();
  if (!sourceBuild?.observedSharedPod || !targetBuild?.observedSharedPod) {
    throw new GatewayCompatibilityPendingError("gateway compatibility pending: status 503: Shared placement lacks exact OpenClaw pod evidence");
  }
  const relation = await compareSharedPlacementBuilds(deps, targets, sourceBuild, targetBuild);
  if (relation === "same") return null;
  if (relation !== "different") {
    throw new GatewayCompatibilityPendingError("gateway compatibility pending: status 503: Shared runtime comparison is unavailable");
  }
  const [sourceAgain, targetAgain] = await readPair();
  if (!measuredPeerMatches(sourceBuild, sourceAgain) || !measuredPeerMatches(targetBuild, targetAgain)) {
    throw new GatewayCompatibilityPendingError("gateway compatibility pending: status 503: observed OpenClaw runtime changed during verification");
  }
  return { operation, sourceAssignmentEpoch: targets.fromEpoch, sourceBuild, targetBuild };
}

async function prepareOpenClawPlacement(deps: MigrateUserDeps, op: Operation, ctx: OperationContext, targets: MigrationTargets) {
  const selection = await selectAutomaticSharedRebuild(deps, op, targets);
  if (selection && deps.automaticSharedRebuild) return deps.automaticSharedRebuild(selection, ctx);
  if (op.input.sharedRebuildRetryOf !== undefined) throw new SharedRebuildRetryRefused("Shared rebuild retry requires the exact durable-rebuild writer pair");
  await assertPreparationOpenClawBuild(deps, op, targets);
  return null;
}

async function recoverBeforeMigrationPreparation(deps: MigrateUserDeps, op: Operation, ctx: OperationContext, user: UserGatewayInfo, uid: string) {
  const rebuilt = await resumePreviousSchedulerAttempt(deps, op, ctx, user, uid);
  return sourceOnlyRecoveryResult(op, rebuilt, ctx, deps.now());
}

async function resolveDeclaredMigrationTargets(deps: MigrateUserDeps, user: UserGatewayInfo,
  request: { uid: string; toGatewayId: string }, migrationInput: MigrateUserInput,
) {
  const resolved = await resolveMigrationTargets(deps, request.uid, user, request.toGatewayId);
  if ("targets" in resolved && declaredMigrationSourceChanged(migrationInput, resolved.targets.fromGatewayId)) {
    return { error: `declared source ${migrationInput.fromGatewayId} does not match resolved source ${resolved.targets.fromGatewayId}`,
      rolledBack: false as const };
  }
  return resolved;
}

async function prepareMigration(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
  migrationInput: MigrateUserInput,
  request: { uid: string; toGatewayId: string },
): Promise<
  | PreparedMigration
  | { result: OperationResult }
  | { error: string; rolledBack?: false }
> {
  let user: UserGatewayInfo | null;
  try {
    user = await deps.readUser(request.uid);
  } catch (error) {
    return { error: op.schedulerHandoff?.stageAfterCutover === true
      ? `migration ownership lookup pending: status 503: ${errorMessage(error)}`
      : errorMessage(error) };
  }
  if (!user) return { error: `user not found: ${request.uid}` };
  if (sourceRecoveryOwnershipChanged(op, user)) {
    return { error: "source recovery cannot reverse cutover or changed ownership", rolledBack: false };
  }
  const recovered = await recoverCommittedMigration(deps, op, ctx, user, request);
  if (recovered) return { result: recovered };
  const terminal = terminalMigrationPreparationError(op, user, request.toGatewayId);
  if (terminal) return terminal;
  const migrationId = deps.genMigrationId(op.id);

  try {
    const rollback = await recoverBeforeMigrationPreparation(deps, op, ctx, user, request.uid);
    if (rollback) return { result: rollback };
    const resolved = await resolveDeclaredMigrationTargets(deps, user, request, migrationInput);
    if ("error" in resolved) return migrationPlacementFailure(op, resolved);
    const sharedRebuild = await prepareOpenClawPlacement(deps, op, ctx, resolved.targets);
    if (sharedRebuild) return { result: sharedRebuild };
    await assertPrivateProjectAgentCompatibility(deps, op, resolved.targets, { uid: request.uid, slug: user.slug });
    await assertForwardRecoveryBeforePreparation(op, resolved.targets, user.slug, request.uid, ctx);
    const automatic = resolveOperationOrigin(op.origin) === "automatic";
    const nativeReturn = await deps.prepareNativeVmReturn({
      fromGatewayId: resolved.targets.fromGatewayId,
      toGatewayId: resolved.targets.toGatewayId,
      uid: request.uid,
      slug: user.slug,
      operationId: op.id,
      claimedStartedAt: op.startedAt,
    });
    const durable = await deps.useDurableMigration(
      user.currentGatewayId,
      request.toGatewayId,
      nativeReturn ? resolved.targets.fromRelease : undefined,
    );
    assertRetainedMigrationStrategy(op,durable,nativeReturn);
    if (nativeReturn) {
      return {
        result: await executeNativeReturn({
          deps,
          ctx,
          op,
          targets: resolved.targets,
          uid: request.uid,
          slug: user.slug,
          migrationId,
          automatic,
          durable,
          nativeReturn,
        }),
      };
    }
    if (durable) {
      const result = await executeOrdinaryMigrationV2({
        deps,
        op,
        ctx,
        targets: resolved.targets,
        uid: request.uid,
        slug: user.slug,
        migrationId,
      });
      return { result };
    }
    return await prepareSharedMigration({ deps, op, ctx, user, request, migrationId, targets: resolved.targets });
  } catch (error) {
    return migrationPreparationFailure(error, op);
  }
}

async function prepareSharedMigration(input: {
  deps: MigrateUserDeps;
  op: Operation;
  ctx: OperationContext;
  user: UserGatewayInfo;
  request: { uid: string; toGatewayId: string };
  migrationId: string;
  targets: MigrationTargets;
}): Promise<PreparedMigration | { error: string }> {
  const { deps, op, ctx, user, request, migrationId, targets } = input;
  const sourcePreparationFenced = await prepareSharedSourceAgentStores({ deps, op, ctx, targets, uid: request.uid, slug: user.slug });
  const clearFence = async (cause: unknown): Promise<void> => {
    if (sourcePreparationFenced) await clearFailedSourcePreparation({ deps, op, ctx, targets, uid: request.uid }, cause);
  };
  const urls = new Map<string, string>();
  let migrationSnapshot: Awaited<ReturnType<MigrateUserDeps["readUserSnapshot"]>>;
  try {
    urls.set(targets.fromGatewayId, await deps.resolveGatewayUrl(targets.fromGatewayId));
    urls.set(targets.toGatewayId, await deps.resolveGatewayUrl(targets.toGatewayId));
    migrationSnapshot = await deps.readUserSnapshot(request.uid, targets.toGatewayId);
  } catch (error) {
    await clearFence(error);
    throw error;
  }
  if (!migrationSnapshot) {
    const error = `durable snapshot not found for ${request.uid}`;
    await clearFence(error);
    return { error };
  }
  return {
    ...request,
    user,
    migrationId,
    targets,
    ...(migrationSnapshot.projectCheckoutScope
      ? { projectCheckoutScope: migrationSnapshot.projectCheckoutScope }
      : {}),
    urls,
    ...(sourcePreparationFenced ? { sourcePreparationFenced: true as const } : {}),
  };
}

function migrationPreparationFailure(error: unknown, op: Operation): { error: string; rolledBack?: false } | { result: OperationResult } {
  if (error instanceof GatewayCompatibilityPendingError) {
    return { result: { ...failure(error.message), output: { gatewayCompatibilityPending: true } } };
  }
  return { error: errorMessage(error), ...(op.schedulerHandoff?.forwardRecovery ? { rolledBack: false as const } : {}) };
}

async function executeOrdinaryMigrationV2(input: {
  deps: MigrateUserDeps;
  op: Operation;
  ctx: OperationContext;
  targets: MigrationTargets;
  uid: string;
  slug: string;
  migrationId: string;
}): Promise<OperationResult> {
  if (input.targets.toRelease === null) {
    return failure("user migration V2 target has no release");
  }
  try {
    return await runOrdinaryMigrationV2(input);
  } catch (error) {
    if (classifyUserMigrationV2Error(error) === "retry") {
      return failure(v2RetryError(error), false);
    }
    return failure(error instanceof Error ? error.message : String(error), false);
  }
}

function shouldClearMigrationPreparation(input: {
  preparationFailed: boolean; postQuiesceFailed: boolean; targetUnmountConfirmed: boolean;
  result: { finalPhase: string; rolledBack: boolean };
}): boolean {
  return input.preparationFailed && input.result.finalPhase === "initialized" ||
    (input.preparationFailed || input.postQuiesceFailed) && input.result.rolledBack && input.targetUnmountConfirmed;
}

async function assertForwardRecoveryBeforePreparation(op: Operation, targets: MigrationTargets, slug: string, uid: string, ctx: OperationContext): Promise<void> {
  if (op.schedulerHandoff?.forwardRecovery === undefined) return;
  assertForwardRecovery(op, targets, slug, uid);
  if (!ctx.assertActiveClaim) throw new Error("forward recovery requires an active operation claim");
  await ctx.assertActiveClaim(true);
}

function assertForwardRecoveryScope(targets: MigrationTargets): void {
  if (!Number.isSafeInteger(targets.fromEpoch) || targets.fromEpoch < 0) {
    throw new Error("migration forward recovery placement fence is malformed");
  }
}

function assertForwardRecovery(op: Operation, targets: MigrationTargets, slug: string, uid: string): void {
  const handoff = op.schedulerHandoff!;
  const checkpoint = handoff.forwardRecovery!;
  assertForwardRecoveryScope(targets);
  const exact = [
    checkpoint.schemaVersion === 1, checkpoint.phase === "source-flushed",
    checkpoint.sourceEpoch === targets.fromEpoch, handoff.uid === uid, handoff.slug === slug,
    handoff.fromGatewayId === targets.fromGatewayId, handoff.toGatewayId === targets.toGatewayId,
    !declaredMigrationSourceChanged(op.input as MigrateUserInput, targets.fromGatewayId),
    op.input.toGatewayId === targets.toGatewayId,
    readSchedulerMigrationIdentity(op.id, handoff.migrationId) !== null,
    checkpoint.sourceSystemConfigCommit === undefined || /^[0-9a-f]{40,64}$/.test(checkpoint.sourceSystemConfigCommit),
  ].every(Boolean);
  if (!exact) {
    throw new Error("migration forward recovery scope changed; source remains fenced");
  }
}

function releasedTargetImportFailure(error: string | undefined, targetGatewayId: string, migrationId: string): boolean {
  if (error === `target import already released for migration ${migrationId} on ${targetGatewayId}`) return true;
  const prefix = `/prepare-rsync-import/${targetGatewayId}: 500 `;
  if (!error?.startsWith(prefix)) return false;
  try {
    const body = JSON.parse(error.slice(prefix.length));
    return body?.error === "prepare-rsync-import failed" &&
      body.message === "surge OpenClaw process gate target migration already released";
  } catch {
    return false;
  }
}

async function recordReleasedIsolatedTarget(input: {
  deps: MigrateUserDeps; ctx: OperationContext; op: Operation; handoff: SchedulerHandoffState;
}): Promise<boolean> {
  const { deps, ctx, op, handoff } = input;
  if (!handoff.forwardRecovery) return false;
  const released = { ...handoff, forwardRecovery: { ...handoff.forwardRecovery, targetReleased: true as const } };
  if (!releasedUserActivationSourceRecovery({ ...op, schedulerHandoff: released })) return false;
  if (!ctx.assertActiveClaim || !ctx.persistSchedulerHandoff) throw new Error("released isolated target requires claimed persistence");
  await ctx.assertActiveClaim(true);
  const owner = await deps.readUser(handoff.uid);
  const source = await deps.resolveSourcePlacement(handoff.uid, handoff.fromGatewayId);
  if (op.cutoverCommittedAt !== undefined || owner?.currentGatewayId !== handoff.fromGatewayId || owner.slug !== handoff.slug ||
      source?.assignmentMode !== "assigned" || source.epoch !== handoff.forwardRecovery.sourceEpoch) return false;
  await ctx.persistSchedulerHandoff(released);
  deps.log(`[migrate-customer] target released before cutover migrationId=${handoff.migrationId}; native source recovery required`);
  return true;
}

function sourceOwnedUserActivation(targets: MigrationTargets): boolean {
  return targets.fromGatewayClass === "shared" && targets.toGatewayClass === "isolated";
}

async function executeMigration(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  prepared: PreparedMigration,
  op: Operation,
): Promise<OperationResult> {
  const reported = { steps: 0 };
  const clearUnstarted = async (cause: unknown): Promise<void> => {
    if (prepared.sourcePreparationFenced && reported.steps === 0) {
      await clearFailedSourcePreparation({ deps, op, ctx, targets: prepared.targets, uid: prepared.uid }, cause);
    }
  };
  let result: OperationResult;
  try {
    result = await executeMigrationAttempt(deps, ctx, prepared, op, reported);
  } catch (error) {
    await clearUnstarted(error);
    throw error;
  }
  if (!result.success && result.waitingForUserIdle !== true) await clearUnstarted(result.error);
  return result;
}

async function executeMigrationAttempt(
  deps: MigrateUserDeps,
  ctx: OperationContext,
  prepared: PreparedMigration,
  op: Operation,
  reported: { steps: number },
): Promise<OperationResult> {
  const operationId = op.id;
  const automatic = resolveOperationOrigin(op.origin) === "automatic";
  const client = schedulerRetirementClient(deps.buildClient((transportId) => {
    const url = prepared.urls.get(transportId);
    if (!url) {
      throw new Error(`migration client called with unexpected gatewayId: ${transportId}`);
    }
    return url;
  }), deps, { uid: prepared.uid, slug: prepared.user.slug, gatewayId: prepared.toGatewayId, operationId: op.id, claimedStartedAt: op.startedAt });
  const progress = migrateUserProgress({ deps, op, targets: prepared.targets, slug: prepared.user.slug, migrationId: prepared.migrationId });
  let targetUnmountConfirmed = false;
  let preparationFailed = false;
  let postQuiesceFailed = false;
  let targetReleased = false;
  const destinationContext: OperationContext = {
    ...ctx,
    reportStep: async (step) => {
      reported.steps += 1;
      await ctx.reportStep(step);
      if (step.name === "rollback:unmount-target" && step.status === "done") targetUnmountConfirmed = true;
      if (["keys-sync-state", "pre-sync-state", "wait-for-active-work"].includes(step.name) && step.status === "failed") preparationFailed = true;
      if (["final-sync-state", TARGET_VERIFY_STEP].includes(step.name) && step.status === "failed") postQuiesceFailed = true;
      if (step.name === "final-sync-state" && step.status === "failed") targetReleased = releasedTargetImportFailure(step.error, prepared.toGatewayId, prepared.migrationId);
      await progress.report(step.name, step.status, step.status === "running" ? step.startedAt : step.completedAt);
    },
  };
  const schedulerMigrationId = op.schedulerHandoff?.forwardRecovery !== undefined
    ? op.schedulerHandoff.migrationId : claimSchedulerMigrationId(prepared.migrationId, op);
  const persistSchedulerHandoff = ctx.persistSchedulerHandoff;
  if (!persistSchedulerHandoff) throw new Error("scheduler handoff persistence is required");
  const heldTarget = prepared.targets.toGatewayClass === "isolated";
  let handoff: SchedulerHandoffState = op.schedulerHandoff?.forwardRecovery !== undefined ? op.schedulerHandoff : {
    migrationId: schedulerMigrationId,
    fromGatewayId: prepared.user.currentGatewayId,
    toGatewayId: prepared.toGatewayId,
    uid: prepared.uid,
    slug: prepared.user.slug,
    ...(heldTarget ? { stageAfterCutover: true as const } : {}),
    scheduleTransfer: true,
  };
  await persistSchedulerHandoff(handoff);
  const restored: ScheduleRestoreOutcome[] = [];
  const transferClient = withImportProgress(client, progress);
  const guardedClient: MigrationClient = {
    ...transferClient,
    transferState: async (request) => {
      await assertLiveHandoffOpenClawBuild(deps, prepared.targets);
      return transferClient.transferState(request);
    },
    verifyTarget: async (request) => {
      const result = await transferClient.verifyTarget(request);
      await assertLiveHandoffOpenClawBuild(deps, prepared.targets);
      return result;
    },
  };
  const result = await runUserMigrationV2(
    {
      migrationId: prepared.migrationId,
      operationId,
      ...(handoff.forwardRecovery ? { resumeForwardRecovery: handoff.forwardRecovery } : {}),
      uid: prepared.uid,
      slug: prepared.user.slug,
      fromGatewayId: prepared.user.currentGatewayId,
      toGatewayId: prepared.toGatewayId,
      ...migrationV2ShardFields(prepared),
      crossGateway: prepared.user.currentGatewayId !== prepared.toGatewayId,
      ...(heldTarget ? { convergeTargetSystemConfig: targetConvergence(prepared.targets.fromGatewayClass) } : {}),
      gateAssignment: true,
      projectCheckoutScope: prepared.projectCheckoutScope,
      includeActivationManifest: true,
      ...(sourceOwnedUserActivation(prepared.targets) && !handoff.forwardRecovery ? { preserveSource: true as const } : {}),
      ...(prepared.targets.toEphemeralHome ? { verifyPreparedTarget: true as const } : {}),
    },
    {
      ...buildV2RunDeps({ deps, client: guardedClient, ctx: destinationContext, automatic, operationId, uid: prepared.uid, sourceGatewayId: prepared.user.currentGatewayId }),
      ...schedulerHandoffDeps(deps, op, ctx, handoff, restored),
      ...(!sourceOwnedUserActivation(prepared.targets) || handoff.forwardRecovery ? { persistForwardRecovery: async (state: { sourceSystemConfigCommit?: string }) => {
        if (!ctx.assertActiveClaim) throw new Error("forward recovery requires an active operation claim");
        await ctx.assertActiveClaim(handoff.forwardRecovery !== undefined);
        const owner = await deps.readUser(prepared.uid);
        const source = await deps.resolveSourcePlacement(prepared.uid, prepared.user.currentGatewayId);
        if (!owner || owner.currentGatewayId !== prepared.user.currentGatewayId || owner.slug !== prepared.user.slug ||
            !source || (source.epoch ?? 0) !== prepared.targets.fromEpoch) {
          throw new Error("migration forward recovery placement changed; source remains fenced");
        }
        assertForwardRecoveryScope(prepared.targets);
        handoff = { ...handoff, forwardRecovery: {
          schemaVersion: 1, phase: "source-flushed",
          sourceEpoch: prepared.targets.fromEpoch, ...state,
        } };
        await persistSchedulerHandoff(handoff);
      } } : {}),
    },
  );
  return finishMigrationAttempt({
    deps, ctx, op, handoff, prepared, result, targetReleased, preparationFailed, postQuiesceFailed, targetUnmountConfirmed, restored,
  });
}

async function finishMigrationAttempt(input: {
  deps: MigrateUserDeps; ctx: OperationContext; op: Operation; handoff: SchedulerHandoffState;
  prepared: PreparedMigration; result: UserMigrationV2RunResult; targetReleased: boolean;
  preparationFailed: boolean; postQuiesceFailed: boolean; targetUnmountConfirmed: boolean;
  restored: readonly ScheduleRestoreOutcome[];
}): Promise<OperationResult> {
  const { deps, ctx, op, handoff, prepared, result, targetReleased, preparationFailed, postQuiesceFailed, targetUnmountConfirmed } = input;
  if (!result.success && targetReleased && await recordReleasedIsolatedTarget({ deps, ctx, op, handoff })) {
    return failure(RELEASED_ISOLATED_TARGET_ERROR, false);
  }
  if (sourceOwnedUserActivation(prepared.targets) && postQuiesceFailed && result.rolledBack && targetUnmountConfirmed) {
    if (!deps.completeMigrationRecovery) throw new Error("migration rollback completion requires claimed recovery authority");
    await deps.completeMigrationRecovery({
      uid: prepared.uid, sourceGatewayId: prepared.user.currentGatewayId,
      operationId: op.id, sourceEpoch: prepared.targets.fromEpoch, claimStartedAt: requiredClaimStartedAt(op),
    });
  } else if (shouldClearMigrationPreparation({ preparationFailed, postQuiesceFailed, targetUnmountConfirmed, result })) {
    await deps.clearMigrationPreparation?.({
      uid: prepared.uid,
      sourceGatewayId: prepared.user.currentGatewayId,
      operationId: op.id,
      sourceAssignmentMode: prepared.targets.sourceAssignmentMode,
      sourceRelease: prepared.targets.fromRelease,
      sourceEpoch: prepared.targets.fromEpoch,
      ...(prepared.targets.sourceRootUpdatedAt !== undefined
        ? { sourceRootUpdatedAt: prepared.targets.sourceRootUpdatedAt } : {}),
    });
  }
  if (result.success) return scheduleRestoreResult(deps, op, handoff, input.restored);
  return {
    steps: [],
    success: false,
    error: result.errorAt?.error,
    ...(result.waitingForUserIdle ? { waitingForUserIdle: true } : {}),
    rolledBack: result.rolledBack,
  };
}

async function runMigrateUser(
  deps: MigrateUserDeps,
  op: Operation,
  ctx: OperationContext,
): Promise<OperationResult> {
  const assertClaim = ctx.assertActiveClaim;
  if (op.schedulerHandoff?.forwardRecovery !== undefined && assertClaim) {
    ctx = { ...ctx, assertActiveClaim: () => assertClaim(true) };
  }
  const input = op.input as MigrateUserInput;
  const request = migrationRequest(input);
  if ("error" in request) return failure(request.error);
  const terminal = terminalDurableMigrationResult(deps, op, input, request);
  if (terminal) return terminal;
  const resumed = resumeDurableMigration(deps, op, ctx);
  if (resumed) return resumed;
  const prepared = await prepareMigration(deps, op, ctx, input, request);
  if ("error" in prepared) return failure(prepared.error, prepared.rolledBack);
  if ("result" in prepared) {
    return prepared.result;
  }
  return executeMigration(deps, ctx, prepared, op);
}

function migrationVms(op: Operation): Array<["source" | "target", string]> {
  const input = op.input as MigrateUserInput;
  const sourceGatewayId = typeof input.fromGatewayId === "string"
    ? input.fromGatewayId
    : op.userMigrationV2?.sourceGatewayId;
  return [
    ...(typeof input.toGatewayId === "string" ? [["target", input.toGatewayId] as ["target", string]] : []),
    ...(sourceGatewayId ? [["source", sourceGatewayId] as ["source", string]] : []),
  ];
}

async function preemptedVm(
  deps: MigrateUserDeps,
  op: Operation,
): Promise<{ role: "source" | "target"; instanceName: string } | null> {
  const since = op.firstStartedAt ?? op.startedAt;
  if (typeof since !== "number") return null;
  for (const [role, gatewayId] of migrationVms(op)) {
    try {
      const instanceName = await deps.findPreemptedVm(gatewayId, since);
      if (instanceName) return { role, instanceName };
    } catch (error) {
      deps.log(`[migrate-customer] ⚠ could not check whether ${gatewayId}'s VM was preempted: ${errorMessage(error)}`);
    }
  }
  return null;
}

async function attributePreemption(
  deps: MigrateUserDeps,
  op: Operation,
  result: OperationResult,
): Promise<OperationResult> {
  if (result.success) return result;
  const preempted = await preemptedVm(deps, op);
  if (!preempted) return result;
  return {
    ...result,
    error: vmPreemptionError(preempted.role, preempted.instanceName, result.error ?? "migration failed"),
  };
}

async function reconcileHeldNativeReturnIfRequested(deps: MigrateUserDeps, op: Operation, ctx: OperationContext): Promise<Operation> {
  const offline = op.schedulerHandoff?.forwardRecovery?.offlineSourceRecovery;
  if (offline) {
    if (offline.phase === "stopped-original" && deps.reconcileHeldNativeOfflineReturn) {
      try {
        await deps.reconcileHeldNativeOfflineReturn(op, ctx);
      } catch (error) {
        throw new Error(`held Native offline source remains fenced: ${errorMessage(error)}`);
      }
    }
    throw new Error("held Native offline source still requires independently verified portable publication");
  }
  const target = op.input.toGatewayId;
  if (typeof target !== "string" || !heldNativeReturnBlocksDestination(op, target)) return op;
  if (!deps.reconcileHeldNativeReturn) throw new Error("held Native return source reconciliation is unavailable");
  const updated = { ...op, schedulerHandoff: await deps.reconcileHeldNativeReturn(op, ctx) };
  if (heldNativeReturnBlocksDestination(updated, target)) throw new Error("held Native return source reconciliation is still fenced");
  return updated;
}

function recoverCompensatingNativeReturn(deps: MigrateUserDeps, op: Operation, ctx: OperationContext) {
  if (!deps.recoverCompensatingNativeReturn) {
    return failure("compensating Native return pending: status 503: independent exclusion provider is unavailable", false);
  }
  return deps.recoverCompensatingNativeReturn(op, ctx);
}

async function restoreDisklessDestination(
  deps: MigrateUserDeps,
  input: DisklessSharedRecoveryInput,
  client: MigrationClient,
  recovery: DisklessSharedRestore,
  snapshot: FleetBrokerUserSnapshot,
): Promise<void> {
  const { uid, slug, toGatewayId, migrationId } = input;
  const authority = await deps.readDisklessRestoreAuthority?.({ uid, slug, gatewayId: toGatewayId });
  if (!authority || authority.migrationId !== migrationId || authority.assignmentEpoch !== recovery.targetEpoch) {
    throw new Error("diskless return target does not own the dispatched durable restore");
  }
  const restored = await client.restoreTarget({
    migrationId, uid, slug, gatewayId: toGatewayId, resume: true, workspaceCommits: recovery.workspaceCommits,
    snapshot: { ...snapshot, restoreAuthority: authority, runtimeMutationFenced: true },
    ...(recovery.freshPreflight ? { freshRuntimeStores: true as const, expectedSystemConfigCommit: recovery.freshPreflight.configRevision } : {}),
  });
  if (recovery.freshPreflight && !isDeepStrictEqual(normalizeDurableConfigOmissions(restored.configOmissions ?? []), recovery.freshPreflight.configOmissions)) {
    throw new Error("diskless Shared config projection changed after preflight");
  }
  if (!restored.restored || restored.slug !== slug || restored.migrationId !== migrationId) {
    throw new Error("diskless Shared restore did not acknowledge its exact owner");
  }
}

async function recoverDisklessScheduleDeclarations(
  deps: MigrateUserDeps,
  input: Pick<DisklessSharedRecoveryInput, "uid" | "slug" | "toGatewayId" | "migrationId">,
  client: MigrationClient,
  plan: ReturnType<typeof planDisklessScheduleRecovery>,
): Promise<void> {
  const { uid, slug, toGatewayId: gatewayId, migrationId } = input;
  const existing = await deps.readScheduleTransfer(uid, migrationId);
  if (existing?.restoreAttemptedTo === gatewayId && existing.restoredAt !== undefined) return;
  const outcome = plan.declarations.length
    ? await client.schedules({ migrationId, slug, gatewayId, op: "restore", reconcileDeclarations: true, records: plan.declarations })
    : { failed: [] };
  const completed = outcome.failed.length === 0;
  const at = deps.now();
  await deps.recordScheduleRestore(uid, migrationId, {
    restoreAttemptedTo: gatewayId, restoreAttemptedAt: at,
    ...(completed ? { restoredTo: gatewayId, restoredAt: at } : {}),
    restoreFailures: [...plan.retained, ...outcome.failed],
  });
  if (!completed) throw new Error(`Could not restore ${outcome.failed.length} recovered schedule declarations: ${outcome.failed[0].error}`);
  if (plan.retained.length) deps.log(`[migrate-customer] ${slug}: saved ${plan.retained.length} schedules for reauthorization from their original requester`);
}

async function readDisklessCompleteSnapshot(
  deps: MigrateUserDeps, input: Pick<DisklessSharedRecoveryInput, "uid" | "slug" | "toGatewayId">, sourceMirror?: string,
): Promise<FleetBrokerUserSnapshot> {
  const snapshot = await deps.readUserSnapshot(input.uid, input.toGatewayId);
  if (!snapshot || snapshot.uid !== input.uid || snapshot.slug !== input.slug ||
      (snapshot.gatewayId !== input.toGatewayId && (!sourceMirror || snapshot.gatewayId !== sourceMirror)) || snapshot.status !== "complete") {
    throw new Error("diskless return target does not own the completed user snapshot");
  }
  return snapshot;
}

async function readDisklessTargetRelease(deps: MigrateUserDeps, gatewayId: string) {
  const placement = await deps.resolveTargetPlacement(gatewayId);
  if (placement?.ok !== true || placement.release === null) {
    throw new Error("diskless return requires a live target release");
  }
  const build = await deps.readOpenClawBuild(gatewayId, placement.release);
  if (!build || !/^[a-f0-9]{40}$/.test(build.openclawSourceSha)) {
    throw new Error("diskless return target has no verified OpenClaw build");
  }
  const { release, openclawSourceSha, payloadHash } = build;
  return { release, openclawSourceSha, payloadHash };
}

function assertJournaledDisklessBuild(recovery: DisklessSharedRestore, release: DisklessSharedRecoveryInput["targetRelease"]): void {
  if (!isDeepStrictEqual(recovery.targetRelease, release)) {
    throw new Error("diskless return target OpenClaw build differs from the journaled release");
  }
}

async function runDisklessSharedReturn(deps: MigrateUserDeps, op: Operation, ctx: OperationContext): Promise<OperationResult> {
  const { uid, userSlug: slug, fromGatewayId, toGatewayId } = op.input;
  if (typeof uid !== "string" || typeof slug !== "string" || typeof fromGatewayId !== "string" ||
      typeof toGatewayId !== "string" || typeof op.startedAt !== "number" || !ctx.assertActiveClaim ||
      !deps.commitDisklessSharedRecovery || !ctx.withUserRestoreFence) {
    return failure("diskless return requires current claim, target restore, and durable coordination", false);
  }
  try {
    await ctx.assertActiveClaim(true);
    const release = await readDisklessTargetRelease(deps, toGatewayId);
    const input = { uid, slug, fromGatewayId, toGatewayId, operationId: op.id, claimStartedAt: op.startedAt,
      migrationId: deps.genMigrationId(op.id), targetRelease: release };
    const freshPreflight = await deps.preflightDisklessSharedRecovery?.(input);
    const recovery = await reportNativeReturnStep(deps, ctx, "cutover-firestore", () =>
      deps.commitDisklessSharedRecovery!({ ...input, ...(freshPreflight ? { freshPreflight } : {}) }));
    assertJournaledDisklessBuild(recovery, release);
    await ctx.reportStep(reportedToOperationStep({ name: "exclude-old-writer", status: "done" }, deps.now()));
    const client = schedulerRetirementClient(await gatewayClient(deps, [toGatewayId]), deps, {
      uid, slug, gatewayId: toGatewayId, operationId: op.id, claimedStartedAt: op.startedAt,
    });
    const scheduler = { migrationId: input.migrationId, slug, gatewayId: toGatewayId };
    const snapshot = await readDisklessCompleteSnapshot(deps, input);
    const requester = await client.scheduler({ ...scheduler, phase: "stage-requester" });
    const plan = planDisklessScheduleRecovery({ snapshot: recovery.scheduler.snapshot, migrationId: scheduler.migrationId,
      requesterProfileId: requester.stageRequesterProfileId ?? null, owner: snapshot, requireReauthorization: recovery.freshPreflight !== undefined });
    const finishSchedules = async () => {
      await ctx.assertActiveClaim!(true);
      const current = await readDisklessTargetRelease(deps, toGatewayId);
      if (current.release !== release.release || current.payloadHash !== release.payloadHash || current.openclawSourceSha !== release.openclawSourceSha) {
        throw new Error("diskless return target OpenClaw build changed during restore");
      }
      await reportNativeReturnStep(deps, ctx, ACTIVATE_SCHEDULER_STEP, () => client.scheduler({ ...scheduler, phase: "activate" }));
      await reportNativeReturnStep(deps, ctx, "restore-durable-schedule-declarations", () => recoverDisklessScheduleDeclarations(deps, input, client, plan));
    };
    if (recovery.restorePending) {
      await ctx.withUserRestoreFence({ uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: recovery.targetEpoch, resume: true }, async () => {
        await reportNativeReturnStep(deps, ctx, "restore-target", () => restoreDisklessDestination(deps, input, client, recovery, snapshot));
        await reportNativeReturnStep(deps, ctx, "stage-durable-scheduler", () => callReleasedTargetScheduler({ client, log: deps.log, now: deps.now, wait: deps.sleep }, {
          ...scheduler, phase: "stage", agentIds: plan.native.agentIds, snapshot: plan.native, retainNonportable: true,
        }));
        await stageDisabledScheduleDeclarations(client, scheduler, plan);
        await reportNativeReturnStep(deps, ctx, TARGET_VERIFY_STEP, () => verifyNativeReturnTarget(deps, input));
        if (!recovery.freshPreflight) await finishSchedules();
      });
    } else if (!recovery.freshPreflight) {
      await finishSchedules();
    }
    if (recovery.freshPreflight) {
      await ctx.assertActiveClaim(true);
      await reportNativeReturnStep(deps, ctx, "release-target-ingress", () =>
        client.resume({ ...scheduler, role: "target", requireExactAcknowledgement: true }));
      await finishSchedules();
    }
    return { steps: [], success: true, rolledBack: false };
  } catch (error) {
    return failure(`diskless Shared return pending: status 503: ${errorMessage(error)}`, false);
  }
}

async function assertPlannedTargetBuild(deps: MigrateUserDeps, input: DurableRebuildRequest,
  phase: "held" | "restoring" | FleetBrokerUserRestoreAuthority,
): Promise<void> {
  const target = input.targetRelease;
  const migrationId = deps.genMigrationId(input.operationId);
  const readBuild = (proof: RebuildProof) => deps.readOpenClawBuild(input.toGatewayId, target.release, false, proof);
  const build = typeof phase === "string" ? await readBuild({ phase, migrationId }) :
    await readBuild({ phase: "restoring", migrationId }) ?? await readBuild({ phase: "held", migrationId }) ??
    await readBuild({ phase: "resuming", authority: phase, targetInstanceId: input.targetInstanceId });
  if (!build || build.openclawSourceSha !== target.openclawSourceSha || build.payloadHash !== target.payloadHash) {
    throw new Error("durable rebuild target does not prove the selected OpenClaw build");
  }
}

async function waitForPlannedTargetBuild(deps: MigrateUserDeps, input: DurableRebuildRequest, proof: RebuildProof): Promise<void> {
  const target = input.targetRelease;
  const deadline = deps.now() + BUILDER_BUILD_OBSERVATION_TIMEOUT_MS;
  for (;;) {
    const build = await deps.readOpenClawBuild(input.toGatewayId, target.release, false, proof);
    if (build?.openclawSourceSha === target.openclawSourceSha && build.payloadHash === target.payloadHash) return;
    const remaining = deadline - deps.now();
    if (build || remaining <= 0) throw new Error("durable rebuild target does not prove the selected OpenClaw build");
    await deps.sleep(Math.min(DEFAULT_AGENT_ATTACH_POLL_MS, remaining));
  }
}

function plannedRestoreAuthorityMatches(authority: FleetBrokerUserRestoreAuthority | undefined, input: DurableRebuildRequest,
  migrationId: string, targetEpoch: number,
): authority is FleetBrokerUserRestoreAuthority {
  return Boolean(authority && [
    authority.uid === input.uid, authority.slug === input.slug, authority.gatewayId === input.toGatewayId,
    authority.fromGatewayId === input.fromGatewayId, authority.operationId === input.operationId,
    authority.claimStartedAt === input.claimStartedAt, authority.migrationId === migrationId, authority.assignmentEpoch === targetEpoch,
    authority.phase === "dispatched", authority.freshRuntimeStores === true, authority.expectedSystemConfigCommit === input.approvedConfigRevision,
  ].every(Boolean));
}

type PlannedBuilderSchedulePlan = ReturnType<typeof planDisklessScheduleRecovery>;

async function checkpointPlannedSource(
  deps: MigrateUserDeps, rebuild: PlannedRebuildDeps, input: DurableRebuildRequest,
  ctx: OperationContext, { writers, trackFence }: { writers: DurableRebuildWriters; trackFence: (possible: boolean) => void },
): Promise<void> {
  const { slug, fromGatewayId: gatewayId, operationId } = input;
  const migrationId = deps.genMigrationId(operationId);
  await assertPlannedTargetBuild(deps, input, "held");
  const disks = await rebuild.verifyFreshCandidate(input, writers);
  const client = await rebuild.sourceClient(input, writers.source);
  await ctx.assertActiveClaim!();
  trackFence(true);
  await rebuild.setSourceAdmission(input, writers.source, "quiescing");
  try {
    const drained = await reportNativeReturnStep(deps, ctx, SOURCE_QUIESCE_STEP, () =>
      client.quiesce({ migrationId, slug, gatewayId, timeoutMs: 60_000, stopMattermost: true,
        schedulerHandoff: true, schedulerMigrationId: migrationId, retainNonportable: true }));
    if (!drained.drained || drained.runningCount !== 0 || drained.migrationId !== migrationId || drained.slug !== slug) {
      throw new Error("durable rebuild source has unsettled work");
    }
    const exportResult = await reportNativeReturnStep(deps, ctx, "save-schedules", () =>
      client.scheduler({ migrationId, slug, gatewayId, phase: "export", retainNonportable: true }));
    const flushStartedAt = deps.now();
    const flushed = await reportNativeReturnStep(deps, ctx, "save-source", () =>
      client.flushGateway({ migrationId, slug, gatewayId, reason: input.sourcePodUid ? "shared-durable-rebuild" : "builder-durable-rebuild" }));
    if (!flushed.ok || flushed.migrationId !== migrationId || flushed.slug !== slug || !flushed.systemConfigCommit) {
      throw new Error("durable rebuild source did not acknowledge an accepted configuration");
    }
    if (!input.sourcePodUid && flushed.workspaceCheckpoint !== true) {
      throw new Error("durable rebuild source did not acknowledge its verified workspace checkpoint");
    }
    await ctx.assertActiveClaim!();
    await rebuild.save(input, { writers, disks, flushStartedAt, systemConfigCommit: flushed.systemConfigCommit, scheduleSnapshot: exportResult.snapshot });
  } catch (error) {
    const progress = await rebuild.readProgress(input, true);
    if (!progress.saved && isDeepStrictEqual(progress.writers.source, writers.source)) {
      await ctx.assertActiveClaim!(true);
      await rebuild.releaseFailedCandidate(input);
      await client.scheduler({ migrationId, slug, gatewayId, phase: "resume" });
      await client.resume({ migrationId, slug, gatewayId });
      await rebuild.setSourceAdmission(input, writers.source, "serving");
      trackFence(false);
    }
    throw error;
  }
}

async function restorePlannedTarget(
  client: MigrationClient, request: Parameters<MigrationClient["restoreTarget"]>[0], endpoint: string,
  assertProbeAuthority: () => Promise<boolean>,
) {
  try {
    return await client.restoreTarget(request);
  } catch (error) {
    if (!(error instanceof MigrationTransportError) || !await assertProbeAuthority().catch(() => false)) throw error;
    const readiness = await probeRestoreStartupReadiness(endpoint);
    throw new MigrationTransportError(`${error.message}; ${readiness}`, { cause: error });
  }
}

async function stagePlannedBuilderSchedules(
  deps: MigrateUserDeps, client: MigrationClient, request: { migrationId: string; slug: string; gatewayId: string },
  plan: PlannedBuilderSchedulePlan, schedulerMigrationId: string | undefined,
): Promise<void> {
  const agentIds = plan.native.agentIds;
  if (schedulerMigrationId === undefined) {
    throw new Error("durable rebuild has no journalled target scheduler");
  }
  const snapshot = stageDisklessScheduleRecovery(plan, schedulerMigrationId);
  await client.scheduler({ ...request, phase: "abort", agentIds });
  await callReleasedTargetScheduler({ client, log: deps.log, now: deps.now, wait: deps.sleep }, {
    ...request, migrationId: schedulerMigrationId, phase: "stage", agentIds, snapshot, retainNonportable: true,
  });
}

async function restorePlannedDestination(
  deps: MigrateUserDeps, rebuild: PlannedRebuildDeps, input: DurableRebuildRequest,
  recovery: DurableRebuildRestore, ctx: OperationContext,
): Promise<OperationResult["output"]> {
  const { uid, slug, fromGatewayId, toGatewayId: gatewayId, operationId } = input;
  const migrationId = deps.genMigrationId(operationId);
  const endpoint = await deps.resolveGatewayUrl(gatewayId, { allowUnready: true });
  const client = clientForResolvedGateways(deps, new Map([[gatewayId, endpoint]]));
  const snapshot = await readDisklessCompleteSnapshot(deps, { uid, slug, toGatewayId: gatewayId }, recovery.restorePending ? fromGatewayId : undefined);
  const scheduleRequest = { migrationId, slug, gatewayId };
  const plan = planDisklessScheduleRecovery({ snapshot: recovery.schedule, migrationId, requesterProfileId: null,
    owner: snapshot, requireReauthorization: true });
  const heldScheduleIds = [...new Set([
    ...plan.retained.flatMap(job => job.sourceJobId ? [job.sourceJobId] : []), ...(recovery.schedule.retainedJobIds ?? []),
  ])].sort();
  if (!isDeepStrictEqual(heldScheduleIds, input.approvedHeldScheduleIds)) {
    throw new Error("durable rebuild schedules requiring review changed since preview");
  }
  if (recovery.restorePending) {
    await ctx.withUserRestoreFence!({ uid, slug, gatewayId, fromGatewayId, assignmentEpoch: recovery.targetEpoch, resume: true }, async () => {
      const readAuthority = () => deps.readDisklessRestoreAuthority?.({ uid, slug, gatewayId });
      const authority = await readAuthority();
      if (!plannedRestoreAuthorityMatches(authority, input, migrationId, recovery.targetEpoch)) {
        throw new Error("durable rebuild target does not own its dispatched restore");
      }
      await assertPlannedTargetBuild(deps, input, authority);
      const restored = await reportNativeReturnStep(deps, ctx, "restore-target", () => restorePlannedTarget(client, {
        ...scheduleRequest, uid, resume: true, snapshot: { ...snapshot, gatewayId, restoreAuthority: authority, runtimeMutationFenced: true },
        freshRuntimeStores: true, workspaceCommits: recovery.workspaceCommits,
        expectedSystemConfigCommit: recovery.expectedSystemConfigCommit,
      }, endpoint, async () => {
        await ctx.assertActiveClaim!(true);
        return isDeepStrictEqual(await readAuthority(), authority);
      }));
      if (!restored.restored || restored.migrationId !== migrationId || restored.slug !== slug) {
        throw new Error("durable rebuild target did not acknowledge its restore");
      }
      const actualOmissions = normalizeDurableConfigOmissions(restored.configOmissions ?? []);
      if (!isDeepStrictEqual(actualOmissions, input.approvedConfigOmissions)) {
        throw new Error("durable rebuild configuration projection changed since preview");
      }
      await rebuild.verifyFreshStoreReceipt(input);
      await reportNativeReturnStep(deps, ctx, "stage-durable-scheduler", () =>
        stagePlannedBuilderSchedules(deps, client, scheduleRequest, plan, recovery.schedulerMigrationId));
      await reportNativeReturnStep(deps, ctx, TARGET_VERIFY_STEP, () => verifyNativeReturnTarget(deps, { toGatewayId: gatewayId, slug, migrationId, allowUnready: true }));
      await waitForPlannedTargetBuild(deps, input, { phase: "resuming", authority, targetInstanceId: input.targetInstanceId, requireRestoredProcess: true });
    });
  }
  await finishPlannedDestination(deps, rebuild, input, ctx, { client, recovery, plan });
  return { targetRelease: input.targetRelease, heldSchedules: heldScheduleIds.length, configOmissions: input.approvedConfigOmissions };
}

async function finishPlannedDestination(deps: MigrateUserDeps, rebuild: PlannedRebuildDeps, input: DurableRebuildRequest,
  ctx: OperationContext, { client, recovery, plan }: { client: MigrationClient; recovery: DurableRebuildRestore; plan: PlannedBuilderSchedulePlan },
): Promise<void> {
  const { uid, slug, fromGatewayId, toGatewayId: gatewayId, operationId } = input;
  const migrationId = deps.genMigrationId(operationId);
  const scheduleRequest = { migrationId, slug, gatewayId };
  await ctx.assertActiveClaim!(true);
  await rebuild.verifyFreshStoreReceipt(input);
  await waitForPlannedTargetBuild(deps, input, { phase: "acknowledged", migrationId, uid, targetInstanceId: input.targetInstanceId });
  const scheduled = await deps.readScheduleTransfer(uid, migrationId);
  if (!scheduled || scheduled.migrationId !== migrationId || scheduled.slug !== slug ||
      scheduled.sourceGatewayId !== fromGatewayId || scheduled.targetGatewayId !== gatewayId) {
    throw new Error("durable rebuild schedule custody changed");
  }
  const schedulesPending = scheduled.restoredTo !== gatewayId || scheduled.restoredAt === undefined;
  const reauthorizeSchedules = () => reportNativeReturnStep(deps, ctx, "restore-durable-schedule-declarations", () =>
    recoverDisklessScheduleDeclarations(deps, { uid, slug, toGatewayId: gatewayId, migrationId }, client, plan));
  if (schedulesPending && recovery.schedulerActivated !== true) {
    await ctx.assertActiveClaim!(true);
    await reportNativeReturnStep(deps, ctx, "ensure-fresh-target-process", () =>
      client.resumeFreshTarget({ ...scheduleRequest, assignmentEpoch: recovery.targetEpoch, phase: "ensure-process" }));
    const activation = await reportNativeReturnStep(deps, ctx, ACTIVATE_SCHEDULER_STEP, () => client.scheduler({
      ...scheduleRequest, migrationId: recovery.schedulerMigrationId ?? migrationId, phase: "activate",
    }));
    if (recovery.schedulerMigrationId !== undefined) {
      assertPlannedSchedulerActivation(activation, recovery.schedulerMigrationId, plan.native.agentIds);
      await rebuild.recordTargetProgress(input, "scheduler-activated");
    }
  }
  await ctx.assertActiveClaim!(true);
  await reportNativeReturnStep(deps, ctx, "release-target-ingress", () =>
    client.resumeFreshTarget({ ...scheduleRequest, assignmentEpoch: recovery.targetEpoch, phase: "activate" }));
  await waitForPlannedTargetBuild(deps, input, { phase: "restoring", migrationId });
  if (recovery.schedulerMigrationId !== undefined) {
    await ctx.assertActiveClaim!(true);
    await rebuild.recordTargetProgress(input, "serving");
  }
  if (schedulesPending) {
    await ctx.assertActiveClaim!(true);
    await reauthorizeSchedules();
  }
}

function assertPlannedSchedulerActivation(result: Awaited<ReturnType<MigrationClient["scheduler"]>>, migrationId: string, agentIds: readonly string[]) {
  if (result.operationId !== migrationId || result.phase !== "activate" || !result.drained ||
      !isDeepStrictEqual([...result.agentIds].sort(), [...agentIds].sort())) {
    throw new Error("durable rebuild target scheduler did not confirm the activated declaration scope");
  }
}

function dormantStagedScheduleJob(job: Record<string, unknown>): Record<string, unknown> {
  const staged: Record<string, unknown> = { ...job, enabled: false, delivery: { mode: "none" } };
  if (staged.failureAlert !== undefined && staged.failureAlert !== false) {
    const mode = staged.failureAlert && typeof staged.failureAlert === "object" && !Array.isArray(staged.failureAlert)
      ? (staged.failureAlert as Record<string, unknown>).mode
      : undefined;
    if (mode !== "webhook") delete staged.failureAlert;
  }
  return staged;
}

async function stageDisabledScheduleDeclarations(
  client: MigrationClient, request: { migrationId: string; slug: string; gatewayId: string },
  plan: ReturnType<typeof planDisklessScheduleRecovery>,
): Promise<void> {
  if (!plan.declarations.length) return;
  const result = await client.schedules({ ...request, op: "restore", reconcileDeclarations: true,
    records: plan.declarations.map(record => ({ ...record, job: dormantStagedScheduleJob(record.job) })) });
  if (result.failed.length) {
    throw new Error(`durable rebuild could not stage the recovered schedule declarations disabled: ${result.failed[0].error}`);
  }
}

async function runPlannedRebuild(deps: MigrateUserDeps, op: Operation, ctx: OperationContext): Promise<OperationResult> {
  const rebuild = deps.plannedRebuild;
  if (!rebuild || !ctx.assertActiveClaim || !ctx.withUserRestoreFence) {
    return failure("planned durable rebuild owner is unavailable", false);
  }
  let fencePending = op.output?.durableRebuildFencePending === true || op.cutoverCommittedAt !== undefined ||
    (op as Operation & { sourceRuntimeRecovery?: { kind?: unknown } }).sourceRuntimeRecovery?.kind === "durable-rebuild";
  try {
    const input = readDurableRebuildRequest(op);
    const progress = await rebuild.readProgress(input);
    fencePending = progress.saved;
    const target = await gatewayClient(deps, [input.toGatewayId], true);
    await target.resumeFreshTarget({
      gatewayId: input.toGatewayId, migrationId: deps.genMigrationId(input.operationId), slug: input.slug,
      phase: "check-support", assignmentEpoch: input.expectedSourceEpoch,
    });
    if (!progress.saved) await checkpointPlannedSource(deps, rebuild, input, ctx, {
      writers: progress.writers, trackFence: possible => { fencePending = possible; },
    });
    await ctx.assertActiveClaim!(true);
    if (!progress.reserved) await assertPlannedTargetBuild(deps, input, "held");
    const recovery = await reportNativeReturnStep(deps, ctx, "exclude-source-and-reserve", () =>
      rebuild.excludeAndReserve(input, progress.writers.source));
    const output = await restorePlannedDestination(deps, rebuild, input, recovery, ctx);
    return { success: true, rolledBack: false, steps: [], output };
  } catch (error) {
    if (!fencePending && error instanceof DurableRebuildApprovalChangedError) {
      return { success: false, rolledBack: true, steps: [], error: error.message };
    }
    return { ...failure(`durable rebuild pending: status 503: ${errorMessage(error)}`, false),
      ...(fencePending ? { output: { durableRebuildFencePending: true } } : {}) };
  }
}

function readAutomaticSharedRun(op: Operation) {
  const { uid, userSlug: slug, fromGatewayId, toGatewayId, plannedSharedRestore, sourcePodName, sourcePodUid, targetRelease } = op.input;
  const target = plannedSharedRestore as { targetPodUid?: unknown; targetPodName?: unknown } | undefined;
  const release = targetRelease as DurableRebuildRequest["targetRelease"] | undefined;
  if (typeof uid !== "string" || typeof slug !== "string" || typeof fromGatewayId !== "string" || typeof toGatewayId !== "string" ||
      typeof sourcePodName !== "string" || typeof sourcePodUid !== "string" || typeof target?.targetPodUid !== "string" ||
      typeof target.targetPodName !== "string" || !release || typeof release.release !== "number" || !op.startedAt) {
    throw new Error("automatic Shared durable rebuild intent is incomplete");
  }
  return { uid, slug, fromGatewayId, toGatewayId, targetRelease: release, source: { uid: sourcePodUid, name: sourcePodName },
    target: { uid: target.targetPodUid, name: target.targetPodName }, claim: { operationId: op.id, claimStartedAt: op.startedAt } };
}

type AutomaticSharedRun = ReturnType<typeof readAutomaticSharedRun>;

async function saveAutomaticSharedSource(deps: MigrateUserDeps, owner: AutomaticSharedRuntime, input: AutomaticSharedRun, ctx: OperationContext) {
  const { fromGatewayId: gatewayId, slug, claim, source } = input;
  const migrationId = deps.genMigrationId(claim.operationId);
  const rpc = { migrationId, gatewayId, slug };
  const sourceRpc = async () => {
    await ctx.assertActiveClaim!();
    const url = await owner.podUrl(gatewayId, source);
    return deps.buildClient(() => url);
  };
  const drained = await reportNativeReturnStep(deps, ctx, SOURCE_QUIESCE_STEP, async () => (await sourceRpc()).quiesce({
    ...rpc, timeoutMs: 60_000, stopMattermost: true, schedulerHandoff: true, schedulerMigrationId: migrationId, retainNonportable: true,
  }));
  if (!drained.drained || drained.runningCount !== 0 || drained.migrationId !== migrationId || drained.slug !== slug) {
    throw new Error("automatic Shared rebuild source has unsettled work");
  }
  const schedule = await reportNativeReturnStep(deps, ctx, "save-schedules", async () =>
    (await sourceRpc()).scheduler({ ...rpc, phase: "export", retainNonportable: true }));
  const flushStartedAt = deps.now();
  const flushed = await reportNativeReturnStep(deps, ctx, "save-source", async () => {
    const client = await sourceRpc();
    const initializedCommit = await initializeSharedSourceConfig(owner, input, ctx);
    const result = await client.flushGateway({ ...rpc, reason: "shared-durable-rebuild" });
    if (typeof initializedCommit === "string" && result.systemConfigCommit !== initializedCommit) {
      throw new Error("automatic Shared rebuild source did not confirm its initial canonical config");
    }
    return result;
  });
  if (!flushed.ok || flushed.migrationId !== migrationId || flushed.slug !== slug || !flushed.systemConfigCommit) {
    throw new Error("automatic Shared rebuild source did not acknowledge an accepted configuration");
  }
  await saveAutomaticSharedRebuild(owner.store, claim,
    { flushStartedAt, systemConfigCommit: flushed.systemConfigCommit, scheduleSnapshot: schedule.snapshot }, deps.now());
}

async function initializeSharedSourceConfig(owner: AutomaticSharedRuntime, input: AutomaticSharedRun, ctx: OperationContext) {
  if (!owner.initializeSharedSystemConfig) return undefined;
  const { uid, slug, fromGatewayId: gatewayId, source, claim } = input;
  const scope = { uid, slug, gatewayId, sourcePodUid: source.uid, ...claim };
  const original = await readInitialSharedConfigSource(owner.store, scope);
  if (!original) return undefined;
  await ctx.assertActiveClaim!(true);
  const commit = await owner.initializeSharedSystemConfig(uid, { slug, ...original });
  await ctx.assertActiveClaim!(true);
  if (!isDeepStrictEqual(await readInitialSharedConfigSource(owner.store, scope), original)) {
    throw new Error("automatic Shared rebuild source authority changed during config initialization");
  }
  return commit;
}

async function runAutomaticSharedRebuild(
  deps: MigrateUserDeps, owner: AutomaticSharedRuntime, operation: Operation, ctx: OperationContext,
): Promise<OperationResult> {
  let armed: AutomaticSharedRun | undefined;
  try {
    if (!ctx.assertActiveClaim || !ctx.withUserRestoreFence) throw new Error("automatic Shared rebuild restore fence is unavailable");
    const op = await owner.store.journal.operations.get(operation.id);
    if (!op || op.startedAt !== operation.startedAt || op.status !== "running") throw new Error("automatic Shared rebuild claim changed");
    const input = readAutomaticSharedRun(op);
    armed = input;
    if (op.sourceRuntimeRecovery?.sharedSourceRollback === "complete") return { success: false, rolledBack: true, steps: [], error: "automatic Shared rebuild restored its original source" };
    if (op.sourceRuntimeRecovery?.sharedSourceRollback === "started") throw new Error("automatic Shared source rollback is being resumed");
    return await continueAutomaticSharedRebuild(deps, owner, op, input, ctx);
  } catch (error) {
    const failureReason = errorMessage(error);
    if (armed && !(error instanceof MigrationDrainPendingError)) {
      try {
        if (await recoverAutomaticSharedSource(deps, owner, armed, ctx)) return {
          success: false, rolledBack: true, steps: [], error: "automatic Shared rebuild restored its original source",
          output: { sourceRecoveryReason: failureReason },
        };
      } catch (rollbackError) {
        deps.log(`automatic Shared rebuild source recovery pending: ${errorMessage(rollbackError)}`);
      }
    }
    return { ...failure(`automatic Shared durable rebuild pending: status 503: ${failureReason}`, false),
      output: { durableRebuildFencePending: true } };
  }
}

async function continueAutomaticSharedRebuild(deps: MigrateUserDeps, owner: AutomaticSharedRuntime,
  op: Pick<Operation, "id"> & { sourceRuntimeRecovery?: Record<string, unknown>; restoreAttempt?: Record<string, unknown> },
  input: AutomaticSharedRun, ctx: OperationContext,
): Promise<OperationResult> {
  const { uid, slug, fromGatewayId, toGatewayId: gatewayId, target, claim } = input;
  const migrationId = deps.genMigrationId(claim.operationId);
  if (!op.sourceRuntimeRecovery) await saveAutomaticSharedSource(deps, owner, input, ctx);
  const saved = (await owner.store.journal.operations.get(op.id))?.sourceRuntimeRecovery;
  const expectedSystemConfigCommit = saved?.expectedSystemConfigCommit;
  if (!saved || typeof expectedSystemConfigCommit !== "string") throw new Error("automatic Shared rebuild lost its accepted revision");
  if (!saved.targetPreflight) {
    await ctx.assertActiveClaim!();
    const gatewayUrl = await owner.podUrl(gatewayId, target);
    const report = await reportNativeReturnStep(deps, ctx, "preflight-target", () => owner.preflight({
      gatewayUrl, gatewayId, fromGatewayId, migrationId, uid, slug, expectedSystemConfigCommit,
      claimStartedAt: claim.claimStartedAt, targetPodUid: target.uid, targetRelease: input.targetRelease,
    }));
    await recordAutomaticSharedPreflight(owner.store, claim, report, deps.now());
  }
  await ctx.assertActiveClaim!(true);
  const recordedExclusion = op.restoreAttempt?.sharedSourceExclusion ?? saved.sharedSourceExclusionConfirmed;
  let exclusion = recordedExclusion as Awaited<ReturnType<typeof beginAutomaticSharedExclusion>> | undefined;
  if (!exclusion) {
    exclusion = await beginAutomaticSharedExclusion(owner.store, claim, deps.now());
    const agentIds = exclusion.excludedAgentIds;
    await reportNativeReturnStep(deps, ctx, "exclude-source", () => owner.exclude({
      gatewayId: fromGatewayId, slug, migrationId, pod: input.source, agentIds,
    }));
    await recordAutomaticSharedSourceExclusion(owner.store, claim, exclusion, deps.now());
  }
  const recovery = await reserveAutomaticSharedRebuild(owner.store, claim, exclusion, deps.now());
  return { success: true, rolledBack: false, steps: [], output: await restoreAutomaticSharedDestination(deps, owner, input, recovery, ctx) };
}

async function recoverAutomaticSharedSource(deps: MigrateUserDeps, owner: AutomaticSharedRuntime, input: AutomaticSharedRun,
  ctx: OperationContext,
): Promise<boolean> {
  const { claim, slug, fromGatewayId: gatewayId, source } = input;
  await ctx.assertActiveClaim!(true);
  if (deps.prepareMigrationAgentStores && await canRestoreAutomaticSharedSourceAgentStores(owner.store, claim, deps.now())) {
    await deps.prepareMigrationAgentStores(gatewayId, slug, {
      expectedUserUid: input.uid,
      assertCurrent: async () => {
        await ctx.assertActiveClaim!(true);
        if (!await canRestoreAutomaticSharedSourceAgentStores(owner.store, claim, deps.now())) {
          throw new Error("automatic Shared rebuild source agent-store restore custody changed");
        }
      },
    });
  }
  if (!await setAutomaticSharedSourceRollback(owner.store, claim, "start", deps.now())) return false;
  const url = await owner.sourceRecoveryUrl(gatewayId, source, slug);
  const client = deps.buildClient(() => url);
  const rpc = { migrationId: deps.genMigrationId(claim.operationId), gatewayId, slug };
  await reportNativeReturnStep(deps, ctx, "resume-source-scheduler", () => client.scheduler({ ...rpc, phase: "resume" }));
  await reportNativeReturnStep(deps, ctx, "resume-source-ingress", () => client.resume({ ...rpc, requireExactAcknowledgement: true }));
  await owner.sourceRecoveryUrl(gatewayId, source, slug);
  return setAutomaticSharedSourceRollback(owner.store, claim, "complete", deps.now());
}

async function restoreAutomaticSharedDestination(deps: MigrateUserDeps, owner: AutomaticSharedRuntime, input: AutomaticSharedRun,
  recovery: DurableRebuildRestore, ctx: OperationContext,
): Promise<OperationResult["output"]> {
  const { uid, slug, fromGatewayId, toGatewayId: gatewayId, target, claim, targetRelease } = input;
  const migrationId = deps.genMigrationId(claim.operationId);
  const rpc = { migrationId, slug, gatewayId };
  const assertTarget = async () => {
    await ctx.assertActiveClaim!(true);
    const proof = await deps.readOpenClawBuild(gatewayId, targetRelease.release);
    if (!proof || proof.payloadHash !== targetRelease.payloadHash || proof.openclawSourceSha !== targetRelease.openclawSourceSha ||
        !isDeepStrictEqual(proof.observedSharedPod, target)) throw new Error("automatic Shared rebuild no longer owns the measured target build");
    const url = await owner.podUrl(gatewayId, target);
    return deps.buildClient(() => url);
  };
  const op = await owner.store.journal.operations.get(claim.operationId);
  const preflight = op?.sourceRuntimeRecovery?.targetPreflight as { skippedSettings?: unknown } | undefined;
  const expectedOmissions = normalizeDurableConfigOmissions(preflight?.skippedSettings);
  if (!expectedOmissions) throw new Error("automatic Shared rebuild lost its preflight result");
  const snapshot = await readDisklessCompleteSnapshot(deps, input, recovery.restorePending ? fromGatewayId : undefined);
  const plan = planDisklessScheduleRecovery({ snapshot: recovery.schedule, migrationId, owner: snapshot, requireReauthorization: true,
    requesterProfileId: null });
  if (recovery.restorePending) {
    await ctx.withUserRestoreFence!({ uid, slug, gatewayId, fromGatewayId, assignmentEpoch: recovery.targetEpoch, resume: true }, async () => {
      const client = await assertTarget();
      const authority = await deps.readDisklessRestoreAuthority?.({ uid, slug, gatewayId });
      if (!authority || authority.migrationId !== migrationId || authority.assignmentEpoch !== recovery.targetEpoch) {
        throw new Error("automatic Shared rebuild has lost its current dispatch authority");
      }
      const restored = await reportNativeReturnStep(deps, ctx, "restore-target", () => client.restoreTarget({
        ...rpc, uid, resume: true, snapshot: { ...snapshot, gatewayId, restoreAuthority: authority, runtimeMutationFenced: true },
        freshRuntimeStores: true, workspaceCommits: recovery.workspaceCommits, expectedSystemConfigCommit: recovery.expectedSystemConfigCommit,
      }));
      if (!restored.restored || restored.migrationId !== migrationId || restored.slug !== slug ||
          !isDeepStrictEqual(normalizeDurableConfigOmissions(restored.configOmissions ?? []), expectedOmissions)) {
        throw new Error("automatic Shared rebuild did not reproduce its verified config projection");
      }
      await reportNativeReturnStep(deps, ctx, "stage-durable-scheduler", () => callReleasedTargetScheduler({
        client, log: deps.log, now: deps.now, wait: deps.sleep,
      }, { ...rpc, phase: "stage", agentIds: plan.native.agentIds, snapshot: plan.native, retainNonportable: true }));
      await stageDisabledScheduleDeclarations(client, rpc, plan);
      const verified = await reportNativeReturnStep(deps, ctx, TARGET_VERIFY_STEP, () => client.verifyTarget(rpc));
      if (!verified.ready) throw new Error("automatic Shared rebuild target is not ready");
      await assertTarget();
    });
  }
  const client = await assertTarget();
  await reportNativeReturnStep(deps, ctx, "release-target-ingress", () => client.resume({ ...rpc, role: "target", requireExactAcknowledgement: true }));
  await reportNativeReturnStep(deps, ctx, ACTIVATE_SCHEDULER_STEP, () => client.scheduler({ ...rpc, phase: "activate" }));
  await reportNativeReturnStep(deps, ctx, "restore-durable-schedule-declarations", () =>
    recoverDisklessScheduleDeclarations(deps, { uid, slug, toGatewayId: gatewayId, migrationId }, client, plan));
  return { targetRelease, configOmissions: expectedOmissions,
    heldSchedules: new Set([...plan.retained.flatMap(job => job.sourceJobId ? [job.sourceJobId] : []),
      ...(recovery.schedule.retainedJobIds ?? [])]).size };
}

function automaticSharedOwners(deps: MigrateUserDeps, owner: AutomaticSharedRuntime): Partial<MigrateUserDeps> {
  return {
    automaticSharedRebuild: async ({ operation, sourceAssignmentEpoch, sourceBuild, targetBuild }, ctx) => {
      if (!operation.startedAt || !sourceBuild.observedSharedPod || !targetBuild.observedSharedPod) {
        return failure("automatic Shared rebuild requires its exact claimed writer pair", false);
      }
      const bind = (build: VerifiedOpenClawBuild, pod: NonNullable<VerifiedOpenClawBuild["observedSharedPod"]>) =>
        ({ podName: pod.name, podUid: pod.uid, release: { release: build.release, payloadHash: build.payloadHash, openclawSourceSha: build.openclawSourceSha } });
      const claim = { operationId: operation.id, claimStartedAt: operation.startedAt };
      const selection = { sourceAssignmentEpoch, source: bind(sourceBuild, sourceBuild.observedSharedPod), target: bind(targetBuild, targetBuild.observedSharedPod) };
      const { uid, userSlug: slug, fromGatewayId, toGatewayId: gatewayId } = operation.input;
      if (typeof uid !== "string" || typeof slug !== "string" || typeof fromGatewayId !== "string" || typeof gatewayId !== "string") {
        return failure("automatic Shared rebuild requires the exact policy-selected tenant and destination", false);
      }
      try {
        const migrationId = deps.genMigrationId(operation.id);
        const sourceUrl = await owner.podUrl(fromGatewayId, sourceBuild.observedSharedPod);
        await owner.assertSourceCapability({ gatewayUrl: sourceUrl, gatewayId: fromGatewayId, uid, slug, migrationId,
          sourcePodUid: selection.source.podUid, sourceOpenClawSourceSha: sourceBuild.openclawSourceSha });
        const gatewayUrl = await owner.podUrl(gatewayId, targetBuild.observedSharedPod);
        await owner.assertTargetEligibility({ gatewayUrl, gatewayId, uid, slug, migrationId,
          targetPodUid: selection.target.podUid, targetOpenClawSourceSha: targetBuild.openclawSourceSha });
        await owner.withRuntimeLock(() => armAutomaticSharedRebuild(owner.store, claim, selection, deps.now()));
      } catch (error) {
        if (error instanceof SharedRuntimeReentryUnavailableError || error instanceof SharedRetirementJournalMissingError || error instanceof SharedRebuildRetryRefused) {
          return failure(error.message, false);
        }
        return failure(`automatic Shared durable rebuild pending: status 503: ${errorMessage(error)}`, false);
      }
      return runAutomaticSharedRebuild(deps, owner, operation, ctx);
    },
    resumeAutomaticSharedRebuild: (operation, ctx) => runAutomaticSharedRebuild(deps, owner, operation, ctx),
  };
}

export function createMigrateUserHandler(input: MigrateUserDeps): OperationHandler {
  const deps = input.automaticSharedRuntime ? { ...input, ...automaticSharedOwners(input, input.automaticSharedRuntime) } : input;
  const runLiveMigration: OperationHandler = async (op, ctx) => {
    if (op.input.sourceTransferMode !== undefined && op.input.sourceTransferMode !== RETAINED_POD) throw new Error('unsupported source transfer mode');
    if (op.input.sourceTransferMode === RETAINED_POD && (!deps.observeSourceTransfer || (typeof op.input.fromGatewayId !== 'string' || !op.input.fromGatewayId.startsWith('shared-')))) throw new Error('retained source transfer requires a Shared source');
    if (op.input.compensatingNativeReturn !== undefined) {
      return recoverCompensatingNativeReturn(deps, op, ctx);
    }
    if (op.input.recoverSourceOnly === true && op.input.nativeReturnSourceRecovery !== undefined) {
      if (!deps.recoverNativeReturnSource) throw new Error("native return source recovery owner is unavailable");
      return deps.recoverNativeReturnSource(op, ctx);
    }
    try {
      op = await reconcileHeldNativeReturnIfRequested(deps, op, ctx);
    } catch (error) {
      return failure(errorMessage(error), false);
    }
    const scoped: MigrateUserDeps = { ...deps, log: operationScopedLog(deps.log) };
    return withLogContext({
      operationId: op.id, migrationId: deps.genMigrationId(op.id), attempt: (op.attempts ?? 0) + 1,
      ...(typeof op.input.fromGatewayId === "string" ? { sourceGateway: op.input.fromGatewayId } : {}),
      ...(typeof op.input.toGatewayId === "string" ? { targetGateway: op.input.toGatewayId, gatewayId: op.input.toGatewayId } : {}),
    }, () => withOperationLogScope(op.id, async () =>
      attributePreemption(scoped, op, await runMigrateUser(scoped, op, ctx)),
    ));
  };
  return (op, ctx) => {
    if (op.input.durableRebuild === true && op.input.plannedSharedRestore !== undefined) {
      return deps.resumeAutomaticSharedRebuild?.(op, ctx) ??
        Promise.resolve(failure("automatic Shared durable rebuild owner is unavailable", false));
    }
    if (op.input.durableRebuild === true) return runPlannedRebuild(deps, op, ctx);
    if (op.input.durableRecovery === true) return runDisklessSharedReturn(deps, op, ctx);
    return runLiveMigration(op, ctx);
  };
}
