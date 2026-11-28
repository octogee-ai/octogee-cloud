import type { Router } from "express";
import type { AdminFleetMutationRunner } from "./admin-fleet-router.js";
import { FleetMutationRefusedError } from "./normal-fleet-mutation.js";
import { PlacementPreconditionFailed } from "./placement-refusal.js";
import type { PlatformStateStore } from "./platform-state/store.js";
import {
  StrandedSourceGatewayCallFailed,
  readStrandedSource,
  restoreStrandedSourceServing,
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

  router.post("/users/:uid/restore-serving", async (req, res, next) => {
    const uid = req.params.uid as string;
    try {
      if (await store.users.records.get(uid) === null) {
        res.status(404).json({ error: "user not found", uid });
        return;
      }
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
          try {
            const { operationId: restoredFrom, ...serving } = await restoreStrandedSourceServing(restoreDeps, source);
            return { ...serving, failedMoveId: restoredFrom, operationId: claim.auditId };
          } catch (error) {
            if (error instanceof PlacementPreconditionFailed) throw new FleetMutationRefusedError(error);
            throw error;
          }
        },
        classifyResult: strandedSourceRestoreOutcome,
      });
      res.json(restored);
    } catch (error) {
      const refusal = refusalOf(error);
      if (refusal !== null) {
        res.status(409).json({ code: "precondition-failed", error: refusal.message, reasonCode: refusal.reasonCode, uid });
        return;
      }
      if (error instanceof StrandedSourceGatewayCallFailed) {
        res.status(error.gatewayAnswered ? GATEWAY_ANSWERED_WITH_ERROR : GATEWAY_UNREACHABLE).json({
          code: error.code, error: error.message, uid, gatewayId: error.gatewayId, failedMoveId: error.operationId,
        });
        return;
      }
      next(error);
    }
  });
}
