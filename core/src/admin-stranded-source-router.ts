import type { Request, Response, Router } from "express";
import type { AdminFleetMutationRunner } from "./admin-fleet-router.js";
import { FleetMutationRefusedError } from "./normal-fleet-mutation.js";
import { PlacementPreconditionFailed } from "./placement-refusal.js";
import type { PlatformStateStore } from "./platform-state/store.js";
import {
  StrandedSourceGatewayCallFailed,
  readScheduleRecovery,
  readScheduleRestoreRetry,
  readScheduleRestoreRetryFence,
  readStrandedSource,
  releaseScheduleRestoreRetryFence,
  restoreStrandedSourceServing,
  retryScheduleRestore,
  scheduleRestoreRetryOutcome,
  strandedSourceRestoreOutcome,
  type StrandedSourceGatewayCalls,
} from "./stranded-source-restore.js";

export type AdminStrandedSourceCapabilities = StrandedSourceGatewayCalls;

export interface AdminStrandedSourceRouterDeps extends AdminStrandedSourceCapabilities {
  store: PlatformStateStore;
  journal: AdminFleetMutationRunner;
  log: (message: string) => void;
  now?: () => number;
}

const GATEWAY_ANSWERED_WITH_ERROR = 502;
const GATEWAY_UNREACHABLE = 503;

function refusalOf(error: unknown): PlacementPreconditionFailed | null {
  if (error instanceof FleetMutationRefusedError) return refusalOf(error.refusal);
  return error instanceof PlacementPreconditionFailed ? error : null;
}

function refusedAsMutation<T>(run: () => Promise<T>): Promise<T> {
  return run().catch((error: unknown) => {
    if (error instanceof PlacementPreconditionFailed) throw new FleetMutationRefusedError(error);
    throw error;
  });
}

function respondToRefusal(error: unknown, res: Response, uid: string): boolean {
  const refusal = refusalOf(error);
  if (refusal === null) return false;
  res.status(409).json({ code: "precondition-failed", error: refusal.message, reasonCode: refusal.reasonCode, uid });
  return true;
}

async function respondedUserMissing(store: PlatformStateStore, req: Request, res: Response): Promise<boolean> {
  const uid = req.params.uid as string;
  if (await store.users.records.get(uid) !== null) return false;
  res.status(404).json({ error: "user not found", uid });
  return true;
}

export function addAdminStrandedSourceRoutes(router: Router, deps: AdminStrandedSourceRouterDeps): void {
  const { store, journal } = deps;
  const clock = deps.now;
  const restoreDeps = {
    store,
    resumeSourceIngress: deps.resumeSourceIngress,
    restoreSourceSchedules: deps.restoreSourceSchedules,
    readSourceHome: deps.readSourceHome,
    discardTargetCopy: deps.discardTargetCopy,
    settleSchedulesWithoutHome: deps.settleSchedulesWithoutHome,
    log: deps.log,
    ...(clock ? { now: () => new Date(clock()) } : {}),
  };

  const retryDeps = { store, restoreSourceSchedules: deps.restoreSourceSchedules, log: deps.log, ...(clock ? { now: clock } : {}) };

  router.post("/users/:uid/restore-serving", async (req, res, next) => {
    const uid = req.params.uid as string;
    try {
      if (await respondedUserMissing(store, req, res)) return;
      const source = await readStrandedSource(store, uid, clock ? clock() : Date.now());
      const { gatewayId, operationId: failedMoveId } = source;
      const restored = await journal({
        req,
        what: "restore stranded source to serving",
        why: "a failed move left the source closed",
        target: { uid, gatewayId },
        preActionStatus: { gatewayId, assignmentState: "quiescing", failedMoveId },
        mutation: { kind: "restore-source-serving", uid, gatewayId, failedMoveId },
        action: async (claim) => {
          const { operationId: restoredFrom, ...serving } = await refusedAsMutation(() => restoreStrandedSourceServing(restoreDeps, source));
          return { ...serving, failedMoveId: restoredFrom, operationId: claim.auditId };
        },
        classifyResult: strandedSourceRestoreOutcome,
      });
      res.json(restored);
    } catch (error) {
      if (respondToRefusal(error, res, uid)) return;
      if (error instanceof StrandedSourceGatewayCallFailed) {
        res.status(error.gatewayAnswered ? GATEWAY_ANSWERED_WITH_ERROR : GATEWAY_UNREACHABLE).json({
          code: error.code, error: error.message, uid, gatewayId: error.gatewayId, failedMoveId: error.operationId,
        });
        return;
      }
      next(error);
    }
  });

  router.get("/users/:uid/schedule-restore", async (req, res, next) => {
    const uid = req.params.uid as string;
    try {
      if (await respondedUserMissing(store, req, res)) return;
      res.json(await readScheduleRecovery(store, uid));
    } catch (error) {
      if (respondToRefusal(error, res, uid)) return;
      next(error);
    }
  });

  router.post("/users/:uid/schedule-restore/retry", async (req, res, next) => {
    const uid = req.params.uid as string;
    try {
      if (await respondedUserMissing(store, req, res)) return;
      const recovery = await readScheduleRestoreRetry(store, uid);
      const { gatewayId, failedMoveId, transfer, restoreAttemptedAt } = recovery;
      const retried = await journal({
        req,
        what: "retry the schedule restore of a failed move",
        why: "the schedules a failed move took off the source are not restored",
        target: { uid, gatewayId },
        preActionStatus: { gatewayId, failedMoveId, transfer, restoreAttemptedAt },
        mutation: { kind: "retry-schedule-restore", uid, gatewayId, failedMoveId },
        action: async (claim) => ({
          ...await refusedAsMutation(() => retryScheduleRestore(retryDeps, recovery, claim.auditId)),
          operationId: claim.auditId,
        }),
        classifyResult: scheduleRestoreRetryOutcome,
      });
      res.json(retried);
    } catch (error) {
      if (respondToRefusal(error, res, uid)) return;
      next(error);
    }
  });

  router.post("/users/:uid/schedule-restore/release", async (req, res, next) => {
    const uid = req.params.uid as string;
    try {
      const expectedAuditId = (req.body as { expectedAuditId?: unknown } | undefined)?.expectedAuditId;
      if (typeof expectedAuditId !== "string" || expectedAuditId.trim() === "") {
        res.status(400).json({ error: "expectedAuditId is required", uid });
        return;
      }
      if (await respondedUserMissing(store, req, res)) return;
      const { gatewayId, failedMoveId, auditId, takenAt, outcome } = await readScheduleRestoreRetryFence(store, uid, expectedAuditId);
      const released = await journal({
        req,
        what: "release the restore fence of a schedule restore retry",
        why: "an operator confirmed the gateway finished the schedule restore whose answer was lost",
        target: { uid, gatewayId },
        preActionStatus: { gatewayId, failedMoveId, auditId, takenAt, outcome },
        mutation: { kind: "release-schedule-restore-fence", uid, gatewayId, expectedAuditId },
        action: async (claim) => ({
          ...await refusedAsMutation(() => releaseScheduleRestoreRetryFence({ store, log: deps.log }, uid, expectedAuditId)),
          operationId: claim.auditId,
        }),
      });
      res.json(released);
    } catch (error) {
      if (respondToRefusal(error, res, uid)) return;
      next(error);
    }
  });
}
