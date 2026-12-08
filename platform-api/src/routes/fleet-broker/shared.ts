import { mirroredState, type MirroredState } from "@octogee/core/provisioning-mirror";
import { routeBudget, type LegacyProvisioning, type ProvisioningWait, type RouteBudget } from "../../lib/legacy-provisioning.js";
import type { PlatformUserRecord, PlatformStateRepositories } from "@octogee/core/platform-state";
import type { Request, Response } from "express";
import { logger, redactRequestPath } from "@octogee/core/http/logging";
import { projectGatewayDesiredRootForGateway, type GatewayDoc } from "@octogee/shared/types/gateway-releases";
import type { GatewayMutableConfig } from "@octogee/core/gateway-live-release";
import type { BrokerRecords } from "../../lib/broker-records.js";

const MIRROR_REFUSAL_REASONS: Readonly<Record<Exclude<MirroredState["state"], "mirrored" | "pending">, string>> = {
  "user-missing": "UserMissing",
  "slug-mismatch": "SlugMismatch",
  "being-erased": "UserBeingErased",
  "chat-id-mismatch": "ChatAccountMismatch",
};

export async function mirroredChat(
  uid: string,
  legacyProvisioning: LegacyProvisioning,
  store: PlatformStateRepositories,
  budget: RouteBudget = routeBudget(),
): Promise<ProvisioningWait<void>> {
  const wait = await legacyProvisioning.chat(uid, budget);
  if (!wait.ready) return wait;
  const mirrored = await mirroredState(store, wait.value.resource, wait.value.chat);
  if (mirrored.state === "mirrored") return { ready: true, value: undefined };
  if (mirrored.state === "pending") return { ready: false, reason: "WaitingForMirror", retryAfterSeconds: 5 };
  const refused = mirrored as Extract<MirroredState, { detail: string }>;
  const reason = MIRROR_REFUSAL_REASONS[refused.state];
  logger.error("legacy provisioning: the mirror refuses this user, so its mount cannot finish", { uid, reason, detail: refused.detail });
  return { ready: false, reason, retryAfterSeconds: 5, refused: true };
}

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
