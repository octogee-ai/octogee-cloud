import type { PlatformUserRecord } from "@octogee/core/platform-state";
import type { Request, Response } from "express";
import { logger, redactRequestPath } from "@octogee/core/http/logging";
import { projectGatewayDesiredRootForGateway, type GatewayDoc } from "@octogee/shared/types/gateway-releases";
import type { GatewayMutableConfig } from "@octogee/core/gateway-live-release";
import type { BrokerRecords } from "../../lib/broker-records.js";

function readPath(obj: Record<string, unknown> | undefined, dotted: string): unknown {
  let cur: unknown = obj;
  for (const part of dotted.split(".")) {
    if (!cur || typeof cur !== "object") return undefined;
    cur = (cur as Record<string, unknown>)[part];
  }
  return cur;
}

export function stringAt(obj: Record<string, unknown> | undefined, dotted: string): string {
  const value = readPath(obj, dotted);
  return typeof value === "string" ? value : "";
}

export function objectBody(req: Request): Record<string, unknown> {
  return req.body && typeof req.body === "object"
    ? (req.body as Record<string, unknown>)
    : {};
}

export function recordBodyValue(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

export function isDurableGatewayRoot(
  data: unknown,
  gatewayId: string,
): data is GatewayDoc & GatewayMutableConfig {
  return (
    projectGatewayDesiredRootForGateway(data, gatewayId) !== null
  );
}

export function validAgentId(value: unknown): string {
  if (typeof value !== "string") return "";
  const trimmed = value.trim();
  if (trimmed.length === 0 || trimmed.length > 160) return "";
  return /^[A-Za-z0-9._:-]+$/.test(trimmed) ? trimmed : "";
}

export function finiteNonNegative(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

export function userCarriesAgentId(userRecord: PlatformUserRecord, agentId: string): boolean {
  return userRecord.openclaw.agentId === agentId || userRecord.agents.agentIds.includes(agentId);
}

export function builderSlug(userRecord: PlatformUserRecord): string {
  if (!userRecord.slug) {
    throw new Error(`[load:${userRecord.uid}] cannot derive slug — neither provisioning.openclaw.slug nor users/{uid}.username is set`);
  }
  return userRecord.slug;
}

export async function readUserAccountDocument(records: BrokerRecords, uid: string): Promise<Record<string, unknown>> {
  const account = await records.userDocuments.account(uid);
  if (account === undefined) {
    logger.warn("[fleet-broker] user account document missing; falling back to empty account metadata", { uid });
    return {};
  }
  return account;
}

export async function runBrokered(
  res: Response,
  fn: () => Promise<void>,
): Promise<void> {
  try {
    await fn();
  } catch (err) {
    logger.error("fleet broker call failed", { path: redactRequestPath(res.req.originalUrl), err });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
  }
}
