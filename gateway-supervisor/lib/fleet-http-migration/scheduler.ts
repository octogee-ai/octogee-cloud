import { log as provisionerLog } from "@octogee/core/config";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { RequestHandler } from "express";
import {
  isSchedulerRequesterProfileId,
  type SchedulerMigrationRequestBody,
  type ScheduleRecord,
  type ScheduleTransferRequestBody,
  type MigrationRequestBody,
} from "@octogee/shared/types/fleet-controller";
import { isRetryableSchedulerFailure, SchedulerRefusal } from "../scheduler-failure.js";
import { type MigrationHandlerDeps, parseAndVerifyJsonBody, isRecord } from "./shared.js";

const SCHEDULER_MIGRATION_PHASES = ["hold", "export", "stage", "activate", "resume", "retire", "abort"];
const SCHEDULER_RETAINING_PHASES = ["hold", "export", "stage"];

function areSchedulerExportOptionsValid(body: SchedulerMigrationRequestBody): boolean {
  const scopeValid = body.resolveAgentScope === undefined ||
    (body.resolveAgentScope === true && body.phase === "export" && body.agentIds === undefined);
  const requesterValid = body.targetRequesterProfileId === undefined ||
    (body.phase === "export" && body.retainNonportable === true && isSchedulerRequesterProfileId(body.targetRequesterProfileId));
  return scopeValid && requesterValid;
}

function isSchedulerMigrationRequest(body: SchedulerMigrationRequestBody): boolean {
  if (body.phase === "stage-requester") {
    return [body.agentIds, body.snapshot, body.retainNonportable, body.resolveAgentScope, body.targetRequesterProfileId]
      .every(value => value === undefined);
  }
  const agentIdsValid = body.agentIds === undefined ||
    (Array.isArray(body.agentIds) && body.agentIds.length > 0 && body.agentIds.every((id) => typeof id === "string" && id));
  const stageValid = body.phase !== "stage" || (body.agentIds !== undefined && body.snapshot !== undefined);
  const retainValid = body.retainNonportable === undefined ||
    (typeof body.retainNonportable === "boolean" && SCHEDULER_RETAINING_PHASES.includes(body.phase));
  return SCHEDULER_MIGRATION_PHASES.includes(body.phase) && agentIdsValid && stageValid && retainValid && areSchedulerExportOptionsValid(body);
}

export function createSchedulerMigrationHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<SchedulerMigrationRequestBody>(req, res, deps, log);
    if (!body) return;
    if (!isSchedulerMigrationRequest(body)) {
      res.status(400).json({ error: "invalid scheduler migration request" });
      return;
    }
    try {
      const result = await deps.adapter.schedulerMigration(body.slug, {
        operationId: body.migrationId, phase: body.phase,
        ...(body.resolveAgentScope ? { resolveAgentScope: true } : {}),
        ...(body.agentIds ? { agentIds: body.agentIds } : {}),
        ...(body.snapshot === undefined ? {} : { snapshot: body.snapshot }),
        ...(body.retainNonportable === undefined ? {} : { retainNonportable: body.retainNonportable }),
        ...(body.targetRequesterProfileId === undefined ? {} : { targetRequesterProfileId: body.targetRequesterProfileId }),
      });
      res.status(result.drained ? 200 : 409).json(result);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      log(`[migration-http] scheduler ${body.phase} failed slug=${body.slug}: ${message}`);
      res.status(500).json({ error: "scheduler migration failed", message, retryable: isRetryableSchedulerFailure(error) });
    }
  });
}

function isScheduleRecord(value: unknown): value is ScheduleRecord {
  return isRecord(value) && typeof value.sourceJobId === "string" && typeof value.agentId === "string" &&
    value.agentId.length > 0 && isRecord(value.job);
}

function isScheduleTransferRequest(body: ScheduleTransferRequestBody): boolean {
  if (body.op === "snapshot") return true;
  if (body.op === "remove") return Array.isArray(body.jobIds) && body.jobIds.every(id => typeof id === "string" && id.length > 0);
  if (body.op !== "restore" && body.op !== "check") return false;
  if (body.op === "restore" && body.reconcileDeclarations !== undefined && body.reconcileDeclarations !== true) return false;
  return Array.isArray(body.records) && body.records.every(isScheduleRecord);
}

export function createScheduleTransferHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<ScheduleTransferRequestBody>(req, res, deps, log);
    if (!body) return;
    if (!isScheduleTransferRequest(body)) {
      res.status(400).json({ error: "invalid schedule transfer request" });
      return;
    }
    try {
      if (!deps.scheduleTransfer) throw new SchedulerRefusal("schedule transfer is not configured");
      res.status(200).json(await deps.scheduleTransfer(body));
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      log(`[migration-http] schedule ${body.op} failed slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({ error: "schedule transfer failed", message, retryable: isRetryableSchedulerFailure(error) });
    }
  });
}

export function createSchedulerReadyHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<MigrationRequestBody>(req, res, deps, log);
    if (!body) return;
    try {
      await deps.adapter.schedulerReady();
      res.status(200).json({ ready: true });
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      log(`[migration-http] scheduler readiness failed migrationId=${body.migrationId}: ${message}`);
      res.status(500).json({ error: "scheduler readiness failed", message });
    }
  });
}
