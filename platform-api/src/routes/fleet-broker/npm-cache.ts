import { brokerRequestLimit } from "../../middleware/broker-request-limit.js";
import { NPM_CACHE_CAPABILITY_AUDIENCE } from "@octogee/shared/types/fleet-broker";
import { Router } from "express";
import { isValidUsername } from "@octogee/shared/types/identity";
import type { FleetBrokerNpmRegistryCredentials } from "@octogee/shared/types/fleet-broker";
import { NpmCacheCapabilityIssueError } from "../../lib/npm-cache-capabilities.js";
import { FORBIDDEN, boundGateway, configuredUserNpmSubject } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";

export function installNpmCacheCapabilityRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  router.post("/npm-registry-credentials", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const slug = typeof req.body?.slug === "string" ? req.body.slug : "";
    if (!isValidUsername(slug)) {
      res.status(400).json({ error: "invalid_slug" });
      return;
    }
    const subject = await configuredUserNpmSubject(deps.store, bound, slug);
    if (!subject || !bound.podUid) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    try {
      const credentials: FleetBrokerNpmRegistryCredentials = deps.npmCacheCapabilities.issue({
        subject: {
          gatewayId: bound.gatewayId,
          uid: subject.uid,
          slug,
          podUid: bound.podUid,
        },
        registryUrl: deps.npmCacheRegistryUrl,
        nowMs: deps.now(),
      });
      res.set("Cache-Control", "no-store");
      res.set("Pragma", "no-cache");
      res.json(credentials);
    } catch (error) {
      const reason = error instanceof NpmCacheCapabilityIssueError
        ? error.reasonCode
        : "unexpected-error";
      deps.reportNpmCacheCapabilityFailure({ gatewayId: bound.gatewayId, reason });
      res.status(reason === "rate-limited" ? 429 : 503).json({
        error: reason === "rate-limited"
          ? "npm_registry_capability_rate_limited"
          : "npm_registry_unavailable",
      });
    }
  });

  router.post("/npm-cache-authorize", brokerRequestLimit(6000), (req, res) => {
    const bound = req.boundTenant;
    if (bound?.kind !== "platform" || bound.actor !== "npm-cache-proxy") {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const token = typeof req.body?.token === "string" ? req.body.token : "";
    const authorization = deps.npmCacheCapabilities.authorize({
      token,
      nowMs: deps.now(),
    });
    if (!authorization || authorization.audience !== NPM_CACHE_CAPABILITY_AUDIENCE) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.set("Cache-Control", "no-store");
    res.json({ authorization });
  });
}
