import { Router, type NextFunction, type Request, type Response } from "express";
import { resolveFileTarget } from "@octogee/core/workspace/fileTarget";
import { WHITEBOARD_WS_PREFIX, type WhiteboardTicketStore } from "./ticket-store.js";

export interface WhiteboardTicketRouterDeps {
  tickets: WhiteboardTicketStore;
  resolveTarget?: typeof resolveFileTarget;
}

function readRequiredString(body: unknown, field: "slug" | "project"): string {
  if (!body || typeof body !== "object") return "";
  const value = (body as Record<string, unknown>)[field];
  return typeof value === "string" ? value.trim() : "";
}

function readCallerIdentity(req: Request): { uid: string | undefined; workspaceSlug: string | null | undefined } {
  const uid = req.uid ?? (typeof req.user?.uid === "string" ? req.user.uid : undefined);
  const workspaceSlug =
    req.workspaceSlug ??
    (typeof req.user?.workspaceSlug === "string" ? req.user.workspaceSlug : undefined);
  return { uid, workspaceSlug };
}

export function createWhiteboardTicketRouter(deps: WhiteboardTicketRouterDeps): Router {
  const router = Router();
  const resolveTarget = deps.resolveTarget ?? resolveFileTarget;

  router.post("/whiteboard/ticket", async (req: Request, res: Response, next: NextFunction) => {
    try {
      const slug = readRequiredString(req.body, "slug");
      const project = readRequiredString(req.body, "project");
      if (!slug || !project) {
        res.status(400).json({ error: "Missing slug or project" });
        return;
      }

      const caller = readCallerIdentity(req);
      if (!caller.uid) {
        res.status(401).json({ error: "Unauthenticated" });
        return;
      }

      const input = {
        slug,
        projectSlug: project,
        callerUid: caller.uid,
        callerWorkspaceSlug: caller.workspaceSlug,
      };

      let writable = true;
      let result = await resolveTarget(input, { access: "write", resolveGithubToken: false });
      if (!result.ok && result.status === 409) {
        writable = false;
        result = await resolveTarget(input, { access: "read", resolveGithubToken: false });
      }
      if (!result.ok) {
        res.status(result.status).json({
          error: result.error,
          ...(result.reason ? { reason: result.reason } : {}),
        });
        return;
      }

      const issued = deps.tickets.issue({
        workspaceSlug: slug,
        projectSlug: project,
        uid: caller.uid,
        writable,
      });

      res.status(200).json({
        ticket: issued.ticket,
        wsPath: `${WHITEBOARD_WS_PREFIX}${issued.ticket}`,
        expiresAt: issued.expiresAt,
        writable,
      });
    } catch (error) {
      next(error);
    }
  });

  return router;
}
