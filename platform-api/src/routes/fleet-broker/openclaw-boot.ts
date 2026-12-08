import { Router } from "express";
import { revisionIdFromGatewayPodName } from "../../lib/gateway-pod-revision.js";
import { createOpenClawBootSentinelStore, OPENCLAW_BUILD_PATTERN } from "../../lib/openclaw-boot-sentinel.js";
import { FORBIDDEN, type GatewayBinding, boundGateway } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { runBrokered } from "./shared.js";

function openClawBootRequest(
  bound: GatewayBinding,
  body: unknown,
): { releaseKey: string; podUid: string; podName: string; openclawBuild?: string } | null {
  const record = body && typeof body === "object" ? body as Record<string, unknown> : {};
  const revisionId = typeof record.revisionId === "string" ? record.revisionId : "";
  const releaseKey = typeof record.releaseKey === "string" ? record.releaseKey.trim() : "";
  const authenticatedRevisionId = revisionIdFromGatewayPodName(bound.gatewayId, bound.podName);
  if (!bound.podUid || !bound.podName || !authenticatedRevisionId || revisionId !== authenticatedRevisionId) {
    return null;
  }
  if (!releaseKey || releaseKey.length > 512) return null;
  const openclawBuild = record.openclawBuild;
  if (openclawBuild !== undefined && (typeof openclawBuild !== "string" || !OPENCLAW_BUILD_PATTERN.test(openclawBuild))) return null;
  return { releaseKey, podUid: bound.podUid, podName: bound.podName, ...(openclawBuild ? { openclawBuild } : {}) };
}

export function installOpenClawBootRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  const store = createOpenClawBootSentinelStore(deps.store, deps.now);

  router.post("/openclaw-boot/claim", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const request = openClawBootRequest(bound, req.body);
    if (!request) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    await runBrokered(res, async () => {
      const result = await store.claim({ gatewayId: bound.gatewayId, ...request });
      if (!result) {
        res.status(409).json({ error: "gateway_runtime_missing" });
        return;
      }
      res.json(result);
    });
  });

  router.post("/openclaw-boot/doctor-current", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const request = openClawBootRequest(bound, req.body), requestId = req.body?.requestId;
    if (!request || typeof requestId !== "string" || !requestId || requestId.includes("/")) { res.status(403).json(FORBIDDEN); return; }
    await runBrokered(res, async () => {
      await store.assertDoctor({ gatewayId: bound.gatewayId, ...request, requestId });
      res.status(204).end();
    });
  });

  router.post("/openclaw-boot/doctor-complete", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const request = openClawBootRequest(bound, req.body);
    const requestId = req.body?.requestId;
    const verifiedAgentIds = req.body?.verifiedAgentIds;
    if (!request || typeof requestId !== "string" || !requestId || requestId.includes("/") ||
        !Array.isArray(verifiedAgentIds) || verifiedAgentIds.length === 0 || !verifiedAgentIds.every((id: unknown) => typeof id === "string")) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    await runBrokered(res, async () => {
      await store.completeDoctor({ gatewayId: bound.gatewayId, ...request, requestId, verifiedAgentIds });
      res.status(204).end();
    });
  });

  router.post("/openclaw-boot/healthy", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const request = openClawBootRequest(bound, req.body);
    if (!request) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    await runBrokered(res, async () => {
      const completed = await store.complete({ gatewayId: bound.gatewayId, ...request });
      if (!completed) {
        res.status(409).json({ error: "gateway_runtime_missing" });
        return;
      }
      res.status(204).end();
    });
  });
}
