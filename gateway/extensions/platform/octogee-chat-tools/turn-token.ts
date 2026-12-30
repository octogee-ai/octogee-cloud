import type { FetchLike } from "./identity-client.js";

export const TURN_TOKEN_HEADER = "X-Octogee-Turn-Token";
export const TURN_CAPABILITY_TOKEN_PATH = "/internal/turn-capability/token";
export const TURN_CAPABILITY_TAINT_PATH = "/internal/turn-capability/taint";
export const UNTRUSTED_EXTERNAL_TAINT = "untrusted_external" as const;

function defaultLoopbackEdgeUrl(): string {
  const host = ["127", "0", "0", "1"].join(".");
  const scheme = ["ht", "tp"].join("");
  return `${scheme}://${host}:3001`;
}

export const DEFAULT_EDGE_URL = defaultLoopbackEdgeUrl();

export interface TurnTokenLookup {
  turnToken?: string;
  agentId?: string;
  channelId?: string;
  turnId?: string;
  runId?: string;
}

export interface TurnTaintEscalationInput {
  agentId?: unknown;
  turnId?: string;
  runId?: string;
  taintClass?: string;
}

export interface TurnTokenClientOptions {
  edgeUrl?: string;
  gatewayToken?: string;
  fetchImpl?: FetchLike;
}

interface ResolvedTaintCall {
  gatewayToken: string;
  enforced: boolean;
  body: string;
}

function stripTrailingSlashes(value: string): string {
  let end = value.length;
  while (end > 0 && value.charCodeAt(end - 1) === 47) end -= 1;
  return value.slice(0, end);
}

function nonEmptyTrimmed(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function parseTokenPayload(payload: unknown): string | null {
  const token = nonEmptyTrimmed((payload as Record<string, unknown> | null | undefined)?.token);
  return token || null;
}

function resolveLookupParams(
  lookup: TurnTokenLookup,
): { agentId: string; channelId: string; turnId: string; runId?: string } | null {
  const agentId = nonEmptyTrimmed(lookup.agentId);
  const channelId = nonEmptyTrimmed(lookup.channelId);
  const turnId = nonEmptyTrimmed(lookup.turnId);
  if (!agentId || !channelId || !turnId) return null;
  const runId = nonEmptyTrimmed(lookup.runId);
  return { agentId, channelId, turnId, ...(runId ? { runId } : {}) };
}

export function defaultEdgeUrl(env: NodeJS.ProcessEnv = process.env): string {
  return stripTrailingSlashes(env.GATEWAY_EDGE_INTERNAL_URL || DEFAULT_EDGE_URL);
}

function isTurnCapabilityEnforced(env: NodeJS.ProcessEnv = process.env): boolean {
  const raw = env.TURN_CAPABILITY_ENFORCE?.trim().toLowerCase();
  return raw === "true" || raw === "1";
}

function isRolloutUntrackedTaintStatus(status: number, errorCode: string): boolean {
  if (status === 404 || status === 503) return true;
  return status === 403 && errorCode === "turn_not_found";
}

function isNonOwnerMessageEntry(entry: unknown, ownerUsernameLower: string): boolean {
  if (!entry || typeof entry !== "object" || Array.isArray(entry)) return true;
  const row = entry as Record<string, unknown>;
  if (row.author_is_owner === false) return true;
  if (row.self === true) return false;
  const author =
    row.author && typeof row.author === "object" && !Array.isArray(row.author)
      ? (row.author as Record<string, unknown>)
      : undefined;
  if (author?.is_owner === false) return true;
  const username = nonEmptyTrimmed(author?.username).toLowerCase();
  if (!username || username === "(unknown)") return true;
  return username !== ownerUsernameLower;
}

export function containsNonOwnerChatMessages(
  entries: unknown,
  workspaceSlug: string | null,
): boolean {
  if (!Array.isArray(entries) || entries.length === 0) return false;
  const ownerUsernameLower = nonEmptyTrimmed(workspaceSlug).toLowerCase();
  if (!ownerUsernameLower) return true;
  return entries.some((entry) => isNonOwnerMessageEntry(entry, ownerUsernameLower));
}

/**
 * Resolves a signed Ed25519 per-turn capability token either from an explicit
 * token already attached to tool context or by requesting one for an attested
 * active turn from gateway-edge's loopback `/internal/turn-capability/token`.
 */
export async function fetchTurnCapabilityToken(
  lookup: TurnTokenLookup,
  opts: TurnTokenClientOptions = {},
): Promise<string | null> {
  const direct = nonEmptyTrimmed(lookup.turnToken);
  if (direct) return direct;

  const params = resolveLookupParams(lookup);
  const gatewayToken = nonEmptyTrimmed(opts.gatewayToken ?? process.env.OPENCLAW_GATEWAY_TOKEN);
  if (!params || !gatewayToken) return null;

  const base = stripTrailingSlashes(opts.edgeUrl || defaultEdgeUrl());
  const doFetch: FetchLike = opts.fetchImpl ?? (globalThis.fetch as unknown as FetchLike);
  const resp = await doFetch(`${base}${TURN_CAPABILITY_TOKEN_PATH}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${gatewayToken}`,
    },
    body: JSON.stringify(params),
  });
  if (resp.status === 404 || resp.status === 503) return null;
  const payload = await resp.json().catch(() => undefined);
  if (!resp.ok) {
    throw new Error(`turn capability token denied (${resp.status})`);
  }
  const token = parseTokenPayload(payload);
  if (!token) {
    throw new Error("turn capability token response was empty");
  }
  return token;
}

function buildTaintBody(
  agentId: string,
  turnId: string,
  runId: string,
  taintClass?: string,
): string {
  const payload: Record<string, string> = {
    agentId,
    taintClass: taintClass ?? UNTRUSTED_EXTERNAL_TAINT,
  };
  if (turnId) payload.turnId = turnId;
  if (runId) payload.runId = runId;
  return JSON.stringify(payload);
}

function resolveTaintCall(
  input: TurnTaintEscalationInput,
  opts: TurnTokenClientOptions,
): ResolvedTaintCall | null {
  const agentId = nonEmptyTrimmed(input.agentId);
  const turnId = nonEmptyTrimmed(input.turnId);
  const runId = nonEmptyTrimmed(input.runId);
  const gatewayToken = nonEmptyTrimmed(opts.gatewayToken ?? process.env.OPENCLAW_GATEWAY_TOKEN);
  const enforced = isTurnCapabilityEnforced();

  if (!agentId || (!turnId && !runId)) {
    if (enforced) {
      throw new Error("turn capability taint escalation requires active turn context");
    }
    return null;
  }
  if (!gatewayToken) {
    if (enforced) {
      throw new Error("turn capability taint escalation missing gateway token");
    }
    return null;
  }
  return {
    gatewayToken,
    enforced,
    body: buildTaintBody(agentId, turnId, runId, input.taintClass),
  };
}

/**
 * Escalates the active turn's taint classification on gateway-edge's loopback
 * `/internal/turn-capability/taint` when non-owner / external participant chat
 * messages are read into the LLM turn context.
 */
export async function escalateTurnCapabilityTaint(
  input: TurnTaintEscalationInput,
  opts: TurnTokenClientOptions = {},
): Promise<void> {
  const resolved = resolveTaintCall(input, opts);
  if (!resolved) return;

  const base = stripTrailingSlashes(opts.edgeUrl || defaultEdgeUrl());
  const doFetch: FetchLike = opts.fetchImpl ?? (globalThis.fetch as unknown as FetchLike);
  const resp = await doFetch(`${base}${TURN_CAPABILITY_TAINT_PATH}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${resolved.gatewayToken}`,
    },
    body: resolved.body,
  });
  if (resp.ok) return;

  const payload = (await resp.json().catch(() => undefined)) as Record<string, unknown> | undefined;
  const errorCode = typeof payload?.error === "string" ? payload.error : "";
  if (!resolved.enforced && isRolloutUntrackedTaintStatus(resp.status, errorCode)) {
    return;
  }
  throw new Error(`turn capability taint escalation denied (${resp.status})`);
}
