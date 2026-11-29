import type { Request, Response } from "express";
import type { ActivityConversation } from "@octogee/core/channels/activity-conversation";
import { openAuthenticatedUpstream } from "@octogee/core/http-candidates/chat-proxy/openclaw/authenticated-upstream";
import { attachUpstreamRpcClient, type UpstreamRpcClient } from "@octogee/core/http-candidates/chat-proxy/openclaw/bridge-upstream-rpc";
import { logger } from "@octogee/core/http/logging";
import { internalFetch } from "@octogee/core/internal-fetch";
import { trustedBrokerBaseUrl } from "@octogee/core/trusted-broker-url";
import { isValidModelRef } from "@octogee/shared/types/agent-models";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import { isMattermostPostId } from "@octogee/shared/types/mattermost-session-route";

type SessionTarget = {
  key: string;
  agentId: string;
};

type FastMode = boolean | "auto" | "ultrafast";
type SessionSettingsPatch = { model?: string | null; thinkingLevel?: string | null; fastMode?: FastMode | null };

interface NativeModelControls {
  thinkingLevels?: { id: string; label: string }[];
  thinkingDefault?: string;
  effectiveFastMode?: FastMode;
}

interface NativeSessionModel extends NativeModelControls {
  modelProvider?: string;
  model?: string;
  modelOverrideSource?: string;
  modelSelectionLocked?: boolean;
  thinkingLevel?: string;
}

interface NativeModelChoice extends NativeModelControls {
  id: string;
  provider: string;
  name: string;
  providerName?: string;
  contextWindow?: number;
  available?: boolean;
  manualSelectionAllowed?: boolean;
  supportsFastMode?: boolean;
  serviceTiers?: string[];
}

function currentModel(session: NativeSessionModel | null) {
  return {
    model: session?.modelProvider && session.model ? `${session.modelProvider}/${session.model}` : null,
    inherited: session?.modelOverrideSource !== "user",
    locked: session?.modelSelectionLocked === true,
    thinkingLevel: session?.thinkingLevel ?? session?.thinkingDefault ?? null,
    thinkingLevels: session?.thinkingLevels,
    fastMode: session?.effectiveFastMode ?? null,
  };
}

async function describeSessionRecord(rpc: UpstreamRpcClient, session: SessionTarget) {
  const response = await rpc.call<{ session: NativeSessionModel | null }>("sessions.describe", session);
  if (!response.ok) throw new Error(response.reason);
  return { hasSession: response.result.session !== null, state: currentModel(response.result.session) };
}

async function describeSession(rpc: UpstreamRpcClient, session: SessionTarget) {
  return (await describeSessionRecord(rpc, session)).state;
}

function projectModelChoice(choice: NativeModelChoice) {
  const ref = `${choice.provider}/${choice.id}`;
  if (!isValidModelRef(ref)) return [];
  return [{
    value: ref,
    label: choice.name,
    provider: choice.provider,
    providerName: choice.providerName,
    contextWindow: choice.contextWindow,
    disabled: choice.available === false || choice.manualSelectionAllowed === false,
    thinkingLevels: choice.thinkingLevels,
    thinkingDefault: choice.thinkingDefault,
    effectiveFastMode: choice.effectiveFastMode,
    supportsFastMode: choice.supportsFastMode,
    serviceTiers: choice.serviceTiers,
  }];
}

type LockedModelAllowance = {
  ref: string;
  label: string;
};

async function readChatModels(rpc: UpstreamRpcClient, session: SessionTarget) {
  const [catalog, current] = await Promise.all([
    rpc.call<{ models: NativeModelChoice[] }>("models.list", {
      view: "configured", agentId: session.agentId, sessionKey: session.key,
    }),
    describeSession(rpc, session),
  ]);
  if (!catalog.ok) throw new Error(catalog.reason);
  return { ...current, agentId: session.agentId, options: catalog.result.models.flatMap(projectModelChoice) };
}

async function readFreeChatModel(
  rpc: UpstreamRpcClient,
  session: SessionTarget,
  allowance: LockedModelAllowance,
) {
  const initial = await describeSessionRecord(rpc, session);
  let current = initial.state;
  if (initial.hasSession && current.model !== allowance.ref) {
    const update = await rpc.call("sessions.patch", { ...session, model: allowance.ref });
    if (!update.ok) throw new Error(update.reason);
    current = await describeSession(rpc, session);
    if (current.model !== allowance.ref) {
      throw new Error("Free session model update was not applied");
    }
  }
  return {
    ...current,
    agentId: session.agentId,
    model: allowance.ref,
    locked: true,
    freeAllowance: true,
    options: [{ value: allowance.ref, label: allowance.label }],
  };
}

async function writeChatModel(rpc: UpstreamRpcClient, session: SessionTarget, patch: SessionSettingsPatch, res: Response) {
  const result = await rpc.call("sessions.patch", { ...session, ...patch });
  if (result.ok) {
    res.json(await describeSession(rpc, session));
    return;
  }
  if (result.error?.code !== "INVALID_REQUEST") throw new Error(result.reason);
  res.status(409).json({ error: "The agent could not use those settings in this conversation." });
}

function isReasoningEffort(value: unknown): value is string {
  return typeof value === "string" && /^[a-z][a-z0-9-]{0,31}$/u.test(value);
}

function isFastMode(value: unknown): value is FastMode {
  return typeof value === "boolean" || value === "auto" || value === "ultrafast";
}

function readSettingsPatch(body: unknown): SessionSettingsPatch | null {
  if (!body || typeof body !== "object" || Array.isArray(body)) return null;
  const { model, thinkingLevel, fastMode } = body as Record<string, unknown>;
  const patch: SessionSettingsPatch = {};
  if (model !== undefined) {
    if (model !== null && !isValidModelRef(model)) return null;
    patch.model = model;
  }
  if (thinkingLevel !== undefined) {
    if (thinkingLevel !== null && !isReasoningEffort(thinkingLevel)) return null;
    patch.thinkingLevel = thinkingLevel;
  }
  if (fastMode !== undefined) {
    if (fastMode !== null && !isFastMode(fastMode)) return null;
    patch.fastMode = fastMode;
  }
  return Object.keys(patch).length ? patch : null;
}

function parseLockedModel(value: unknown): LockedModelAllowance | null {
  if (value === null) return null;
  if (
    !value ||
    typeof value !== "object" ||
    !isValidModelRef((value as { ref?: unknown }).ref) ||
    typeof (value as { label?: unknown }).label !== "string" ||
    !(value as { label: string }).label
  ) {
    throw new Error("Conversation model allowance unavailable");
  }
  return {
    ref: (value as { ref: string }).ref,
    label: (value as { label: string }).label,
  };
}

async function lookupConversation(gatewayId: string, uid: string, channelId: string, threadRootPostId?: string) {
  const brokerUrl = process.env.OPENCLAW_RUNTIME_BROKER_URL;
  if (!brokerUrl) throw new Error("OpenClaw runtime broker unavailable");
  const base = trustedBrokerBaseUrl(brokerUrl, process.env);
  const response = await internalFetch(`${base}/internal/openclaw/activity/conversation-access`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ gatewayId, uid, channelId, threadRootPostId, includeModelAccess: true }),
    redirect: "error",
  }, { requireProjectedToken: true, timeoutMs: 5000 });
  if (response.status === 403 || response.status === 404) return null;
  if (!response.ok) throw new Error(`OpenClaw conversation authorization returned ${response.status}`);
  const scope = await response.json() as ActivityConversation & { lockedModel?: unknown };
  if (scope.ownerUid !== uid || scope.gatewayId !== gatewayId || scope.channelId !== channelId ||
    scope.threadRootPostId !== threadRootPostId) return null;
  const lockedModel = parseLockedModel(scope.lockedModel);
  return { session: { key: scope.sessionKey, agentId: scope.expectedAgentId }, lockedModel };
}

function readModelRequest(req: Request, res: Response) {
  const { gatewayId } = req.params;
  if (!isValidGatewayId(gatewayId) || gatewayId !== process.env.GATEWAY_ID) {
    res.status(404).json({ error: "Chat model controls are unavailable here." });
    return null;
  }
  const { channelId, threadRootPostId } = req.query;
  if (!isMattermostPostId(channelId) || (threadRootPostId !== undefined && !isMattermostPostId(threadRootPostId))) {
    res.status(400).json({ error: "Select a valid conversation." });
    return null;
  }
  const switching = req.method === "POST";
  const patch = switching ? readSettingsPatch(req.body) : null;
  if (switching && !patch) {
    res.status(400).json({ error: "Select valid model, speed, or reasoning settings." });
    return null;
  }
  return { gatewayId, channelId, threadRootPostId, patch };
}

export async function chatModel(req: Request, res: Response): Promise<void> {
  const input = readModelRequest(req, res);
  if (!input) return;
  const { gatewayId, channelId, threadRootPostId, patch } = input;
  try {
    const access = await lookupConversation(gatewayId, req.uid!, channelId, threadRootPostId);
    if (!access) {
      res.status(403).json({ error: "Model selection is unavailable for this conversation." });
      return;
    }
    const { session, lockedModel } = access;
    res.set("Cache-Control", "no-store");
    if (lockedModel && patch) {
      res.status(402).json({ error: "Model selection is locked on the Free allowance." });
      return;
    }
    const ws = await openAuthenticatedUpstream({
      gatewayId, url: process.env.OPENCLAW_GATEWAY_URL ?? "http://127.0.0.1:18789", timeoutMs: 5000,
    });
    const rpc = attachUpstreamRpcClient(ws);
    try {
      if (patch) await writeChatModel(rpc, session, patch, res);
      else if (lockedModel) res.json(await readFreeChatModel(rpc, session, lockedModel));
      else res.json(await readChatModels(rpc, session));
    } finally {
      rpc.dispose();
      ws.close();
    }
  } catch (error) {
    logger.warn("Chat model request failed", { gatewayId, error: error instanceof Error ? error.message : String(error) });
    res.status(503).json({ error: patch
      ? "Could not confirm the change. Reopen the dial to check the current settings."
      : "Could not load models. Open the picker to try again." });
  }
}
