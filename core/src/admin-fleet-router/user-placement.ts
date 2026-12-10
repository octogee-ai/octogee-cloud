import type { NextFunction, Request, Response, Router } from "express";
import type { AdminFleetMutationRunner, FleetRouterDeps } from "../admin-fleet-router.js";
import { resolveImmutableGatewayRelease } from "../artifact-registry.js";
import type { GatewayArtifact } from "../gateway-live-release.js";
import { isolatedRuntimeMutationFenced } from "../gateway-retirement-claim.js";
import type { OperationAuditActionClaim } from "../operation-audit.js";
import {
  giveOperatorIsolatedGateway,
  operatorAllocationId,
  ownIsolatedGatewayTargetRefusal,
  planOperatorIsolatedGateway,
} from "../operator-isolated-gateway.js";
import {
  commitInitialPlacement,
  commitOperatorPlacement,
  planOperatorPlacement,
  SHARED_GATEWAY_MIRROR,
  type OperatorPlacementRefusal,
} from "../operator-placement.js";
import type { OperationRecord } from "../platform-state/operations.js";
import type { PlatformStateTransaction } from "../platform-state/store.js";
import type { PlatformUserRecord } from "../platform-state/users.js";
import { assertSameAgentStoreCell, isCrossCellMigrationError } from "@octogee/shared/types/agent-store-cells";
import {
  ADMIN_FLEET_REQUEST_REASON,
  createOperation,
  ERR_GATEWAY_NOT_FOUND,
  ERR_USER_NOT_FOUND,
  inFlightOperationsForUid,
  OP_KIND_MIGRATE_USER,
  readGatewayRegistrationReadiness,
  type ActorRequest,
} from "./shared.js";

export const ERR_TARGET_GATEWAY_NOT_READY = "target gateway not ready";

export function isInFlightUserMigration(operation: OperationRecord): boolean {
  return operation.kind === OP_KIND_MIGRATE_USER &&
    (operation.status === "pending" || operation.status === "running");
}

function sendOperatorPlacementRefusal(res: Response, refusal: OperatorPlacementRefusal, uid: string, gatewayId: string): void {
  if (refusal.reason === "user-not-found") {
    res.status(404).json({ error: ERR_USER_NOT_FOUND, uid });
    return;
  }
  if (refusal.reason === "gateway-not-found") {
    res.status(404).json({ error: ERR_GATEWAY_NOT_FOUND, gatewayId });
    return;
  }
  res.status(refusal.reason === "gateway-not-shared" ? 400 : 409).json({ error: refusal.message, reason: refusal.reason, uid, gatewayId });
}

async function servingSharedReleaseBlocker(
  transaction: PlatformStateTransaction,
  input: { uid: string; gatewayId: string | null; expectedGatewayId: string; operations: readonly { id: string; status: string }[] },
): Promise<string | null> {
  if (input.gatewayId !== input.expectedGatewayId) return `user is on ${input.gatewayId ?? "no gateway"}, not ${input.expectedGatewayId}`;
  const [root, assignment] = await Promise.all([
    transaction.gateways.roots.get(input.gatewayId),
    transaction.gateways.assignments.get(input.gatewayId, input.uid),
  ]);
  if (root?.gatewayClass !== "shared") return "not on a shared gateway";
  if (assignment?.state !== "serving") return `assignment is ${assignment?.state ?? "missing"}`;
  const operation = input.operations[0];
  return operation ? `operation ${operation.id} is ${operation.status}` : null;
}

function userMountOf(userRecord: PlatformUserRecord | null): { currentGatewayId: string | null; builderSlug: string | null } {
  return { currentGatewayId: userRecord?.gateway?.gatewayId ?? null, builderSlug: userRecord?.slug ?? null };
}

async function crossCellMigrationRefusal(
  store: FleetRouterDeps["store"],
  uid: string,
  userRecord: PlatformUserRecord | null,
  currentGatewayId: string | null,
  targetGatewayId: string,
): Promise<Record<string, unknown> | null> {
  const [sourceRoot, targetRoot] = await Promise.all([
    currentGatewayId ? store.gateways.roots.get(currentGatewayId) : Promise.resolve(null),
    store.gateways.roots.get(targetGatewayId),
  ]);
  if (userRecord?.agentStoreShardId == null && sourceRoot?.agentStoreShardId == null && targetRoot?.agentStoreShardId == null) {
    return null;
  }
  try {
    assertSameAgentStoreCell({
      uid,
      userShardId: userRecord?.agentStoreShardId,
      ...(currentGatewayId ? { sourceGatewayId: currentGatewayId, sourceShardId: sourceRoot?.agentStoreShardId } : {}),
      targetGatewayId,
      targetShardId: targetRoot?.agentStoreShardId,
    });
    return null;
  } catch (error) {
    if (isCrossCellMigrationError(error)) {
      return { code: error.code, error: error.message, details: error.details };
    }
    throw error;
  }
}

async function setOperatorParkedIsolatedGatewayStatus(transaction: PlatformStateTransaction, gatewayId: string, input: { actor: string | undefined; uid: string; desiredStatus: "paused" | "running" }): Promise<{ dedicated: boolean; error?: string }> {
  const gateway = await transaction.gateways.roots.get(gatewayId);
  if (gateway?.gatewayClass !== "isolated") return { dedicated: false };
  if (gateway.ownerUid !== input.uid || gateway.desiredStatus === "retired" || gateway.runtimeRestartFence !== undefined || gateway.retirementClaim != null) {
    return { dedicated: true, error: "dedicated gateway ownership or runtime outcome must settle before changing parking" };
  }
  await transaction.gateways.roots.patch(gatewayId, { desiredStatus: input.desiredStatus, updatedAt: Date.now(), updatedBy: input.actor ?? "unknown" });
  return { dedicated: true };
}

async function updateOperatorParkingGateway(transaction: PlatformStateTransaction, input: { gatewayId: string | null; uid: string; actor: string | undefined; park: boolean }): Promise<{ dedicated: boolean; error?: string }> {
  if (!input.gatewayId) return { dedicated: false };
  const assignment = await transaction.gateways.assignments.get(input.gatewayId, input.uid);
  if (assignment && assignment.state !== "serving") return { dedicated: false, error: `user roster state ${assignment.state} must settle before changing parking` };
  const gateway = await setOperatorParkedIsolatedGatewayStatus(transaction, input.gatewayId, { ...input, desiredStatus: input.park ? "paused" : "running" });
  if (gateway.error) return gateway;
  if (input.park && !gateway.dedicated) await transaction.gateways.assignments.delete(input.gatewayId, input.uid);
  return gateway;
}

export function addAdminUserAssignmentRoutes(
  router: Router,
  deps: FleetRouterDeps,
  runAdminFleetMutation: AdminFleetMutationRunner,
): void {
  const { store } = deps;

router.post(
    "/users/:uid/first-placement",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const uid = req.params.uid as string;
        const { gatewayId, slug, expectedTargetUsersAtMost } = (req.body ?? {}) as Record<string, unknown>;
        if (typeof gatewayId !== "string" || !gatewayId || typeof slug !== "string" || !slug ||
            typeof expectedTargetUsersAtMost !== "number" || !Number.isSafeInteger(expectedTargetUsersAtMost) ||
            expectedTargetUsersAtMost < 0) {
          res.status(400).json({ error: "gatewayId, slug, and a nonnegative expectedTargetUsersAtMost are required" });
          return;
        }
        const placement = await runAdminFleetMutation({
          req,
          what: "place a user on their first gateway",
          why: ADMIN_FLEET_REQUEST_REASON,
          target: { uid, gatewayId },
          preActionStatus: { gatewayId: null },
          mutation: { kind: "first-placement", uid, slug, gatewayId, expectedTargetUsersAtMost },
          classifyResult: result => result.kind === "refused"
            ? { outcome: "failed", error: result.message }
            : { outcome: "completed" },
          action: () => commitInitialPlacement(store, { uid, slug, gatewayId, expectedTargetUsersAtMost, now: Date.now() }),
        });
        if (placement.kind === "refused") {
          const notFound = placement.reason === "user-not-found" || placement.reason === "gateway-not-found";
          res.status(notFound ? 404 : 409).json({
            code: notFound ? "not-found" : "precondition-failed", reasonCode: placement.reason, reason: placement.message,
          });
          return;
        }
        res.status(placement.kind === "assigned" ? 202 : 200).json({ uid, gatewayId, outcome: placement.kind });
      } catch (error) {
        next(error);
      }
    },
  );

router.post(
    "/users/:uid/assign",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const uid = req.params.uid as string;
        const body = req.body as Partial<{ gatewayId: string }>;
        if (!body.gatewayId || typeof body.gatewayId !== "string") {
          res.status(400).json({ error: "missing gatewayId in body" });
          return;
        }
        const targetGatewayId = body.gatewayId;
        const plan = await planOperatorPlacement(store, { uid, gatewayId: targetGatewayId });
        if (plan.kind === "refused") {
          sendOperatorPlacementRefusal(res, plan, uid, targetGatewayId);
          return;
        }
        const repair = plan.currentGatewayId === targetGatewayId;
        const { placement, operationId } = await runAdminFleetMutation({
          req,
          what: "assign user to gateway",
          why: ADMIN_FLEET_REQUEST_REASON,
          target: { uid, gatewayId: targetGatewayId },
          preActionStatus: { gatewayId: plan.currentGatewayId },
          mutation: {
            kind: "assign-user",
            uid,
            gatewayId: targetGatewayId,
            assignmentWrite: repair ? "create-if-missing" : "upsert",
          },
          classifyResult: (result) => result.placement.kind === "refused"
            ? { outcome: "failed", error: result.placement.message }
            : { outcome: "completed" },
          action: async (claim: OperationAuditActionClaim) => ({
            placement: await commitOperatorPlacement(store, { uid, gatewayId: targetGatewayId, source: "repair", now: Date.now() }),
            operationId: claim.auditId,
          }),
        });
        if (placement.kind === "refused") {
          sendOperatorPlacementRefusal(res, placement, uid, targetGatewayId);
          return;
        }
        res.status(repair ? 200 : 202).json({
          uid,
          gatewayId: targetGatewayId,
          gatewayProfile: SHARED_GATEWAY_MIRROR.gatewayProfile,
          ...(repair ? { repaired: true } : {}),
          operationId,
        });
      } catch (e) {
        next(e);
      }
    },
  );
}

// eslint-disable-next-line max-lines-per-function -- the user move routes register together to keep their order in the fleet router
export function addAdminUserMoveRoutes(
  router: Router,
  deps: FleetRouterDeps,
  runAdminFleetMutation: AdminFleetMutationRunner,
): void {
  const { store } = deps;

router.get(
    "/user-by-slug/:slug",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const slug = req.params.slug as string;
        const userRecord = await store.users.records.findBySlug(slug);
        if (userRecord) {
          res.json({ uid: userRecord.uid, currentGatewayId: userRecord.gateway?.gatewayId ?? null });
          return;
        }
        res.status(404).json({ error: "user not found", slug });
      } catch (e) {
        next(e);
      }
    },
  );

  function parsePlacementCommand(body: unknown): { park: boolean; release: boolean; expectedGatewayId: string | undefined } | { error: string } {
    const command = (body ?? {}) as { managedBy?: unknown; gatewayId?: unknown; expectedGatewayId?: unknown };
    const park = command.managedBy === "operator" && command.gatewayId === null;
    const release = command.managedBy === "cowboy" && command.gatewayId === undefined;
    if (!park && !release) return { error: "choose operator with gatewayId=null to park, or cowboy to release" };
    const expectedGatewayId = command.expectedGatewayId;
    if (expectedGatewayId === undefined) return { park, release, expectedGatewayId };
    if (!release || typeof expectedGatewayId !== "string" || expectedGatewayId === "") {
      return { error: "expectedGatewayId names the shared gateway a user is released on, and only with cowboy" };
    }
    return { park, release, expectedGatewayId };
  }

  async function findInFlightMigrateOp(
    uid: string,
  ): Promise<{ id: string } | null> {
    const operation = (await inFlightOperationsForUid(store, uid)).find(isInFlightUserMigration);
    return operation ? { id: operation.id } : null;
  }

  router.patch("/users/:uid/placement", async (req, res, next) => {
    try {
      const command = parsePlacementCommand(req.body);
      if ("error" in command) {
        res.status(400).json({ error: command.error });
        return;
      }
      const { park, release, expectedGatewayId } = command;
      const uid = req.params.uid as string;
      const before = await store.users.records.get(uid);
      const outcome = await runAdminFleetMutation({
        req,
        what: park ? "park user" : "release user to the fleet controller",
        why: ADMIN_FLEET_REQUEST_REASON,
        target: { uid },
        preActionStatus: { gatewayId: before?.gateway?.gatewayId ?? null },
        mutation: { kind: park ? "park-user" : "place-user", uid },
        classifyResult: result => result.status >= 400
          ? { outcome: "failed", error: String(result.body.error) }
          : { outcome: "completed" },
        action: () => store.transaction({ label: "admin.fleet.customerPlacement" }, async (transaction): Promise<{ status: number; body: Record<string, unknown> }> => {
          const [userRecord, operations] = await Promise.all([
            transaction.users.records.get(uid),
            inFlightOperationsForUid(transaction, uid),
          ]);
          if (!userRecord) return { status: 404, body: { error: ERR_USER_NOT_FOUND, uid } };
          if (isolatedRuntimeMutationFenced(userRecord)) return { status: 409, body: { error: "user restore or source transfer is unresolved — cannot change placement", uid } };
          const inFlight = operations.find(isInFlightUserMigration);
          if (inFlight) return { status: 409, body: { error: "user migration is pending or running — cannot change placement", operationId: inFlight.id, uid } };
          const gatewayId = userRecord.gateway?.gatewayId ?? null;
          if (typeof expectedGatewayId === "string") {
            const blocker = await servingSharedReleaseBlocker(transaction, { uid, gatewayId, expectedGatewayId, operations });
            if (blocker !== null) return { status: 409, body: { code: "precondition-failed", error: blocker, uid } };
          }
          const gateway = await updateOperatorParkingGateway(transaction, { gatewayId, uid, actor: (req as ActorRequest).uid, park });
          if (gateway.error) return { status: 409, body: { error: gateway.error, uid } };
          if (release) {
            const provisioningComplete = (userRecord.provisioning.status ?? userRecord.openclaw.status) === "complete";
            await transaction.users.records.patch(uid, {
              openclaw: { managedBy: "cowboy" },
              ...(provisioningComplete ? { provisioning: { status: "complete" } } : {}),
            });
            return { status: 200, body: { uid, managedBy: "cowboy" } };
          }
          await transaction.users.records.patch(uid, { openclaw: { managedBy: "operator" } });
          if (gateway.dedicated) {
            return { status: 200, body: { uid, parked: true, gatewayId, managedBy: "operator" } };
          }
          await transaction.users.records.setGatewayMirror(uid, { clear: true });
          return { status: 200, body: { uid, parked: true, managedBy: "operator" } };
        }),
      });
      res.status(outcome.status).json(outcome.body);
    } catch (error) { next(error); }
  });

  router.post("/users/:uid/isolated-gateway", async (req, res, next) => {
    try {
      const uid = req.params.uid as string;
      const body = (req.body ?? {}) as { sizingProfile?: unknown; sourceSha?: unknown };
      const sizingProfile = body.sizingProfile;
      let artifactOverride: GatewayArtifact | undefined;
      let sourceSha: string | undefined;
      if (body.sourceSha !== undefined) {
        const resolved = await resolveImmutableGatewayRelease(deps, body.sourceSha);
        if ("error" in resolved) {
          res.status(resolved.error.status).json(resolved.error.body);
          return;
        }
        artifactOverride = resolved.ok.artifact;
        sourceSha = resolved.ok.sourceSha;
      }
      const planned = await planOperatorIsolatedGateway(store, { uid, sizingProfile, artifactOverride });
      if ("refusal" in planned) {
        res.status(planned.refusal.status).json(planned.refusal.body);
        return;
      }
      const allocationId = operatorAllocationId();
      const outcome = await runAdminFleetMutation({
        req,
        what: "move user to an isolated gateway",
        idempotencyScope: "give user an isolated gateway",
        why: ADMIN_FLEET_REQUEST_REASON,
        target: { uid },
        preActionStatus: { gatewayId: planned.sourceGatewayId },
        mutation: {
          kind: "move-to-isolated-gateway",
          uid,
          sizingProfile: planned.sizingKey,
          fromGatewayId: planned.sourceGatewayId,
          ...(sourceSha === undefined ? {} : { sourceSha }),
        },
        classifyResult: (result) => result.status >= 400
          ? { outcome: "failed", error: String(result.body.error) }
          : { outcome: "completed" },
        action: () => giveOperatorIsolatedGateway(store, {
          uid,
          sizingProfile,
          artifactOverride,
          actor: (req as ActorRequest).uid ?? "unknown",
          allocationId,
          now: Date.now(),
        }),
      });
      res.status(outcome.status).json(outcome.body);
    } catch (error) { next(error); }
  });

  router.post(
    "/users/:uid/migrate",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const uid = req.params.uid as string;
        const body = req.body as Partial<{ to: string }>;
        if (typeof body.to !== "string" || body.to.length === 0) {
          res
            .status(400)
            .json({ error: "missing target gateway", required: ["to"] });
          return;
        }
        const inFlight = await findInFlightMigrateOp(uid);
        if (inFlight) {
          res.status(409).json({
            error:
              "a migration for this user is already pending or running",
            operationId: inFlight.id,
            uid,
          });
          return;
        }
        // Registration is either doc; readiness comes from the relocated
        // glmGateways/{id}.heartbeat (cutover step 2).
        const target = await readGatewayRegistrationReadiness(store, body.to);
        if (!target.registered) {
          res.status(404).json({
            error: "target gateway not registered",
            gatewayId: body.to,
          });
          return;
        }
        if (target.gatewayClass !== "shared") {
          const refusal = await ownIsolatedGatewayTargetRefusal(store, uid, body.to);
          if (refusal) {
            res.status(refusal.status).json(refusal.body);
            return;
          }
        }
        if (target.status !== "ready") {
          res.status(409).json({
            error: ERR_TARGET_GATEWAY_NOT_READY,
            gatewayId: body.to,
            status: target.status ?? "unknown",
          });
          return;
        }
        const userRecord = await store.users.records.get(uid);
        const { currentGatewayId, builderSlug } = userMountOf(userRecord);
        if (currentGatewayId === body.to) {
          res.status(409).json({
            error: "user is already mounted on the target gateway",
            uid,
            gatewayId: body.to,
          });
          return;
        }
        const cellRefusal = await crossCellMigrationRefusal(store, uid, userRecord, currentGatewayId, body.to);
        if (cellRefusal !== null) {
          res.status(409).json(cellRefusal);
          return;
        }
        const actor = req as ActorRequest;
        const createdBy = actor.uid ?? "unknown";
        const operationId = await runAdminFleetMutation({
          req,
          what: "migrate user",
          why: ADMIN_FLEET_REQUEST_REASON,
          target: { uid, gatewayId: body.to },
          preActionStatus: { gatewayId: currentGatewayId ?? null },
          mutation: {
            kind: OP_KIND_MIGRATE_USER,
            uid,
            ...(currentGatewayId ? { fromGatewayId: currentGatewayId } : {}),
            toGatewayId: body.to,
          },
          action: async () => createOperation(store, {
            kind: OP_KIND_MIGRATE_USER,
            createdBy,
            input: {
              uid,
              ...(builderSlug ? { userSlug: builderSlug } : {}),
              ...(currentGatewayId ? { fromGatewayId: currentGatewayId } : {}),
              toGatewayId: body.to,
            },
          }),
        });
        res.status(202).json({ operationId });
      } catch (e) {
        next(e);
      }
    },
  );

  // Clears the user's gateway placement so they land in pending-placement:
  // deletes gateways/{gw}/assignments/{uid} AND clears the user mirror fields in
  // ONE transaction (same all-or-nothing discipline as commitCutoverAtomic). The
  // guard runs INSIDE that transaction — it re-reads the in-flight migrate ops
  // (a migrate enqueued between check and commit conflicts the txn's query read
  // and retries) and the assignment doc's durable `state`, refusing (409) if a
  // migrate op is pending/running OR the durable roster state is not "serving"
  // (a terminal failed roll can leave the user quiescing with no live op).
  // Never destructive beyond the placement: the user + workspace stay put.
  router.post(
    "/users/:uid/unassign",
    async (req: Request, res: Response, next: NextFunction) => {
      try {
        const uid = req.params.uid as string;
        const userBefore = await store.users.records.get(uid);
        const preActionGatewayId = userBefore?.gateway?.gatewayId ?? null;
        const outcome = await runAdminFleetMutation({
          req,
          what: "unassign user from gateway",
          why: ADMIN_FLEET_REQUEST_REASON,
          target: { uid },
          preActionStatus: { gatewayId: preActionGatewayId },
          mutation: {
            kind: "unassign-user",
            uid,
            ...(preActionGatewayId ? { gatewayId: preActionGatewayId } : {}),
          },
          classifyResult: (result) => result.status >= 400
            ? {
                outcome: "failed",
                error: typeof result.body.error === "string"
                  ? result.body.error
                  : `unassign returned ${result.status}`,
              }
            : { outcome: "completed" },
          action: async (claim: OperationAuditActionClaim) => store.transaction({ label: "admin.fleet.unassignCustomer" }, async (transaction): Promise<{
            status: number;
            body: Record<string, unknown>;
            from?: string;
          }> => {
            const userRecord = await transaction.users.records.get(uid);
            if (!userRecord) {
              return { status: 404, body: { error: ERR_USER_NOT_FOUND, uid } };
            }
            if (isolatedRuntimeMutationFenced(userRecord)) {
              const action = userRecord.fences.restoreFence !== undefined ? "restore" : "source transfer";
              return { status: 409, body: { error: `user ${action} outcome is unresolved — cannot unassign`, uid } };
            }
            const currentGatewayId = userRecord.gateway?.gatewayId ?? null;
            if (!currentGatewayId) {
              return { status: 409, body: { error: "user is already unassigned", uid } };
            }
            const [assignment, operations] = await Promise.all([
              transaction.gateways.assignments.get(currentGatewayId, uid),
              inFlightOperationsForUid(transaction, uid),
            ]);
            const inFlight = operations.find(isInFlightUserMigration);
            if (inFlight) {
              return {
                status: 409,
                body: {
                  error:
                    "a migration for this user is pending or running — let it finish or fail before unassigning",
                  operationId: inFlight.id,
                  uid,
                },
              };
            }
            if (assignment && assignment.state !== "serving") {
              return {
                status: 409,
                body: {
                  error: `user is mid-migration (roster state ${assignment.state}) — cannot unassign until the migration settles`,
                  uid,
                  state: assignment.state,
                },
              };
            }
            await transaction.gateways.assignments.delete(currentGatewayId, uid);
            await transaction.users.records.setGatewayMirror(uid, { clear: true });
            return {
              status: 200,
              body: {
                unassigned: true,
                uid,
                from: currentGatewayId,
                operationId: claim.auditId,
              },
              from: currentGatewayId,
            };
          }),
        });
        if (outcome.status === 200) {
          const actor = (req as ActorRequest).uid ?? "unknown";
          deps.logger.info("admin unassigned user from gateway", {
            actor,
            uid,
            from: outcome.from,
          });
        }
        res.status(outcome.status).json(outcome.body);
      } catch (e) {
        next(e);
      }
    },
  );
}
