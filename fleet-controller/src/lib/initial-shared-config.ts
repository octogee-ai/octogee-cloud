import { isCompensatedSharedRebuildRetryParent } from "@octogee/core/durable-user-rebuild";
import type { GatewayAssignment, OperationRecord, PlatformStateStore, PlatformUserRecord } from "@octogee/core/platform-state";

interface HistoricMove {
  id?: string;
  kind: string;
  status: string;
  input: { fromGatewayId?: unknown; toGatewayId?: unknown };
  cutoverCommittedAt?: number;
  sourceRuntimeRecovery?: Readonly<Record<string, unknown>>;
  restoreAttempt?: unknown;
}

const SHARED_SLOT = /^shared-[a-f0-9]{12}$/u;

function sharedSlot(value: unknown): value is string {
  return typeof value === "string" && SHARED_SLOT.test(value);
}

function hasHistoricalConfigEvidence(move: HistoricMove, verifiedRetryParent?: string): boolean {
  if (move.restoreAttempt !== undefined) return true;
  const recovery = move.sourceRuntimeRecovery;
  if (recovery === undefined) return false;
  return !(verifiedRetryParent !== undefined && move.id === verifiedRetryParent && move.kind === "migrate-user" &&
    move.status === "failed" && move.cutoverCommittedAt === undefined && recovery.sharedSourceRollback === "complete" &&
    Object.keys(recovery).length === 1);
}

function isSharedCutover(move: HistoricMove, source: unknown, since: number): boolean {
  const { fromGatewayId, toGatewayId } = move.input;
  return [move.kind === "migrate-user", move.status === "succeeded", Number.isSafeInteger(move.cutoverCommittedAt),
    move.cutoverCommittedAt! > since, sharedSlot(fromGatewayId), sharedSlot(toGatewayId),
    fromGatewayId !== toGatewayId, fromGatewayId === source].every(Boolean);
}

export function completeSharedConfigHistory(
  moves: readonly HistoricMove[], source: string, epoch: number, verifiedRetryParent?: string,
): boolean {
  if (!sharedSlot(source) || !Number.isSafeInteger(epoch) || epoch < 0 ||
      moves.some(move => hasHistoricalConfigEvidence(move, verifiedRetryParent))) return false;
  const committed = moves.filter(move => move.cutoverCommittedAt !== undefined)
    .sort((left, right) => left.cutoverCommittedAt! - right.cutoverCommittedAt!);
  if (committed.length !== epoch) return false;
  let previousAt = 0;
  let current: unknown = committed[0]?.input.fromGatewayId ?? source;
  for (const move of committed) {
    if (!isSharedCutover(move, current, previousAt)) return false;
    current = move.input.toGatewayId;
    previousAt = move.cutoverCommittedAt!;
  }
  return current === source;
}

function initialProvisioning(user: PlatformUserRecord | null, slug: string, gatewayId: string) {
  if (!user || ![user.slug === slug, user.admitted, user.gateway?.gatewayId === gatewayId,
    user.openclaw.status === "complete", user.openclaw.managedBy !== "operator",
    (user.accountLifecycle?.status ?? "active") === "active"].every(Boolean)) return null;
  const { startedAt, gitCreatedAt } = user.provisioning;
  if (!user.createdAt || !startedAt || !gitCreatedAt || ![
    user.createdAt <= startedAt, startedAt <= gitCreatedAt, Object.keys(user.home).length === 0, !user.activationLease?.targetGatewayId,
    (user.activationLease?.status ?? "parked") === "parked",
  ].every(Boolean)) return null;
  return { startedAt, gitCreatedAt };
}

interface SharedConfigSource {
  uid: string;
  slug: string;
  gatewayId: string;
  sourcePodUid: string;
  operationId: string;
  claimStartedAt: number;
}

function matchesClaim(op: OperationRecord, input: SharedConfigSource): boolean {
  return [op.kind === "migrate-user", op.origin === "automatic", op.status === "running", op.startedAt === input.claimStartedAt,
    op.cancellationRequestedAt === undefined, op.restoreAttempt === undefined, op.sourceRuntimeRecovery === undefined, op.cutoverCommittedAt === undefined,
    op.input.durableRebuild === true, op.input.uid === input.uid, op.input.userSlug === input.slug,
    op.input.fromGatewayId === input.gatewayId, op.input.sourcePodUid === input.sourcePodUid].every(Boolean);
}

function ownsQuiescedSource(user: PlatformUserRecord, assignment: GatewayAssignment, op: OperationRecord, input: SharedConfigSource): boolean {
  return [assignment.slug === input.slug, assignment.gatewayId === input.gatewayId, assignment.state === "quiescing",
    assignment.updatedByOperationId === input.operationId, assignment.epoch === op.input.expectedSourceEpoch,
    user.fences.migration?.operationId === input.operationId,
    Object.keys(user.fences).every(name => name === "migration")].every(Boolean);
}

export async function readInitialSharedConfigSource(store: PlatformStateStore, input: SharedConfigSource) {
  return store.transaction({ label: "initial-shared-config.source", readOnly: true }, async (tx) => {
    const { uid, slug, gatewayId, operationId } = input;
    const [op, user, assignments, root, moves] = await Promise.all([
      tx.journal.operations.get(operationId), tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      tx.gateways.roots.get(gatewayId), tx.journal.operations.listForUid(uid, { kind: "migrate-user" }),
    ]);
    const [source] = assignments;
    if (!op || !user || !source || assignments.length !== 1 || root?.gatewayClass !== "shared" ||
        !matchesClaim(op, input) || !ownsQuiescedSource(user, source, op, input)) return null;
    const priorId = op.input.sharedRebuildRetryOf;
    const candidateParent = typeof priorId === "string" ? moves.find(move => move.id === priorId) : undefined;
    if (priorId !== undefined && (!candidateParent || !await isCompensatedSharedRebuildRetryParent(tx, op, candidateParent))) return null;
    return completeSharedConfigHistory(moves.filter(move => move.id !== operationId), gatewayId, source.epoch, candidateParent?.id)
      ? initialProvisioning(user, slug, gatewayId) : null;
  });
}
