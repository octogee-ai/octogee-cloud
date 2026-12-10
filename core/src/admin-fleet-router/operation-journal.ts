import type { NextFunction, Request, Response, Router } from "express";
import {
  isOperationAuditRecord,
  isOperationAuditRow,
  isValidGatewayId,
  type GlmOperationRecord,
  type OperationAuditDocument,
  type OperationAuditStatus,
  type OperationStatus,
} from "@octogee/shared/types/glm";
import { isUserReturnOperationIdFor } from "@octogee/shared/types/isolated-operation-ids";
import { isSharedPoolSlotId } from "@octogee/shared/types/shared-gateway-pool";
import { respondToAdminFleetMutationError, type AdminFleetMutationRunner, type FleetRouterDeps } from "../admin-fleet-router.js";
import {
  DurableRebuildRollbackRefused,
  requestDurableRebuildRollback,
  retargetParkedSharedRebuild,
  retryRolledBackSharedRebuild,
  SharedRebuildRetargetRefused,
  SharedRebuildRetryRefused,
  SHARED_REBUILD_RETARGET_MUTATION,
  SHARED_ROLLBACK_RETRY_MUTATION,
} from "../durable-user-rebuild.js";
import { FleetMutationIdempotencyError } from "../normal-fleet-mutation.js";
import { placementOwnerRefusalBody } from "../placement-automation-owner.js";
import { withActorEmails } from "../admin-journal-actor.js";
import { withSourceRecoveryPending, type SourceRecoveryPendingReader } from "../fleet-state-sections.js";
import {
  assertResumableParkedOperation,
  ParkedOperationResumeRefused,
  parkedOperationViews,
  resumeParkedOperationInTransaction,
} from "../operation-stall-park.js";
import { migrationTransferTaskId, retargetedMigrationTransferId } from "../platform-state/migration-tasks.js";
import type { OperationRecord } from "../platform-state/operations.js";
import type { PlatformStateStore, Stored } from "../platform-state/store.js";
import {
  asStringOrNull,
  coerceNumberOrNull,
  OP_KIND_MIGRATE_USER,
  operationDocs,
  ROLLED_BACK_STATUS,
  type ActorRequest,
  type FirestoreDocLike,
} from "./shared.js";

const ERR_OPERATION_NOT_FOUND = "operation not found";
const ERR_OPERATOR_IDENTITY_REQUIRED = "Authenticated operator identity is required";

export const OPERATION_LOOKUP_MAX_IDS = 200;

function parseOperationLookupIds(raw: unknown): string[] | string {
  if (raw === undefined) return "ids is required: a comma-separated list of operation ids";
  if (typeof raw !== "string") return "ids must be given once, as a comma-separated list";
  const ids = raw.split(",");
  if (ids.some((id) => id === "")) return "ids must not be empty or contain an empty operation id";
  if (ids.length > OPERATION_LOOKUP_MAX_IDS) return `ids holds ${ids.length} operation ids, more than ${OPERATION_LOOKUP_MAX_IDS}`;
  if (new Set(ids).size !== ids.length) return "ids must not repeat an operation id";
  return ids;
}

function operationReadShape(
  record: { readonly id: string },
  sourceRecoveryPending: SourceRecoveryPendingReader | undefined,
): Record<string, unknown> {
  const [doc] = operationDocs([record]);
  const shaped = shapeOperationsHistoryRecord(doc.id, doc.data());
  const annotated = withSourceRecoveryPending(record as Stored<OperationRecord>, sourceRecoveryPending);
  return "sourceRecoveryPending" in annotated ? { ...shaped, sourceRecoveryPending: annotated.sourceRecoveryPending } : shaped;
}
async function readReturnKeysTransferTarget(
  { migrationTasks }: Pick<PlatformStateStore, "migrationTasks">,
  input: Record<string, unknown>,
  migrationId: string,
  expectedTarget?: string,
): Promise<string | undefined> {
  const taskId = migrationTransferTaskId({ migrationId, mode: "keys" });
  const task = await migrationTasks.get(taskId);
  if (!task) return undefined;
  if (task.kind !== "gateway-rsync-transfer" || task.migrationId !== migrationId ||
      task.slug !== input.userSlug || task.sourceGatewayId !== input.fromGatewayId ||
      task.mode !== "keys" || !isSharedPoolSlotId(task.targetGatewayId) ||
      (expectedTarget !== undefined && task.targetGatewayId !== expectedTarget)) {
    throw new Error(`return transfer task ${taskId} does not match its lease operation`);
  }
  return task.targetGatewayId;
}

export async function retryTransferTargetGatewayId(
  store: Pick<PlatformStateStore, "migrationTasks">,
  operation: Stored<OperationRecord>,
): Promise<string | undefined> {
  const { input, id } = operation;
  if (operation.kind !== "migrate-user" || operation.origin !== "automatic" ||
      operation.createdBy !== "glm-controller-placement-policy" ||
      !["failed", ROLLED_BACK_STATUS].includes(operation.status) || !operation.retryRequestedAt ||
      input.source !== "builder-activation-lease" || !isUserReturnOperationIdFor(id, input.fromGatewayId)) {
    return undefined;
  }
  const migrationId = `mig-${id}`;
  const currentTarget = input.toGatewayId;
  if (isSharedPoolSlotId(currentTarget) && operation.gatewayId === currentTarget) {
    const retargeted = retargetedMigrationTransferId(migrationId, currentTarget);
    const target = await readReturnKeysTransferTarget(store, input, retargeted, currentTarget);
    if (target !== undefined) return target;
  }
  return readReturnKeysTransferTarget(store, input, migrationId);
}

function shapeInvalidOperationAuditHistoryRecord(
  id: string,
  data: Record<string, unknown>,
): Record<string, unknown> {
  return {
    id,
    recordType: "audit",
    invalid: true,
    schemaVersion: typeof data.schemaVersion === "number" ? data.schemaVersion : null,
    status: "invalid",
    lifecycleStage: "invalid",
    createdAt: typeof data.createdAt === "number" && Number.isFinite(data.createdAt)
      ? data.createdAt
      : 0,
    completedAt: null,
    error: "Unsupported or malformed operation audit record",
  };
}

function shapeAuditHistoryPreCreatedAtFields(
  data: OperationAuditDocument,
): Record<string, unknown> {
  return {
    ...(data.aliasOutcomes ? { aliasOutcomes: data.aliasOutcomes } : {}),
    ...(data.releaseRollout ? { releaseRollout: data.releaseRollout } : {}),
    ...(data.testProvenance ? { testProvenance: data.testProvenance } : {}),
    ...(data.outcome ? { outcome: data.outcome } : {}),
    ...(data.partialOutcome ? { partialOutcome: data.partialOutcome } : {}),
  };
}

function shapeAuditHistoryActionFields(
  data: OperationAuditDocument,
): Record<string, unknown> {
  return {
    ...(data.actionClaimId ? { actionClaimId: data.actionClaimId } : {}),
    ...(data.actionStartedAt !== undefined ? { actionStartedAt: data.actionStartedAt } : {}),
    ...(data.actionRecoveryCount !== undefined
      ? { actionRecoveryCount: data.actionRecoveryCount }
      : {}),
  };
}

function shapeAuditHistoryErrorField(
  data: OperationAuditDocument,
): Record<string, unknown> {
  return {
    ...(typeof data.error === "string" ? { error: data.error } : {}),
  };
}

function shapeValidOperationAuditHistoryRecord(
  id: string,
  data: OperationAuditDocument,
): Record<string, unknown> {
  return {
    id,
    recordType: data.recordType,
    schemaVersion: data.schemaVersion,
    status: data.status,
    lifecycleStage: data.lifecycleStage,
    idempotencyKey: data.idempotencyKey,
    mutationFingerprint: data.mutationFingerprint,
    mutation: data.mutation,
    kind: data.mutation.kind,
    actor: data.actor,
    createdBy: data.actor,
    forced: data.forced,
    what: data.what,
    why: data.why,
    target: data.target,
    preActionStatus: data.preActionStatus,
    aliasPlan: data.aliasPlan,
    ...shapeAuditHistoryPreCreatedAtFields(data),
    createdAt: data.createdAt,
    ...shapeAuditHistoryActionFields(data),
    completedAt: data.completedAt,
    ...shapeAuditHistoryErrorField(data),
  };
}

function isUnresolvedMigrationFailure(data: Record<string, unknown>): boolean {
  return data.kind === OP_KIND_MIGRATE_USER && (data.status === "failed" || data.status === ROLLED_BACK_STATUS);
}

async function listUnresolvedOperationDocs(
  store: PlatformStateStore,
  limit: number,
): Promise<FirestoreDocLike[]> {
  const [inFlight, assignments] = await Promise.all([
    store.journal.operations.listByStatus(["pending", "running"]),
    store.gateways.assignments.listAll(),
  ]);
  const inFlightIds = new Set(inFlight.map((operation) => operation.id));
  const pointed = new Set<string>();
  for (const assignment of assignments) {
    const operationId = asStringOrNull(assignment.updatedByOperationId);
    if (operationId && !inFlightIds.has(operationId)) pointed.add(operationId);
  }
  const pointedOperations = await store.journal.operations.getMany([...pointed]);
  const pointedFailures = [...pointedOperations.values()].filter((operation) =>
    isUnresolvedMigrationFailure({ ...operation }));
  const createdAt = (operation: OperationRecord): number => coerceNumberOrNull(operation.createdAt) ?? 0;
  const newestFirst = (operations: OperationRecord[]): OperationRecord[] =>
    operations.sort((a, b) => createdAt(b) - createdAt(a));
  const inFlightCapped = newestFirst([...inFlight]).slice(0, limit);
  return operationDocs(newestFirst([...pointedFailures, ...inFlightCapped]));
}

const JOURNAL_STATUS_FILTERS = [
  "pending",
  "running",
  "succeeded",
  "failed",
  ROLLED_BACK_STATUS,
  "recorded",
  "in-progress",
  "completed",
] as const satisfies readonly (OperationStatus | OperationAuditStatus)[];

type JournalStatusFilter = (typeof JOURNAL_STATUS_FILTERS)[number];

const JOURNAL_SCAN_PAGE_SIZE = 100;

function isJournalStatusFilter(value: unknown): value is JournalStatusFilter {
  return (JOURNAL_STATUS_FILTERS as readonly unknown[]).includes(value);
}

async function listJournalDocsWithStatus(
  store: PlatformStateStore,
  status: JournalStatusFilter,
  limit: number,
): Promise<FirestoreDocLike[]> {
  const matching: GlmOperationRecord[] = [];
  let after: string | null = null;
  do {
    const page = await store.journal.listRecent(
      after === null ? { limit: JOURNAL_SCAN_PAGE_SIZE } : { limit: JOURNAL_SCAN_PAGE_SIZE, after },
    );
    for (const record of page.items) {
      if (record.status !== status) continue;
      matching.push(record);
      if (matching.length === limit) return operationDocs(matching);
    }
    after = page.next;
  } while (after !== null);
  return operationDocs(matching);
}

async function listOperationDocsForStatus(
  store: PlatformStateStore,
  status: "unresolved" | JournalStatusFilter | undefined,
  limit: number,
): Promise<FirestoreDocLike[]> {
  if (status === undefined) return operationDocs((await store.journal.listRecent({ limit })).items);
  if (status === "unresolved") return listUnresolvedOperationDocs(store, limit);
  return listJournalDocsWithStatus(store, status, limit);
}

export function shapeOperationsHistoryRecord(
  id: string,
  data: Record<string, unknown>,
): Record<string, unknown> {
  if (isOperationAuditRow(data) && !isOperationAuditRecord(data)) {
    return shapeInvalidOperationAuditHistoryRecord(id, data);
  }
  if (isOperationAuditRecord(data)) {
    return shapeValidOperationAuditHistoryRecord(id, data);
  }
  return { id, ...data };
}

const DURABLE_REBUILD_ROLLBACK_PATH = "/operations/:id/rollback-durable-rebuild";
const DURABLE_REBUILD_ROLLBACK_MUTATION = "rollback-durable-rebuild";

function rollbackOperationId(value: unknown): value is string {
  return typeof value === "string" && /^rebuild-[a-f0-9]{64}$/u.test(value);
}

function rollbackNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

function rollbackOwnerUid(value: unknown): value is string {
  return typeof value === "string" && /^[^/]{1,128}$/u.test(value);
}

function rollbackApproval(input: unknown, id: string) {
  if (typeof input !== "object" || input === null || Array.isArray(input) || Object.keys(input).length !== 7) return null;
  const { operationId, parkedAt, uid, sourceGatewayId, targetGatewayId, sourceAssignmentEpoch, targetAssignmentEpoch } =
    input as Record<string, unknown>;
  if (operationId !== id || !rollbackOwnerUid(uid) ||
      !isValidGatewayId(sourceGatewayId) || !isValidGatewayId(targetGatewayId) || sourceGatewayId === targetGatewayId ||
      !rollbackNumber(sourceAssignmentEpoch) || !rollbackNumber(targetAssignmentEpoch) || !rollbackNumber(parkedAt)) return null;
  return { operationId, parkedAt, uid, sourceGatewayId, targetGatewayId, sourceAssignmentEpoch, targetAssignmentEpoch };
}

function addDurableRebuildRollbackRoutes(router: Router, store: PlatformStateStore, mutate: AdminFleetMutationRunner): void {
  function respondToRollbackError(error: unknown, req: Request, res: Response, next: NextFunction) {
    if (error instanceof DurableRebuildRollbackRefused) {
      res.status(409).json({ error: error.message });
      return;
    }
    respondToAdminFleetMutationError(error, req, res, next);
  }
  router.get(DURABLE_REBUILD_ROLLBACK_PATH, async (req, res, next) => {
    const operationId = req.params.id;
    res.set("Cache-Control", "no-store");
    if (!(req as ActorRequest).uid) { res.status(403).json({ error: ERR_OPERATOR_IDENTITY_REQUIRED }); return; }
    if (!rollbackOperationId(operationId)) { res.status(400).json({ error: "An exact durable rebuild operation ID is required" }); return; }
    try {
      const plan = await store.transaction({ label: "preview-durable-rebuild-rollback", readOnly: true }, tx =>
        requestDurableRebuildRollback(tx, { operationId, now: Date.now() }));
      res.json(plan);
    } catch (error) {
      respondToRollbackError(error, req, res, next);
    }
  });
  router.post(DURABLE_REBUILD_ROLLBACK_PATH, async (req, res, next) => {
    const operationId = req.params.id;
    const actor = (req as ActorRequest).uid;
    const reason = typeof req.body?.reason === "string" ? req.body.reason.trim() : "";
    res.set("Cache-Control", "no-store");
    if (!actor) { res.status(403).json({ error: ERR_OPERATOR_IDENTITY_REQUIRED }); return; }
    const plan = rollbackOperationId(operationId) ? rollbackApproval(req.body?.plan, operationId) : null;
    if (!plan || !reason || reason.length > 500 || Object.keys(req.body).length !== 2) {
      res.status(400).json({ error: "An exact rollback plan and reason are required" }); return;
    }
    const { operationId: approvedOperationId, ...approved } = plan;
    try {
      const result = await mutate({
        req, what: "roll back a parked durable rebuild", why: reason, target: plan,
        preActionStatus: { parkedAt: plan.parkedAt },
        mutation: { kind: DURABLE_REBUILD_ROLLBACK_MUTATION, ...plan },
        idempotencyScope: `${DURABLE_REBUILD_ROLLBACK_MUTATION}:${approvedOperationId}:${plan.parkedAt}`,
        action: claim => store.transaction({ label: "request-durable-rebuild-rollback" }, tx =>
          requestDurableRebuildRollback(tx, { operationId: approvedOperationId, now: Date.now(),
            approval: { ...approved, actor, reason, auditId: claim.auditId } })),
      });
      res.status(202).json(result);
    } catch (error) {
      respondToRollbackError(error, req, res, next);
    }
  });
}

function parseRetargetSharedRebuildBody(body: unknown): { toGatewayId: string; reason: string } | null {
  if (typeof body !== "object" || body === null || Array.isArray(body)) return null;
  const keys = Object.keys(body);
  if (keys.length !== 2 || !Object.hasOwn(body, "toGatewayId") || !Object.hasOwn(body, "reason")) return null;
  const { toGatewayId, reason: rawReason } = body as Record<string, unknown>;
  if (!isValidGatewayId(toGatewayId) || !toGatewayId.startsWith("shared-") || typeof rawReason !== "string") return null;
  const reason = rawReason.trim();
  if (!reason || reason.length > 500) return null;
  return { toGatewayId, reason };
}

function addSharedRebuildRetargetRoute(router: Router, deps: FleetRouterDeps, mutate: AdminFleetMutationRunner): void {
  const { store } = deps;
  router.post("/operations/:id/retarget-shared-rebuild", async (req, res, next) => {
    const operationId = req.params.id as string;
    const actor = (req as ActorRequest).uid;
    res.set("Cache-Control", "no-store");
    if (!actor) { res.status(403).json({ error: ERR_OPERATOR_IDENTITY_REQUIRED }); return; }
    const parsed = parseRetargetSharedRebuildBody(req.body);
    if (!parsed) {
      res.status(400).json({ error: "A valid shared-* toGatewayId and reason (1-500 chars) are required with no extra fields" });
      return;
    }
    const { toGatewayId, reason } = parsed;
    try {
      const plan = await store.transaction({ label: "preview-shared-rebuild-retarget", readOnly: true }, tx =>
        retargetParkedSharedRebuild(tx, { operationId, toGatewayId, now: Date.now() }));
      const isApplyRequest = req.query.dryRun === undefined || req.query.dryRun === "false";
      if (isApplyRequest && plan.uncommittedFreshStoreCleanup && !deps.cleanupUncommittedSharedRebuildStores) {
        res.status(503).json({
          error: "Shared rebuild retarget with uncommitted fresh runtime stores requires agent-store admin cleanup",
        });
        return;
      }
      const result = await mutate({
        req,
        what: "retarget a parked automatic Shared rebuild",
        why: reason,
        target: {
          operationId: plan.operationId,
          uid: plan.uid,
          fromGatewayId: plan.fromGatewayId,
          oldTargetGatewayId: plan.oldTargetGatewayId,
          toGatewayId: plan.toGatewayId,
          ...(plan.uncommittedFreshStoreCleanup
            ? { uncommittedFreshStoreCleanup: plan.uncommittedFreshStoreCleanup }
            : {}),
        },
        preActionStatus: {
          parkedAt: plan.parkedAt,
          toGatewayId: plan.oldTargetGatewayId,
          targetRelease: plan.oldTargetRelease,
        },
        mutation: { kind: SHARED_REBUILD_RETARGET_MUTATION, ...plan },
        idempotencyScope: `${SHARED_REBUILD_RETARGET_MUTATION}:${operationId}:${plan.parkedAt}:${toGatewayId}`,
        action: async claim => {
          let freshStoreCleanup: Awaited<ReturnType<NonNullable<FleetRouterDeps["cleanupUncommittedSharedRebuildStores"]>>> | undefined;
          if (plan.uncommittedFreshStoreCleanup) {
            if (!deps.cleanupUncommittedSharedRebuildStores) {
              throw new SharedRebuildRetargetRefused(
                "Shared rebuild retarget with uncommitted fresh runtime stores requires agent-store admin cleanup",
                503,
              );
            }
            const expectedCleanup = plan.uncommittedFreshStoreCleanup;
            freshStoreCleanup = await deps.cleanupUncommittedSharedRebuildStores({
              uid: plan.uid,
              slug: plan.slug,
              oldTargetGatewayId: plan.oldTargetGatewayId,
              agentStoreShardId: expectedCleanup.agentStoreShardId,
              sourceSchemas: expectedCleanup.sourceSchemas,
              ...(expectedCleanup.boundAt !== undefined ? { requireSourceSchemasPresent: true } : {}),
              assertCurrent: async () => {
                const current = await store.transaction({ label: "verify-shared-rebuild-retarget-custody", readOnly: true }, tx =>
                  retargetParkedSharedRebuild(tx, { operationId, toGatewayId, now: Date.now() }));
                if (
                  current.parkedAt !== plan.parkedAt ||
                  current.oldTargetGatewayId !== plan.oldTargetGatewayId ||
                  current.uncommittedFreshStoreCleanup?.oldTargetPodUid !== expectedCleanup.oldTargetPodUid ||
                  current.uncommittedFreshStoreCleanup?.reservedAt !== expectedCleanup.reservedAt ||
                  current.uncommittedFreshStoreCleanup?.boundAt !== expectedCleanup.boundAt ||
                  JSON.stringify(current.uncommittedFreshStoreCleanup?.boundTargetSchemas ?? null) !==
                    JSON.stringify(expectedCleanup.boundTargetSchemas ?? null)
                ) {
                  throw new SharedRebuildRetargetRefused("Shared rebuild state changed during uncommitted fresh store cleanup");
                }
              },
            });
          }
          return store.transaction({ label: "admin-retarget-shared-rebuild" }, tx =>
            retargetParkedSharedRebuild(tx, {
              operationId,
              toGatewayId,
              now: Date.now(),
              approval: {
                actor,
                reason,
                auditId: claim.auditId,
                expectedParkedAt: plan.parkedAt,
                ...(freshStoreCleanup ? { uncommittedFreshStoreCleanup: freshStoreCleanup } : {}),
              },
            }));
        },
      });
      res.status(202).json(result);
    } catch (error) {
      if (error instanceof SharedRebuildRetargetRefused) {
        res.status(error.status).json({ error: error.message });
        return;
      }
      respondToAdminFleetMutationError(error, req, res, next);
    }
  });
}

export function addAdminParkedOperationRoutes(
  router: Router,
  deps: FleetRouterDeps,
  runAdminFleetMutation: AdminFleetMutationRunner,
): void {
  const { store } = deps;
  addDurableRebuildRollbackRoutes(router, store, runAdminFleetMutation);
  addSharedRebuildRetargetRoute(router, deps, runAdminFleetMutation);

  router.get("/operations/parked", async (_req, res, next) => {
    try {
      const active = await store.journal.operations.listByStatus(["pending", "running"]);
      const now = Date.now();
      res.json({ operations: parkedOperationViews(active, now), generatedAt: new Date(now).toISOString() });
    } catch (error) {
      next(error);
    }
  });

  router.post("/operations/:id/retry-shared-rebuild", async (req, res, next) => {
    const operationId = req.params.id as string;
    const reason = typeof req.body?.reason === "string" ? req.body.reason.trim() : "";
    if (!reason) { res.status(400).json({ error: "a reason is required to retry a Shared rebuild" }); return; }
    if (!(req as ActorRequest).uid) { res.status(403).json({ error: ERR_OPERATOR_IDENTITY_REQUIRED }); return; }
    const witness = () => store.transaction({ label: "preview-shared-rebuild-retry", readOnly: true }, tx =>
      retryRolledBackSharedRebuild(tx, { operationId, now: Date.now() }));
    try {
      if (!await store.journal.operations.get(operationId)) { res.status(404).json({ error: ERR_OPERATION_NOT_FOUND }); return; }
      const plan = await witness();
      const result = await runAdminFleetMutation({
        req, what: "retry a rolled back automatic Shared rebuild", why: reason,
        target: plan, preActionStatus: { sourceRollback: "complete" },
        mutation: { kind: SHARED_ROLLBACK_RETRY_MUTATION, ...plan },
        idempotencyScope: `${SHARED_ROLLBACK_RETRY_MUTATION}:${operationId}`,
        action: claim => store.transaction({ label: "admin-shared-rebuild-retry" }, tx =>
          retryRolledBackSharedRebuild(tx, { operationId, auditId: claim.auditId, now: Date.now() })),
      });
      res.status(202).json(result);
    } catch (error) {
      const refused = placementOwnerRefusalBody(error);
      if (refused || error instanceof SharedRebuildRetryRefused) {
        res.status(409).json(refused ?? { error: error instanceof Error ? error.message : "Shared rebuild retry refused" }); return;
      }
      if (error instanceof FleetMutationIdempotencyError && error.status === "completed") {
        try { res.status(202).json(await witness()); } catch (replayError) { next(replayError); }
        return;
      }
      respondToAdminFleetMutationError(error, req, res, next);
    }
  });

  router.post("/operations/:id/resume-parked", async (req, res, next) => {
    try {
      const operationId = req.params.id as string;
      const reason = typeof req.body?.reason === "string" ? req.body.reason.trim() : "";
      if (reason.length === 0) { res.status(400).json({ error: "a reason is required to resume a parked operation" }); return; }
      const actor = (req as ActorRequest).uid;
      if (!actor) { res.status(403).json({ error: ERR_OPERATOR_IDENTITY_REQUIRED }); return; }
      const park = assertResumableParkedOperation(await store.journal.operations.get(operationId), operationId);
      const resumed = await runAdminFleetMutation({
        req, what: "resume a parked operation", why: reason,
        target: { operationId }, preActionStatus: { park },
        mutation: { kind: "resume-parked-operation", operationId, parkedAt: park.parkedAt },
        idempotencyScope: `resume-parked-operation:${operationId}:${park.parkedAt}`,
        action: (claim) => store.transaction({ label: "admin-resume-parked-operation" }, (tx) =>
          resumeParkedOperationInTransaction(tx, {
            operationId, parkedAt: park.parkedAt, actor, reason, auditId: claim.auditId, now: Date.now(),
          })),
      });
      res.status(202).json({ operationId, park: resumed });
    } catch (error) {
      if (error instanceof ParkedOperationResumeRefused) {
        res.status(/does not exist/.test(error.message) ? 404 : 409).json({ error: error.message }); return;
      }
      next(error);
    }
  });
}

export function addAdminOperationReadRoutes(
  router: Router,
  deps: FleetRouterDeps,
): void {
  const { accounts, store } = deps;

router.get(
    "/operations",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const limit = Math.min(
          100,
          Math.max(1, parseInt((req.query.limit as string) ?? "25", 10)),
        );
        const status = req.query.status;
        if (status !== undefined && status !== "unresolved" && !isJournalStatusFilter(status)) {
          res.status(400).json({
            error: `status must be omitted, "unresolved", or one of: ${JOURNAL_STATUS_FILTERS.join(", ")}`,
            got: status,
          });
          return;
        }
        const docs = await listOperationDocsForStatus(store, status, limit);
        const operations = await withActorEmails(accounts, docs.map((doc) =>
          shapeOperationsHistoryRecord(doc.id, doc.data()),
        ));
        res.json({ operations, generatedAt: new Date().toISOString() });
      } catch (e) {
        next(e);
      }
    },
  );

  router.get(
    "/operations/lookup",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const ids = parseOperationLookupIds(req.query.ids);
        if (typeof ids === "string") {
          res.status(400).json({ error: ids });
          return;
        }
        const { present, missing } = await store.transaction({ label: "admin-operation-lookup", readOnly: true }, async tx => {
          const found = await tx.journal.operations.getMany(ids);
          const present = await Promise.all(ids.flatMap((id) => {
            const record = found.get(id);
            if (record === undefined) return [];
            return [retryTransferTargetGatewayId(tx, record).then(targetGatewayId => {
              const shaped = operationReadShape(record, deps.placement?.schedulerHandoffAwaitingRelease);
              return targetGatewayId ? { ...shaped, retryTransferTargetGatewayId: targetGatewayId } : shaped;
            })];
          }));
          return { present, missing: ids.filter(id => !found.has(id)) };
        });
        const operations = await withActorEmails(accounts, present);
        res.json({ operations, missing, generatedAt: new Date().toISOString() });
      } catch (e) {
        next(e);
      }
    },
  );

  router.get(
    "/operations/:id",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const id = req.params.id as string;
        const record = await store.journal.getRecord(id);
        if (!record) {
          res.status(404).json({ error: ERR_OPERATION_NOT_FOUND, operationId: id });
          return;
        }
        const [operation] = await withActorEmails(accounts, [operationReadShape(record, deps.placement?.schedulerHandoffAwaitingRelease)]);
        res.json({ operation });
      } catch (e) {
        next(e);
      }
    },
  );
}
