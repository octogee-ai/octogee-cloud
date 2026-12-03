import { hasNoActiveSharedPlacementFence, CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR } from "@octogee/core/placement-migrations";
import type { GatewayRoot, OperationRecord, PlatformStateTransaction, PlatformUserRecord } from "@octogee/core/platform-state";
import { builderActivateOperationId } from "@octogee/shared/types/isolated-operation-ids";
import { incomingSharedPlacementTouchesOnlyActivationSource, isUnstartedSharedPlacementMove } from "../operation-queue.js";

const MIGRATE_USER = "migrate-user";

const READ_ONLY_COMPATIBILITY_FAILURES = new Set([
  "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support",
  "automatic Shared durable rebuild pending: status 503: Target native durable rebuild preflight returned HTTP 400",
  "gateway compatibility pending: status 503: Shared placement lacks exact OpenClaw pod evidence",
  "gateway compatibility pending: status 503: Shared runtime comparison is unavailable",
  "gateway compatibility pending: status 503: observed OpenClaw runtime changed during verification",
]);

function hasNoPlacementEffects(move: OperationRecord): boolean {
  return [
    move.userMigrationV2, move.sourceTransferExecution, move.schedulerHandoff, move.cutoverCommittedAt,
    move.schedulerHandoffLost, move.schedulerHandoffReleased, move.schedulerHandoffReleasedAt,
    move.restoreAttempt, move.restoreRuntimeRecovery, move.sourceRuntimeRecovery, move.sourceRecoveryRequestedAt,
    move.sourceRecoverySupersededBy, move.cancellationRequestedAt, move.lastResumedAt,
    move.retryRequestedAt, move.supersededBy, move.forceDrainRequest, move.nativeReturnSourceRecoveryReceipts,
  ].every(value => value === undefined) && !move.progress?.length && !move.resumeCount && !move.rolledBack;
}

function progressIsOnlyClaim(move: OperationRecord): boolean {
  const first = move.attemptHistory?.[0];
  const last = move.attemptHistory?.at(-1);
  return (move.firstStartedAt == null || move.firstStartedAt === first?.startedAt) &&
    (move.lastProgressAt === undefined || move.lastProgressAt === last?.startedAt);
}

function isKnownPreArmRetry(move: OperationRecord): boolean {
  if (!move.attempts || move.attemptHistory?.length !== move.attempts || move.steps.length !== 0 || !progressIsOnlyClaim(move)) return false;
  if (move.output && (Object.keys(move.output).length !== 1 || move.output.gatewayCompatibilityPending !== true)) return false;
  return move.attemptHistory.every((attempt, index) =>
    attempt.attempt === index + 1 && attempt.classification === "transient" && attempt.steps.length === 0 &&
    Number.isSafeInteger(attempt.startedAt) && Number.isSafeInteger(attempt.completedAt) &&
    attempt.startedAt > 0 && attempt.completedAt >= attempt.startedAt && READ_ONLY_COMPATIBILITY_FAILURES.has(attempt.error));
}

function placementScope(operation: OperationRecord) {
  const { uid, userSlug, fromGatewayId, toGatewayId } = operation.input;
  if (typeof uid !== "string" || !uid || typeof userSlug !== "string" || !userSlug ||
      typeof fromGatewayId !== "string" || !fromGatewayId || typeof toGatewayId !== "string" || !toGatewayId) return null;
  const inputFields = ["uid", "userSlug", "fromGatewayId", "toGatewayId", "source"];
  if (!Object.keys(operation.input).every(key => inputFields.includes(key))) return null;
  return { uid, userSlug, fromGatewayId, toGatewayId };
}

function untouchedIncomingPlacement(move: OperationRecord): boolean {
  if (move.status !== "pending" || move.startedAt !== null || move.completedAt !== null ||
      move.origin !== "automatic" || move.createdBy !== PLACEMENT_MIGRATION_ACTOR ||
      move.input.source !== CONTINUOUS_PLACEMENT_SOURCE || !hasNoPlacementEffects(move)) return false;
  return (move.lastProgressAt === undefined && isUnstartedSharedPlacementMove(move)) || isKnownPreArmRetry(move);
}

async function ownsServingSource(tx: PlatformStateTransaction, uid: string, slug: string, source: string, operationId: string) {
  const [user, assignments] = await Promise.all([tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid)]);
  const assigned = assignments[0];
  if (assignments.length !== 1 || !user || user.openclaw.managedBy === "operator" ||
      user.slug !== slug || user.gateway?.gatewayId !== source ||
      assigned?.gatewayId !== source || assigned.state !== "serving" || assigned.slug !== slug ||
      assigned.updatedByOperationId === operationId) return null;
  return await hasNoActiveSharedPlacementFence(tx, user) ? user : null;
}

function activationBelongsToLease(activation: OperationRecord, lease: PlatformUserRecord["activationLease"]) {
  return lease?.status === "activating" && typeof lease.targetGatewayId === "string" &&
    lease.targetGatewayId === activation.input.toGatewayId && lease.activationOperationId === activation.id &&
    Number.isSafeInteger(lease.generation) && lease.generation > 0 &&
    activation.id === builderActivateOperationId(lease.targetGatewayId, lease.generation);
}

function activationTargetMatches(target: GatewayRoot | null, uid: string, lease: NonNullable<PlatformUserRecord["activationLease"]>) {
  return target?.gatewayClass === "isolated" && target.desiredStatus === "running" && target.ownerUid === uid &&
    target.allocation?.leaseId === lease.leaseId && target.allocation?.generation === lease.generation;
}

function usableSharedRoot(root: GatewayRoot | null): boolean {
  return root?.gatewayClass === "shared" && ["running", "draining"].includes(root.desiredStatus) &&
    root.runtimeRestartFence === undefined && root.retirementClaim == null;
}

async function verifiedOwnerActivation(tx: PlatformStateTransaction, activation: OperationRecord): Promise<boolean> {
  const scope = placementScope(activation);
  if (!scope || activation.kind !== MIGRATE_USER || activation.status !== "pending" || activation.origin !== "automatic" ||
      activation.createdBy !== PLACEMENT_MIGRATION_ACTOR || activation.startedAt !== null || !hasNoPlacementEffects(activation)) return false;
  const { uid, userSlug, fromGatewayId, toGatewayId } = scope;
  const [user, source, target] = await Promise.all([
    ownsServingSource(tx, uid, userSlug, fromGatewayId, activation.id),
    tx.gateways.roots.get(fromGatewayId),
    tx.gateways.roots.get(toGatewayId),
  ]);
  const lease = user?.activationLease;
  return Boolean(lease && usableSharedRoot(source) && activationBelongsToLease(activation, lease) && activationTargetMatches(target, uid, lease));
}

export function untouchedSharedPlacementScope(move: OperationRecord) {
  if (move.kind !== MIGRATE_USER || !untouchedIncomingPlacement(move)) return null;
  const scope = placementScope(move);
  if (!scope || scope.fromGatewayId === scope.toGatewayId ||
      ![scope.fromGatewayId, scope.toGatewayId].every(id => id.startsWith("shared-"))) return null;
  return scope;
}

export async function verifiedSharedPlacementSource(tx: PlatformStateTransaction, move: OperationRecord,
  { uid, userSlug, fromGatewayId, toGatewayId }: NonNullable<ReturnType<typeof placementScope>>) {
  const [movingOwner, source, tasks] = await Promise.all([
    ownsServingSource(tx, uid, userSlug, fromGatewayId, move.id), tx.gateways.roots.get(fromGatewayId),
    tx.migrationTasks.listByStatus(["running"]),
  ]);
  if (!movingOwner || !usableSharedRoot(source) ||
      tasks.some(task => task.slug === userSlug && (task.sourceGatewayId === fromGatewayId || task.targetGatewayId === toGatewayId))) return null;
  return source;
}

export async function verifiedIncomingSharedMoveCanYield(
  tx: PlatformStateTransaction, activation: OperationRecord, move: OperationRecord,
): Promise<boolean> {
  if (!incomingSharedPlacementTouchesOnlyActivationSource(move, activation)) return false;
  const scope = untouchedSharedPlacementScope(move);
  if (!scope) return false;
  const [ownerActivation, source] = await Promise.all([
    verifiedOwnerActivation(tx, activation), verifiedSharedPlacementSource(tx, move, scope),
  ]);
  return ownerActivation && source !== null;
}
