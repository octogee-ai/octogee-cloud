import { clientRequestLimit } from "@octogee/core/http/authenticated-request-limit";
import { Router, type Response } from "express";
import { createGatewayInternalAuth } from "../../middleware/gateway-internal-auth.js";
import { observeBuilderWorkspaceCheckpoint, persistBuilderWorkspaceCheckpoint, persistUserProjects, persistSharedUserFiles, sharedPersistenceIdle } from "../../lib/project-persistence.js";
import { isValidUsername } from "@octogee/shared/types/identity";
import { logger } from "@octogee/core/http/logging";
import { claimedUserIdentity } from "@octogee/core/identity/user-identity";
import { isIsolatedGatewayClassValue } from "@octogee/shared/types/glm";

export function createProjectPersistenceRouter(
  persistProjects = persistUserProjects,
  persistManaged = persistSharedUserFiles,
  observeBuilder = observeBuilderWorkspaceCheckpoint,
  checkpointBuilder = persistBuilderWorkspaceCheckpoint,
): Router {
  const router = Router();
  router.use(clientRequestLimit(600, true), createGatewayInternalAuth({ allowSharedGateway: true }));
  router.post("/idle", (req, res) => {
    if (process.env.GATEWAY_CLASS !== "shared") {
      res.status(409).json({ error: "Shared persistence status is unavailable on this gateway" });
      return;
    }
    const slug = req.body?.slug;
    if (!authorizeFlushOwner(slug, true, res)) return;
    res.json({ idle: sharedPersistenceIdle({ root: persistenceRoot(), slug }) });
  });
  router.post("/flush", async (req, res) => {
    const shared = process.env.GATEWAY_CLASS === "shared";
    const slug = req.body?.slug;
    if (!authorizeFlushOwner(slug, shared, res)) return;
    const managed = shared || process.env.GATEWAY_EPHEMERAL_HOME === "true";
    const persist = managed ? persistManaged : persistProjects;
    const regular = persistentBuilderRuntime(shared) ? observeBuilder : persist;
    const save = shared && req.body?.autosave === true
      ? (input: { root: string; slug: string }) => persistManaged({ ...input, autosave: true })
      : regular;
    await sendProjectPersistenceResult(res, slug, save, "Workspace remote save failed; local work retained");
  });
  router.post("/checkpoint", async (req, res) => {
    const shared = process.env.GATEWAY_CLASS === "shared";
    const slug = req.body?.slug;
    if (!authorizeFlushOwner(slug, shared, res)) return;
    if (!persistentBuilderRuntime(shared)) {
      res.status(409).json({ error: "Workspace checkpoint is unavailable on this gateway" });
      return;
    }
    await sendProjectPersistenceResult(res, slug, async input => ({
      ...await checkpointBuilder(input), workspaceCheckpoint: true,
    }), "Workspace checkpoint could not be verified. Save pending workspace changes before retrying.");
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

function persistentBuilderRuntime(shared: boolean): boolean {
  return !shared && process.env.GATEWAY_EPHEMERAL_HOME !== "true" && process.env.GATEWAY_RUNTIME_KIND === "gce-vm";
}

function persistenceRoot(): string {
  return process.env.CUSTOMERS_DIR || "/home/node/.openclaw/customers";
}

async function sendProjectPersistenceResult(
  res: Response, slug: string, persist: (input: { root: string; slug: string }) => Promise<{ projects: number }>, errorMessage: string,
): Promise<void> {
  try {
    res.json(await persist({ root: persistenceRoot(), slug }));
  } catch (error) {
    logger.error("workspace checkpoint failed; local work must be retained", { slug, error: String(error) });
    res.status(503).json({ error: errorMessage });
  }
}
