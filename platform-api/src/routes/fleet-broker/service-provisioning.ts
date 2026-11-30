import { holdsServiceGitKeys, respondProvisioningNotReady, routeBudget, SERVICE_GIT_KEYS_NOT_FOR_GATEWAY, type LegacyProvisioning, type ProvisioningWait } from "../../lib/legacy-provisioning.js";
import type { PlatformStateRepositories } from "@octogee/core/platform-state";
import { Router, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { isValidUsername } from "@octogee/shared/types/identity";
import { FORBIDDEN, type GatewayBinding, boundGateway, gitKeyHolder, requireAssignedUser } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { mirroredChat, objectBody, runBrokered } from "./shared.js";

async function serviceProvisioningReadiness(
  uid: string,
  legacyProvisioning: LegacyProvisioning,
  store: PlatformStateRepositories,
): Promise<ProvisioningWait<void>> {
  const budget = routeBudget();
  const chat = await mirroredChat(uid, legacyProvisioning, store, budget);
  if (!chat.ready) return chat;
  return legacyProvisioning.git(uid, null, budget);
}

function serviceRouteConfigured<T>(res: Response, route: string, dependency: T | null): dependency is T {
  if (dependency !== null) return true;
  logger.error("gateway provisioning route called while the platform is not configured with the provisioning service", { route });
  res.status(409).json({ error: "provisioning_service_not_configured" });
  return false;
}

export function installServiceProvisioningRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store } = deps;

  router.post("/provisioning-readiness", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const { legacyProvisioning } = deps;
    if (!serviceRouteConfigured(res, "provisioning-readiness", legacyProvisioning)) return;
    await runBrokered(res, async () => {
      const answer = await serviceProvisioningReadiness(assigned.uid, legacyProvisioning, store);
      if (!answer.ready) {
        respondProvisioningNotReady(res, { route: "provisioning-readiness", uid: assigned.uid }, answer);
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/git-key", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const publicKey = objectBody(req).publicKey;
    if (!isSshPublicKeyLine(publicKey)) {
      res.status(400).json({ error: "invalid_public_key" });
      return;
    }
    const holder = requireGitKeyHolder(assigned.bound, res);
    if (!holder) return;
    const { legacyProvisioning } = deps;
    if (!serviceRouteConfigured(res, "git-key", legacyProvisioning)) return;
    await runBrokered(res, async () => {
      if (!holdsServiceGitKeys(await store.gateways.roots.get(assigned.bound.gatewayId))) {
        logger.warn("gateway git key registration: only a shared gateway holds a git key row, so the provisioning service is not asked and the registration is refused", { gatewayId: assigned.bound.gatewayId, holder, uid: assigned.uid });
        res.status(422).json({ error: "provisioning_refused", reason: SERVICE_GIT_KEYS_NOT_FOR_GATEWAY });
        return;
      }
      const answer = await legacyProvisioning.gitKey(assigned.uid, holder, publicKey.trim(), routeBudget());
      if (!answer.ready) {
        respondProvisioningNotReady(res, { route: "git-key", uid: assigned.uid }, answer);
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/git-key/release", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const { slug, publicKey } = objectBody(req);
    if (!isValidUsername(slug)) {
      res.status(400).json({ error: "invalid_slug" });
      return;
    }
    if (!isSshPublicKeyLine(publicKey)) {
      res.status(400).json({ error: "invalid_public_key" });
      return;
    }
    const holder = requireGitKeyHolder(bound, res);
    if (!holder) return;
    const { legacyProvisioning } = deps;
    if (!serviceRouteConfigured(res, "git-key/release", legacyProvisioning)) return;
    try {
      await releaseServiceGitKeyRow(store, legacyProvisioning, { gatewayId: bound.gatewayId, holder, slug, publicKey: publicKey.trim() });
      res.status(204).end();
    } catch (err) {
      logger.error("gateway git key release failed", { err, gatewayId: bound.gatewayId, holder, slug });
      res.status(502).json({ error: "git_key_release_failed" });
    }
  });
}

async function releaseServiceGitKeyRow(
  store: PlatformStateRepositories,
  legacyProvisioning: LegacyProvisioning,
  { gatewayId, holder, slug, publicKey }: { gatewayId: string; holder: string; slug: string; publicKey: string },
): Promise<void> {
  if (!holdsServiceGitKeys(await store.gateways.roots.get(gatewayId))) {
    logger.info("gateway git key release: only a shared gateway holds a git key row, so the provisioning service is not asked", { gatewayId, holder });
    return;
  }
  const user = await store.users.records.findBySlug(slug);
  if (user === null) {
    logger.info("gateway git key release: no user carries the slug, so there is no row to release", { gatewayId, holder, slug });
    return;
  }
  const { uid } = user;
  const outcome = await legacyProvisioning.releaseGitKey(uid, holder, publicKey, routeBudget());
  if (outcome === "superseded") {
    logger.info("gateway git key release: the row holds a newer registration, which stays", { uid, holder });
  }
}

function requireGitKeyHolder(bound: GatewayBinding, res: Response): string | null {
  const holder = gitKeyHolder(bound);
  if (holder === null) {
    logger.error("gateway git key route called by a token that binds no pod", { gatewayId: bound.gatewayId });
    res.status(403).json(FORBIDDEN);
  }
  return holder;
}

function isSshPublicKeyLine(value: unknown): value is string {
  return typeof value === "string" && value.length > 0 && value.length <= 8192 &&
    /^(ssh-(ed25519|rsa)|ecdsa-sha2-nistp\d+) [A-Za-z0-9+/=]+( [^\r\n]*)?$/u.test(value.trim());
}
