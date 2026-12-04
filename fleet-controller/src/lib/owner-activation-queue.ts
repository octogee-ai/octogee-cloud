import { unsettledUserFences } from "@octogee/core/fleet-state";
import { CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, hasNoPlacementEffects } from "@octogee/core/placement-migrations";
import type { GatewayRoot, OperationRecord, PlatformStateTransaction, PlatformUserRecord } from "@octogee/core/platform-state";
import { isSharedPoolMemberRoot } from "@octogee/shared/types/shared-gateway-pool";
import { builderActivateOperationId } from "@octogee/shared/types/isolated-operation-ids";
import { isCompletedNativeReturn, readNativeSchedulerRetirement } from "./native-scheduler-retirement.js";
import { incomingSharedPlacementTouchesOnlyActivationSource, isUnstartedSharedPlacementMove } from "../operation-queue.js";

const MIGRATE_USER = "migrate-user";

const READ_ONLY_COMPATIBILITY_FAILURES = new Set([
  "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support",
  "automatic Shared durable rebuild pending: status 503: Target native durable rebuild preflight returned HTTP 400",
  "gateway compatibility pending: status 503: Shared placement lacks exact OpenClaw pod evidence",
  "gateway compatibility pending: status 503: Shared runtime comparison is unavailable",
  "gateway compatibility pending: status 503: observed OpenClaw runtime changed during verification",
]);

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

async function hasNoActivePlacementFence(tx: PlatformStateTransaction, user: PlatformUserRecord): Promise<boolean> {
  const { pendingNativeSchedulerRetirement, ...otherFences } = user.fences;
  if (unsettledUserFences(otherFences).length) return false;
  const dormant = readNativeSchedulerRetirement(pendingNativeSchedulerRetirement);
  if (!dormant) return true;
  const home = user.home.homeDisk;
  if (!home || dormant.uid !== user.uid || dormant.slug !== user.slug ||
      home.id !== dormant.homeDiskId || home.source !== dormant.homeDiskSource) return false;
  return isCompletedNativeReturn((await tx.journal.operations.get(dormant.returnOperationId)) ?? undefined, dormant);
}

async function readServingSource(tx: PlatformStateTransaction, uid: string, slug: string, source: string, operationId: string) {
  const [user, assignments] = await Promise.all([tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid)]);
  const assigned = assignments[0];
  if (assignments.length !== 1 || !user || user.openclaw.managedBy === "operator" ||
      user.slug !== slug || user.gateway?.gatewayId !== source ||
      assigned?.gatewayId !== source || assigned.state !== "serving" || assigned.slug !== slug ||
      assigned.updatedByOperationId === operationId) return null;
  return { user, assignment: assigned };
}

async function ownsServingSource(tx: PlatformStateTransaction, uid: string, slug: string, source: string, operationId: string) {
  const owner = await readServingSource(tx, uid, slug, source, operationId);
  return owner && await hasNoActivePlacementFence(tx, owner.user) ? owner : null;
}

function activationBelongsToLease(activation: OperationRecord, lease: PlatformUserRecord["activationLease"], epoch: number) {
  return lease?.status === "activating" && typeof lease.targetGatewayId === "string" &&
    lease.targetGatewayId === activation.input.toGatewayId && lease.activationOperationId === activation.id &&
    lease.sourceGatewayId === activation.input.fromGatewayId && lease.sourceAssignmentEpoch === epoch &&
    Number.isSafeInteger(lease.generation) && lease.generation > 0 &&
    activation.id === builderActivateOperationId(lease.targetGatewayId, lease.generation);
}

function activationTargetMatches(target: GatewayRoot | null, owner: Pick<PlatformUserRecord, "uid" | "slug">,
  lease: NonNullable<PlatformUserRecord["activationLease"]>) {
  const allocation = target?.allocation;
  return target?.gatewayClass === "isolated" && target.desiredStatus === "running" &&
    target.ownerUid === owner.uid && target.builderSlug === owner.slug &&
    allocation?.kind === "disposable-builder" && allocation.claimedByUid === owner.uid &&
    lease.leaseId.length > 0 && allocation.leaseId === lease.leaseId && allocation.generation === lease.generation;
}

function usableSharedRoot(root: GatewayRoot | null): root is GatewayRoot {
  return root !== null && isSharedPoolMemberRoot(root) && ["running", "draining"].includes(root.desiredStatus) &&
    root.ownerUid === null && root.builderSlug === null && root.allocation == null &&
    root.runtimeRestartFence === undefined && root.retirementClaim == null;
}

async function verifiedOwnerActivation(tx: PlatformStateTransaction, activation: OperationRecord): Promise<boolean> {
  const scope = placementScope(activation);
  if (!scope || activation.kind !== MIGRATE_USER || activation.status !== "pending" || activation.origin !== "automatic" ||
      activation.createdBy !== PLACEMENT_MIGRATION_ACTOR || activation.startedAt !== null || !hasNoPlacementEffects(activation)) return false;
  const { uid, userSlug, fromGatewayId, toGatewayId } = scope;
  const [owner, source, target] = await Promise.all([
    ownsServingSource(tx, uid, userSlug, fromGatewayId, activation.id),
    tx.gateways.roots.get(fromGatewayId),
    tx.gateways.roots.get(toGatewayId),
  ]);
  const lease = owner?.user.activationLease;
  return Boolean(owner && lease && usableSharedRoot(source) &&
    activationBelongsToLease(activation, lease, owner.assignment.epoch) && activationTargetMatches(target, owner.user, lease));
}

export function untouchedSharedPlacementScope(move: OperationRecord) {
  if (move.kind !== MIGRATE_USER || !untouchedIncomingPlacement(move)) return null;
  const scope = placementScope(move);
  if (!scope || scope.fromGatewayId === scope.toGatewayId ||
      ![scope.fromGatewayId, scope.toGatewayId].every(id => id.startsWith("shared-"))) return null;
  return scope;
}

export async function verifiedSharedPlacementSource(tx: PlatformStateTransaction, move: OperationRecord,
  { uid, userSlug, fromGatewayId }: NonNullable<ReturnType<typeof placementScope>>) {
  const [owner, source, tasks] = await Promise.all([
    ownsServingSource(tx, uid, userSlug, fromGatewayId, move.id), tx.gateways.roots.get(fromGatewayId),
    tx.migrationTasks.listByStatus(["running"]),
  ]);
  if (!owner || !source || !usableSharedRoot(source) || tasks.some(task => task.slug === userSlug)) return null;
  return { source, ...owner };
}

export async function verifiedIncomingSharedMoveCanYield(
  tx: PlatformStateTransaction, activation: OperationRecord, move: OperationRecord,
): Promise<boolean> {
  if (!incomingSharedPlacementTouchesOnlyActivationSource(move, activation) || !untouchedIncomingPlacement(move)) return false;
  const scope = placementScope(move);
  if (!scope) return false;
  const { uid, userSlug, fromGatewayId } = scope;
  const [ownerActivation, movingOwner, source, tasks] = await Promise.all([
    verifiedOwnerActivation(tx, activation),
    ownsServingSource(tx, uid, userSlug, fromGatewayId, move.id),
    tx.gateways.roots.get(fromGatewayId),
    tx.migrationTasks.listByStatus(["running"]),
  ]);
  return ownerActivation && movingOwner !== null && usableSharedRoot(source) &&
    !tasks.some(task => task.slug === userSlug || task.slug === activation.input.userSlug);
}


function receiptFields(value: unknown): Readonly<Record<string, unknown>> {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function recoveredRolloutReceiptMatches(recovery: OperationRecord | null, rollout: OperationRecord): boolean {
  if (recovery?.kind !== "restart-gateway" || recovery.status !== "succeeded") return false;
  const receipt = recovery.sourceRuntimeRecovery;
  const { gatewayId, targetRelease } = rollout.input;
  if (!receipt || receipt.gatewayId !== gatewayId || recovery.input.gatewayId !== gatewayId ||
      typeof receipt.podUid !== "string" || !receipt.podUid) return false;
  const release = receiptFields(receipt.release);
  return release.operationId === rollout.id && release.release === targetRelease && receiptFields(receipt.managementHealth).health === true;
}

async function hasCompletedDetachedReturn(tx: PlatformStateTransaction, user: PlatformUserRecord): Promise<boolean> {
  const { pendingNativeSchedulerRetirement, ...otherFences } = user.fences;
  if (user.home.homeDisk || user.home.homeArchive || unsettledUserFences(otherFences).length) return false;
  const retirement = readNativeSchedulerRetirement(pendingNativeSchedulerRetirement);
  if (!retirement || retirement.uid !== user.uid || retirement.slug !== user.slug || retirement.completedAt === undefined) return false;
  const returned = await tx.journal.operations.get(retirement.returnOperationId);
  return returned !== null && returned.completedAt !== null && returned.completedAt >= retirement.completedAt &&
    isCompletedNativeReturn(returned, retirement);
}

function recoveryCapturedAssignment(assignments: readonly unknown[], scope: NonNullable<ReturnType<typeof placementScope>>, epoch: number): boolean {
  return assignments.some(value => {
    const captured = receiptFields(value);
    return captured.uid === scope.uid && captured.slug === scope.userSlug && captured.assignmentEpoch === epoch &&
      receiptFields(captured.assignment).gatewayId === scope.fromGatewayId;
  });
}

async function pairedMoveCanYield(
  tx: PlatformStateTransaction, move: OperationRecord, fromGatewayId: string, toGatewayId: string, assignments: readonly unknown[],
): Promise<boolean> {
  const scope = untouchedSharedPlacementScope(move);
  if (!scope || scope.fromGatewayId !== fromGatewayId || scope.toGatewayId !== toGatewayId) return false;
  const { uid, userSlug } = scope;
  const [owner, tasks] = await Promise.all([
    readServingSource(tx, uid, userSlug, fromGatewayId, move.id), tx.migrationTasks.listByStatus(["running"]),
  ]);
  if (!owner || tasks.some(task => task.slug === userSlug)) return false;
  const epoch = owner.assignment.epoch;
  if (!recoveryCapturedAssignment(assignments, scope, epoch) || move.id !== continuousPlacementMigrationOperationId({
    uid, builderSlug: userSlug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: epoch,
  })) return false;
  return await hasNoActivePlacementFence(tx, owner.user) || await hasCompletedDetachedReturn(tx, owner.user);
}

function pendingSharedRolloutGateway(rollout: OperationRecord): string | null {
  const { gatewayId } = rollout.input;
  return rollout.kind === "rollout" && rollout.status === "pending" && rollout.origin === "operator" &&
    typeof gatewayId === "string" && gatewayId.startsWith("shared-") ? gatewayId : null;
}

export async function sharedDeparturesYieldingToRecoveredRollout(
  tx: PlatformStateTransaction, rollout: OperationRecord, pending: readonly OperationRecord[],
): Promise<Set<string>> {
  const yielding = new Set<string>();
  const gatewayId = pendingSharedRolloutGateway(rollout);
  if (!gatewayId) return yielding;
  const [recovery, root, scaler] = await Promise.all([
    tx.journal.operations.get(rollout.createdBy),
    tx.gateways.roots.get(gatewayId),
    tx.controllerState.sharedPoolScaler.get(),
  ]);
  if (!recoveredRolloutReceiptMatches(recovery, rollout) || !usableSharedRoot(root) ||
      root.desiredStatus !== "draining" || root.desiredRelease !== rollout.input.targetRelease) return yielding;

  const replacements = scaler?.replacements.filter(pair => pair.sourceGatewayId === gatewayId) ?? [];
  const assignments = receiptFields(recovery?.input.sourceRecovery).assignments;
  if (replacements.length !== 1 || !Array.isArray(assignments)) return yielding;
  for (const move of pending) {
    if (await pairedMoveCanYield(tx, move, gatewayId, replacements[0]!.targetGatewayId, assignments)) yielding.add(move.id);
  }
  return yielding;
}
