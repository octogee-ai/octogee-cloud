import { clientRequestLimit } from "@octogee/core/http/authenticated-request-limit";
import { Router } from "express";
import { logger } from "@octogee/core/http/logging";
import { authorizeChannelAgentReadiness } from "@octogee/core/http-candidates/channels/channel-agent-readiness-authorization-broker";
import { readChannelAgentReadiness, readinessFailureReason } from "@octogee/core/http-candidates/channels/channel-agent-readiness";

export function createChannelAgentReadinessRouter(deps = {
  authorize: authorizeChannelAgentReadiness,
  read: readChannelAgentReadiness,
  localGatewayId: () => process.env.GATEWAY_ID,
}) {
  const router: Router = Router({ mergeParams: true });
  router.get<{ gatewayId: string; channelId: string }>("/:channelId", clientRequestLimit(600), async (req, res) => {
    const gatewayId = req.params.gatewayId;
    const channelId = req.params.channelId;
    if (typeof gatewayId !== "string" || gatewayId !== deps.localGatewayId() ||
        typeof channelId !== "string" || !/^[a-z0-9]{26}$/u.test(channelId)) {
      res.status(404).json({ error: "not_found" }); return;
    }
    let access: Awaited<ReturnType<typeof deps.authorize>>;
    try {
      access = await deps.authorize({ gatewayId, channelId, authorization: req.get("authorization") });
    } catch (error) {
      logger.error("[channel-agent-readiness] Authorization check failed", { err: error });
      res.status(503).json({ error: "Agent readiness unavailable", reason: "platform-unavailable" });
      return;
    }
    if (access.kind === "unauthenticated") { res.status(401).json({ error: "Unauthenticated" }); return; }
    if (access.kind === "not_found") { res.status(404).json({ error: "not_found" }); return; }
    const scope = access.authorization;
    try {
      const ready = await deps.read({
        workspaceId: scope.workspaceId, project: scope.project,
        channelId, agentId: scope.agentId, peerKind: scope.peerKind,
        ...(scope.vmStartedAt === undefined ? {} : { vmStartedAt: scope.vmStartedAt }),
      });
      res.set("cache-control", "no-store").json({ channelId, agentMmUserId: scope.agentMmUserId, ready });
    } catch (error) {
      logger.error("[channel-agent-readiness] Runtime check failed", { err: error });
      res.status(503).json({ error: "Agent readiness unavailable", reason: readinessFailureReason(error) });
    }
  });
  return router;
}
