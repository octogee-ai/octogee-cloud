import { buildOperationAuditIntent } from "@octogee/core/operation-audit";
import { CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, type SharedReplacementSupersession } from "@octogee/core/placement-migrations";
import type { OperationRecord, PlatformStateTransaction, Stored } from "@octogee/core/platform-state";
import { untouchedSharedPlacementScope, verifiedSharedPlacementSource } from "./owner-activation-queue.js";

export async function closeSupersededSharedPlacement(tx: PlatformStateTransaction, move: Stored<OperationRecord>, now: number): Promise<boolean> {
  const scope = untouchedSharedPlacementScope(move);
  if (!scope) return false;
  const { uid, userSlug: builderSlug, fromGatewayId, toGatewayId } = scope;
  const state = await tx.controllerState.sharedPoolScaler.get();
  const pairs = state?.replacements.filter(pair => pair.sourceGatewayId === fromGatewayId);
  if (pairs?.length !== 1) return false;
  const pair = pairs[0]!;
  if (pair.targetGatewayId === toGatewayId || pair.targetGatewayId === fromGatewayId ||
      !pair.targetGatewayId.startsWith("shared-") || !Number.isSafeInteger(pair.updatedAt) ||
      pair.updatedAt <= move.createdAt || pair.updatedAt > now) return false;
  const [source, replacement, assignment] = await Promise.all([
    verifiedSharedPlacementSource(tx, move, scope), tx.gateways.roots.get(pair.targetGatewayId),
    tx.gateways.assignments.get(fromGatewayId, uid),
  ]);
  if (source?.desiredStatus !== "draining" || replacement?.gatewayClass !== "shared" || replacement.desiredStatus !== "running" ||
      replacement.runtimeRestartFence || replacement.retirementClaim || !replacement.liveRelease ||
      replacement.liveRelease !== replacement.desiredRelease || !assignment ||
      assignment.updatedByOperationId === move.id || !Number.isSafeInteger(assignment.epoch) || assignment.epoch < 0) return false;
  const priorId = continuousPlacementMigrationOperationId({ uid, builderSlug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: assignment.epoch });
  if (priorId !== move.id) return false;
  const audit = buildOperationAuditIntent({
    actor: PLACEMENT_MIGRATION_ACTOR, forced: false, what: "Close superseded Shared placement",
    why: "A newer ready replacement superseded an intent without runtime effects",
    target: { uid, gatewayId: fromGatewayId, obsoleteTargetGatewayId: toGatewayId },
    preActionStatus: { source: CONTINUOUS_PLACEMENT_SOURCE, attempts: move.attempts ?? 0,
      attemptHistory: move.attemptHistory ?? [], stallPark: move.stallPark ?? null, firstStartedAt: move.firstStartedAt ?? null },
    mutation: { kind: "shared-pool-replacement", operationId: move.id, sourceAssignmentEpoch: assignment.epoch,
      replacementTargetGatewayId: pair.targetGatewayId, replacementUpdatedAt: pair.updatedAt },
    idempotencyKey: `shared-pool-replacement:${move.id}:${pair.updatedAt}`, now: () => now,
  });
  const marker: SharedReplacementSupersession = {
    kind: "shared-pool-replacement", sourceAssignmentEpoch: assignment.epoch, targetGatewayId: pair.targetGatewayId,
    replacementUpdatedAt: pair.updatedAt, at: now, auditId: audit.id,
  };
  await tx.journal.audits.create({ ...audit.document, id: audit.id, status: "completed", lifecycleStage: "action-completed",
    actionClaimId: audit.id, actionStartedAt: now, actionRecoveryCount: 0, completedAt: now, outcome: "completed" });
  await tx.journal.operations.patch(move.id, {
    status: "failed", completedAt: now, error: "Shared replacement target changed before migration acquired runtime authority",
    supersededBy: { ...marker },
    waitingOn: {clear:true}, nextAttemptAt: {clear:true}, queuedAt: {clear:true},
  }, {status:["pending"], startedAt:null, revision: move.revision});
  return true;
}
