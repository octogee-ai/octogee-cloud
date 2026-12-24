import type { FetchLike } from "./identity-client.js";

export const TURN_TOKEN_HEADER = "X-Octogee-Turn-Token";
export const TURN_CAPABILITY_TOKEN_PATH = "/internal/turn-capability/token";
export const DEFAULT_EDGE_URL = "http://127.0.0.1:3001";

export interface TurnTokenLookup {
  turnToken?: string;
  agentId?: string;
  channelId?: string;
  turnId?: string;
  runId?: string;
}

export interface TurnTokenClientOptions {
  edgeUrl?: string;
  gatewayToken?: string;
  fetchImpl?: FetchLike;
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
    const errorCode = nonEmptyTrimmed((payload as Record<string, unknown> | null | undefined)?.error);
    if (resp.status === 403 && errorCode === "turn_not_found") {
      return null;
    }
    throw new Error(`turn capability token denied (${resp.status})`);
  }
  const token = parseTokenPayload(payload);
  if (!token) {
    throw new Error("turn capability token response was empty");
  }
  return token;
}
