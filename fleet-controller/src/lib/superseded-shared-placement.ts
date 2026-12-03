import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { buildOperationAuditIntent } from "@octogee/core/operation-audit";
import { PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, sharedPlacementReplacementReady, sharedReplacementPriorAttempt, type SharedReplacementSupersession } from "@octogee/core/placement-migrations";
import type { SharedPoolReplacement } from "@octogee/shared/types/shared-gateway-pool";
import type { OperationRecord, PlatformStateTransaction, Stored } from "@octogee/core/platform-state";
import { OPERATION_JOURNAL_RETENTION_MS } from "../operation-retry.js";
import { untouchedSharedPlacementScope, verifiedSharedPlacementSource } from "./owner-activation-queue.js";

function findSupersedingPair(replacements: readonly SharedPoolReplacement[] | undefined, source: string, target: string,
  started: number, now: number): SharedPoolReplacement | null {
  const pairs = replacements?.filter(pair => pair.sourceGatewayId === source);
  const pair = pairs?.[0];
  if (pairs?.length !== 1 || !pair || pair.targetGatewayId === target || pair.targetGatewayId === source ||
      !pair.targetGatewayId.startsWith("shared-") || !Number.isSafeInteger(pair.updatedAt) ||
      pair.updatedAt <= started || pair.updatedAt > now) return null;
  return pair;
}

async function verifySupersedableSharedDrainAuthority(tx: PlatformStateTransaction, move: Stored<OperationRecord>,
  scope: NonNullable<ReturnType<typeof untouchedSharedPlacementScope>>) {
  const { uid, userSlug: builderSlug, fromGatewayId, toGatewayId } = scope;
  const [serving, otherMigrations] = await Promise.all([
    verifiedSharedPlacementSource(tx, move, scope),
    tx.journal.operations.listForUid(uid, { kind: "migrate-user", statuses: ["running"] }),
  ]);
  if (otherMigrations.length || !serving || !accountAllowsInteractiveAccess({ accountLifecycle: serving.user.accountLifecycle })) return null;
  const { assignment } = serving;
  if (!Number.isSafeInteger(assignment.epoch) || assignment.epoch < 0) return null;
  const priorId = continuousPlacementMigrationOperationId({ uid, builderSlug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: assignment.epoch });
  return priorId === move.id ? serving : null;
}

export async function proveSupersedableSharedDrainMove(tx: PlatformStateTransaction, move: Stored<OperationRecord>): Promise<boolean> {
  const scope = untouchedSharedPlacementScope(move);
  return scope !== null && (await verifySupersedableSharedDrainAuthority(tx, move, scope)) !== null;
}

export async function reconcileSupersededSharedPlacement(tx: PlatformStateTransaction, move: Stored<OperationRecord>,
  now: number): Promise<"unaffected" | "waiting" | "closed"> {
  const scope = untouchedSharedPlacementScope(move);
  if (!scope) return "unaffected";
  const { uid, fromGatewayId, toGatewayId } = scope;
  const state = await tx.controllerState.sharedPoolScaler.get();
  const pair = findSupersedingPair(state?.replacements, fromGatewayId, toGatewayId, move.createdAt, now);
  if (!pair) return "unaffected";
  const [serving, replacement, runtime] = await Promise.all([
    verifySupersedableSharedDrainAuthority(tx, move, scope), tx.gateways.roots.get(pair.targetGatewayId),
    tx.fleetRegistry.get(pair.targetGatewayId),
  ]);
  if (!serving) return "unaffected";
  const { assignment } = serving;
  if (serving.source.desiredStatus !== "draining" || !sharedPlacementReplacementReady(replacement, runtime, now)) return "waiting";
  const audit = buildOperationAuditIntent({
    actor: PLACEMENT_MIGRATION_ACTOR, forced: false, what: "Close superseded Shared placement",
    why: "A newer ready replacement superseded an intent without runtime effects",
    target: { uid, gatewayId: fromGatewayId, obsoleteTargetGatewayId: toGatewayId },
    preActionStatus: sharedReplacementPriorAttempt(move),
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
    status: "failed", completedAt: now, expireAt: now + OPERATION_JOURNAL_RETENTION_MS, error: "Shared replacement target changed before migration acquired runtime authority",
    supersededBy: { ...marker },
    waitingOn: {clear:true}, nextAttemptAt: {clear:true}, queuedAt: {clear:true},
  }, {status:["pending"], startedAt:null, revision: move.revision});
  return "closed";
}
