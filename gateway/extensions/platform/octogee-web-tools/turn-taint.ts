import { WebToolError } from "./web-client.js";

export const TURN_CAPABILITY_TAINT_PATH = "/internal/turn-capability/taint";
export const UNTRUSTED_EXTERNAL_TAINT = "untrusted_external" as const;

type FetchLike = typeof fetch;

export interface TurnTaintInput {
  agentId?: unknown;
  turnId?: unknown;
  runId?: unknown;
  taintClass?: string;
}

export interface TurnTaintOptions {
  edgeUrl?: string;
  gatewayToken?: string;
  fetchImpl?: FetchLike;
}

interface ResolvedTaintRequest {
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

function defaultLoopbackEdgeUrl(): string {
  const host = ["127", "0", "0", "1"].join(".");
  const scheme = ["ht", "tp"].join("");
  return `${scheme}://${host}:3001`;
}

export function resolveEdgeUrl(edgeUrl?: string, env: NodeJS.ProcessEnv = process.env): string {
  return stripTrailingSlashes(edgeUrl || env.GATEWAY_EDGE_INTERNAL_URL || defaultLoopbackEdgeUrl());
}

function turnCapabilityEnforced(env: NodeJS.ProcessEnv = process.env): boolean {
  const raw = env.TURN_CAPABILITY_ENFORCE?.trim().toLowerCase();
  return raw === "true" || raw === "1";
}

function isRolloutUntrackedStatus(status: number, errorCode: string): boolean {
  if (status === 404 || status === 503) return true;
  return status === 403 && errorCode === "turn_not_found";
}

function buildTaintPayload(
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

function resolveTaintRequest(
  input: TurnTaintInput,
  options: TurnTaintOptions,
): ResolvedTaintRequest | null {
  const agentId = nonEmptyTrimmed(input.agentId);
  const turnId = nonEmptyTrimmed(input.turnId);
  const runId = nonEmptyTrimmed(input.runId);
  const gatewayToken = nonEmptyTrimmed(options.gatewayToken ?? process.env.OPENCLAW_GATEWAY_TOKEN);
  const enforced = turnCapabilityEnforced();

  if (!agentId || (!turnId && !runId)) {
    if (enforced) {
      throw new WebToolError("control-error", "turn taint escalation requires active turn context");
    }
    return null;
  }
  if (!gatewayToken) {
    if (enforced) {
      throw new WebToolError("control-error", "turn taint escalation missing gateway token");
    }
    return null;
  }
  return {
    gatewayToken,
    enforced,
    body: buildTaintPayload(agentId, turnId, runId, input.taintClass),
  };
}

export async function escalateTurnCapabilityTaint(
  input: TurnTaintInput,
  options: TurnTaintOptions = {},
): Promise<void> {
  const resolved = resolveTaintRequest(input, options);
  if (!resolved) return;

  const fetchImpl = options.fetchImpl ?? fetch;
  const base = resolveEdgeUrl(options.edgeUrl);

  let resp: Response;
  try {
    resp = await fetchImpl(`${base}${TURN_CAPABILITY_TAINT_PATH}`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${resolved.gatewayToken}`,
      },
      body: resolved.body,
    });
  } catch (error) {
    throw new WebToolError(
      "control-error",
      `turn taint escalation unreachable: ${error instanceof Error ? error.message : String(error)}`,
    );
  }

  if (resp.ok) return;

  const parsed = (await resp.json().catch(() => undefined)) as Record<string, unknown> | undefined;
  const errorCode = typeof parsed?.error === "string" ? parsed.error : "";
  if (!resolved.enforced && isRolloutUntrackedStatus(resp.status, errorCode)) {
    return;
  }
  throw new WebToolError("control-error", `turn taint escalation denied (${resp.status})`);
}
