import type { FetchLike } from "./identity-client.js";

export const TURN_TOKEN_HEADER = "X-Octogee-Turn-Token";
export const TURN_CAPABILITY_TOKEN_PATH = "/internal/turn-capability/token";
export const DEFAULT_EDGE_URL = "http://127.0.0.1:3001";

export interface TurnTokenLookup {
  turnToken?: string;
  agentId?: string;
  channelId?: string;
  turnId?: string;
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
  const direct = typeof lookup.turnToken === "string" ? lookup.turnToken.trim() : "";
  if (direct.length > 0) return direct;

  const agentId = typeof lookup.agentId === "string" ? lookup.agentId.trim() : "";
  const channelId = typeof lookup.channelId === "string" ? lookup.channelId.trim() : "";
  const turnId = typeof lookup.turnId === "string" ? lookup.turnId.trim() : "";
  if (!agentId || !channelId || !turnId) return null;

  const gatewayToken = (opts.gatewayToken ?? process.env.OPENCLAW_GATEWAY_TOKEN ?? "").trim();
  if (!gatewayToken) return null;

  const base = stripTrailingSlashes(opts.edgeUrl || defaultEdgeUrl());
  const doFetch: FetchLike = opts.fetchImpl ?? (globalThis.fetch as unknown as FetchLike);
  try {
    const resp = await doFetch(`${base}${TURN_CAPABILITY_TOKEN_PATH}`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${gatewayToken}`,
      },
      body: JSON.stringify({ agentId, channelId, turnId }),
    });
    if (!resp.ok) return null;
    const parsed = (await resp.json().catch(() => undefined)) as Record<string, unknown> | undefined;
    const tok = typeof parsed?.token === "string" ? parsed.token.trim() : "";
    return tok.length > 0 ? tok : null;
  } catch {
    return null;
  }
}
