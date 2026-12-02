import { updateVoiceMigration } from '../voice-migration.js';
import { log as provisionerLog } from "@octogee/core/config";
import { withLogContext, type LogContext } from "@octogee/shared/server/service-logger";
import type { Request, Response, RequestHandler } from "express";
import {
  type CompleteSurgeHandoffRequestBody,
  type MigrationRequestBody,
  type MigrationProgressRequestBody,
  SIGNATURE_HEADER,
} from "@octogee/shared/types/fleet-controller";
import { gatewayScopedJobId, verifyFleetRequest } from "../fleet-signature.js";
import { rejectMisaddressedGateway } from "../fleet-gateway-path.js";
import type { UserLifecycleAdapter } from "../user-lifecycle.js";
import { type MigrationHandlerDeps, ensureMigrationGiteaKey, parseAndVerifyJsonBody } from "./shared.js";

function parseAndVerifySurgeBody(
  req: Request,
  res: Response,
  deps: Pick<MigrationHandlerDeps, "publicKey" | "gatewayId">,
  log: (msg: string, fields?: LogContext) => void,
): CompleteSurgeHandoffRequestBody | null {
  const rawBody: string = (req as unknown as { rawBody?: string }).rawBody ?? "";
  let body: CompleteSurgeHandoffRequestBody;
  try {
    body = JSON.parse(rawBody) as CompleteSurgeHandoffRequestBody;
  } catch {
    res.status(400).json({ error: "invalid JSON body" });
    return null;
  }
  if (
    typeof body.migrationId !== "string" ||
    body.migrationId.length === 0 ||
    typeof body.targetPodUid !== "string" ||
    body.targetPodUid.length === 0 ||
    body.targetPodUid.length > 128
  ) {
    res.status(400).json({ error: "missing or invalid migrationId/targetPodUid" });
    return null;
  }
  const signature = req.header(SIGNATURE_HEADER);
  if (!verifyFleetRequest(
    deps.publicKey,
    gatewayScopedJobId(body.migrationId, deps.gatewayId),
    rawBody,
    signature ?? undefined,
  )) {
    log(`[surge-handoff] bad signature migrationId=${body.migrationId}`);
    res.status(401).json({ error: "invalid signature" });
    return null;
  }
  if (rejectMisaddressedGateway(req, res, deps.gatewayId, log)) return null;
  return body;
}

export function createCompleteSurgeHandoffHandler(
  deps: MigrationHandlerDeps,
): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifySurgeBody(req, res, deps, log);
    if (!body) return;
    if (!deps.releaseSurgeReadiness) {
      res.status(500).json({ error: "surge readiness is not configured" });
      return;
    }
    try {
      await deps.releaseSurgeReadiness({
        migrationId: body.migrationId,
        targetPodUid: body.targetPodUid,
      });
      log(`🟢 [surge-handoff] readiness released targetPodUid=${body.targetPodUid}`);
      res.status(200).json({ released: true, targetPodUid: body.targetPodUid });
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      log(`🔴 [surge-handoff] readiness release failed: ${message}`, { status: "failed" });
      res.status(500).json({
        error: "surge readiness release failed",
        message,
      });
    }
  });
}

export function createMigrationProgressHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<MigrationProgressRequestBody>(req, res, deps, log);
    if (!body) return;
    const icons = { pending: "🟡", running: "🟡", done: "🟢", failed: "🔴", skipped: "🟡" };
    if (
      typeof body.phase !== "string" || !/^[a-zA-Z0-9:-]{1,80}$/.test(body.phase) ||
      typeof body.source !== "string" || !/^[a-zA-Z0-9.-]{1,253}$/.test(body.source) ||
      !Object.hasOwn(icons, body.status) ||
      (body.elapsedMs !== undefined && (!Number.isSafeInteger(body.elapsedMs) || body.elapsedMs < 0)) ||
      typeof body.migrationId !== "string" || !/^[a-zA-Z0-9_.:-]{1,200}$/.test(body.migrationId)
    ) {
      res.status(400).json({ error: "invalid migration progress" });
      return;
    }
    log(`Migration ${body.phase}`, {
      category: "migration", builderSlug: body.slug, operationId: body.migrationId,
      sourceGateway: body.source, gatewayId: deps.gatewayId, phase: body.phase,
      status: body.status, ...(body.elapsedMs === undefined ? {} : { durationMs: body.elapsedMs }),
    });
    res.status(200).json({ ok: true });
  });
}

async function reportResumedTargetProvisioned(
  adapter: UserLifecycleAdapter,
  slug: string,
  log: typeof provisionerLog,
): Promise<void> {
  try {
    const uid = await adapter.uidForSlug(slug);
    if (!uid) throw new Error("no user is assigned to this slug");
    await adapter.reportProvisioned({ uid, slug }, { first: false });
  } catch (error) {
    log(`[migration-http] provisioned report failed slug=${slug}: ${error instanceof Error ? error.message : String(error)}`, { status: "failed" });
  }
}

export function createResumeHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<MigrationRequestBody & { role?: "target" }>(req, res, deps, log);
    if (!body) return;
    try {
      await ensureMigrationGiteaKey(deps, body.slug, "source-resume");
      if (body.role === "target") {
        await deps.freshTargetResume?.({ migrationId: body.migrationId, slug: body.slug, phase: "ensure-process" });
      }
      await deps.adapter.resumeUser(body.slug, { migrationId: body.migrationId, ...(body.role ? { role: body.role } : {}) });
      if (body.role === "target") {
        await deps.freshTargetResume?.({ migrationId: body.migrationId, slug: body.slug, phase: "publish" });
        await reportResumedTargetProvisioned(deps.adapter, body.slug, log);
      }
      await (deps.voiceMigration ?? updateVoiceMigration)({ slug: body.slug, operationId: body.migrationId, phase: "resume" });
      res.status(200).json({ migrationId: body.migrationId, slug: body.slug, resumed: true });
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      log(`[migration-http] resume failed slug=${body.slug}: ${message}`);
      res.status(500).json({ error: "resume failed", message });
    }
  });
}
