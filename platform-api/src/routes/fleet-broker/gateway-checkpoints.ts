import { claimEphemeralWriter } from "@octogee/core/isolated-gateway-lifecycle";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, readGatewayScheduleRestore, recordGatewayScheduleCheckpoint, recordGatewayWorkspaceCheckpoint } from "@octogee/core/fleet-state";
import { Router, type RequestHandler } from "express";
import { logger } from "@octogee/core/http/logging";
import { FORBIDDEN, boundGateway } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { objectBody, runBrokered } from "./shared.js";

export function installGatewayCheckpointRoutes(router: Router, { store, now }: ResolvedFleetBrokerRouteDeps): void {
  router.post("/ephemeral-writer/claim", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    if (!bound.ownerUid || !bound.podUid || !bound.podName) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const { gatewayId, ownerUid, podUid, podName } = bound;
    await runBrokered(res, async () => {
      if (!await claimEphemeralWriter({ store, gatewayId, ownerUid, pod: { podUid, podName } })) {
        res.status(409).json({ error: "ephemeral_writer_claim_conflict" });
        return;
      }
      res.status(204).end();
    });
  });

  const checkpoint = (kind: "schedule" | "workspace"): RequestHandler => async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    if (!bound.podUid || !bound.podName) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const { uid, assignmentEpoch, observedAt, snapshot: value, commits: revisions } = objectBody(req);
    if (typeof uid !== "string" || typeof assignmentEpoch !== "number" ||
        !Number.isSafeInteger(assignmentEpoch) || typeof observedAt !== "number") {
      res.status(400).json({ error: `invalid_${kind}_checkpoint` });
      return;
    }
    const { gatewayId, podUid, podName } = bound;
    const scope = { store, gatewayId, uid, assignmentEpoch, pod: { podUid, podName }, now: now(), observedAt };
    const snapshot = kind === "schedule" ? parseScheduleCheckpoint(value) : null;
    const commits = kind === "workspace" ? parseWorkspaceCheckpoint(revisions) : null;
    if (!snapshot && !commits) {
      res.status(400).json({ error: `invalid_${kind}_checkpoint` });
      return;
    }
    await runBrokered(res, async () => {
      const result = snapshot
        ? await recordGatewayScheduleCheckpoint({ ...scope, snapshot })
        : await recordGatewayWorkspaceCheckpoint({ ...scope, commits: commits! });
      if (result !== "accepted") {
        logger.warn(`${kind} checkpoint refused`, { gatewayId, uid, podName, reason: result });
        res.status(409).json({ error: `${kind}_checkpoint_writer_conflict`, reason: result });
        return;
      }
      res.status(204).end();
    });
  };
  router.post("/schedule-checkpoint", checkpoint("schedule"));
  router.post("/workspace-checkpoint", checkpoint("workspace"));

  router.post("/schedule-restore", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    if (!bound.podUid || !bound.podName) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const { uid, assignmentEpoch } = objectBody(req);
    if (typeof uid !== "string" || typeof assignmentEpoch !== "number" || !Number.isSafeInteger(assignmentEpoch)) {
      res.status(400).json({ error: "invalid_schedule_restore" });
      return;
    }
    const { gatewayId, podUid, podName } = bound;
    await runBrokered(res, async () => {
      const result = await readGatewayScheduleRestore({ store, gatewayId, uid, assignmentEpoch, pod: { podUid, podName }, now: now() });
      if (typeof result === "string") {
        logger.warn("schedule restore refused", { gatewayId, uid, podName, reason: result });
        res.status(409).json({ error: "schedule_restore_refused", reason: result });
        return;
      }
      res.status(200).json(result);
    });
  });
}
