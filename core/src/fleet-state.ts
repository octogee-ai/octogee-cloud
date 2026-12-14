import type { RuntimeConfigRestoreOmission } from "@octogee/shared/types/fleet-controller";
import { GATEWAY_UNREACHABLE_AFTER_MS, type ScheduleTransferDoc } from "@octogee/shared/types/fleet-controller";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { assertSameAgentStoreCell, isCrossCellMigrationError } from "@octogee/shared/types/agent-store-cells";
import { ephemeralSourceMatches, excludedDisklessActivation, excludedDisklessWriter } from "./isolated-gateway-lifecycle/ephemeral-recovery-state.js";
import { parseWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
import { readNativeSchedulerRetirementCustody } from "./placement-migrations.js";
import { promoteDurableRebuildHomeInTransaction, type DurableRebuildHomePromotion } from "./durable-rebuild-home.js";
import { readSharedGatewayAutoscalingConfigInStore, readSharedGatewayPoolConfigInStore } from "./shared-gateway-pool-read.js";
import { isDeepStrictEqual } from "node:util";
import {
  type GatewayRuntime,
  type UserMigrationV2GatewayRootFence,
  resolveGatewayRuntime,
  resolveUserGatewayControlState,
  readSchedulerMigrationIdentity,
} from "@octogee/shared/types/glm";
import {
  releasePayloadHash,
  hasFreshReadyKubernetesObservation,
  isGatewayRuntimeDoc,
  projectGatewayDesiredRootForGateway,
  type AssignmentSource,
  type AssignmentState,
  type GatewayRuntimeDoc,
} from "@octogee/shared/types/gateway-releases";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import type { FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { readWorkspaceMigrationMarker, type WorkspaceMigrationMarker, type WorkspaceMigrationPhase } from "@octogee/shared/types/workspace-migration";
import {
  type CutoverCommit,
  userMigrationV2GatewayRootFenceEqual,
  userMigrationV2GatewayRootFenceMatches,
} from "./user-migration-v2.js";
import {
  withCurrentSizingKey,
  type SizingKeyReader,
  type CurrentSizingKey,
} from "./sizing-key.js";
import { builderActivateOperationId, builderReturnOperationId } from "@octogee/shared/types/isolated-operation-ids";
import { gatewayAuthorizationFromRootDocument, readGatewayArtifactInStore } from "./gateway-live-release.js";
import { gatewayRetiredInStore } from "./gateway-retirement-claim.js";
import { requireFleetControllerPlacementOwner, type PlacementOwnerFence } from "./placement-automation-owner.js";
import { MalformedRecordError } from "./platform-state/index.js";
import type {
  ActivationLeaseFence,
  AgentStoreRecord,
  UserFences,
  PlatformUserRecord,
  FleetRegistryRecord,
  GatewayAssignment,
  GatewayRoot,
  OperationRecord,
  PlatformStateStore,
  PlatformStateTransaction,
  Stored,
} from "./platform-state/index.js";

const USER_ACTIVATION_LEASE_SOURCE = "builder-activation-lease";

const MIGRATE_USER_OPERATION_KIND = "migrate-user" as const;
const CLEAR = { clear: true } as const;

type Data = Record<string, unknown>;
type User = Stored<PlatformUserRecord>;
type Assignment = Stored<GatewayAssignment>;

export interface FleetStateDeps {
  store: PlatformStateStore;
  now?: () => Date;
  log?: (msg: string) => void;
}

export interface CutoverDeps extends FleetStateDeps {
  readSizingKey: SizingKeyReader;
}

export class FleetStatePreconditionError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "FleetStatePreconditionError";
  }
}

function nowMs(deps: Pick<FleetStateDeps, "now">): number {
  return deps.now ? deps.now().getTime() : Date.now();
}

function recordOrEmpty(value: unknown): Data {
  if (!value || typeof value !== "object" || Array.isArray(value)) return {};
  return value as Data;
}

function withoutRevision(record: { readonly revision: unknown } | null): Data | undefined {
  if (record === null) return undefined;
  const { revision: _revision, ...data } = record;
  return data;
}

function runtimeDocument(record: Stored<FleetRegistryRecord> | null): Data | undefined {
  const data = withoutRevision(record);
  return data === undefined ? undefined : { docKind: "runtime", ...data };
}

function operationData(record: Stored<OperationRecord> | null): Data | undefined {
  return record === null ? undefined : record as unknown as Data;
}

function migrationMarker(user: User | null): WorkspaceMigrationMarker | null {
  return readWorkspaceMigrationMarker({ migration: user?.fences.migration });
}

function activationLeaseView(user: User | null): Data {
  return { activationLease: user?.activationLease ?? undefined };
}

function interactiveAccess(user: User | null): boolean {
  return accountAllowsInteractiveAccess({ accountLifecycle: user?.accountLifecycle ?? undefined });
}

function assertRestoreUnfenced(user: User | null): void {
  if (user?.fences.restoreFence !== undefined) throw new FleetStatePreconditionError("user restore outcome is unresolved");
  if (user?.fences.sourceTransferFence !== undefined) throw new FleetStatePreconditionError("user source transfer outcome is unresolved");
}

async function clearWorkspaceMigrationMarker(tx: PlatformStateTransaction, user: User | null, uid: string): Promise<void> {
  await tx.users.records.setFence(uid, "migration", CLEAR, user?.fences.migration ?? "absent");
}

function workspaceMigrationMarker(
  operationId: string | undefined,
  startedAt: number,
): WorkspaceMigrationMarker {
  return { state: "moving", startedAt, ...(operationId ? { operationId } : {}) };
}

export async function setWorkspaceMigrationPhase(
  deps: FleetStateDeps,
  params: { uid: string; sourceGatewayId: string; operationId: string; phase: WorkspaceMigrationPhase },
): Promise<void> {
  const startedAt = nowMs(deps);
  const { phase } = params;
  const state = phase === "preparing" || phase === "waiting" ? "preparing" : "moving";
  const progress: Pick<WorkspaceMigrationMarker, "phase" | "activity"> =
    phase === "activating" || phase === "checkpointing" ? { phase: "transferring", activity: phase } : { phase };
  await deps.store.transaction({ label: "fleet-state.setWorkspaceMigrationPhase" }, async (tx) => {
    const [user, stored] = await Promise.all([
      tx.users.records.get(params.uid),
      tx.journal.operations.get(params.operationId),
    ]);
    assertRestoreUnfenced(user);
    const operation = recordOrEmpty(stored);
    const input = recordOrEmpty(operation.input);
    const prior = migrationMarker(user);
    const expectedGateway = params.phase === "connecting" && typeof operation.cutoverCommittedAt === "number"
      ? input.toGatewayId : params.sourceGatewayId;
    const exact = [
      user !== null, stored !== null,
      operation.kind === "migrate-user", operation.status === "running",
      operation.cancellationRequestedAt === undefined || migrationCancellationDeferred(operation, params.operationId), input.uid === params.uid,
      input.fromGatewayId === params.sourceGatewayId, user?.gateway?.gatewayId === expectedGateway,
      !prior?.operationId || prior.operationId === params.operationId,
    ].every(Boolean);
    if (!exact) throw new Error("workspace migration phase authority changed");
    await tx.users.records.setFence(params.uid, "migration", {
      state, ...progress,
      operationId: params.operationId,
      startedAt: prior?.startedAt ?? startedAt,
    }, user?.fences.migration ?? "absent");
  });
}

export interface WorkspaceMigrationPreparationParams {
  uid: string;
  sourceGatewayId: string;
  operationId: string;
  sourceAssignmentMode: "assigned" | "unassigned-live";
  sourceRelease: number;
  sourceEpoch: number;
  sourceRootUpdatedAt?: number;
}

export interface WorkspaceMigrationRecoveryParams {
  uid: string;
  sourceGatewayId: string;
  operationId: string;
  sourceEpoch: number;
  claimStartedAt: number;
}

export interface WorkspaceMigrationSourcePreparationParams extends WorkspaceMigrationRecoveryParams {
  slug: string;
  targetGatewayId: string;
}

export async function assertWorkspaceMigrationSourcePreparationAuthority(deps: FleetStateDeps, params: WorkspaceMigrationSourcePreparationParams): Promise<void> {
  if (![params.uid, params.slug, params.sourceGatewayId, params.targetGatewayId, params.operationId].every(value =>
    typeof value === "string" && value.length > 0 && !value.includes("/")) ||
    params.sourceGatewayId === params.targetGatewayId || !Number.isSafeInteger(params.sourceEpoch) || params.sourceEpoch < 0 ||
    !Number.isSafeInteger(params.claimStartedAt) || params.claimStartedAt <= 0) {
    throw new Error("workspace migration source preparation identity is invalid");
  }
  await deps.store.transaction({ label: "fleet-state.assertWorkspaceMigrationSourcePreparationAuthority", readOnly: true }, async (tx) => {
    const [user, stored, source, storedSourceRoot, target, storedTargetRoot, targetRuntime] = await Promise.all([
      tx.users.records.get(params.uid),
      tx.journal.operations.get(params.operationId),
      tx.gateways.assignments.get(params.sourceGatewayId, params.uid),
      tx.gateways.roots.get(params.sourceGatewayId),
      tx.gateways.assignments.get(params.targetGatewayId, params.uid),
      tx.gateways.roots.get(params.targetGatewayId),
      tx.fleetRegistry.get(params.targetGatewayId),
    ]);
    assertRestoreUnfenced(user);
    const marker = migrationMarker(user);
    const operation = recordOrEmpty(stored);
    const input = recordOrEmpty(operation.input);
    const sourceRoot = projectGatewayDesiredRootForGateway(withoutRevision(storedSourceRoot), params.sourceGatewayId);
    const targetRoot = projectGatewayDesiredRootForGateway(withoutRevision(storedTargetRoot), params.targetGatewayId);
    const exact = [
      user !== null, stored !== null,
      user?.gateway?.gatewayId === params.sourceGatewayId, user?.slug === params.slug,
      sourcePreparationJournalCurrent(params, marker, operation, input),
      preparationAssignmentMatches(params, source), source?.slug === params.slug,
      sourceRoot?.gatewayClass === "shared", sourceRoot?.desiredStatus === "running" || sourceRoot?.desiredStatus === "draining",
      storedSourceRoot?.runtimeRestartFence === undefined,
      storedTargetRoot?.runtimeRestartFence === undefined,
      targetRoot?.desiredStatus === "running", target === null,
      sourcePreparationAttemptClean(operation, params), sourcePreparationTargetUnadmitted(runtimeDocument(targetRuntime), params),
    ].every(Boolean);
    if (!exact) throw new Error("workspace migration source preparation authority changed");
    assertRecoveryTarget({
      operationId: params.operationId, input, openclaw: activationLeaseView(user), sourceEpoch: params.sourceEpoch,
      targetRoot: withoutRevision(storedTargetRoot), schedulerHandoff: undefined,
    });
  });
}

function sourcePreparationJournalCurrent(
  params: WorkspaceMigrationSourcePreparationParams,
  marker: WorkspaceMigrationMarker | null,
  operation: Data,
  input: Data,
): boolean {
  return [
    marker?.operationId === params.operationId, marker?.state === "preparing", marker?.phase === "preparing",
    operation.kind === MIGRATE_USER_OPERATION_KIND, operation.status === "running", operation.startedAt === params.claimStartedAt,
    operation.cancellationRequestedAt === undefined, operation.cutoverCommittedAt === undefined,
    operation.userMigrationV2 === undefined, operation.sourceTransferExecution === undefined,
    operation.restoreAttempt === undefined,
    operation.schedulerHandoffLost === undefined, input.recoverSourceOnly !== true, input.sourceTransferMode === undefined,
    input.uid === params.uid, input.fromGatewayId === params.sourceGatewayId, input.toGatewayId === params.targetGatewayId,
    input.userSlug === undefined || input.userSlug === params.slug,
  ].every(Boolean);
}

function sourcePreparationAttemptClean(operation: Data, params: WorkspaceMigrationSourcePreparationParams): boolean {
  if (!Array.isArray(operation.steps) || operation.steps.length !== 0) return false;
  if (operation.schedulerHandoff === undefined) return operation.schedulerHandoffReleased === undefined && operation.schedulerHandoffReleasedAt === undefined;
  const handoff = recordOrEmpty(operation.schedulerHandoff);
  const identity = readSchedulerMigrationIdentity(params.operationId, handoff.migrationId);
  return [
    operation.schedulerHandoffReleased === true,
    Number.isSafeInteger(operation.schedulerHandoffReleasedAt),
    identity !== null && identity.claimStartedAt < params.claimStartedAt,
    identity !== null && Number(operation.schedulerHandoffReleasedAt) >= identity.claimStartedAt,
    handoff.uid === params.uid, handoff.slug === params.slug,
    handoff.fromGatewayId === params.sourceGatewayId, handoff.toGatewayId === params.targetGatewayId,
  ].every(Boolean);
}

function sourcePreparationTargetUnadmitted(runtime: Data | undefined, params: WorkspaceMigrationSourcePreparationParams): boolean {
  if (runtime === undefined) return true;
  const heartbeat = recordOrEmpty(runtime.heartbeat);
  return isGatewayRuntimeDoc(runtime) && runtime.gatewayId === params.targetGatewayId &&
    Array.isArray(heartbeat.mountedCustomers) && !heartbeat.mountedCustomers.includes(params.slug) &&
    Array.isArray(heartbeat.migratingIn) && !heartbeat.migratingIn.includes(params.slug);
}

export async function assertWorkspaceMigrationRecoveryAuthority(deps: FleetStateDeps, params: WorkspaceMigrationRecoveryParams): Promise<void> {
  await workspaceMigrationRecovery(deps, params, false);
}

export function userActivationRecoveryTargetMatches(params: {
  operationId: string;
  input: Record<string, unknown>;
  openclaw: Record<string, unknown>;
  sourceEpoch: number;
  targetRoot: unknown;
}): boolean {
  const { input, openclaw } = params;
  const lease = recordOrEmpty(openclaw.activationLease);
  const root = recordOrEmpty(params.targetRoot);
  const allocation = recordOrEmpty(root.allocation);
  const generationValid = Number.isSafeInteger(lease.generation) && Number(lease.generation) > 0;
  return [
    params.operationId === (generationValid && typeof input.toGatewayId === "string" && input.toGatewayId !== ""
      ? builderActivateOperationId(input.toGatewayId, lease.generation as number)
      : null),
    input.source === USER_ACTIVATION_LEASE_SOURCE,
    root.gatewayClass === "isolated", root.gatewayId === input.toGatewayId, root.ownerUid === input.uid,
    allocation.kind === "disposable-builder", allocation.claimedByUid === input.uid,
    typeof lease.leaseId === "string", lease.leaseId !== "", allocation.leaseId === lease.leaseId,
    Number.isSafeInteger(lease.generation), Number(lease.generation) > 0, allocation.generation === lease.generation,
    lease.status === "activating" || lease.status === "failed",
    lease.sourceGatewayId === input.fromGatewayId, lease.sourceAssignmentEpoch === params.sourceEpoch,
    lease.targetGatewayId === input.toGatewayId,
  ].every(Boolean);
}

export async function completeWorkspaceMigrationRecovery(deps: FleetStateDeps, params: WorkspaceMigrationRecoveryParams): Promise<void> {
  await workspaceMigrationRecovery(deps, params, true);
}

export function sharedRecoveryTargetCleaned(input: Record<string, unknown>, schedulerHandoff: unknown): boolean {
  if (input.recoverSourceOnly !== true || input.source === USER_ACTIVATION_LEASE_SOURCE) return false;
  const steps = recordOrEmpty(recordOrEmpty(schedulerHandoff).sourceRecovery).steps;
  if (!Array.isArray(steps)) return false;
  return steps.some(value => {
    const step = recordOrEmpty(value);
    return step.name === "rollback:unmount-target" && step.status === "done";
  });
}

export function retiredTargetSourceRecovery(input: Record<string, unknown>, schedulerHandoff: unknown): boolean {
  const retiredTarget = recordOrEmpty(recordOrEmpty(recordOrEmpty(schedulerHandoff).sourceRecovery).retiredTarget);
  return input.recoverSourceOnly === true && input.source !== USER_ACTIVATION_LEASE_SOURCE &&
    typeof input.toGatewayId === "string" && retiredTarget.gatewayId === input.toGatewayId;
}

export function isolatedTargetBelongsToUser(targetRoot: unknown, input: Record<string, unknown>): boolean {
  const root = projectGatewayDesiredRootForGateway(targetRoot, String(input.toGatewayId));
  return root?.gatewayClass === "isolated" && typeof input.uid === "string" && root.ownerUid === input.uid &&
    root.allocation?.kind === "disposable-builder" && root.allocation.claimedByUid === input.uid;
}

function assertRecoveryTarget(params: Parameters<typeof userActivationRecoveryTargetMatches>[0] & { schedulerHandoff: unknown }): void {
  const matches = params.input.source === USER_ACTIVATION_LEASE_SOURCE
    ? userActivationRecoveryTargetMatches(params)
    : sharedRecoveryTargetCleaned(params.input, params.schedulerHandoff) ||
      projectGatewayDesiredRootForGateway(params.targetRoot, String(params.input.toGatewayId))?.gatewayClass === "shared" ||
      isolatedTargetBelongsToUser(params.targetRoot, params.input);
  if (!matches) throw new Error("workspace migration recovery target authority changed");
}

async function workspaceMigrationRecovery(
  deps: FleetStateDeps,
  params: WorkspaceMigrationRecoveryParams,
  complete: boolean,
): Promise<void> {
  const completedAt = nowMs(deps);
  const label = complete ? "fleet-state.completeWorkspaceMigrationRecovery" : "fleet-state.assertWorkspaceMigrationRecoveryAuthority";
  await deps.store.transaction({ label, readOnly: !complete }, async (tx) => {
    const [user, stored, source, sourceRoot] = await Promise.all([
      tx.users.records.get(params.uid),
      tx.journal.operations.get(params.operationId),
      tx.gateways.assignments.get(params.sourceGatewayId, params.uid),
      tx.gateways.roots.get(params.sourceGatewayId),
    ]);
    assertRestoreUnfenced(user);
    const operation = recordOrEmpty(stored);
    const input = recordOrEmpty(operation.input);
    const handoff = recordOrEmpty(operation.schedulerHandoff);
    const exact = [
      recoveryIntentMatches(params, input, handoff),
      operation.kind === MIGRATE_USER_OPERATION_KIND, operation.status === "running",
      operation.startedAt === params.claimStartedAt, Number.isFinite(params.claimStartedAt), params.claimStartedAt > 0,
      operation.cutoverCommittedAt === undefined, operation.userMigrationV2 === undefined,
      operation.cancellationRequestedAt === undefined,
      input.uid === params.uid, input.fromGatewayId === params.sourceGatewayId,
      typeof input.toGatewayId === "string", input.toGatewayId !== params.sourceGatewayId,
      recoverySourceCurrent(params, user, source),
      projectGatewayDesiredRootForGateway(withoutRevision(sourceRoot), params.sourceGatewayId)?.gatewayClass === "shared",
    ].every(Boolean);
    if (!exact) throw new Error("workspace migration recovery authority changed");
    const [target, targetRoot] = await Promise.all([
      tx.gateways.assignments.get(String(input.toGatewayId), params.uid),
      tx.gateways.roots.get(String(input.toGatewayId)),
    ]);
    if (target !== null) throw new Error("workspace migration recovery target assignment remains");
    if (retiredTargetSourceRecovery(input, handoff)) {
      if (!await gatewayRetiredInStore(tx, String(input.toGatewayId))) throw new Error("workspace migration recovery target authority changed");
    } else {
      assertRecoveryTarget({
        operationId: params.operationId, input, openclaw: activationLeaseView(user), sourceEpoch: params.sourceEpoch,
        targetRoot: withoutRevision(targetRoot), schedulerHandoff: handoff,
      });
    }
    if (!complete) return;
    await tx.gateways.assignments.patch(
      params.sourceGatewayId,
      params.uid,
      { state: "serving", updatedByOperationId: params.operationId, updatedAt: completedAt },
      { epoch: params.sourceEpoch },
    );
    await tx.journal.operations.patch(
      params.operationId,
      { schedulerHandoffReleased: true, schedulerHandoffReleasedAt: completedAt },
      { status: ["running"], startedAt: params.claimStartedAt },
    );
    await clearWorkspaceMigrationMarker(tx, user, params.uid);
  });
}

function recoveryIntentMatches(params: WorkspaceMigrationRecoveryParams, input: Data, handoff: Data): boolean {
  if (input.recoverSourceOnly !== true) return true;
  const recovery = recordOrEmpty(handoff.sourceRecovery);
  return [
    handoff.uid === params.uid, handoff.fromGatewayId === params.sourceGatewayId, handoff.toGatewayId === input.toGatewayId,
    readSchedulerMigrationIdentity(params.operationId, handoff.migrationId) !== null, recovery.migrationId === handoff.migrationId,
    recovery.sourceEpoch === params.sourceEpoch, Array.isArray(recovery.steps),
  ].every(Boolean);
}

function recoverySourceCurrent(params: WorkspaceMigrationRecoveryParams, user: User | null, source: Assignment | null): boolean {
  if (source === null) return false;
  const marker = migrationMarker(user);
  const ownedBySource = source.updatedByOperationId === params.operationId;
  return [
    user?.gateway?.gatewayId === params.sourceGatewayId,
    marker?.operationId === params.operationId ||
      user?.fences.migration === undefined && source.state === "serving" && ownedBySource,
    source.uid === params.uid, source.gatewayId === params.sourceGatewayId, source.epoch === params.sourceEpoch,
    Number.isSafeInteger(params.sourceEpoch), params.sourceEpoch >= 0,
    source.state === "serving" || source.state === "quiescing" && ownedBySource,
  ].every(Boolean);
}

function preparationAssignmentMatches(
  params: Pick<WorkspaceMigrationPreparationParams, "uid" | "sourceGatewayId" | "sourceEpoch">,
  source: Assignment | null,
): boolean {
  return source !== null && source.uid === params.uid && source.gatewayId === params.sourceGatewayId &&
    source.state === "serving" && Number.isSafeInteger(params.sourceEpoch) && params.sourceEpoch >= 0 &&
    source.epoch === params.sourceEpoch;
}

async function preparationSourceMatches(
  tx: PlatformStateTransaction,
  params: WorkspaceMigrationPreparationParams,
  source: Assignment | null,
): Promise<boolean> {
  if (params.sourceAssignmentMode === "assigned") return preparationAssignmentMatches(params, source);
  if (params.sourceAssignmentMode !== "unassigned-live" || source !== null || params.sourceEpoch !== 0 ||
      !Number.isSafeInteger(params.sourceRelease) || params.sourceRelease < 1 ||
      !Number.isFinite(params.sourceRootUpdatedAt)) return false;
  const stored = await tx.gateways.roots.get(params.sourceGatewayId);
  const root = gatewayAuthorizationFromRootDocument(withoutRevision(stored), params.sourceGatewayId)?.gateway;
  return root !== undefined && root.desiredStatus === "running" &&
    root.desiredRelease === params.sourceRelease && root.liveRelease === params.sourceRelease &&
    root.updatedAt === params.sourceRootUpdatedAt;
}

export async function clearWorkspaceMigrationPreparation(
  deps: FleetStateDeps,
  params: WorkspaceMigrationPreparationParams,
): Promise<void> {
  await deps.store.transaction({ label: "fleet-state.clearWorkspaceMigrationPreparation" }, async (tx) => {
    const [user, stored, source] = await Promise.all([
      tx.users.records.get(params.uid),
      tx.journal.operations.get(params.operationId),
      tx.gateways.assignments.get(params.sourceGatewayId, params.uid),
    ]);
    assertRestoreUnfenced(user);
    const marker = migrationMarker(user);
    const operation = recordOrEmpty(stored);
    const input = recordOrEmpty(operation.input);
    const exact = [
      user !== null, stored !== null,
      marker?.state === "preparing", marker?.operationId === params.operationId,
      user?.gateway?.gatewayId === params.sourceGatewayId,
      input.uid === params.uid, input.fromGatewayId === params.sourceGatewayId,
      typeof input.toGatewayId === "string", input.toGatewayId !== params.sourceGatewayId,
      await preparationSourceMatches(tx, params, source),
      preparationCleanupMatches(operation, marker?.phase),
    ].every(Boolean);
    if (!exact) throw new Error("workspace preparation cleanup authority changed");
    const target = await tx.gateways.assignments.get(String(input.toGatewayId), params.uid);
    if (target !== null) throw new Error("workspace preparation target assignment remains");
    await clearWorkspaceMigrationMarker(tx, user, params.uid);
  });
}

function transferringRollbackConfirmed(operation: Data): boolean {
  const steps = (operation.steps as unknown[]).map(recordOrEmpty);
  const once = (name: string, statuses: string[]) => {
    const matches = steps.filter(step => step.name === name);
    return matches.length === 1 && statuses.includes(String(matches[0]?.status));
  };
  return once("quiesce-source", ["done"]) &&
    (once("final-sync-state", ["failed"]) || once("verify-target", ["failed"])) &&
    once("rollback:unmount-target", ["done"]) && once("rollback:resume-ingress", ["done"]);
}

function preparationCleanupMatches(operation: Data, phase: unknown): boolean {
  if (phase === "preparing" && preparationStepsMatch(operation, "done")) return true;
  if (operation.kind !== MIGRATE_USER_OPERATION_KIND ||
      !["running", "failed"].includes(String(operation.status)) ||
      operation.cutoverCommittedAt !== undefined || operation.userMigrationV2 !== undefined ||
      operation.cancellationRequestedAt !== undefined || !Array.isArray(operation.steps)) return false;
  if (phase === "transferring" || phase === "connecting") {
    return transferringRollbackConfirmed(operation);
  }
  if (phase !== "preparing" && phase !== "waiting") return false;
  const steps = operation.steps.map(value => {
    const step = recordOrEmpty(value);
    return [step.name, step.status];
  });
  if (phase === "preparing") return steps.length === 0 || isDeepStrictEqual(steps, [["keys-sync-state", "failed"]]);
  return isDeepStrictEqual(steps, [
    ["keys-sync-state", "done"], ["pre-sync-state", "done"],
    ["wait-for-active-work", "failed"], ["rollback:unmount-target", "done"],
  ]);
}

export async function clearRetiredUserActivationPreparation(
  deps: FleetStateDeps,
  params: { uid: string; targetGatewayId: string; generation: number; retirementOperationId: string },
): Promise<boolean> {
  const operationId = builderActivateOperationId(params.targetGatewayId, params.generation);
  return deps.store.transaction({ label: "fleet-state.clearRetiredBuilderActivationPreparation" }, async (tx) => {
    const [user, stored, storedTargetRoot, storedRetirement, targetAssignment] = await Promise.all([
      tx.users.records.get(params.uid),
      tx.journal.operations.get(operationId),
      tx.gateways.roots.get(params.targetGatewayId),
      tx.journal.operations.get(params.retirementOperationId),
      tx.gateways.assignments.get(params.targetGatewayId, params.uid),
    ]);
    const marker = migrationMarker(user);
    if (marker?.operationId !== operationId) return false;
    assertRestoreUnfenced(user);
    const operation = recordOrEmpty(stored);
    const input = recordOrEmpty(operation.input);
    if (typeof input.fromGatewayId !== "string" || input.fromGatewayId === "") throw new Error("retired activation preparation source is missing");
    const sourceGatewayId = input.fromGatewayId;
    const [sourceAssignment, sourceRoot] = await Promise.all([
      tx.gateways.assignments.get(sourceGatewayId, params.uid),
      tx.gateways.roots.get(sourceGatewayId),
    ]);
    const lease = user?.activationLease;
    const sourceEpoch = typeof lease?.sourceAssignmentEpoch === "number" ? lease.sourceAssignmentEpoch : NaN;
    const targetRoot = withoutRevision(storedTargetRoot);
    const retirement = recordOrEmpty(storedRetirement);
    const handoff = recordOrEmpty(operation.schedulerHandoff);
    const exact = [
      marker.state === "preparing", marker.phase === "preparing",
      operation.status === "failed", operation.userMigrationV2 === undefined,
      operation.schedulerHandoffReleased === true,
      preparationStepsMatch(operation, "failed"),
      input.uid === params.uid, input.toGatewayId === params.targetGatewayId,
      user?.gateway?.gatewayId === sourceGatewayId,
      handoff.uid === params.uid, handoff.fromGatewayId === sourceGatewayId, handoff.toGatewayId === params.targetGatewayId,
      preparationAssignmentMatches({ uid: params.uid, sourceGatewayId, sourceEpoch }, sourceAssignment),
      projectGatewayDesiredRootForGateway(withoutRevision(sourceRoot), sourceGatewayId)?.gatewayClass === "shared",
      targetAssignment === null,
      userActivationRecoveryTargetMatches({ operationId, input, openclaw: activationLeaseView(user), sourceEpoch, targetRoot }),
      projectGatewayDesiredRootForGateway(targetRoot, params.targetGatewayId)?.desiredStatus === "retired",
      recordOrEmpty(targetRoot?.retirementClaim).operationId === params.retirementOperationId,
      retirement.kind === "retire-gateway", retirement.status === "succeeded",
      recordOrEmpty(retirement.input).gatewayId === params.targetGatewayId,
    ].every(Boolean);
    if (!exact) throw new Error("retired activation preparation cleanup authority changed");
    await clearWorkspaceMigrationMarker(tx, user, params.uid);
    return true;
  });
}

function preparationStepsMatch(operation: Data, unmountStatus: "done" | "failed"): boolean {
  if (operation.kind !== MIGRATE_USER_OPERATION_KIND ||
      !["running", "failed"].includes(String(operation.status)) ||
      operation.cutoverCommittedAt !== undefined || !Array.isArray(operation.steps)) return false;
  const expected: Record<string, string> = {
    "keys-sync-state": "done",
    "pre-sync-state": "failed",
    "rollback:unmount-target": unmountStatus,
  };
  return operation.steps.length === Object.keys(expected).length &&
    operation.steps.every((value) => {
      const step = recordOrEmpty(value);
      return typeof step.name === "string" && Object.hasOwn(expected, step.name) && expected[step.name] === step.status;
    }) && new Set(operation.steps.map(value => recordOrEmpty(value).name)).size === Object.keys(expected).length;
}

export interface UserRestoreInput {
  fromGatewayId: string;
  uid: string;
  slug: string;
  gatewayId: string;
  assignmentEpoch: number;
  operationId: string;
  claimStartedAt: number;
  attemptId: string;
}

class UserRestoreAuthorityUnavailableError extends Error {}

function assertUserRestoreInput(input: UserRestoreInput): void {
  if (![input.uid, input.slug, input.gatewayId, input.fromGatewayId, input.operationId, input.attemptId].every(value => typeof value === "string" && value.length > 0) ||
      !Number.isSafeInteger(input.assignmentEpoch) || input.assignmentEpoch < 0 ||
      !Number.isSafeInteger(input.claimStartedAt) || input.claimStartedAt <= 0) {
    throw new UserRestoreAuthorityUnavailableError("user restore identity is invalid");
  }
}

interface UserRestoreAuthority {
  user: User;
  operation: Data;
  gateway: Stored<GatewayRoot> | null;
  assignment: Assignment;
  excludedSource: Assignment | null;
}

async function readUserRestoreAuthority(tx: PlatformStateTransaction, input: UserRestoreInput, now: number): Promise<UserRestoreAuthority> {
  assertUserRestoreInput(input);
  const [user, stored, assignment, gateway] = await Promise.all([
    tx.users.records.get(input.uid),
    tx.journal.operations.get(input.operationId),
    tx.gateways.assignments.get(input.gatewayId, input.uid),
    tx.gateways.roots.get(input.gatewayId),
  ]);
  if (gateway?.runtimeRestartFence !== undefined) throw new UserRestoreAuthorityUnavailableError("gateway runtime restart outcome is unresolved");
  const operation = recordOrEmpty(stored);
  const reserving = operationInputIsReservedRebuild(operation);
  const excludedSource = reserving ? await readReservedRebuildSource(tx, input, operation) : null;
  const exact = [
    stored !== null, !reserving || excludedSource !== null,
    userRestoreOperationCurrent(operation, input),
    userRestoreAssignmentCurrent(assignment, input, reserving),
  ].every(Boolean);
  if (!exact || assignment === null || user === null || !userRestoreUserCurrent(user, input, reserving)) {
    throw new UserRestoreAuthorityUnavailableError("user restore authority changed");
  }
  const intent = recordOrEmpty(operation.restoreAttempt);
  if (intent.freshRuntimeStores === true) {
    await assertFreshUserRestoreRelease(tx, input, { user, operation, gateway, assignment, excludedSource }, intent, now);
  }
  return { user, operation, gateway, assignment, excludedSource };
}

async function assertFreshUserRestoreRelease(tx: PlatformStateTransaction, input: UserRestoreInput,
  current: UserRestoreAuthority, intent: Data, now: number): Promise<void> {
  const { gateway, user, operation, assignment } = current;
  const selected = recordOrEmpty(intent.targetRelease);
  const request = recordOrEmpty(operation.input);
  const fence = recordOrEmpty(user.fences.restoreFence);
  if (!gateway || !freshRestoreGatewayMatches(gateway, input, request, selected) || ![
    fence.freshRuntimeStores === true, isDeepStrictEqual(fence.targetRelease, selected),
    fence.expectedSystemConfigCommit === intent.expectedSystemConfigCommit,
    typeof intent.expectedSystemConfigCommit === "string", /^[a-f0-9]{40}$/.test(String(intent.expectedSystemConfigCommit)),
    assignment.updatedByOperationId === input.operationId,
  ].every(Boolean)) {
    throw new UserRestoreAuthorityUnavailableError("fresh store restore has lost its dispatched destination");
  }
  const artifact = await readGatewayArtifactInStore(tx, input.gatewayId, gateway.liveRelease);
  if (!artifact?.openclawSourceSha || artifact.openclawSourceSha !== selected.openclawSourceSha ||
      releasePayloadHash(artifact) !== selected.payloadHash) {
    throw new UserRestoreAuthorityUnavailableError("fresh store restore target release changed");
  }
  if (gateway.gatewayClass === "shared" && request.durableRebuild === true) {
    await assertPlannedSharedRestoreWriter(tx, current, { request, fence, intent }, now);
  }
}

function freshRestoreGatewayMatches(gateway: GatewayRoot, input: UserRestoreInput, request: Data, selected: Data): boolean {
  if (gateway.retirementClaim || gateway.desiredStatus !== "running" ||
      selected.release !== gateway.liveRelease || selected.release !== gateway.desiredRelease) return false;
  if (gateway.gatewayClass === "shared") {
    return request.durableRebuild !== true || (!gateway.ownerUid && !gateway.builderSlug &&
      request.source === "continuous-placement-policy" && isDeepStrictEqual(request.targetRelease, selected));
  }
  return gateway.gatewayClass === "isolated" && request.durableRebuild === true &&
    gateway.ownerUid === input.uid && gateway.builderSlug === input.slug && isDeepStrictEqual(request.targetRelease, selected);
}

async function assertPlannedSharedRestoreWriter(
  tx: PlatformStateTransaction, current: UserRestoreAuthority, { request, fence, intent }: { request: Data; fence: Data; intent: Data }, now: number,
): Promise<void> {
  const { gateway, operation, user } = current;
  const { pendingNativeSchedulerRetirement: _retirement, ...fences } = user.fences;
  if (fences.migration?.operationId !== operation.id ||
      unsettledUserFences(fences).some(name => name !== "migration" && name !== "restoreFence") ||
      await readNativeSchedulerRetirementCustody(tx, user) !== "confirmed") {
    throw new UserRestoreAuthorityUnavailableError("planned Shared restore fence or native retirement authority changed");
  }
  const scope = recordOrEmpty(request.plannedSharedRestore);
  const { targetPodUid, targetPodName } = scope;
  const published = gateway?.ephemeralWriter;
  const runtime = gateway ? await tx.fleetRegistry.get(gateway.gatewayId) : null;
  const release = recordOrEmpty(intent.targetRelease);
  const publishedMatches = !published || (!published.exclusion && published.podUid === targetPodUid && published.podName === targetPodName);
  if (![
    operation.origin === "automatic", typeof targetPodUid === "string", targetPodUid, typeof targetPodName === "string", targetPodName,
    isDeepStrictEqual(scope, fence.plannedSharedRestore), isDeepStrictEqual(scope, intent.plannedSharedRestore), publishedMatches,
    runtime?.release === release.release, runtime?.openclawHealthyBuild === release.openclawSourceSha,
    matchesCurrentSharedRestorePod(runtime, scope, now),
  ].every(Boolean)) throw new UserRestoreAuthorityUnavailableError("planned Shared restore has lost its destination pod");
}

function matchesCurrentSharedRestorePod(runtime: FleetRegistryRecord | null, scope: Data, now: number): boolean {
  const observed = runtime?.kubernetes;
  const [pod] = observed?.pods ?? [];
  return Boolean(observed && [
    runtime?.runtime === "cluster", observed.observedAt <= now, observed.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
    observed.status === "ready", observed.totalPods === 1, observed.readyPods === 1, observed.pods?.length === 1,
    pod?.uid === scope.targetPodUid, pod?.name === scope.targetPodName,
  ].every(Boolean));
}

async function readReservedRebuildSource(tx: PlatformStateTransaction, input: UserRestoreInput, operation: Data): Promise<Assignment | null> {
  const assignments = await tx.gateways.assignments.listForUid(input.uid);
  const source = assignments.find(row => row.gatewayId === input.fromGatewayId);
  return assignments.length === 2 && source?.slug === input.slug && source.state === "quiescing" &&
    source.epoch === recordOrEmpty(operation.input).expectedSourceEpoch && source.updatedByOperationId === input.operationId ? source : null;
}

function operationInputIsReservedRebuild(operation: Data): boolean {
  return recordOrEmpty(operation.input).durableRebuild === true && operation.cutoverCommittedAt === undefined;
}

function userRestoreUserCurrent(user: User, input: UserRestoreInput, reserving: boolean): boolean {
  return [
    user.slug === input.slug, interactiveAccess(user),
    user.gateway?.gatewayId === (reserving ? input.fromGatewayId : input.gatewayId), user.openclaw.status === "complete",
  ].every(Boolean);
}

function userRestoreOperationCurrent(operation: Data, input: UserRestoreInput): boolean {
  const operationInput = recordOrEmpty(operation.input);
  const handoff = recordOrEmpty(operation.schedulerHandoff);
  return [
    operation.kind === "migrate-user", operation.status === "running",
    operation.startedAt === input.claimStartedAt,
    operation.cancellationRequestedAt === undefined || migrationCancellationDeferred(operation, input.operationId),
    operationInput.uid === input.uid, operationInput.toGatewayId === input.gatewayId,
    operationInput.fromGatewayId === input.fromGatewayId, input.fromGatewayId !== input.gatewayId,
    operationInputIsReservedRebuild(operation)
      ? recordOrEmpty(operation.restoreAttempt).phase === "dispatched"
      : typeof operation.cutoverCommittedAt === "number" && Number.isFinite(operation.cutoverCommittedAt) && operation.cutoverCommittedAt > 0,
    handoff.uid === input.uid, handoff.slug === input.slug,
    handoff.fromGatewayId === input.fromGatewayId, handoff.toGatewayId === input.gatewayId,
  ].every(Boolean);
}

function userRestoreAssignmentCurrent(assignment: Assignment | null, input: UserRestoreInput, reserving: boolean): boolean {
  if (assignment === null) return false;
  return [
    assignment.uid === input.uid, assignment.slug === input.slug,
    assignment.gatewayId === input.gatewayId, assignment.epoch === input.assignmentEpoch,
    assignment.state === (reserving ? "migrating" : "serving"),
  ].every(Boolean);
}

function hasPriorUserRestoreWork(operation: Data): boolean {
  const histories = Array.isArray(operation.attemptHistory) ? operation.attemptHistory : [];
  const attempts = [operation, ...histories.map(recordOrEmpty)];
  return attempts.some(attempt => Array.isArray(attempt.steps) &&
    attempt.steps.some(step => recordOrEmpty(step).name === "restore-target"));
}

function restoreDispatchClaim(operation: Data, intent: Data): number | null {
  if (intent.dispatchClaimStartedAt !== undefined) {
    return Number.isSafeInteger(intent.dispatchClaimStartedAt) && Number(intent.dispatchClaimStartedAt) > 0
      ? Number(intent.dispatchClaimStartedAt) : null;
  }
  if (Number(intent.dispatchedAt) >= Number(intent.claimStartedAt)) return Number(intent.claimStartedAt);
  const history = Array.isArray(operation.attemptHistory) ? operation.attemptHistory.map(recordOrEmpty) : [];
  const candidates = history.filter(attempt => Number.isSafeInteger(attempt.startedAt) &&
    Number(attempt.startedAt) > 0 && Number(attempt.startedAt) <= Number(intent.dispatchedAt) &&
    Array.isArray(attempt.steps) && attempt.steps.some(step => recordOrEmpty(step).name === "restore-target"));
  return candidates.length === 1 ? Number(candidates[0]!.startedAt) : null;
}

export function resumedRestoreIntent(current: Pick<UserRestoreAuthority, "operation" | "user">, input: Omit<UserRestoreInput, "attemptId">): UserRestoreInput & { dispatchClaimStartedAt: number } {
  const prior = recordOrEmpty(current.operation.restoreAttempt);
  const fence = recordOrEmpty(current.user.fences.restoreFence);
  const identity = ["uid", "slug", "gatewayId", "fromGatewayId", "assignmentEpoch", "operationId"] as const;
  const dispatchClaimStartedAt = restoreDispatchClaim(current.operation, prior);
  const validClock = [
    Number.isSafeInteger(prior.claimStartedAt), Number(prior.claimStartedAt) > 0,
    Number.isSafeInteger(prior.dispatchedAt), Number(prior.dispatchedAt) > 0,
    dispatchClaimStartedAt !== null, Number(dispatchClaimStartedAt) <= Number(prior.claimStartedAt),
    Number(prior.claimStartedAt) <= input.claimStartedAt, Number(prior.dispatchedAt) >= Number(dispatchClaimStartedAt),
  ].every(Boolean);
  const exact = prior.phase === "dispatched" && fence.phase === "dispatched" && validClock &&
    identity.every(key => prior[key] === input[key] && fence[key] === prior[key]) &&
    typeof prior.attemptId === "string" && prior.attemptId.trim().length > 0 &&
    ["attemptId", "claimStartedAt", "dispatchedAt", "dispatchClaimStartedAt"].every(key => fence[key] === prior[key]);
  if (!exact) throw new UserRestoreAuthorityUnavailableError("user restore resumption does not own the dispatch intent");
  if (current.user.fences.sourceTransferFence !== undefined) throw new UserRestoreAuthorityUnavailableError("user source transfer outcome is unresolved");
  return { ...input, attemptId: prior.attemptId as string, dispatchClaimStartedAt: dispatchClaimStartedAt! };
}

export async function readUserRestoreAuthoritySnapshot(
  deps: Pick<FleetStateDeps, "store"> & { now?: FleetStateDeps["now"] },
  scope: { uid: string; slug: string; gatewayId: string },
): Promise<FleetBrokerUserRestoreAuthority | undefined> {
  return deps.store.transaction<FleetBrokerUserRestoreAuthority | undefined>(
    { label: "fleet-state.readCustomerRestoreAuthoritySnapshot", readOnly: true },
    async (tx) => {
      const user = await tx.users.records.get(scope.uid);
      const restoreFence = user?.fences.restoreFence;
      if (restoreFence === undefined) return undefined;
      const fence = recordOrEmpty(restoreFence);
      const operationId = fence.operationId;
      if (typeof operationId !== "string" || !operationId || operationId.includes("/")) {
        throw new UserRestoreAuthorityUnavailableError("user restore authority is malformed");
      }
      const operation = recordOrEmpty(await tx.journal.operations.get(operationId));
      const input: UserRestoreInput = {
        ...scope, operationId,
        fromGatewayId: fence.fromGatewayId as string,
        assignmentEpoch: fence.assignmentEpoch as number,
        attemptId: fence.attemptId as string,
        claimStartedAt: operation.startedAt as number,
      };
      const current = await readUserRestoreAuthority(tx, input, nowMs(deps));
      const intent = recordOrEmpty(current.operation.restoreAttempt);
      if (current.gateway?.gatewayClass !== "shared" && intent.freshRuntimeStores !== true) {
        throw new UserRestoreAuthorityUnavailableError("user restore requires its assigned recovery gateway");
      }
      if (fence.claimStartedAt !== input.claimStartedAt || intent.claimStartedAt !== input.claimStartedAt) {
        throw new UserRestoreAuthorityUnavailableError("user restore authority has not resumed under its current claim");
      }
      const resumed = resumedRestoreIntent(current, input);
      return {
        ...resumed, phase: "dispatched", migrationId: `mig-${operationId}`,
        ...(intent.freshRuntimeStores === true ? { freshRuntimeStores: true, expectedSystemConfigCommit: intent.expectedSystemConfigCommit as string } : {}),
        dispatchedAt: intent.dispatchedAt as number,
      };
    },
  ).catch((error: unknown) => {
    if (error instanceof UserRestoreAuthorityUnavailableError || error instanceof MalformedRecordError) return undefined;
    throw error;
  });
}

function hasBoundStoreRoster(receipt: Data): boolean {
  const { anchors, roster } = receipt;
  if (!Array.isArray(anchors) || !anchors.length || !Array.isArray(roster) || anchors.length !== roster.length) return false;
  const agentIds = anchors.map(raw => recordOrEmpty(raw).agentId);
  return agentIds.every(id => typeof id === "string" && id.length > 0) &&
    new Set(agentIds).size === agentIds.length && isDeepStrictEqual([...agentIds].sort(), [...roster].sort());
}

export async function hasBoundFreshBuilderRestoreStores(tx: PlatformStateTransaction, scope: {
  authority: FleetBrokerUserRestoreAuthority; targetInstanceId: string; now: number;
}): Promise<boolean> {
  const { authority, targetInstanceId, now } = scope;
  try {
    const current = await readUserRestoreAuthority(tx, authority, now);
    const { operation, gateway, user, assignment } = current;
    const intent = recordOrEmpty(operation.restoreAttempt);
    const request = recordOrEmpty(operation.input);
    const fence = recordOrEmpty(user.fences.restoreFence);
    const resumed = resumedRestoreIntent(current, authority);
    const receipt = recordOrEmpty(intent.freshRuntimeStoreReceipt);
    if (![
      operationInputIsReservedRebuild(operation), gateway?.gatewayClass === "isolated", assignment.state === "migrating",
      request.source === "operator-durable-rebuild", request.targetInstanceId === targetInstanceId, /^\d+$/.test(targetInstanceId),
      authority.phase === "dispatched", authority.migrationId === `mig-${authority.operationId}`,
      resumed.attemptId === authority.attemptId, resumed.dispatchClaimStartedAt === authority.dispatchClaimStartedAt,
      authority.dispatchedAt === intent.dispatchedAt, intent.claimStartedAt === authority.claimStartedAt,
      fence.claimStartedAt === authority.claimStartedAt, authority.freshRuntimeStores === true, intent.freshRuntimeStores === true,
      typeof authority.expectedSystemConfigCommit === "string", intent.expectedSystemConfigCommit === authority.expectedSystemConfigCommit,
      receipt.podUid === targetInstanceId, Number.isSafeInteger(receipt.reservedAt), Number.isSafeInteger(receipt.boundAt),
      authority.dispatchedAt <= Number(receipt.reservedAt), Number(receipt.reservedAt) <= Number(receipt.boundAt), Number(receipt.boundAt) <= now,
    ].every(Boolean)) return false;
    return hasBoundStoreRoster(receipt);
  } catch (error) {
    if (error instanceof UserRestoreAuthorityUnavailableError || error instanceof MalformedRecordError) return false;
    throw error;
  }
}

function userRestoreOperationFence(input: UserRestoreInput) {
  return { status: ["running"] as const, startedAt: input.claimStartedAt };
}

export async function beginUserRestore(deps: FleetStateDeps, input: UserRestoreInput, options: { resume?: boolean } = {}): Promise<UserRestoreInput> {
  const now = nowMs(deps);
  return deps.store.transaction({ label: "fleet-state.beginCustomerRestore" }, async (tx) => {
    const current = await readUserRestoreAuthority(tx, input, now);
    if (options.resume === true) {
      const resumed = resumedRestoreIntent(current, input);
      const intent = { ...recordOrEmpty(current.operation.restoreAttempt), ...resumed };
      await tx.users.records.setFence(input.uid, "restoreFence", { ...current.user.fences.restoreFence, ...resumed }, current.user.fences.restoreFence ?? "absent");
      await tx.journal.operations.patch(input.operationId, { restoreAttempt: intent }, userRestoreOperationFence(input));
      return resumed;
    }
    assertRestoreUnfenced(current.user);
    if (current.operation.restoreAttempt !== undefined ||
        hasPriorUserRestoreWork(current.operation)) {
      throw new Error("user restore was already dispatched or has unknown prior work");
    }
    const intent = { ...input, dispatchClaimStartedAt: input.claimStartedAt, phase: "dispatched", dispatchedAt: now };
    await tx.users.records.setFence(input.uid, "restoreFence", intent, "absent");
    await tx.journal.operations.patch(
      input.operationId,
      { restoreAttempt: intent, lastProgressAt: now },
      userRestoreOperationFence(input),
    );
    return input;
  });
}

function droppedFreshRestoreAgents(existing: readonly string[], receipt: Data | undefined): string[] {
  if (!receipt || !hasBoundStoreRoster(receipt)) return [];
  const active = new Set(receipt.roster as string[]);
  return existing.filter(id => !active.has(id));
}

export async function acknowledgeUserRestore(deps: FleetStateDeps, input: UserRestoreInput): Promise<void> {
  const now = nowMs(deps);
  await deps.store.transaction({ label: "fleet-state.acknowledgeCustomerRestore" }, async (tx) => {
    const current = await readUserRestoreAuthority(tx, input, now);
    const attempt = recordOrEmpty(current.operation.restoreAttempt);
    const receipt = attempt.freshRuntimeStores === true ? recordOrEmpty(attempt.freshRuntimeStoreReceipt) : undefined;
    if (receipt && (!Number.isSafeInteger(receipt.boundAt) || !Array.isArray(receipt.anchors) || !receipt.anchors.length)) {
      throw new Error("fresh runtime store receipt is missing before restore acknowledgement");
    }
    for (const value of [current.user.fences.restoreFence, current.operation.restoreAttempt]) {
      const intent = recordOrEmpty(value);
      if (intent.phase !== "dispatched" || Object.entries(input).some(([key, expected]) => intent[key] !== expected)) {
        throw new Error("user restore acknowledgement does not own the dispatch intent");
      }
    }
    const reservedRebuild = operationInputIsReservedRebuild(current.operation);
    if (reservedRebuild) await acknowledgeReservedRebuildPlacement(tx, current, input, attempt, now);
    const prunedAgents = droppedFreshRestoreAgents(current.user.agents.agentIds, receipt);
    if (prunedAgents.length > 0) await tx.users.records.removeAgents(input.uid, prunedAgents);
    await tx.users.records.setFence(input.uid, "restoreFence", CLEAR, current.user.fences.restoreFence ?? "absent");
    await tx.journal.operations.patch(input.operationId, {
      restoreAttempt: { ...attempt, phase: "acknowledged", acknowledgedAt: now },
      ...(reservedRebuild ? { cutoverCommittedAt: now } : {}),
      lastProgressAt: now,
    }, userRestoreOperationFence(input));
  });
}

async function acknowledgeReservedRebuildPlacement(
  tx: PlatformStateTransaction, current: UserRestoreAuthority, input: UserRestoreInput, attempt: Data, now: number,
): Promise<void> {
  const { user, gateway, assignment, excludedSource } = current;
  const { uid, fromGatewayId, gatewayId, operationId, assignmentEpoch } = input;
  const migration = user.fences.migration;
  const promotion = attempt.durableRebuildHomePromotion as DurableRebuildHomePromotion | undefined;
  if (!gateway || !excludedSource || migration?.operationId !== operationId) {
    throw new Error("durable rebuild restore lost its reserved placement");
  }
  assertReservedRebuildLease(user, gateway, attempt);
  if (gateway.gatewayClass === "shared") {
    assertPlannedSharedRestoreReceipt(attempt);
  } else {
    if (!promotion) throw new Error("durable rebuild restore lost its reserved home promotion");
    await promoteDurableRebuildHomeInTransaction(tx, input, promotion);
  }
  await tx.gateways.assignments.delete(fromGatewayId, uid,
    { revision: excludedSource.revision, epoch: excludedSource.epoch, state: ["quiescing"] });
  await tx.gateways.assignments.patch(gatewayId, uid, { state: "serving", updatedAt: now },
    { revision: assignment.revision, epoch: assignmentEpoch, state: ["migrating"] });
  const control = resolveUserGatewayControlState({ ...gateway, builderAccess: gateway.builderAccess ?? undefined }, uid);
  await tx.users.records.setGatewayMirror(uid, {
    gatewayId, gatewayAssignedAt: now, gatewayProfile: control.gatewayProfile, controlUiEnabled: control.controlUiEnabled,
  }, { gatewayId: fromGatewayId });
  await tx.users.records.setFence(uid, "migration", CLEAR, migration);
  if (user.activationLease && gateway.gatewayClass === "isolated") {
    await assignReservedRebuildLease(tx, { uid, gatewayId, lease: user.activationLease, activates: Boolean(promotion?.sourcePodUid), now });
  }
}

async function assignReservedRebuildLease(tx: PlatformStateTransaction, input: {
  uid: string; gatewayId: string; lease: NonNullable<User["activationLease"]>; activates: boolean; now: number;
}) {
  const { uid, gatewayId, lease, activates, now } = input;
  const { leaseId, generation, status } = lease;
  const nextStatus = activates ? "active" : status;
  await tx.users.records.patchActivationLease(uid, { targetGatewayId: gatewayId,
    ...(nextStatus === "active" ? { status: nextStatus, recoveryReadyAt: now } : {}),
    ...(activates && status !== "active" && lease.activeAt === undefined ? { activeAt: now } : {}),
  }, { leaseId, generation, status: [status] });
}

function assertPlannedSharedRestoreReceipt(attempt: Data): void {
  const { targetPodUid } = recordOrEmpty(attempt.plannedSharedRestore);
  const receipt = recordOrEmpty(attempt.freshRuntimeStoreReceipt);
  if (typeof targetPodUid !== "string" || receipt.podUid !== targetPodUid || attempt.durableRebuildHomePromotion !== undefined) {
    throw new Error("fresh Shared restore receipt does not own the reserved destination");
  }
}

function assertReservedRebuildLease(user: User, target: GatewayRoot, attempt: Data): void {
  const lease = user.activationLease;
  const current = lease ? { leaseId: lease.leaseId, generation: lease.generation, status: lease.status,
    targetGatewayId: lease.targetGatewayId ?? null } : null;
  if (!isDeepStrictEqual(current, attempt.rebuildActivationScope) ||
      (lease && target.gatewayClass === "isolated" &&
        (target.allocation?.leaseId !== lease.leaseId || target.allocation.generation !== lease.generation))) {
    throw new Error("durable rebuild activation lease changed before cutover");
  }
}

export interface CutoverCommitParams {
  uid: string;
  slug: string;
  toGatewayId: string;
  fromGatewayId: string;
  flipMirror: boolean;
  assignment: {
    source: AssignmentSource;
    updatedByOperationId: string | null;
  } | null;
  builderHandoff?: CutoverCommit["builderHandoff"];
  userMigrationV2Fence?: {
    claimStartedAt?: number;
    operationId: string;
    migrationId: string;
    uid: string;
    slug: string;
    sourceGatewayId: string;
    sourceEpoch: number;
    sourceRelease: number;
    sourceAssignmentMode: "assigned" | "unassigned-live";
    sourceRootFence: UserMigrationV2GatewayRootFence;
    targetGatewayId: string;
    targetRelease: number;
    targetRootFence: UserMigrationV2GatewayRootFence;
  };
  automatic?: boolean;
}

export function legacyForwardRecoveryMatches(operationId: string, input: Record<string, unknown>, handoff: Record<string, unknown>): boolean {
  const recovery = recordOrEmpty(handoff.forwardRecovery);
  return recovery.schemaVersion === 1 && recovery.phase === "source-flushed" &&
    readSchedulerMigrationIdentity(operationId, handoff.migrationId) !== null &&
    handoff.uid === input.uid && handoff.fromGatewayId === input.fromGatewayId && handoff.toGatewayId === input.toGatewayId &&
    Number.isSafeInteger(recovery.sourceEpoch) && Number(recovery.sourceEpoch) >= 0;
}

export function migrationCancellationDeferred(operation: Record<string, unknown>, operationId: string): boolean {
  const input = recordOrEmpty(operation.input);
  const state = recordOrEmpty(operation.userMigrationV2);
  const durableV2 = state.operationId === operationId && state.uid === input.uid &&
    state.sourceGatewayId === input.fromGatewayId && state.targetGatewayId === input.toGatewayId &&
    ["sourceQuiesced", "finalSynced", "targetVerified", "cutover", "sourceRetired", "complete"].includes(String(state.phase));
  const saved = recordOrEmpty(operation.sourceRuntimeRecovery);
  const rebuildCommitted = input.durableRebuild === true && ((saved.kind === "durable-rebuild" &&
    Number.isSafeInteger(saved.savedAt)) || typeof operation.cutoverCommittedAt === "number");
  return legacyForwardRecoveryMatches(operationId, input, recordOrEmpty(operation.schedulerHandoff)) || durableV2 || rebuildCommitted ||
    (input.durableRecovery === true && typeof operation.cutoverCommittedAt === "number");
}

type UserMigrationV2Fence = NonNullable<CutoverCommitParams["userMigrationV2Fence"]>;

function userMigrationV2FenceIsExact(
  operation: Data | undefined,
  fence: UserMigrationV2Fence,
): boolean {
  const state = recordOrEmpty(operation?.userMigrationV2);
  const sourceRootFence = state.sourceRootFence as UserMigrationV2GatewayRootFence;
  const targetRootFence = state.targetRootFence as UserMigrationV2GatewayRootFence;
  const claimBound = recordOrEmpty(operation?.input).sourceTransferMode === "retained-pod" || fence.claimStartedAt !== undefined;
  const claimCurrent = !claimBound || (
    Number.isSafeInteger(fence.claimStartedAt) && (fence.claimStartedAt ?? 0) > 0 &&
    operation?.startedAt === fence.claimStartedAt
  );
  return [
    operation?.status === "running",
    claimCurrent,
    state.phase === "targetVerified",
    state.operationId === fence.operationId,
    state.migrationId === fence.migrationId,
    state.uid === fence.uid,
    state.slug === fence.slug,
    state.sourceGatewayId === fence.sourceGatewayId,
    state.sourceEpoch === fence.sourceEpoch,
    state.sourceRelease === fence.sourceRelease,
    state.sourceAssignmentMode === fence.sourceAssignmentMode,
    userMigrationV2GatewayRootFenceEqual(sourceRootFence, fence.sourceRootFence),
    state.targetGatewayId === fence.targetGatewayId,
    state.targetRelease === fence.targetRelease,
    userMigrationV2GatewayRootFenceEqual(targetRootFence, fence.targetRootFence),
  ].every(Boolean);
}

export async function commitCutoverAtomic(
  deps: CutoverDeps,
  params: CutoverCommitParams,
): Promise<void> {
  const now = nowMs(deps);
  if (!params.userMigrationV2Fence) return commitCutoverInStore(deps, params, now, null);
  return withCurrentSizingKey(
    { store: deps.store, readSizingKey: deps.readSizingKey, uid: params.uid, now },
    (current) => commitCutoverInStore(deps, params, now, current),
  );
}

function assertSameAgentStoreCellInFleetState(input: {
  uid: string;
  user: User | null;
  sourceGatewayId?: string;
  sourceRoot?: Stored<GatewayRoot> | null;
  targetGatewayId: string;
  targetRoot: Stored<GatewayRoot> | null;
}): void {
  if (
    input.user?.agentStoreShardId == null &&
    input.sourceRoot?.agentStoreShardId == null &&
    input.targetRoot?.agentStoreShardId == null
  ) {
    return;
  }
  try {
    assertSameAgentStoreCell({
      uid: input.uid,
      userShardId: input.user?.agentStoreShardId,
      ...(input.sourceGatewayId !== undefined
        ? { sourceGatewayId: input.sourceGatewayId, sourceShardId: input.sourceRoot?.agentStoreShardId }
        : {}),
      targetGatewayId: input.targetGatewayId,
      targetShardId: input.targetRoot?.agentStoreShardId,
    });
  } catch (error) {
    if (isCrossCellMigrationError(error)) {
      throw new FleetStatePreconditionError(error.message);
    }
    throw error;
  }
}

async function commitCutoverInStore(
  deps: CutoverDeps,
  params: CutoverCommitParams,
  now: number,
  current: CurrentSizingKey | null,
): Promise<void> {
  await deps.store.transaction({ label: "fleet-state.commitCutoverAtomic" }, async (tx) => {
    const user = await tx.users.records.get(params.uid);
    current?.assertCurrent(user);
    assertRestoreUnfenced(user);
    const prior = await readPriorAssignment(tx, params);
    const [sourceRoot, targetRoot] = await Promise.all([
      params.fromGatewayId !== params.toGatewayId ? tx.gateways.roots.get(params.fromGatewayId) : Promise.resolve(null),
      tx.gateways.roots.get(params.toGatewayId),
    ]);
    assertTargetAcceptsCutover(targetRoot, params.toGatewayId);
    assertSameAgentStoreCellInFleetState({
      uid: params.uid,
      user,
      ...(params.fromGatewayId !== params.toGatewayId ? { sourceGatewayId: params.fromGatewayId, sourceRoot } : {}),
      targetGatewayId: params.toGatewayId,
      targetRoot,
    });
    if (params.userMigrationV2Fence) {
      const alreadyCommitted = await assertUserMigrationV2FenceCurrent({
        tx, params, user, targetRoot, prior, sizingKey: current?.sizingKey ?? null,
      });
      if (alreadyCommitted) return;
    }
    if (params.builderHandoff) {
      await recordBuilderHandoffAtCutover(tx, params, prior, params.builderHandoff);
    }
    const activationSourceMove = await userActivationSourceCutoverMove({ tx, params, user, prior, targetRoot });
    const custodyUpdates = await readSharedAgentStoreCustodyUpdates(tx, params, prior, targetRoot);
    await seedDisklessActivationCheckpoints(tx, params, user, prior, targetRoot);
    await updateUserMirror(tx, params, user, targetRoot, activationSourceMove);
    await updateAssignment(tx, params, prior, now);
    for (const store of custodyUpdates) {
      await tx.users.agentStores.put(params.uid, store);
    }
  });
}

interface PriorAssignment {
  assignment: Assignment | null;
  epoch: number;
}

async function recordBuilderHandoffAtCutover(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
  prior: PriorAssignment,
  { operationId, acknowledgment }: NonNullable<CutoverCommitParams["builderHandoff"]>,
): Promise<void> {
  const operation = await tx.journal.operations.get(operationId);
  const handoff = operation?.schedulerHandoff;
  if (!operation || !handoff || ![
    operation.status === "running", operation.kind === MIGRATE_USER_OPERATION_KIND,
    operation.cancellationRequestedAt === undefined || handoff.forwardRecovery !== undefined,
    operation.startedAt === acknowledgment.claimStartedAt, acknowledgment.migrationId === `mig-${operationId}`,
    handoff.uid === params.uid, handoff.slug === params.slug,
    handoff.fromGatewayId === params.fromGatewayId, handoff.toGatewayId === params.toGatewayId,
    prior.assignment?.state === "quiescing", prior.epoch === acknowledgment.sourceEpoch,
    acknowledgment.uid === params.uid, acknowledgment.slug === params.slug,
    acknowledgment.sourceGatewayId === params.fromGatewayId, acknowledgment.gatewayId === params.toGatewayId,
  ].every(Boolean)) {
    throw new FleetStatePreconditionError("Builder handoff no longer matches the active cutover");
  }
  await tx.journal.operations.patch(operationId, { schedulerHandoff: { ...handoff, builderAcknowledgment: acknowledgment } });
}

async function readSharedAgentStoreCustodyUpdates(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
  prior: PriorAssignment,
  targetRoot: Stored<GatewayRoot> | null,
): Promise<AgentStoreRecord[]> {
  const { uid, fromGatewayId, toGatewayId } = params;
  if (!params.assignment || prior.assignment === null || fromGatewayId === toGatewayId ||
      targetRoot?.gatewayClass !== "shared") return [];
  const source = await tx.gateways.roots.get(fromGatewayId);
  if (!source) return [];
  if (source.gatewayClass === "isolated") {
    const operationId = prior.assignment.updatedByOperationId;
    if (!operationId || ![source.ownerUid === uid, source.builderSlug === params.slug,
      prior.assignment.state === "quiescing", prior.assignment.slug === params.slug, params.flipMirror].every(Boolean)) return [];
    const op = await tx.journal.operations.get(operationId);
    if (!op || !op.startedAt || ![op.kind === MIGRATE_USER_OPERATION_KIND, op.status === "running",
      op.input.uid === uid, op.input.userSlug === params.slug, op.input.fromGatewayId === fromGatewayId,
      op.input.toGatewayId === toGatewayId].every(Boolean)) return [];
    const start = op.firstStartedAt ?? op.startedAt;
    const imported = await tx.users.agentStores.list(uid);
    return imported.filter(row => row.kind === "agent" && agentIdBelongsToSlug(row.agentId, params.slug) &&
      row.gatewayId === fromGatewayId && row.assignmentEpoch === prior.epoch && row.recordedAt >= start)
      .map(({ revision: _revision, ...store }) => ({ ...store, gatewayId: toGatewayId, assignmentEpoch: prior.epoch + 1 }));
  }
  if (source.gatewayClass !== "shared") return [];
  const stores = await tx.users.agentStores.list(uid);
  return stores
    .filter((store) => store.gatewayId === fromGatewayId && store.assignmentEpoch === prior.epoch)
    .map(({ revision: _revision, ...store }) => ({ ...store, gatewayId: toGatewayId, assignmentEpoch: prior.epoch + 1 }));
}

function disklessActivationMatches(
  params: CutoverCommitParams,
  user: User | null,
  prior: PriorAssignment,
  target: Stored<GatewayRoot> | null,
): user is User {
  const lease = user?.activationLease;
  if (!lease || !ephemeralSourceMatches(target, params.uid)) return false;
  return [
    params.flipMirror, params.automatic === true, params.assignment !== null,
    params.fromGatewayId !== params.toGatewayId, user?.slug === params.slug,
    lease.status === "activating", prior.assignment?.state === "quiescing",
    lease.sourceGatewayId === params.fromGatewayId, lease.sourceAssignmentEpoch === prior.epoch,
    lease.targetGatewayId === params.toGatewayId, target.builderSlug === params.slug,
    target.allocation?.leaseId === lease.leaseId, target.allocation?.generation === lease.generation,
  ].every(Boolean);
}

async function seedDisklessActivationCheckpoints(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
  user: User | null,
  prior: PriorAssignment,
  target: Stored<GatewayRoot> | null,
): Promise<void> {
  if (!disklessActivationMatches(params, user, prior, target)) return;
  const { workspaceCheckpoint, scheduleCheckpoint } = user;
  const isSourceCheckpoint = (checkpoint: { gatewayId: string; assignmentEpoch: number }) =>
    checkpoint.gatewayId === params.fromGatewayId && checkpoint.assignmentEpoch === prior.epoch;
  const binding = { gatewayId: params.toGatewayId, assignmentEpoch: prior.epoch + 1 };
  const workspace = workspaceCheckpoint && isSourceCheckpoint(workspaceCheckpoint)
    ? { workspaceCheckpoint: { ...workspaceCheckpoint, ...binding } } : {};
  const schedule = scheduleCheckpoint && isSourceCheckpoint(scheduleCheckpoint)
    ? { scheduleCheckpoint: { ...scheduleCheckpoint, ...binding } } : {};
  if (Object.keys(workspace).length || Object.keys(schedule).length) {
    await tx.users.records.patch(user.uid, { ...workspace, ...schedule }, { revision: user.revision, gatewayId: params.fromGatewayId });
  }
}

interface ActivationSourceMove {
  fence: ActivationLeaseFence;
  sourceAssignmentEpoch: number;
}

function activationSourceAssignmentCurrent(
  assignment: Assignment | null,
  params: CutoverCommitParams,
  leaseEpoch: unknown,
): boolean {
  if (assignment === null) return false;
  return [
    leaseEpoch === assignment.epoch,
    assignment.uid === params.uid, assignment.gatewayId === params.fromGatewayId,
    Number.isSafeInteger(assignment.epoch), assignment.epoch >= 0,
    assignment.epoch < Number.MAX_SAFE_INTEGER,
    assignment.state === "serving" || assignment.state === "quiescing",
  ].every(Boolean);
}

function isolatedOnboardingSource(
  source: Stored<GatewayRoot> | null, user: User, assignment: Assignment | null,
): source is Stored<GatewayRoot> {
  return [
    source?.gatewayClass === "isolated", source?.desiredStatus === "running", source?.liveRelease === source?.desiredRelease,
    source?.allocation == null, source?.retirementClaim == null, source?.runtimeRestartFence === undefined,
    source?.ownerUid === user.uid, source?.builderSlug === user.slug,
    assignment?.source === "onboarding", assignment?.state === "quiescing", assignment?.slug === user.slug,
    user.fences.computerRecovery === undefined,
    user.home.computer == null, user.home.homeDisk == null, user.home.homeStorage == null, user.home.homeCheckpoint == null,
  ].every(Boolean);
}

function exactOnboardingMove(operation: OperationRecord | null, id: string, params: CutoverCommitParams, epoch: number): boolean {
  const handoff = recordOrEmpty(operation?.schedulerHandoff);
  return [
    operation?.kind === MIGRATE_USER_OPERATION_KIND, operation?.origin === "automatic", operation?.status === "running",
    typeof operation?.startedAt === "number" && Number.isSafeInteger(operation.startedAt) && operation.startedAt > 0,
    operation?.cancellationRequestedAt === undefined, operation?.cutoverCommittedAt === undefined,
    operation?.input.uid === params.uid, operation?.input.fromGatewayId === params.fromGatewayId,
    operation?.input.toGatewayId === params.toGatewayId, handoff.slug === params.slug,
    recordOrEmpty(handoff.forwardRecovery).sourceEpoch === epoch,
    legacyForwardRecoveryMatches(id, operation?.input ?? {}, handoff),
  ].every(Boolean);
}

function isolatedOnboardingRuntimeMatches(runtime: FleetRegistryRecord | null, source: GatewayRoot): boolean {
  return runtime?.gatewayId === source.gatewayId && runtime.runtime === "cluster" &&
    runtime.release === source.liveRelease && runtime.kubernetes?.totalPods === 1;
}

async function canMoveUnallocatedOnboardingActivation(input: {
  tx: PlatformStateTransaction;
  params: CutoverCommitParams;
  user: User;
  prior: PriorAssignment;
  source: Stored<GatewayRoot> | null;
}): Promise<boolean> {
  const { tx, params, user, prior, source } = input;
  const lease = user.activationLease;
  if (params.automatic !== true || lease?.status !== "requested" || lease.targetGatewayId != null ||
      !isolatedOnboardingSource(source, user, prior.assignment)) return false;
  const marker = user.fences.migration;
  const operationId = prior.assignment?.updatedByOperationId;
  if (!operationId || marker?.operationId !== operationId || marker.state !== "moving") return false;
  const [operation, runtime, assignments] = await Promise.all([
    tx.journal.operations.get(operationId), tx.fleetRegistry.get(params.fromGatewayId),
    tx.gateways.assignments.listForUid(params.uid),
  ]);
  return [
    assignments.length === 1, assignments[0]?.gatewayId === params.fromGatewayId, assignments[0]?.epoch === prior.epoch,
    isolatedOnboardingRuntimeMatches(runtime, source),
    exactOnboardingMove(operation, operationId, params, prior.epoch),
  ].every(Boolean);
}

async function userActivationSourceCutoverMove(input: {
  tx: PlatformStateTransaction;
  params: CutoverCommitParams;
  user: User | null;
  prior: PriorAssignment;
  targetRoot: Stored<GatewayRoot> | null;
}): Promise<ActivationSourceMove | null> {
  const { params, prior, user } = input;
  const lease = user?.activationLease ?? null;
  const applies = [
    params.flipMirror, params.assignment !== null, params.fromGatewayId !== params.toGatewayId,
    input.targetRoot?.gatewayClass === "shared",
    ["requested", "provisioning", "activating"].includes(String(lease?.status)),
  ].every(Boolean);
  if (!applies || lease === null || user === null) return null;
  const source = await input.tx.gateways.roots.get(params.fromGatewayId);
  const exact = [
    lease.status !== "activating",
    user.gateway?.gatewayId === params.fromGatewayId,
    lease.sourceGatewayId === params.fromGatewayId,
    activationSourceAssignmentCurrent(prior.assignment, params, lease.sourceAssignmentEpoch),
  ].every(Boolean);
  if (!exact || (source?.gatewayClass !== "shared" &&
      !await canMoveUnallocatedOnboardingActivation({ tx: input.tx, params, user, prior, source }))) {
    throw new Error("User activation source changed before Shared cutover");
  }
  return {
    fence: { leaseId: lease.leaseId, generation: lease.generation },
    sourceAssignmentEpoch: prior.epoch + 1,
  };
}

async function readPriorAssignment(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
): Promise<PriorAssignment> {
  if (!params.assignment) {
    return { assignment: null, epoch: 0 };
  }
  const assignment = await tx.gateways.assignments.get(params.fromGatewayId, params.uid);
  return { assignment, epoch: assignment?.epoch ?? 0 };
}

function assertTargetAcceptsCutover(
  targetRoot: Stored<GatewayRoot> | null,
  gatewayId: string,
): void {
  if (targetRoot?.desiredStatus === "retired" || targetRoot?.retirementClaim != null) {
    throw new Error(`gateway ${gatewayId} has a current retirement claim`);
  }
}

interface UserMigrationV2FenceValidationInput {
  tx: PlatformStateTransaction;
  params: CutoverCommitParams;
  user: User | null;
  targetRoot: Stored<GatewayRoot> | null;
  prior: PriorAssignment;
  sizingKey: string | null;
}

async function assertUserMigrationV2FenceCurrent(
  input: UserMigrationV2FenceValidationInput,
): Promise<boolean> {
  const { tx, params, user, targetRoot, prior, sizingKey } = input;
  const fence = params.userMigrationV2Fence!;
  assertUserMigrationV2ParametersExact(params, fence);
  const [stored, targetAssignment, sourceRoot] = await Promise.all([
    tx.journal.operations.get(fence.operationId),
    tx.gateways.assignments.get(params.toGatewayId, params.uid),
    tx.gateways.roots.get(fence.sourceGatewayId),
  ]);
  const operation = operationData(stored);
  assertUserMigrationV2ProofsExact({
    fence,
    operation,
    targetRoot: withoutRevision(targetRoot),
    sourceRoot: withoutRevision(sourceRoot),
  });
  if (userMigrationAlreadyCommitted(prior, targetAssignment, fence)) return true;
  assertUserActivationCutoverAuthorized({ operation, user, targetRoot, fence, sizingKey });
  assertUserMigrationSourceAssignmentExact(prior, fence);
  return false;
}

function assertUserActivationCutoverAuthorized(input: {
  operation: Data | undefined;
  user: User | null;
  targetRoot: Stored<GatewayRoot> | null;
  fence: UserMigrationV2Fence;
  sizingKey: string | null;
}): void {
  const operationInput = recordOrEmpty(input.operation?.input);
  const allocation = recordOrEmpty(input.targetRoot?.allocation);
  if (operationInput.source !== USER_ACTIVATION_LEASE_SOURCE ||
      allocation.kind !== "disposable-builder") return;
  const lease = recordOrEmpty(input.user?.activationLease);
  const authorized = [
    interactiveAccess(input.user),
    input.sizingKey !== null,
    lease.status === "activating",
    lease.targetGatewayId === input.fence.targetGatewayId,
    typeof lease.leaseId === "string" && lease.leaseId.length > 0,
    Number.isSafeInteger(lease.generation) && (lease.generation as number) > 0,
    allocation.kind === "disposable-builder",
    allocation.claimedByUid === input.fence.uid,
    allocation.leaseId === lease.leaseId,
    allocation.generation === lease.generation,
  ].every(Boolean);
  if (!authorized) {
    throw new Error("User activation authorization changed before cutover");
  }
}

function assertUserMigrationV2ParametersExact(
  params: CutoverCommitParams,
  fence: UserMigrationV2Fence,
): void {
  const parametersExact = [
    fence.uid === params.uid,
    fence.slug === params.slug,
    fence.sourceGatewayId === params.fromGatewayId,
    fence.targetGatewayId === params.toGatewayId,
    params.assignment !== null,
  ].every(Boolean);
  if (!parametersExact) {
    throw new Error("user migration V2 cutover parameters changed after verification");
  }
}

function assertUserMigrationV2ProofsExact(input: {
  fence: UserMigrationV2Fence;
  operation: Data | undefined;
  targetRoot: Data | undefined;
  sourceRoot: Data | undefined;
}): void {
  const { fence, operation, targetRoot, sourceRoot } = input;
  if (!userMigrationV2FenceIsExact(operation, fence)) {
    throw new Error("user migration V2 is not durably cutover-ready");
  }
  if (!userMigrationV2GatewayRootFenceMatches(targetRoot, fence.targetRootFence)) {
    throw new Error("user migration V2 target root changed before cutover");
  }
  if (!userMigrationV2GatewayRootFenceMatches(sourceRoot, fence.sourceRootFence)) {
    throw new Error("user migration V2 source root changed before cutover");
  }
}

function userMigrationAlreadyCommitted(
  prior: PriorAssignment,
  targetAssignment: Assignment | null,
  fence: UserMigrationV2Fence,
): boolean {
  return prior.assignment === null &&
    targetAssignment?.gatewayId === fence.targetGatewayId &&
    targetAssignment.updatedByOperationId === fence.operationId &&
    targetAssignment.state === "serving";
}

function assertUserMigrationSourceAssignmentExact(
  prior: PriorAssignment,
  fence: UserMigrationV2Fence,
): void {
  const sourceAssignmentExact = [
    prior.epoch === fence.sourceEpoch,
    prior.assignment?.uid === fence.uid,
    prior.assignment?.slug === fence.slug,
    prior.assignment?.gatewayId === fence.sourceGatewayId,
    prior.assignment?.state === "quiescing",
    prior.assignment?.updatedByOperationId === fence.operationId,
  ].every(Boolean);
  if (!sourceAssignmentExact) {
    throw new Error("user migration V2 source assignment changed before cutover");
  }
}

async function updateUserMirror(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
  user: User | null,
  targetRoot: Stored<GatewayRoot> | null,
  activationSourceMove: ActivationSourceMove | null,
): Promise<void> {
  if (!params.flipMirror) {
    await clearWorkspaceMigrationMarker(tx, user, params.uid);
    return;
  }
  const controlState = resolveUserGatewayControlState(withoutRevision(targetRoot), params.uid);
  if (activationSourceMove !== null) {
    await tx.users.records.patchActivationLease(params.uid, {
      sourceGatewayId: params.toGatewayId,
      sourceAssignmentEpoch: activationSourceMove.sourceAssignmentEpoch,
    }, activationSourceMove.fence);
  }
  await tx.users.records.setGatewayMirror(params.uid, {
    gatewayId: params.toGatewayId,
    gatewayAssignedAt: { serverNow: true },
    gatewayProfile: controlState.gatewayProfile,
    controlUiEnabled: controlState.controlUiEnabled,
  }, activationSourceMove === null ? { gatewayId: user?.gateway?.gatewayId ?? null } : undefined);
  await tx.users.records.setFence(params.uid, "migration", CLEAR);
}

async function updateAssignment(
  tx: PlatformStateTransaction,
  params: CutoverCommitParams,
  prior: PriorAssignment,
  now: number,
): Promise<void> {
  if (!params.assignment) return;
  await tx.gateways.assignments.put({
    uid: params.uid,
    slug: params.slug,
    gatewayId: params.toGatewayId,
    source: params.assignment.source,
    state: "serving" satisfies AssignmentState,
    epoch: prior.epoch + 1,
    createdAt: now,
    updatedAt: now,
    updatedByOperationId: params.assignment.updatedByOperationId,
  });
  if (params.fromGatewayId !== params.toGatewayId) {
    await tx.gateways.assignments.delete(
      params.fromGatewayId,
      params.uid,
      prior.assignment === null ? undefined : { epoch: prior.assignment.epoch },
    );
  }
}

export interface UnavailableGatewayRecoveryParams {
  requireOwner: PlacementOwnerFence;
  operationId: string;
  kind: "recover-shared-customer";
  uid: string;
  slug: string;
  fromGatewayId: string;
  toGatewayId: string;
  expectedSourceEpoch: number;
  sharedGatewayIds: readonly string[];
  targetHeartbeatMaxAgeMs: number;
  validateTarget?: (context: UnavailableGatewayRecoveryTargetValidationContext) => Promise<void>;
  validateSource?: (context: UnavailableGatewayRecoverySourceValidationContext) => Promise<void>;
}

export interface UnavailableGatewayRecoverySourceValidationContext {
  transaction: PlatformStateTransaction;
  sourceGatewayId: string;
  sourceDesiredRelease: number | null;
  sourceLiveRelease: number | null;
  sourceHeartbeatAt: number | null;
  sourceUpdatedAt: number | null;
  sourceRuntime: GatewayRuntime;
}

export interface UnavailableGatewayRecoveryTargetValidationContext {
  transaction: PlatformStateTransaction;
  targetGatewayId: string;
  targetRoot: Record<string, unknown>;
  targetRuntime: Record<string, unknown>;
}

type ProjectedGatewayRoot = NonNullable<
  ReturnType<typeof projectGatewayDesiredRootForGateway>
>;

function millisFromUnknown(value: unknown): number | null {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (value instanceof Date) return value.getTime();
  if (
    value &&
    typeof value === "object" &&
    typeof (value as { toMillis?: unknown }).toMillis === "function"
  ) {
    const result = (value as { toMillis: () => unknown }).toMillis();
    return typeof result === "number" && Number.isFinite(result) ? result : null;
  }
  return null;
}

function recoveryOperationMatches(
  operation: Data | undefined,
  params: UnavailableGatewayRecoveryParams,
): boolean {
  const input = recordOrEmpty(operation?.input);
  const operationMatches = [
    operation?.kind === MIGRATE_USER_OPERATION_KIND,
    operation?.status === "succeeded",
    operation?.origin === "automatic",
    operation?.createdBy === "glm-controller-placement-policy",
    operation?.gatewayId === params.toGatewayId,
    operation?.inputUid === params.uid,
    input.uid === params.uid,
    input.slug === params.slug,
    input.recoveryKind === params.kind,
    input.fromGatewayId === params.fromGatewayId,
    input.toGatewayId === params.toGatewayId,
    input.sourceEpoch === params.expectedSourceEpoch,
  ].every(Boolean);
  return operationMatches;
}

function recoveredTargetAssignmentExact(
  assignment: Assignment | null,
  params: UnavailableGatewayRecoveryParams,
  operationAt: number | null,
): boolean {
  if (assignment === null) return false;
  return [
    assignment.uid === params.uid,
    assignment.slug === params.slug,
    assignment.gatewayId === params.toGatewayId,
    assignment.source === "repair",
    assignment.state === "serving",
    assignment.epoch === params.expectedSourceEpoch + 1,
    assignment.updatedByOperationId === params.operationId,
    assignment.updatedAt === operationAt,
  ].every(Boolean);
}

function recoveryAlreadyCommitted(input: {
  params: UnavailableGatewayRecoveryParams;
  operation: Data | undefined;
  user: User | null;
  targetRootData: Data | undefined;
  sourceAssignmentExists: boolean;
  targetAssignment: Assignment | null;
}): boolean {
  const mirror = input.user?.gateway;
  const targetRoot = projectGatewayDesiredRootForGateway(
    input.targetRootData,
    input.params.toGatewayId,
  );
  const controlState = resolveUserGatewayControlState(
    targetRoot
      ? { ...targetRoot, builderAccess: targetRoot.builderAccess ?? undefined }
      : undefined,
    input.params.uid,
  );
  const operationAt = millisFromUnknown(input.operation?.completedAt);
  const targetAssignmentExact = recoveredTargetAssignmentExact(input.targetAssignment, input.params, operationAt);
  const operationTimingExact = [
    operationAt !== null,
    input.operation?.createdAt === operationAt,
    input.operation?.startedAt === operationAt,
  ].every(Boolean);
  return [
    recoveryOperationMatches(input.operation, input.params),
    !input.sourceAssignmentExists,
    mirror?.gatewayId === input.params.toGatewayId,
    millisFromUnknown(mirror?.gatewayAssignedAt) === operationAt,
    mirror?.gatewayProfile === controlState.gatewayProfile,
    mirror?.controlUiEnabled === controlState.controlUiEnabled,
    targetAssignmentExact,
    operationTimingExact,
    input.user?.fences.runtimeReset === undefined,
  ].every(Boolean);
}

type RecoveryTargetRequirements = Pick<UnavailableGatewayRecoveryParams, "toGatewayId" | "sharedGatewayIds" | "targetHeartbeatMaxAgeMs">;

function recoveryTargetRootReady(
  root: ProjectedGatewayRoot | null,
  params: RecoveryTargetRequirements,
): root is ProjectedGatewayRoot {
  if (root === null) return false;
  return [
    params.sharedGatewayIds.includes(params.toGatewayId),
    root.gatewayClass === "shared",
    root.desiredStatus === "running",
    root.liveRelease !== null,
    root.desiredRelease === root.liveRelease,
  ].every(Boolean);
}

function recoveryTargetRuntimeReady(
  runtime: GatewayRuntimeDoc | null,
  root: ProjectedGatewayRoot,
  params: RecoveryTargetRequirements,
  now: number,
): boolean {
  if (runtime === null) return false;
  const heartbeatAt = millisFromUnknown(runtime.heartbeat.lastHeartbeatAt);
  const heartbeatFresh = heartbeatAt === null
    ? false
    : now - heartbeatAt <= params.targetHeartbeatMaxAgeMs;
  return [
    runtime.gatewayId === params.toGatewayId,
    runtime.release === root.liveRelease,
    runtime.lifecycle === "serving",
    runtime.heartbeat.status === "ready",
    heartbeatFresh,
    hasFreshReadyKubernetesObservation(runtime, now, params.targetHeartbeatMaxAgeMs),
  ].every(Boolean);
}

function assertRecoveryTargetReady(input: {
  params: RecoveryTargetRequirements;
  targetRootData: Data | undefined;
  targetRuntimeData: Data | undefined;
  now: number;
}): void {
  const { params, targetRootData, targetRuntimeData, now } = input;
  const root = projectGatewayDesiredRootForGateway(targetRootData, params.toGatewayId);
  const runtime = isGatewayRuntimeDoc(targetRuntimeData) ? targetRuntimeData : null;
  if (
    !recoveryTargetRootReady(root, params) ||
    !recoveryTargetRuntimeReady(runtime, root, params, now)
  ) {
    throw new FleetStatePreconditionError(`recovery target runtime is not freshly ready: ${params.toGatewayId}`);
  }
}

function assertRecoverySourceIdentity(
  root: ProjectedGatewayRoot | null,
  user: User | null,
  sourceAssignment: Assignment | null,
  params: UnavailableGatewayRecoveryParams,
): asserts root is ProjectedGatewayRoot {
  if (!root || !sourceAssignment) {
    throw new FleetStatePreconditionError("unavailable gateway recovery source changed before cutover");
  }
  const exact = [
    user?.gateway?.gatewayId === params.fromGatewayId,
    sourceAssignment.uid === params.uid,
    sourceAssignment.slug === params.slug,
    sourceAssignment.gatewayId === params.fromGatewayId,
    sourceAssignment.state === "serving",
    sourceAssignment.epoch === params.expectedSourceEpoch,
  ].every(Boolean);
  if (!exact) throw new FleetStatePreconditionError("unavailable gateway recovery source changed before cutover");
}

function assertSharedRecoverySource(
  root: ProjectedGatewayRoot,
  params: UnavailableGatewayRecoveryParams,
): void {
  const invalid = [
    root.gatewayClass !== "shared",
    !["running", "draining"].includes(root.desiredStatus),
    !params.sharedGatewayIds.includes(params.fromGatewayId),
  ].some(Boolean);
  if (invalid) throw new FleetStatePreconditionError("shared gateway recovery source is not an active pool member");
}

function assertMissingDrainingSource(input: {
  sourceRootData: Data | undefined;
  sourceRuntime: Stored<FleetRegistryRecord> | null;
  sourceAssignment: Assignment | null;
  now: number;
  maxAgeMs: number;
}): void {
  const { sourceRootData: root, sourceRuntime, sourceAssignment, now, maxAgeMs } = input;
  const runtime = runtimeDocument(sourceRuntime);
  if (!root || !isGatewayRuntimeDoc(runtime) || runtime.kubernetes === undefined) {
    throw new FleetStatePreconditionError("draining Shared source is not confirmed missing");
  }
  const observed = runtime.kubernetes;
  const heartbeat = millisFromUnknown(runtime.heartbeat.lastHeartbeatAt);
  const safe = [
    root.retirementClaim == null, root.runtimeRestartFence == null,
    root.liveRelease === root.desiredRelease, runtime.release === root.liveRelease,
    sourceAssignment?.sharedSurgeForwardRecovery === undefined,
    observed.status === "missing", observed.totalPods === 0, observed.readyPods === 0,
    now >= observed.observedAt && now - observed.observedAt <= maxAgeMs,
    heartbeat !== null && now - heartbeat > maxAgeMs,
  ].every(Boolean);
  if (!safe) throw new FleetStatePreconditionError("draining Shared source is not confirmed missing");
}

function assertRecoverySource(input: {
  params: UnavailableGatewayRecoveryParams;
  sourceRootData: Data | undefined;
  sourceRuntime: Stored<FleetRegistryRecord> | null;
  user: User | null;
  sourceAssignment: Assignment | null;
  now: number;
}): void {
  const { params, sourceRootData, user, sourceAssignment } = input;
  const root = projectGatewayDesiredRootForGateway(sourceRootData, params.fromGatewayId);
  assertRecoverySourceIdentity(root, user, sourceAssignment, params);
  assertSharedRecoverySource(root, params);
  if (root.desiredStatus === "draining") assertMissingDrainingSource({ ...input, maxAgeMs: params.targetHeartbeatMaxAgeMs });
}

function attemptsStoppedBeforeSharedTransfer(operation: OperationRecord, params: UnavailableGatewayRecoveryParams): boolean {
  const history = operation.attemptHistory ?? [];
  const missingSource = `expected exactly one ready pod for transport=${params.fromGatewayId}; found 0`;
  const compatibilityFailure = `gateway compatibility pending: status 503: expected exactly one running pod for transport=${params.fromGatewayId}; found 0`;
  const destinationAbortFailure = `/scheduler/${params.toGatewayId} transport failed: fetch failed`;
  const exactDestinationCleanup = operation.input.toGatewayId === params.toGatewayId &&
    operation.input.recoverSourceOnly !== true && operation.input.sourceTransferMode === undefined;
  const missedKeysTransfer = (attempt: (typeof history)[number]) => attempt.steps.length === 1 &&
    attempt.steps[0].name === "keys-sync-state" && attempt.steps[0].status === "failed" &&
    attempt.error === missingSource;
  const stoppedBeforeSteps = (attempt: (typeof history)[number]) => attempt.steps.length === 0 &&
    (attempt.error === compatibilityFailure || (exactDestinationCleanup && attempt.error === destinationAbortFailure));
  const [first, ...retries] = history;
  return first !== undefined && missedKeysTransfer(first) &&
    retries.every(attempt => missedKeysTransfer(attempt) || stoppedBeforeSteps(attempt));
}

async function assertDrainingMigrationUnclaimed(
  tx: PlatformStateTransaction,
  operation: OperationRecord,
  params: UnavailableGatewayRecoveryParams,
): Promise<void> {
  const handoff = recordOrEmpty(operation.schedulerHandoff);
  const safe = [
    operation.status === "pending", operation.startedAt == null, operation.completedAt == null,
    operation.input.uid === params.uid, operation.input.fromGatewayId === params.fromGatewayId,
    operation.steps.length === 0, operation.sourceTransferExecution === undefined,
    operation.cutoverCommittedAt === undefined, operation.userMigrationV2 === undefined,
    operation.restoreAttempt === undefined, operation.schedulerHandoffLost === undefined,
    handoff.stageAfterCutover === undefined, handoff.stagedAt === undefined, handoff.forwardRecovery === undefined,
    handoff.sourceRecovery === undefined,
  ].every(Boolean);
  if (!safe) throw new FleetStatePreconditionError("missing draining Shared source has unresolved migration custody");
  if (operation.schedulerHandoff === undefined || operation.schedulerHandoffReleased === true) return;
  const exactHandoff = handoff.uid === params.uid && handoff.slug === params.slug &&
    handoff.fromGatewayId === params.fromGatewayId && handoff.toGatewayId === operation.input.toGatewayId &&
    readSchedulerMigrationIdentity(operation.id, handoff.migrationId) !== null;
  if (handoff.scheduleTransfer !== true || typeof handoff.migrationId !== "string" || !exactHandoff ||
    !attemptsStoppedBeforeSharedTransfer(operation, params) ||
    await tx.users.scheduleTransfers.get(params.uid, handoff.migrationId) !== null) {
    throw new FleetStatePreconditionError("missing draining Shared source has unresolved scheduler custody");
  }
}

async function supersedeDrainingMigrations(
  tx: PlatformStateTransaction,
  params: UnavailableGatewayRecoveryParams,
  now: number,
): Promise<void> {
  const active = await tx.journal.operations.listForUid(params.uid, {
    kind: MIGRATE_USER_OPERATION_KIND, statuses: ["pending", "running"],
  });
  for (const operation of active) await assertDrainingMigrationUnclaimed(tx, operation, params);
  for (const operation of active) {
    await tx.journal.operations.patch(operation.id, {
      status: "failed", completedAt: now, rolledBack: false, nextAttemptAt: CLEAR, waitingOn: CLEAR,
      supersededBy: { kind: "missing-shared-source-recovery", operationId: params.operationId },
      error: "superseded by confirmed missing Shared source recovery",
    }, { status: ["pending"] });
  }
}

async function clearRecoveredSourceMount(
  tx: PlatformStateTransaction,
  sourceRuntime: Stored<FleetRegistryRecord> | null,
  gatewayId: string,
  slug: string,
): Promise<void> {
  const runtime = runtimeDocument(sourceRuntime);
  if (!isGatewayRuntimeDoc(runtime) || !runtime.heartbeat.mountedCustomers.includes(slug)) return;
  await tx.fleetRegistry.patch(gatewayId, {
    heartbeat: {
      ...runtime.heartbeat,
      mountedCustomers: runtime.heartbeat.mountedCustomers.filter(
        (mountedUser) => mountedUser !== slug,
      ),
    },
  });
}

async function validateRecoverySource(
  tx: PlatformStateTransaction,
  params: UnavailableGatewayRecoveryParams,
  sourceRootData: Data | undefined,
  sourceRuntime: Stored<FleetRegistryRecord> | null,
): Promise<void> {
  if (!params.validateSource) return;
  const root = projectGatewayDesiredRootForGateway(sourceRootData, params.fromGatewayId);
  const runtime = runtimeDocument(sourceRuntime);
  await params.validateSource({
    transaction: tx,
    sourceGatewayId: params.fromGatewayId,
    sourceDesiredRelease: root?.desiredRelease ?? null,
    sourceLiveRelease: root?.liveRelease ?? null,
    sourceHeartbeatAt: isGatewayRuntimeDoc(runtime) ? millisFromUnknown(runtime.heartbeat.lastHeartbeatAt) : null,
    sourceUpdatedAt: millisFromUnknown(root?.updatedAt),
    sourceRuntime: resolveGatewayRuntime(sourceRuntime?.runtime),
  });
}

export interface DisklessTargetRelease {
  release: number;
  openclawSourceSha: string;
  payloadHash: string;
}

export interface DisklessSharedRecoveryInput {
  targetRelease: DisklessTargetRelease;
  freshPreflight?: { configRevision: string; targetPodUid: string; configOmissions: RuntimeConfigRestoreOmission[] };
  operationId: string;
  migrationId: string;
  claimStartedAt: number;
  uid: string;
  slug: string;
  fromGatewayId: string;
  toGatewayId: string;
}

export interface DisklessSharedRestore {
  targetRelease: DisklessTargetRelease;
  targetEpoch: number;
  restorePending: boolean;
  workspaceCommits: Readonly<Record<string, string>>;
  scheduler: NonNullable<ScheduleTransferDoc["nativeExport"]>;
  schedulerMigrationId?: string;
  freshPreflight?: NonNullable<DisklessSharedRecoveryInput["freshPreflight"]>;
}

function assertDisklessOperation(input: DisklessSharedRecoveryInput, operation: Stored<OperationRecord> | null): asserts operation is Stored<OperationRecord> {
  if (!operation || operation.kind !== MIGRATE_USER_OPERATION_KIND || operation.origin !== "automatic" || operation.status !== "running" ||
      operation.startedAt !== input.claimStartedAt || operation.input.durableRecovery !== true ||
      operation.input.uid !== input.uid || operation.input.userSlug !== input.slug ||
      operation.input.fromGatewayId !== input.fromGatewayId || operation.input.toGatewayId !== input.toGatewayId ||
      input.migrationId !== `mig-${input.operationId}`) {
    throw new FleetStatePreconditionError("diskless return claim changed");
  }
  if (operation.cancellationRequestedAt !== undefined && operation.cutoverCommittedAt === undefined) {
    throw new FleetStatePreconditionError("diskless return was cancelled before cutover");
  }
}

function disklessAuthority(lease: unknown, source: Stored<GatewayRoot> | null, input: DisklessSharedRecoveryInput): boolean {
  const activation = recordOrEmpty(lease);
  const { leaseId, generation, status, targetGatewayId } = activation;
  if (typeof leaseId !== "string" || typeof generation !== "number" || targetGatewayId !== input.fromGatewayId) return false;
  return (status === "active" || status === "returning" || status === "activating") &&
    input.operationId === builderReturnOperationId(input.fromGatewayId, generation) &&
    excludedDisklessWriter(source, { uid: input.uid, slug: input.slug, leaseId, generation });
}

function disklessCheckpointFor(user: User, sourceEpoch: number, input: DisklessSharedRecoveryInput) {
  const workspace = user.workspaceCheckpoint;
  const schedule = user.scheduleCheckpoint;
  if (!workspace || !schedule || [workspace, schedule].some(checkpoint =>
    checkpoint.gatewayId !== input.fromGatewayId || checkpoint.assignmentEpoch !== sourceEpoch)) {
    throw new FleetStatePreconditionError("diskless return waits for same-epoch workspace and scheduler checkpoints");
  }
  return { workspace, schedule };
}

async function resolveDisklessSchedulerMigrationId(
  tx: PlatformStateTransaction,
  input: DisklessSharedRecoveryInput,
  operation: Stored<OperationRecord>,
  restorePending: boolean,
): Promise<string | undefined> {
  const targetSchedulerMigrationId = `${input.migrationId}-declarations`;
  const recorded = operation.sourceRuntimeRecovery?.targetSchedulerMigrationId;
  if (recorded !== undefined && recorded !== targetSchedulerMigrationId) {
    throw new FleetStatePreconditionError("diskless return target scheduler identity changed");
  }
  if (typeof recorded === "string") return recorded;
  if (!restorePending) return undefined;
  await tx.journal.operations.patch(input.operationId, {
    sourceRuntimeRecovery: { ...operation.sourceRuntimeRecovery, targetSchedulerMigrationId },
  }, { revision: operation.revision, status: ["running"], startedAt: input.claimStartedAt });
  return targetSchedulerMigrationId;
}

async function disklessResume(
  tx: PlatformStateTransaction,
  input: DisklessSharedRecoveryInput,
  state: { user: User; target: Assignment | null; operation: Stored<OperationRecord>; transfer: ScheduleTransferDoc | null },
): Promise<DisklessSharedRestore> {
  const { user, target, operation, transfer } = state;
  const intent = recordOrEmpty(operation.restoreAttempt);
  if (!isDeepStrictEqual(intent.targetRelease, input.targetRelease)) {
    throw new FleetStatePreconditionError("diskless return target release changed after dispatch");
  }
  const commits = parseWorkspaceCheckpoint(intent.workspaceCommits);
  if (!target || !commits || !transfer?.nativeExport || ![
    target.updatedByOperationId === input.operationId, user.gateway?.gatewayId === input.toGatewayId,
    target.state === "serving", target.epoch === intent.assignmentEpoch, transfer.sourceGatewayId === input.fromGatewayId,
    transfer.targetGatewayId === input.toGatewayId, ["dispatched", "acknowledged"].includes(String(intent.phase)),
  ].every(Boolean)) {
    throw new FleetStatePreconditionError("diskless return no longer owns its restore intent");
  }
  const restorePending = intent.phase === "dispatched";
  const schedulerMigrationId = await resolveDisklessSchedulerMigrationId(tx, input, operation, restorePending);
  const fresh = intent.freshPreflight as DisklessSharedRestore["freshPreflight"];
  return { targetRelease: input.targetRelease, targetEpoch: target.epoch, restorePending,
    workspaceCommits: commits, scheduler: transfer.nativeExport,
    ...(schedulerMigrationId !== undefined ? { schedulerMigrationId } : {}),
    ...(fresh ? { freshPreflight: fresh } : {}) };
}

function assertDisklessOwner(user: User | null, input: DisklessSharedRecoveryInput): asserts user is User {
  if (!user || user.slug !== input.slug || user.openclaw.status !== "complete" || !interactiveAccess(user) ||
      user.openclaw.managedBy === "operator") throw new FleetStatePreconditionError("diskless return owner changed");
}

function assertDisklessSource(
  input: DisklessSharedRecoveryInput,
  user: User,
  source: Stored<GatewayRoot> | null,
  assignment: Assignment | null,
  targetAlreadyReserved: boolean,
): asserts assignment is Assignment {
  if (!source || !disklessAuthority(user.activationLease, source, input)) {
    throw new FleetStatePreconditionError("diskless return waits for verified exclusion of the original writer");
  }
  assertRestoreUnfenced(user);
  if (unsettledUserFences(user.fences).length || !assignment || assignment.slug !== input.slug ||
      assignment.state !== "serving" || user.gateway?.gatewayId !== input.fromGatewayId || targetAlreadyReserved) {
    throw new FleetStatePreconditionError("diskless return source assignment changed");
  }
}

function assertDisklessTarget(
  gatewayId: string,
  target: Stored<GatewayRoot> | null,
  runtime: Stored<FleetRegistryRecord> | null,
  sharedGatewayIds: readonly string[],
  now: number,
): void {
  assertRecoveryTargetReady({
    params: { toGatewayId: gatewayId, sharedGatewayIds, targetHeartbeatMaxAgeMs: GATEWAY_UNREACHABLE_AFTER_MS },
    targetRootData: withoutRevision(target), targetRuntimeData: runtimeDocument(runtime), now,
  });
  if (target?.runtimeRestartFence || target?.retirementClaim) throw new FleetStatePreconditionError("diskless return target is fenced");
}

async function assertDisklessTargetCapacity(tx: PlatformStateTransaction, toGatewayId: string): Promise<void> {
  const [config, assignments] = await Promise.all([
    readSharedGatewayAutoscalingConfigInStore(tx),
    tx.gateways.assignments.list(toGatewayId),
  ]);
  if (assignments.length >= config.buildersPerGateway) {
    throw new FleetStatePreconditionError(`diskless return target ${toGatewayId} has reached its configured capacity`);
  }
}

function defaultAgentStoreHasDisklessCustody(
  anchor: AgentStoreRecord,
  user: User,
  source: Assignment,
): boolean {
  if (anchor.kind !== "agent" || anchor.agentId !== workspaceDefaultAgentId(source.slug)) return false;
  if (anchor.gatewayId === source.gatewayId) return true;
  const lease = user.activationLease;
  return lease?.sourceGatewayId === anchor.gatewayId && lease.sourceAssignmentEpoch === anchor.assignmentEpoch &&
    typeof anchor.assignmentEpoch === "number" && source.epoch === anchor.assignmentEpoch + 1;
}

function acceptedDisklessConfigCheckpoint(
  source: Stored<GatewayRoot> | null, runtime: FleetRegistryRecord | null, uid: string, epoch: number, now: number,
) {
  const checkpoint = runtime?.heartbeat.configStatus?.acceptedCheckpoint;
  return checkpoint?.uid === uid && checkpoint.assignmentEpoch === epoch &&
    checkpoint.podUid === source?.ephemeralWriter?.podUid && /^[0-9a-f]{40}$/.test(checkpoint.commit) &&
    Number.isSafeInteger(checkpoint.observedAt) && checkpoint.observedAt <= now
    ? { commit: checkpoint.commit, observedAt: checkpoint.observedAt } : undefined;
}

function disklessTargetPodUid(runtime: FleetRegistryRecord | null, now: number): string | undefined {
  const observation = runtime?.kubernetes;
  return observation?.status === "ready" && observation.totalPods === 1 && observation.readyPods === 1 &&
    observation.pods?.length === 1 && observation.observedAt <= now &&
    now - observation.observedAt <= GATEWAY_UNREACHABLE_AFTER_MS ? observation.pods[0]?.uid ?? undefined : undefined;
}

export async function readDisklessSharedFreshPreflight(
  deps: FleetStateDeps, input: DisklessSharedRecoveryInput,
): Promise<{ configRevision: string; targetPodUid: string } | null> {
  const now = nowMs(deps);
  const { uid, slug, fromGatewayId, toGatewayId, operationId, targetRelease: pinned, migrationId } = input;
  return deps.store.transaction({ label: "fleet-state.readDisklessSharedFreshPreflight", readOnly: true }, async tx => {
    const [operation, user, source, target, assignment, targetAssignment, sourceRuntime, targetRuntime, pool, transfer] = await Promise.all([
      tx.journal.operations.get(operationId), tx.users.records.get(uid), tx.gateways.roots.get(fromGatewayId),
      tx.gateways.roots.get(toGatewayId), tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.get(toGatewayId, uid),
      tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(toGatewayId), readSharedGatewayPoolConfigInStore(tx),
      tx.users.scheduleTransfers.get(uid, migrationId),
    ]);
    assertDisklessOperation(input, operation);
    assertDisklessOwner(user, input);
    if (operation.cutoverCommittedAt !== undefined) return null;
    assertDisklessSource(input, user, source, assignment, targetAssignment !== null || transfer !== null);
    const previous = await readGatewayArtifactInStore(tx, fromGatewayId, source?.liveRelease ?? null);
    if (previous && releasePayloadHash(previous) === pinned.payloadHash) return null;
    assertDisklessTarget(toGatewayId, target, targetRuntime, pool?.sharedGatewayIds ?? [], now);
    if (!disklessTargetReleaseMatches(target, targetRuntime, pinned)) {
      throw new FleetStatePreconditionError("diskless target preflight release changed");
    }
    const artifact = await readGatewayArtifactInStore(tx, toGatewayId, pinned.release);
    if (!artifact || releasePayloadHash(artifact) !== pinned.payloadHash) throw new FleetStatePreconditionError("diskless target preflight artifact changed");
    const checkpoint = acceptedDisklessConfigCheckpoint(source, sourceRuntime, uid, assignment.epoch, now);
    const targetPodUid = disklessTargetPodUid(targetRuntime, now);
    if (!checkpoint || !targetPodUid) throw new FleetStatePreconditionError(`diskless recovery for ${slug} needs an accepted config revision and exact target pod`);
    return { configRevision: checkpoint.commit, targetPodUid };
  });
}

function disklessTargetReleaseMatches(target: GatewayRoot | null, runtime: FleetRegistryRecord | null,
  pinned: DisklessSharedRecoveryInput["targetRelease"],
): boolean {
  return target?.liveRelease === pinned.release && target.desiredRelease === pinned.release &&
    runtime?.release === pinned.release && runtime.openclawHealthyBuild === pinned.openclawSourceSha;
}

function disklessDestinationArtifactMatches(artifact: Awaited<ReturnType<typeof readGatewayArtifactInStore>>,
  pinned: DisklessSharedRecoveryInput["targetRelease"],
): boolean {
  return !!artifact?.openclawSourceSha && artifact.openclawSourceSha === pinned.openclawSourceSha &&
    /@sha256:[a-f0-9]{64}$/.test(artifact.imageTag) && releasePayloadHash(artifact) === pinned.payloadHash;
}

async function requireDisklessDispatch(tx: PlatformStateTransaction, input: DisklessSharedRecoveryInput, state: {
  user: User; source: Stored<GatewayRoot> | null; sourceAssignment: Assignment; target: Stored<GatewayRoot> | null;
  runtime: Stored<FleetRegistryRecord> | null; sharedGatewayIds: readonly string[]; now: number;
}) {
  const { uid, slug, fromGatewayId, toGatewayId } = input;
  const { user, source, sourceAssignment, target, runtime, sharedGatewayIds, now } = state;
  const previous = await readGatewayArtifactInStore(tx, fromGatewayId, source?.liveRelease ?? null);
  const crossBuild = !previous || releasePayloadHash(previous) !== input.targetRelease.payloadHash;
  if (crossBuild && !input.freshPreflight) {
    throw new FleetStatePreconditionError("diskless return across different or unknown builds requires fresh stores with verified preflight");
  }
  const interruptedActivation = user.activationLease?.status === "activating" ? user.activationLease : null;
  if (interruptedActivation && !await excludedDisklessActivation(tx, { uid, slug, gatewayId: fromGatewayId })) {
    throw new FleetStatePreconditionError("diskless return has no completed exclusion of the interrupted activation");
  }
  assertDisklessTarget(toGatewayId, target, runtime, sharedGatewayIds, now);
  await assertDisklessTargetCapacity(tx, toGatewayId);
  const { workspace, schedule } = disklessCheckpointFor(user, sourceAssignment.epoch, input);
  const anchors = await tx.users.agentStores.list(uid);
  if (!anchors.some(anchor => defaultAgentStoreHasDisklessCustody(anchor, user, sourceAssignment))) {
    throw new FleetStatePreconditionError("diskless return has no durable default-agent store anchor");
  }
  const sourceConfigCheckpoint = acceptedDisklessConfigCheckpoint(source, await tx.fleetRegistry.get(fromGatewayId), uid, sourceAssignment.epoch, now);
  const freshPreflight = crossBuild ? input.freshPreflight : undefined;
  if (freshPreflight && !isDeepStrictEqual(
    { configRevision: freshPreflight.configRevision, targetPodUid: freshPreflight.targetPodUid },
    { configRevision: sourceConfigCheckpoint?.commit, targetPodUid: disklessTargetPodUid(runtime, now) },
  )) {
    throw new FleetStatePreconditionError("diskless fresh-store preflight changed before cutover");
  }
  return { workspace, schedule, interruptedActivation, sourceConfigCheckpoint, freshPreflight };
}

export async function commitDisklessSharedRecovery(deps: FleetStateDeps, input: DisklessSharedRecoveryInput): Promise<DisklessSharedRestore> {
  const now = nowMs(deps);
  const { uid, slug, fromGatewayId, toGatewayId, operationId, migrationId, claimStartedAt } = input;
  return deps.store.transaction({ label: "fleet-state.commitDisklessSharedRecovery" }, async tx => {
    const [operation, user, source, target, sourceAssignment, targetAssignment, runtime, pool, transfer] = await Promise.all([
      tx.journal.operations.get(operationId), tx.users.records.get(uid), tx.gateways.roots.get(fromGatewayId),
      tx.gateways.roots.get(toGatewayId), tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.get(toGatewayId, uid),
      tx.fleetRegistry.get(toGatewayId), readSharedGatewayPoolConfigInStore(tx), tx.users.scheduleTransfers.get(uid, migrationId),
    ]);
    assertDisklessOperation(input, operation);
    assertDisklessOwner(user, input);
    const pinned = input.targetRelease;
    if (!pinned || !disklessTargetReleaseMatches(target, runtime, pinned)) {
      throw new FleetStatePreconditionError("diskless return target release is no longer serving");
    }
    const destination = await readGatewayArtifactInStore(tx, toGatewayId, pinned.release);
    if (!disklessDestinationArtifactMatches(destination, pinned)) {
      throw new FleetStatePreconditionError("diskless return target release identity changed");
    }
    if (operation.cutoverCommittedAt !== undefined) return disklessResume(tx, input, { user, target: targetAssignment, operation, transfer });
    assertDisklessSource(input, user, source, sourceAssignment, targetAssignment !== null || transfer !== null);
    const { workspace, schedule, interruptedActivation, sourceConfigCheckpoint, freshPreflight } = await requireDisklessDispatch(
      tx, input, { user, source, sourceAssignment, target, runtime, sharedGatewayIds: pool?.sharedGatewayIds ?? [], now },
    );
    const targetRootData = withoutRevision(target);
    const scheduler = { agentIds: schedule.snapshot.agentIds, snapshot: { ...schedule.snapshot, operationId: migrationId } };
    const targetEpoch = sourceAssignment.epoch + 1;
    const intent = { uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: targetEpoch,
      operationId, claimStartedAt, attemptId: `${operationId}-${claimStartedAt}`, dispatchClaimStartedAt: claimStartedAt,
      phase: "dispatched" as const, dispatchedAt: now, targetRelease: pinned, workspaceCommits: workspace.commits, workspaceObservedAt: workspace.observedAt,
      ...(sourceConfigCheckpoint ? { sourceConfigCheckpoint } : {}),
      ...(freshPreflight ? { freshPreflight, freshRuntimeStores: true, expectedSystemConfigCommit: freshPreflight.configRevision } : {}) };
    const control = resolveUserGatewayControlState(targetRootData, uid);
    await tx.users.scheduleTransfers.put(uid, {
      migrationId, slug, sourceGatewayId: fromGatewayId, targetGatewayId: toGatewayId,
      nativeExport: scheduler, records: [], skipped: [], snapshotAt: schedule.observedAt,
    });
    await tx.gateways.roots.patch(fromGatewayId, { desiredStatus: "paused", updatedBy: operationId, updatedAt: now }, { revision: source!.revision });
    await tx.gateways.assignments.put({
      gatewayId: toGatewayId, uid, slug, state: "serving", source: MIGRATE_USER_OPERATION_KIND,
      epoch: targetEpoch, createdAt: now, updatedAt: now, updatedByOperationId: operationId,
    });
    await tx.gateways.assignments.delete(fromGatewayId, uid, { epoch: sourceAssignment.epoch });
    await tx.users.records.setGatewayMirror(uid, {
      gatewayId: toGatewayId, gatewayAssignedAt: now, gatewayProfile: control.gatewayProfile, controlUiEnabled: control.controlUiEnabled,
    }, { gatewayId: fromGatewayId, revision: user.revision });
    await tx.users.records.setFence(uid, "restoreFence", intent, "absent");
    if (interruptedActivation) {
      await tx.users.records.patchActivationLease(uid, {
        status: "returning", returnOperationId: operationId, returningAt: now, returnReason: "source-unavailable",
      }, { leaseId: interruptedActivation.leaseId, generation: interruptedActivation.generation, status: ["activating"] });
    }
    const schedulerMigrationId = `${migrationId}-declarations`;
    await tx.journal.operations.patch(operationId, {
      cutoverCommittedAt: now, restoreAttempt: intent, lastProgressAt: now,
      schedulerHandoff: { uid, slug, migrationId, fromGatewayId, toGatewayId, stageAfterCutover: true },
      sourceRuntimeRecovery: { ...operation.sourceRuntimeRecovery, targetSchedulerMigrationId: schedulerMigrationId },
    }, { status: ["running"], startedAt: claimStartedAt });
    return { targetRelease: pinned, targetEpoch, restorePending: true, workspaceCommits: workspace.commits, scheduler,
      schedulerMigrationId, ...(freshPreflight ? { freshPreflight } : {}) };
  });
}

export function readDisklessActivationWriterExcluded(
  store: PlatformStateStore,
  input: { uid: string; slug: string; gatewayId: string; claim: { operationId: string; startedAt: number } },
): Promise<boolean> {
  return store.transaction({ label: "diskless-recovery.activation-exclusion", readOnly: true },
    tx => excludedDisklessActivation(tx, input));
}

export async function commitUnavailableGatewayRecoveryAtomic(
  deps: FleetStateDeps,
  params: Omit<UnavailableGatewayRecoveryParams, "requireOwner">,
): Promise<{ operationId: string }> {
  const now = nowMs(deps);
  await deps.store.transaction({ label: "fleet-state.commitUnavailableGatewayRecoveryAtomic" }, (tx) =>
    commitUnavailableGatewayRecoveryInTransaction(tx, { ...params, requireOwner: requireFleetControllerPlacementOwner }, now));
  return { operationId: params.operationId };
}

export async function commitUnavailableGatewayRecoveryInTransaction(
  tx: PlatformStateTransaction,
  params: UnavailableGatewayRecoveryParams,
  now: number,
): Promise<"committed" | "already-committed"> {
  await params.requireOwner(tx);
  if (params.kind !== "recover-shared-customer") {
    throw new Error("User recovery requires its retained home; metadata-only recovery is forbidden");
  }
  if (
    !params.operationId ||
    !Number.isSafeInteger(params.expectedSourceEpoch) ||
    params.expectedSourceEpoch < 0 ||
    params.fromGatewayId === params.toGatewayId
  ) {
    throw new Error("unavailable gateway recovery parameters are invalid");
  }
  const [
    operation,
    user,
    sourceRoot,
    targetRoot,
    sourceRuntime,
    targetRuntime,
    sourceAssignment,
    targetAssignment,
  ] = await Promise.all([
    tx.journal.operations.get(params.operationId),
    tx.users.records.get(params.uid),
    tx.gateways.roots.get(params.fromGatewayId),
    tx.gateways.roots.get(params.toGatewayId),
    tx.fleetRegistry.get(params.fromGatewayId),
    tx.fleetRegistry.get(params.toGatewayId),
    tx.gateways.assignments.get(params.fromGatewayId, params.uid),
    tx.gateways.assignments.get(params.toGatewayId, params.uid),
  ]);
  assertRestoreUnfenced(user);
  const targetRootData = withoutRevision(targetRoot);
  if (recoveryAlreadyCommitted({
    params,
    operation: operationData(operation),
    user,
    targetRootData,
    sourceAssignmentExists: sourceAssignment !== null,
    targetAssignment,
  })) {
    return "already-committed";
  }
  if (operation !== null) {
    throw new FleetStatePreconditionError(`recovery operation ${params.operationId} conflicts with current authority`);
  }
  const targetRuntimeData = runtimeDocument(targetRuntime);
  assertRecoveryTargetReady({ params, targetRootData, targetRuntimeData, now });
  assertSameAgentStoreCellInFleetState({
    uid: params.uid,
    user,
    sourceGatewayId: params.fromGatewayId,
    sourceRoot,
    targetGatewayId: params.toGatewayId,
    targetRoot,
  });
  if (!params.validateTarget) {
    throw new Error("unavailable gateway recovery requires an atomic target admission fence");
  }
  await params.validateTarget({
    transaction: tx,
    targetGatewayId: params.toGatewayId,
    targetRoot: targetRootData!,
    targetRuntime: targetRuntimeData!,
  });
  assertRecoverySource({
    params,
    sourceRootData: withoutRevision(sourceRoot),
    sourceRuntime,
    user,
    sourceAssignment,
    now,
  });
  await validateRecoverySource(tx, params, withoutRevision(sourceRoot), sourceRuntime);
  if (sourceRoot?.desiredStatus === "draining") await supersedeDrainingMigrations(tx, params, now);
  const controlState = resolveUserGatewayControlState(targetRootData, params.uid);
  await clearRecoveredSourceMount(tx, sourceRuntime, params.fromGatewayId, params.slug);
  await tx.users.records.setGatewayMirror(params.uid, {
    gatewayId: params.toGatewayId,
    gatewayAssignedAt: now,
    gatewayProfile: controlState.gatewayProfile,
    controlUiEnabled: controlState.controlUiEnabled,
  }, { gatewayId: params.fromGatewayId });
  await tx.users.records.setFence(params.uid, "migration", CLEAR);
  await tx.gateways.assignments.put({
    uid: params.uid,
    slug: params.slug,
    gatewayId: params.toGatewayId,
    source: "repair",
    state: "serving" satisfies AssignmentState,
    epoch: params.expectedSourceEpoch + 1,
    createdAt: now,
    updatedAt: now,
    updatedByOperationId: params.operationId,
  });
  await tx.gateways.assignments.delete(params.fromGatewayId, params.uid, { epoch: params.expectedSourceEpoch });
  await tx.journal.operations.put({
    id: params.operationId,
    kind: MIGRATE_USER_OPERATION_KIND,
    status: "succeeded",
    origin: "automatic",
    createdBy: "glm-controller-placement-policy",
    createdAt: now,
    startedAt: now,
    completedAt: now,
    input: {
      uid: params.uid,
      slug: params.slug,
      recoveryKind: params.kind,
      fromGatewayId: params.fromGatewayId,
      toGatewayId: params.toGatewayId,
      sourceEpoch: params.expectedSourceEpoch,
    },
    steps: [],
    gatewayId: params.toGatewayId,
    inputUid: params.uid,
  });
  return "committed";
}

export interface RecoveredDisposableRuntimeResetParams {
  requireOwner: PlacementOwnerFence;
  operationId: string;
  previousRecoveryOperationId: string;
  uid: string;
  slug: string;
  targetGatewayId: string;
  expectedAssignmentEpoch: number;
  sharedGatewayIds: readonly string[];
  targetHeartbeatMaxAgeMs: number;
}

function priorDisposableRecovery(input: {
  operation: Data | undefined;
  params: RecoveredDisposableRuntimeResetParams;
}): {
  sourceGatewayId: string;
  leaseId: string;
  leaseGeneration: number;
} | null {
  const { operation, params } = input;
  const priorInput = recordOrEmpty(operation?.input);
  const lease = recordOrEmpty(priorInput.disposableLease);
  const sourceGatewayId = typeof priorInput.fromGatewayId === "string"
    ? priorInput.fromGatewayId
    : "";
  const leaseId = typeof lease.leaseId === "string" ? lease.leaseId : "";
  const leaseGeneration = lease.generation;
  const exact = [
    operation?.kind === MIGRATE_USER_OPERATION_KIND,
    operation?.status === "succeeded",
    operation?.origin === "automatic",
    operation?.createdBy === "glm-controller-placement-policy",
    operation?.gatewayId === params.targetGatewayId,
    operation?.inputUid === params.uid,
    priorInput.uid === params.uid,
    priorInput.slug === params.slug,
    priorInput.recoveryKind === "recover-disposable-customer",
    priorInput.toGatewayId === params.targetGatewayId,
    priorInput.sourceEpoch === params.expectedAssignmentEpoch - 1,
    sourceGatewayId.length > 0,
    leaseId.length > 0,
    Number.isSafeInteger(leaseGeneration),
    (leaseGeneration as number) >= 0,
  ].every(Boolean);
  return exact
    ? { sourceGatewayId, leaseId, leaseGeneration: leaseGeneration as number }
    : null;
}

type RuntimeResetMarker = Extract<NonNullable<UserFences["runtimeReset"]>, { status: "pending" }>;

function recoveredRuntimeResetMarker(input: {
  params: RecoveredDisposableRuntimeResetParams;
  prior: NonNullable<ReturnType<typeof priorDisposableRecovery>>;
  requestedAt: number;
}): RuntimeResetMarker {
  return {
    status: "pending",
    uid: input.params.uid,
    slug: input.params.slug,
    operationId: input.params.operationId,
    sourceGatewayId: input.prior.sourceGatewayId,
    targetGatewayId: input.params.targetGatewayId,
    generation: input.params.expectedAssignmentEpoch + 1,
    disposableLeaseId: input.prior.leaseId,
    disposableLeaseGeneration: input.prior.leaseGeneration,
    requestedAt: input.requestedAt,
  };
}

function storedResetMatches(
  value: unknown,
  expected: RuntimeResetMarker,
): boolean {
  const actual = recordOrEmpty(value);
  if (actual.status !== "pending" && actual.status !== "acknowledged") return false;
  return Object.entries(expected)
    .filter(([key]) => key !== "status")
    .every(([key, expectedValue]) => actual[key] === expectedValue);
}

function recoveredRuntimeResetReplayIsExact(input: {
  params: RecoveredDisposableRuntimeResetParams;
  operation: Data;
  assignment: Assignment | null;
  runtimeReset: unknown;
  marker: RuntimeResetMarker;
}): boolean {
  const operationInput = recordOrEmpty(input.operation.input);
  return [
    input.operation.kind === MIGRATE_USER_OPERATION_KIND,
    input.operation.status === "succeeded",
    operationInput.recoveryKind === "recover-disposable-customer-runtime-reset",
    operationInput.previousRecoveryOperationId === input.params.previousRecoveryOperationId,
    input.assignment?.epoch === input.params.expectedAssignmentEpoch + 1,
    input.assignment?.updatedByOperationId === input.params.operationId,
    storedResetMatches(input.runtimeReset, input.marker),
  ].every(Boolean);
}

function recoveredRuntimeResetTargetIsReady(input: {
  params: RecoveredDisposableRuntimeResetParams;
  targetRoot: ProjectedGatewayRoot | null;
  targetRuntime: GatewayRuntimeDoc | null;
  now: number;
}): boolean {
  const heartbeatAt = millisFromUnknown(input.targetRuntime?.heartbeat.lastHeartbeatAt);
  return [
    input.targetRoot?.gatewayClass === "shared",
    input.targetRoot?.desiredStatus === "running",
    input.targetRoot?.liveRelease !== null,
    input.targetRoot?.desiredRelease === input.targetRoot?.liveRelease,
    input.targetRuntime?.gatewayId === input.params.targetGatewayId,
    input.targetRuntime?.release === input.targetRoot?.liveRelease,
    input.targetRuntime?.lifecycle === "serving",
    heartbeatAt !== null,
    heartbeatAt !== null && input.now - heartbeatAt <= input.params.targetHeartbeatMaxAgeMs,
    !input.targetRuntime?.heartbeat.mountedCustomers.includes(input.params.slug),
  ].every(Boolean);
}

function recoveredRuntimeResetUserStateIsExact(input: {
  params: RecoveredDisposableRuntimeResetParams;
  user: User | null;
  assignment: Assignment | null;
}): boolean {
  return [
    input.user?.gateway?.gatewayId === input.params.targetGatewayId,
    input.user?.fences.runtimeReset === undefined,
    input.assignment?.uid === input.params.uid,
    input.assignment?.slug === input.params.slug,
    input.assignment?.gatewayId === input.params.targetGatewayId,
    input.assignment?.source === "repair",
    input.assignment?.state === "serving",
    input.assignment?.epoch === input.params.expectedAssignmentEpoch,
    input.assignment?.updatedByOperationId === input.params.previousRecoveryOperationId,
  ].every(Boolean);
}

export async function commitRecoveredDisposableRuntimeResetAtomic(
  deps: FleetStateDeps,
  params: Omit<RecoveredDisposableRuntimeResetParams, "requireOwner">,
): Promise<{ operationId: string }> {
  const now = nowMs(deps);
  await deps.store.transaction({ label: "fleet-state.commitRecoveredDisposableRuntimeResetAtomic" }, (tx) =>
    commitRecoveredDisposableRuntimeResetInTransaction(tx, { ...params, requireOwner: requireFleetControllerPlacementOwner }, now));
  return { operationId: params.operationId };
}

export async function commitRecoveredDisposableRuntimeResetInTransaction(
  tx: PlatformStateTransaction,
  params: RecoveredDisposableRuntimeResetParams,
  now: number,
): Promise<"committed" | "already-committed"> {
  await params.requireOwner(tx);
  if (
    !params.operationId ||
    !params.previousRecoveryOperationId ||
    !params.sharedGatewayIds.includes(params.targetGatewayId) ||
    !Number.isSafeInteger(params.expectedAssignmentEpoch) ||
    params.expectedAssignmentEpoch < 1
  ) {
    throw new Error("recovered disposable runtime reset parameters are invalid");
  }
  const [
    user,
    storedTargetRoot,
    storedTargetRuntime,
    assignment,
    previousOperation,
    operation,
  ] = await Promise.all([
    tx.users.records.get(params.uid),
    tx.gateways.roots.get(params.targetGatewayId),
    tx.fleetRegistry.get(params.targetGatewayId),
    tx.gateways.assignments.get(params.targetGatewayId, params.uid),
    tx.journal.operations.get(params.previousRecoveryOperationId),
    tx.journal.operations.get(params.operationId),
  ]);
  assertRestoreUnfenced(user);
  const targetRoot = projectGatewayDesiredRootForGateway(
    withoutRevision(storedTargetRoot),
    params.targetGatewayId,
  );
  const targetRuntimeData = runtimeDocument(storedTargetRuntime);
  const targetRuntime = isGatewayRuntimeDoc(targetRuntimeData) ? targetRuntimeData : null;
  const prior = priorDisposableRecovery({
    operation: operationData(previousOperation),
    params,
  });
  if (!prior) throw new FleetStatePreconditionError("previous disposable recovery fence changed");
  const marker = recoveredRuntimeResetMarker({ params, prior, requestedAt: now });

  if (operation !== null) {
    if (recoveredRuntimeResetReplayIsExact({
      params,
      operation: recordOrEmpty(operation),
      assignment,
      runtimeReset: user?.fences.runtimeReset,
      marker,
    })) return "already-committed";
    throw new FleetStatePreconditionError(`recovered runtime reset ${params.operationId} conflicts with current state`);
  }

  const targetExact = recoveredRuntimeResetTargetIsReady({
    params,
    targetRoot,
    targetRuntime,
    now,
  }) && recoveredRuntimeResetUserStateIsExact({
    params,
    user,
    assignment,
  });
  if (!targetExact || assignment === null) throw new FleetStatePreconditionError("recovered disposable runtime reset fence changed");

  await tx.users.records.setFence(params.uid, "runtimeReset", marker, "absent");
  const { revision: _revision, ...current } = assignment;
  await tx.gateways.assignments.put({
    ...current,
    epoch: params.expectedAssignmentEpoch + 1,
    updatedAt: now,
    updatedByOperationId: params.operationId,
  });
  await tx.journal.operations.put({
    id: params.operationId,
    kind: MIGRATE_USER_OPERATION_KIND,
    status: "succeeded",
    origin: "automatic",
    createdBy: "glm-controller-placement-policy",
    createdAt: now,
    startedAt: now,
    completedAt: now,
    input: {
      uid: params.uid,
      slug: params.slug,
      recoveryKind: "recover-disposable-customer-runtime-reset",
      previousRecoveryOperationId: params.previousRecoveryOperationId,
      targetGatewayId: params.targetGatewayId,
      sourceEpoch: params.expectedAssignmentEpoch,
      disposableLease: {
        leaseId: prior.leaseId,
        generation: prior.leaseGeneration,
      },
    },
    steps: [],
    gatewayId: params.targetGatewayId,
    inputUid: params.uid,
  });
  return "committed";
}

export interface MarkAssignmentStateParams {
  gatewayId: string;
  uid: string;
  state: AssignmentState;
  slug?: string;
  epoch?: number;
  updatedByOperationId?: string;
  createIfMissing?: boolean;
  expected?: {
    state: AssignmentState;
    updatedByOperationId: string | null;
    updatedAt?: number;
  };
  automatic?: boolean;
  advanceEpoch?: boolean;
  clearSharedSurgeForwardRecovery?: { operationId: string; targetPodUid: string; receivingPodUid: string };
}

interface SharedSurgeForwardRecoveryParams {
  gatewayId: string; uid: string; slug: string; epoch: number; operationId: string;
  targetPodUid: string; expectedUpdatedAt: number;
}

export async function markSharedSurgeForwardRecovery(deps: FleetStateDeps, params: SharedSurgeForwardRecoveryParams): Promise<void> {
  await writeSharedSurgeForwardRecovery(deps, { ...params, receivingPodUid: params.targetPodUid });
}

export async function rebindSharedSurgeForwardRecovery(deps: FleetStateDeps, params: SharedSurgeForwardRecoveryParams & {
  expectedReceivingPodUid: string; receivingPodUid: string;
}): Promise<void> {
  await writeSharedSurgeForwardRecovery(deps, params);
}

async function writeSharedSurgeForwardRecovery(deps: FleetStateDeps, params: SharedSurgeForwardRecoveryParams & {
  receivingPodUid: string; expectedReceivingPodUid?: string;
}): Promise<void> {
  if (![params.gatewayId, params.uid, params.slug, params.operationId, params.targetPodUid, params.receivingPodUid,
    params.expectedReceivingPodUid ?? params.targetPodUid].every(value =>
    typeof value === "string" && value.length > 0 && !value.includes("/")) ||
    !Number.isSafeInteger(params.epoch) || params.epoch < 0 ||
    !Number.isSafeInteger(params.expectedUpdatedAt) || params.expectedUpdatedAt <= 0) {
    throw new Error("Shared surge forward recovery identity is invalid");
  }
  await deps.store.transaction({ label: "fleet-state.writeSharedSurgeForwardRecovery" }, async (tx) => {
    const [assignment, root] = await Promise.all([
      tx.gateways.assignments.get(params.gatewayId, params.uid),
      tx.gateways.roots.get(params.gatewayId),
    ]);
    const marker = { operationId: params.operationId, targetPodUid: params.targetPodUid, receivingPodUid: params.receivingPodUid };
    const prior = params.expectedReceivingPodUid === undefined ? marker : { ...marker, receivingPodUid: params.expectedReceivingPodUid };
    const markerMatches = isDeepStrictEqual(assignment?.sharedSurgeForwardRecovery, prior) ||
      params.expectedReceivingPodUid === undefined && assignment?.sharedSurgeForwardRecovery === undefined;
    const exact = [assignment !== null, root?.gatewayClass === "shared",
      assignment?.uid === params.uid, assignment?.slug === params.slug, assignment?.gatewayId === params.gatewayId,
      assignment?.epoch === params.epoch, assignment?.state === "quiescing",
      assignment?.updatedByOperationId === params.operationId, assignment?.updatedAt === params.expectedUpdatedAt,
      markerMatches,
    ].every(Boolean);
    if (!exact) throw new Error("Shared surge forward recovery authority changed");
    await tx.gateways.assignments.patch(
      params.gatewayId,
      params.uid,
      { sharedSurgeForwardRecovery: marker },
      { epoch: params.epoch, updatedAt: params.expectedUpdatedAt },
    );
  });
}

export async function markAssignmentState(
  deps: FleetStateDeps,
  params: MarkAssignmentStateParams,
): Promise<void> {
  const now = nowMs(deps);
  await deps.store.transaction({ label: "fleet-state.markAssignmentState" }, (tx) => markAssignmentStateInTransaction(tx, params, now));
}

export async function markAssignmentStateInTransaction(
  tx: PlatformStateTransaction,
  params: MarkAssignmentStateParams,
  now: number,
): Promise<void> {
  const user = await tx.users.records.get(params.uid);
  assertRestoreUnfenced(user);
  const assignment = await tx.gateways.assignments.get(params.gatewayId, params.uid);
  if (assignment === null) {
    if (params.expected?.updatedAt !== undefined) throw new Error("source assignment changed before roster state update");
    if (!params.createIfMissing) return;
    await createMissingAssignment(tx, user, params, now);
    return;
  }
  assertAssignmentStateUpdateMatches(assignment, params);
  assertSharedSurgeForwardStateUpdate(assignment, params);
  assertEpochAdvanceFenced(params);
  const agentStores = params.advanceEpoch ? await tx.users.agentStores.list(params.uid) : [];
  const updatesClock = params.updatedByOperationId || params.expected?.updatedAt !== undefined;
  const updatedAt = nextAssignmentStateClock(now, updatesClock ? assignment.updatedAt : undefined);
  await tx.gateways.assignments.patch(params.gatewayId, params.uid, {
    state: params.state,
    ...(params.advanceEpoch ? { epoch: assignment.epoch + 1 } : {}),
    ...(updatesClock ? { updatedAt } : {}),
    ...(params.updatedByOperationId ? { updatedByOperationId: params.updatedByOperationId } : {}),
    ...(params.clearSharedSurgeForwardRecovery ? { sharedSurgeForwardRecovery: CLEAR } : {}),
  }, { epoch: assignment.epoch, updatedAt: assignment.updatedAt });
  await writeWorkspaceMigrationMarkerForState(tx, user, params, updatedAt);
  if (params.advanceEpoch) await carryEpochCustody(tx, user, params, assignment.epoch, agentStores);
}

function assertEpochAdvanceFenced(params: MarkAssignmentStateParams): void {
  if (params.advanceEpoch && (params.state !== "serving" || params.epoch === undefined || params.expected?.updatedAt === undefined)) {
    throw new Error("advancing the assignment epoch needs a serving state and an exact source fence");
  }
}

async function carryEpochCustody(
  tx: PlatformStateTransaction,
  user: User | null,
  params: MarkAssignmentStateParams,
  epoch: number,
  agentStores: readonly Stored<AgentStoreRecord>[],
): Promise<void> {
  const { gatewayId, uid } = params;
  const next = epoch + 1;
  const bound = (checkpoint: { gatewayId: string; assignmentEpoch: number } | undefined) =>
    checkpoint?.gatewayId === gatewayId && checkpoint.assignmentEpoch === epoch;
  const workspaceCheckpoint = user?.workspaceCheckpoint, scheduleCheckpoint = user?.scheduleCheckpoint;
  const checkpoints = {
    ...(bound(workspaceCheckpoint) ? { workspaceCheckpoint: { ...workspaceCheckpoint!, assignmentEpoch: next } } : {}),
    ...(bound(scheduleCheckpoint) ? { scheduleCheckpoint: { ...scheduleCheckpoint!, assignmentEpoch: next } } : {}),
  };
  if (Object.keys(checkpoints).length > 0) await tx.users.records.patch(uid, checkpoints, { gatewayId });
  const lease = user?.activationLease;
  if (lease?.sourceGatewayId === gatewayId && lease.sourceAssignmentEpoch === epoch) {
    await tx.users.records.patchActivationLease(uid, { sourceAssignmentEpoch: next },
      { leaseId: lease.leaseId, generation: lease.generation, status: [lease.status] });
  }
  for (const { revision: _revision, ...store } of agentStores) {
    if (store.gatewayId === gatewayId && store.assignmentEpoch === epoch) {
      await tx.users.agentStores.put(uid, { ...store, assignmentEpoch: next });
    }
  }
}

function assertSharedSurgeForwardStateUpdate(assignment: Assignment, params: MarkAssignmentStateParams): void {
  const marker = assignment.sharedSurgeForwardRecovery;
  const clear = params.clearSharedSurgeForwardRecovery;
  if (clear !== undefined) {
    const exact = [params.state === "serving", isDeepStrictEqual(marker, clear),
      params.updatedByOperationId === clear.operationId, params.expected?.updatedByOperationId === clear.operationId,
      params.expected?.state === "quiescing", params.expected?.updatedAt !== undefined,
      params.slug !== undefined, params.epoch !== undefined].every(Boolean);
    if (!exact) throw new Error("Shared surge forward recovery completion authority changed");
  } else if (marker !== undefined && (params.state === "serving" ||
    params.updatedByOperationId !== undefined && params.updatedByOperationId !== assignment.updatedByOperationId)) {
    throw new Error("Shared surge forward recovery cannot reopen its source or change owner");
  }
}

function nextAssignmentStateClock(now: number, previous: unknown = 0): number {
  if (typeof previous !== "number" || !Number.isSafeInteger(previous) || previous < 0) {
    throw new Error("source assignment clock is invalid");
  }
  const updatedAt = Math.max(now, previous + 1);
  if (!Number.isSafeInteger(updatedAt) || updatedAt <= 0) throw new Error("source assignment clock is invalid");
  return updatedAt;
}

async function writeWorkspaceMigrationMarkerForState(
  tx: PlatformStateTransaction,
  user: User | null,
  params: MarkAssignmentStateParams,
  updatedAt: number,
): Promise<void> {
  if (params.state === "quiescing") {
    const prior = migrationMarker(user);
    const sameOperation = prior?.operationId !== undefined && prior.operationId === params.updatedByOperationId;
    const continuing = sameOperation ? prior : null;
    const marker = continuing?.state === "moving" ? continuing :
      workspaceMigrationMarker(params.updatedByOperationId, continuing?.startedAt ?? updatedAt);
    await tx.users.records.setFence(
      params.uid,
      "migration",
      marker,
      user?.fences.migration ?? "absent",
    );
    return;
  }
  if (params.state === "serving") await clearWorkspaceMigrationMarker(tx, user, params.uid);
}

async function createMissingAssignment(
  tx: PlatformStateTransaction,
  user: User | null,
  params: MarkAssignmentStateParams,
  now: number,
): Promise<void> {
  if (params.state !== "quiescing" || !params.slug || typeof params.epoch !== "number" || !params.updatedByOperationId) {
    throw new Error("unassigned source quiesce requires an exact operation binding");
  }
  const updatedAt = nextAssignmentStateClock(now);
  await tx.gateways.assignments.put({
    uid: params.uid,
    slug: params.slug,
    gatewayId: params.gatewayId,
    source: MIGRATE_USER_OPERATION_KIND,
    state: params.state,
    epoch: params.epoch,
    createdAt: updatedAt,
    updatedAt,
    updatedByOperationId: params.updatedByOperationId,
  });
  await writeWorkspaceMigrationMarkerForState(tx, user, params, updatedAt);
}

function assertAssignmentStateUpdateMatches(
  assignment: Assignment,
  params: MarkAssignmentStateParams,
): void {
  const exact = [
    params.slug === undefined || assignment.slug === params.slug,
    params.epoch === undefined || assignment.epoch === params.epoch,
    assignment.gatewayId === params.gatewayId,
    assignment.uid === params.uid,
    !params.createIfMissing || assignment.updatedByOperationId === (params.updatedByOperationId ?? null),
    params.expected === undefined || (
      assignment.state === params.expected.state &&
      assignment.updatedByOperationId === params.expected.updatedByOperationId &&
      assignmentClockMatches(assignment.updatedAt, params.expected.updatedAt)
    ),
  ].every(Boolean);
  if (!exact) throw new Error("source assignment changed before roster state update");
}

function assignmentClockMatches(current: number, expected: number | undefined): boolean {
  return expected === undefined || Number.isSafeInteger(expected) && expected > 0 && current === expected;
}

export {
  assertHeldNativeReturnRepairClaim, completeHeldNativeReturnRepair, heldNativeReturnBlocksDestination, heldNativeReturnBlocksOwnerDestination,
  requestHeldNativeReturnRepair, readHeldNativeReturnForTargetExclusion, readHeldNativeReturnForTargetMaintenance, reserveNativeReturnTargetDrain, nativeReturnAllowsSharedDeparture,
  readHeldNativeReturnForRetiredTargetCompensation, readNativeReturnSharedDrains,
  HeldNativeReturnConflict, reserveHeldNativeOfflineSource, readReservedHeldNativeOfflineSource, bindHeldNativeStoppedOriginal,
  assertHeldNativeOfflineSourceClaim, assertHeldNativeOfflineSourceClaimable, assertPendingHeldNativeOfflineProjection, recordHeldNativeOfflineStage, recordHeldNativeOriginalRestart, HELD_NATIVE_OFFLINE_SOURCE_FENCE_KIND,
  type HeldNativeReturnAuthority, type HeldNativeReturnSelection, type HeldNativeReturnSourceProof, type HeldNativeStoppedOriginalWitness, type HeldNativeOriginalRestartWitness,
} from "./held-native-return-repair.js";

export {
  assertSharedInertEmptyPeerHeld, assertSharedInertEmptyPeerRestorable, holdSharedInertEmptyPeer, releaseSharedInertEmptyPeer, type SharedInertEmptyPeerScope,
  acquireSharedHeldReturnMaintenance, advanceSharedHeldReturnMaintenance, assertSharedHeldReturnMaintenance,
  authorizeSharedInertMaintenance, assertSharedInertPreLaunch, authorizeSharedInertStockLaunch, readAuthorizedSharedInertStock, rollbackSharedInertBeforeStock,
  type SharedInertMaintenancePriorProof, type SharedInertMaintenanceCommonProof,
  assertSharedHeldReturnMaintenanceReserved, assertSharedHeldReturnMaintenanceUnfenced, completeSharedHeldReturnMaintenance, readSharedHeldReturnMaintenanceDispatch, readSharedHeldReturnMaintenanceTerminal, resumeSharedHeldReturnMaintenance,
  stageSharedHeldReturnMaintenanceRelease, withdrawSharedHeldReturnMaintenance, type ObservedSharedMaintenanceHelm,
  SHARED_HELD_RETURN_MAINTENANCE, SharedHeldReturnMaintenanceConflict, type SharedHeldReturnMaintenanceAdmin, type SharedHeldReturnMaintenanceAdmission, type SharedHeldReturnMaintenanceClaim,
  type SharedHeldReturnMaintenanceCommand, type SharedHeldReturnMaintenanceDispatch,
  type SharedHeldReturnMaintenancePlan, type SharedHeldReturnMaintenanceResult, type SharedHeldReturnMaintenanceWithdrawal,
} from "./shared-held-return-maintenance.js";

export { NATIVE_RETURN_TARGET_EXCLUSION, nativeReturnTargetExclusionId, nativeReturnTargetDenied, nativeReturnSharedStoreHandoffDenied, readNativeOldTargetRetirement, readNativeReturnTargetDrain, type NativeOldTargetRetirement } from "./native-return-target-deny.js";

export { parseScheduleCheckpoint, parseWorkspaceCheckpoint, readGatewayScheduleRestore, recordGatewayScheduleCheckpoint, recordGatewayWorkspaceCheckpoint, scheduleRestoreOperationId, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
