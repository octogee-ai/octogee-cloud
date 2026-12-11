import { timingSafeEqual } from "node:crypto";
import type { Express, Request, RequestHandler, Response } from "express";
import { isSafeAgentId } from "./byosub-restore.js";
import type { GooglePlanAuthManager } from "./google-plan-auth.js";

export interface GooglePlanHttpDeps {
  manager: GooglePlanAuthManager;
  internalServiceKey: string;
  log?: (m: string) => void;
}

function internalKeyEquals(presented: string, key: string): boolean {
  if (presented.length !== key.length) return false;
  try {
    return timingSafeEqual(Buffer.from(presented, "utf8"), Buffer.from(key, "utf8"));
  } catch {
    return false;
  }
}

function denied(req: Request, res: Response, key: string): boolean {
  if (!key) {
    res.status(503).json({ error: "Google plan OAuth internal auth is not configured" });
    return true;
  }
  const presented = req.header("X-Internal-Service-Key") ?? "";
  if (internalKeyEquals(presented, key)) return false;
  res.status(401).json({ error: "unauthorized" });
  return true;
}

export function createGooglePlanStartHandler(deps: GooglePlanHttpDeps): RequestHandler {
  const log = deps.log ?? (() => {});
  return async (req, res) => {
    if (denied(req, res, deps.internalServiceKey)) return;
    const agentId = (req.body as { agentId?: unknown } | undefined)?.agentId;
    if (typeof agentId !== "string" || !agentId) {
      res.status(400).json({ error: "agentId required" });
      return;
    }
    if (!isSafeAgentId(agentId)) {
      res.status(400).json({ error: "agentId is not path-safe" });
      return;
    }
    try {
      res.json(await deps.manager.start(agentId));
    } catch (e) {
      const message = (e as Error).message;
      log(`google-plan: start failed for ${agentId} — ${message}`);
      res.status(503).json({ error: `Google plan OAuth unavailable: ${message}` });
    }
  };
}

export function createGooglePlanSubmitHandler(deps: GooglePlanHttpDeps): RequestHandler {
  const log = deps.log ?? (() => {});
  return async (req, res) => {
    if (denied(req, res, deps.internalServiceKey)) return;
    const flowId = (req.body as { flowId?: unknown } | undefined)?.flowId;
    const code = (req.body as { code?: unknown } | undefined)?.code;
    if (typeof flowId !== "string" || !flowId || typeof code !== "string" || !code) {
      res.status(400).json({ error: "flowId and code required" });
      return;
    }
    try {
      const out = await deps.manager.submit(flowId, code);
      if (!out) {
        res.status(404).json({ error: "flow not found" });
        return;
      }
      res.json(out);
    } catch (e) {
      const message = (e as Error).message;
      log(`google-plan: submit failed for ${flowId} — ${message}`);
      res.status(503).json({ error: `Google plan OAuth unavailable: ${message}` });
    }
  };
}

export function createGooglePlanStatusHandler(deps: GooglePlanHttpDeps): RequestHandler {
  return (req, res) => {
    if (denied(req, res, deps.internalServiceKey)) return;
    const out = deps.manager.status(req.params.flowId as string);
    if (!out) {
      res.status(404).json({ error: "flow not found" });
      return;
    }
    res.json(out);
  };
}

export function mountGooglePlanAuth(app: Express, deps: GooglePlanHttpDeps): void {
  app.post("/internal/byosub/google-plan/start", createGooglePlanStartHandler(deps));
  app.post("/internal/byosub/google-plan/submit", createGooglePlanSubmitHandler(deps));
  app.get("/internal/byosub/google-plan/status/:flowId", createGooglePlanStatusHandler(deps));
}
