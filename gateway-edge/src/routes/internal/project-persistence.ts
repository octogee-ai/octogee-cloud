import { clientRequestLimit } from "@octogee/core/http/authenticated-request-limit";
import { Router, type Response } from "express";
import { createGatewayInternalAuth } from "../../middleware/gateway-internal-auth.js";
import { persistBuilderWorkspaceCheckpoint, persistUserProjects, persistSharedUserFiles } from "../../lib/project-persistence.js";
import { isValidUsername } from "@octogee/shared/types/identity";
import { logger } from "@octogee/core/http/logging";
import { claimedUserIdentity } from "@octogee/core/identity/user-identity";
import { isIsolatedGatewayClassValue } from "@octogee/shared/types/glm";

export function createProjectPersistenceRouter(
  persistProjects = persistUserProjects,
  persistManaged = persistSharedUserFiles,
  persistBuilder = persistBuilderWorkspaceCheckpoint,
): Router {
  const router = Router();
  router.use(clientRequestLimit(600, true), createGatewayInternalAuth({ allowSharedGateway: true }));
  router.post("/flush", async (req, res) => {
    const shared = process.env.GATEWAY_CLASS === "shared";
    const slug = req.body?.slug;
    if (!authorizeFlushOwner(slug, shared, res)) return;
    const managed = shared || process.env.GATEWAY_EPHEMERAL_HOME === "true";
    const persistentBuilder = !managed && process.env.GATEWAY_RUNTIME_KIND === "gce-vm";
    const requireWorkspaceCheckpoint = req.body?.requireWorkspaceCheckpoint === true;
    if (requireWorkspaceCheckpoint && !supportsWorkspaceCheckpoint(shared, managed, persistentBuilder)) {
      res.status(409).json({ error: "Workspace checkpoint is unavailable on this gateway" });
      return;
    }
    const input = { root: process.env.CUSTOMERS_DIR || "/home/node/.openclaw/customers", slug };
    try {
      const persist = managed ? persistManaged : persistProjects;
      const result = persistentBuilder ? await persistBuilder({ ...input, requireWorkspaceCheckpoint }) : await persist(input);
      res.json(requireWorkspaceCheckpoint ? { ...result, workspaceCheckpoint: true } : result);
    } catch (error) {
      logger.error("workspace checkpoint failed; local work must be retained", { slug, error: String(error) });
      const message = requireWorkspaceCheckpoint
        ? "Workspace checkpoint could not be verified. Save pending workspace changes before retrying."
        : "Workspace remote save failed; local work retained";
      res.status(503).json({ error: message });
    }
  });
  return router;
}

function authorizeFlushOwner(slug: unknown, shared: boolean, res: Response): slug is string {
  if (shared) {
    if (isValidUsername(slug)) return true;
    res.status(400).json({ error: "invalid project owner" });
    return false;
  }
  if (isIsolatedGatewayClassValue(process.env.GATEWAY_CLASS) && typeof slug === "string" && slug &&
      slug === claimedUserIdentity()?.builderSlug) return true;
  res.status(403).json({ error: "project owner differs from this user" });
  return false;
}

function supportsWorkspaceCheckpoint(shared: boolean, managed: boolean, persistentBuilder: boolean): boolean {
  return !shared && (managed || persistentBuilder);
}
