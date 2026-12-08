import { brokerRequestLimit } from "../../middleware/broker-request-limit.js";
import type { PlatformUserRecord, PlatformStateRepositories, Stored } from "@octogee/core/platform-state";
import { isIP } from "node:net";
import { Router, type Request, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { isValidUsername } from "@octogee/shared/types/identity";
import type { WebResearchExtractInput, WebResearchSearchInput } from "../../lib/web-research-service.js";
import { WebResearchError } from "@octogee/core/model-broker/web-research-error";
import { isPublicIp } from "../../lib/link-unfurl.js";
import type { OwnerWorkspaceTurnVerifier } from "../../lib/openclaw-owner-turn.js";
import { FORBIDDEN, type GatewayBinding, assignedUser, boundGateway, findAssignedUidBySlug, findAssignedUserByAgentId } from "./auth.js";
import type { ChatBrokerIdentity, ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { objectBody, runBrokered, userCarriesAgentId, validAgentId } from "./shared.js";

function validIdentityEmoji(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0 && value.length <= 32;
}

async function requireAssignedAgentWorkspace(
  deps: Pick<ResolvedFleetBrokerRouteDeps, "store">,
  req: Request,
  res: Response,
): Promise<{
  bound: GatewayBinding;
  agentId: string;
  uid: string;
  slug: string;
  userRecord: Stored<PlatformUserRecord>;
} | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const body = objectBody(req);
  const slug = typeof body.workspaceSlug === "string" ? body.workspaceSlug : "";
  if (!isValidUsername(slug)) {
    res.status(400).json({ error: "invalid_workspace_slug" });
    return null;
  }
  const agentId = validAgentId(body.agentId);
  if (!agentId) {
    res.status(400).json({ error: "invalid_agent_id" });
    return null;
  }
  const uid = await findAssignedUidBySlug(deps.store, bound.gatewayId, slug);
  if (!uid) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const userRecord = await assignedUser(deps.store, bound.gatewayId, uid);
  if (!userRecord || !userCarriesAgentId(userRecord, agentId)) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return { bound, agentId, uid, slug, userRecord };
}

async function verifyOwnerWorkspaceTurnFailClosed(
  verify: OwnerWorkspaceTurnVerifier,
  input: Parameters<OwnerWorkspaceTurnVerifier>[0],
  operation: string,
): Promise<boolean> {
  try {
    return await verify(input);
  } catch (error) {
    logger.error("[fleet-broker] owner turn verification failed", {
      operation,
      gatewayId: input.gatewayId,
      agentId: input.agentId,
      err: error,
    });
    return false;
  }
}

// A chat-broker caller is validated in three layers:
// gateway binding (boundGateway) -> workspace assigned to that gateway ->
// exact workspace-owner turn proof -> user PAT resolution.
function validChatBrokerSiteUrl(value: unknown): string | null {
  return typeof value === "string" && /^https?:\/\//.test(value) ? value : null;
}

function forbiddenChatIdentityCode(code: unknown): boolean {
  return code === "foreign-agent" ||
    code === "no-builder-pat" ||
    code === "no-coach-identity" ||
    code === "no-project-pat" ||
    code === "project-archived";
}

function respondChatIdentityError(res: Response, error: unknown): boolean {
  const code = (error as { code?: unknown }).code;
  if (code === "invalid-agent") {
    res.status(400).json({ error: "invalid_agent_id", code });
    return true;
  }
  if (!forbiddenChatIdentityCode(code)) return false;
  res.status(403).json({ error: "forbidden", code });
  return true;
}

async function assignedChatOwnerTurnAllowed(input: {
  deps: ResolvedFleetBrokerRouteDeps;
  req: Request;
  gatewayId: string;
  uid: string;
  userRecord: PlatformUserRecord | null;
  agentId: string;
}): Promise<boolean> {
  if (!input.userRecord || !userCarriesAgentId(input.userRecord, input.agentId)) return false;
  return verifyOwnerWorkspaceTurnFailClosed(input.deps.verifyOwnerWorkspaceTurn, {
    req: input.req,
    gatewayId: input.gatewayId,
    agentId: input.agentId,
    ownerUid: input.uid,
    owner: input.userRecord,
  }, "agent-chat");
}

async function requireAssignedChatIdentity(
  deps: ResolvedFleetBrokerRouteDeps,
  req: Request,
  res: Response,
): Promise<{ identity: ChatBrokerIdentity; slug: string } | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const body = objectBody(req);
  const slug = typeof body.workspaceSlug === "string" ? body.workspaceSlug : "";
  if (!isValidUsername(slug)) {
    res.status(400).json({ error: "invalid_workspace_slug" });
    return null;
  }
  const agentId = validAgentId(body.agentId);
  if (!agentId) {
    res.status(400).json({ error: "invalid_agent_id" });
    return null;
  }
  const siteUrl = validChatBrokerSiteUrl(body.siteUrl);
  if (!siteUrl) {
    res.status(400).json({ error: "invalid_site_url" });
    return null;
  }
  const uid = await findAssignedUidBySlug(deps.store, bound.gatewayId, slug);
  if (!uid) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const userRecord = await assignedUser(deps.store, bound.gatewayId, uid);
  if (!await assignedChatOwnerTurnAllowed({
    deps,
    req,
    gatewayId: bound.gatewayId,
    uid,
    userRecord,
    agentId,
  })) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  try {
    const resolved = await deps.resolveChatIdentity(deps, { uid, slug, agentId });
    return {
      slug,
      identity: {
        pat: resolved.pat,
        defaultAgentMmUserId: resolved.defaultAgentMmUserId,
        unread: resolved.unread,
        slug,
        siteUrl,
        ...(resolved.canReadChannel
          ? { canReadChannel: resolved.canReadChannel }
          : {}),
        ...(resolved.includeArchivedProjectHistory === true
          ? { includeArchivedProjectHistory: true as const }
          : {}),
      },
    };
  } catch (err) {
    if (respondChatIdentityError(res, err)) return null;
    throw err;
  }
}

async function respondChatBrokerError(res: Response, err: unknown): Promise<void> {
  const { chatBrokerErrorStatus } = await import(
    "../../lib/chat-broker/execute.js"
  );
  const { status, code } = chatBrokerErrorStatus(err);
  res.status(status).json({
    error: err instanceof Error ? err.message : String(err),
    code,
  });
}

function optionalString(value: unknown): string | undefined {
  return typeof value === "string" && value.length > 0 ? value : undefined;
}

function optionalInt(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) ? Math.trunc(value) : undefined;
}

function boundedString(value: unknown, min: number, max: number): string | null {
  if (typeof value !== "string") return null;
  const trimmed = value.trim();
  return trimmed.length >= min && trimmed.length <= max ? trimmed : null;
}

function boundedInteger(value: unknown, min: number, max: number): number | undefined {
  return typeof value === "number" && Number.isInteger(value) && value >= min && value <= max
    ? value
    : undefined;
}

function enumValue<T extends string>(value: unknown, values: readonly T[]): T | undefined {
  return typeof value === "string" && values.includes(value as T) ? (value as T) : undefined;
}

function stringList(value: unknown, maxItems: number, maxLength: number): string[] | undefined {
  if (value === undefined) return undefined;
  if (!Array.isArray(value) || value.length > maxItems) return undefined;
  const items = value.map((item) => boundedString(item, 1, maxLength));
  return items.every((item): item is string => item !== null) ? items : undefined;
}

function publicHttpUrl(value: unknown): string | null {
  const raw = boundedString(value, 1, 4_096);
  if (!raw) return null;
  try {
    const parsed = new URL(raw);
    if ((parsed.protocol !== "http:" && parsed.protocol !== "https:") || parsed.username || parsed.password) {
      return null;
    }
    const host = parsed.hostname.replace(/^\[|\]$/g, "").toLowerCase();
    const internalName = host === "localhost" || host.endsWith(".localhost") || host.endsWith(".internal");
    const nonPublicIp = isIP(host) !== 0 && !isPublicIp(host);
    return internalName || nonPublicIp ? null : parsed.toString();
  } catch {
    return null;
  }
}

function httpUrls(value: unknown): string[] | null {
  if (!Array.isArray(value) || value.length < 1 || value.length > 20) return null;
  const urls = value.map(publicHttpUrl);
  return urls.every((url): url is string => url !== null) ? urls : null;
}

type WebAgentAttribution = {
  gatewayId: string;
  ownerUid: string;
  agentId: string;
  requestId: string;
};

type WebSearchInputResult =
  | { input: WebResearchSearchInput }
  | { error: "invalid_query" | "invalid_provider" | "invalid_search_options" };

function optionalField<K extends string, V>(
  key: K,
  value: V | null | undefined,
): Partial<Record<K, V>> {
  return value === null || value === undefined ? {} : { [key]: value } as Record<K, V>;
}

function braveWebSearchInput(
  body: Record<string, unknown>,
  assigned: WebAgentAttribution,
  query: string,
): WebSearchInputResult {
  const count = boundedInteger(body.count, 1, 10);
  const country = boundedString(body.country, 2, 2);
  const searchLang = boundedString(body.searchLang, 2, 10);
  const uiLang = boundedString(body.uiLang, 2, 10);
  const freshness = enumValue(body.freshness, ["day", "week", "month", "year"] as const);
  const invalid =
    (body.count !== undefined && count === undefined) ||
    (body.country !== undefined && country === null) ||
    (body.searchLang !== undefined && searchLang === null) ||
    (body.uiLang !== undefined && uiLang === null) ||
    (body.freshness !== undefined && freshness === undefined);
  if (invalid) return { error: "invalid_search_options" };
  return {
    input: {
      ...assigned,
      provider: "brave",
      query,
      ...optionalField("count", count),
      ...optionalField("country", country?.toUpperCase()),
      ...optionalField("searchLang", searchLang),
      ...optionalField("uiLang", uiLang),
      ...optionalField("freshness", freshness),
    },
  };
}

function tavilyWebSearchInput(
  body: Record<string, unknown>,
  assigned: WebAgentAttribution,
  query: string,
): WebSearchInputResult {
  const maxResults = boundedInteger(body.maxResults, 1, 20);
  const includeDomains = stringList(body.includeDomains, 20, 253);
  const excludeDomains = stringList(body.excludeDomains, 20, 253);
  const invalid =
    (body.maxResults !== undefined && maxResults === undefined) ||
    (body.includeDomains !== undefined && includeDomains === undefined) ||
    (body.excludeDomains !== undefined && excludeDomains === undefined);
  if (invalid) return { error: "invalid_search_options" };
  const searchDepth = enumValue(body.searchDepth, ["basic", "advanced"] as const);
  const topic = enumValue(body.topic, ["general", "news", "finance"] as const);
  const timeRange = enumValue(body.timeRange, ["day", "week", "month", "year"] as const);
  return {
    input: {
      ...assigned,
      provider: "tavily",
      query,
      ...optionalField("searchDepth", searchDepth),
      ...optionalField("topic", topic),
      ...optionalField("maxResults", maxResults),
      ...optionalField("timeRange", timeRange),
      ...optionalField("includeDomains", includeDomains),
      ...optionalField("excludeDomains", excludeDomains),
    },
  };
}

function webSearchInput(
  body: Record<string, unknown>,
  assigned: WebAgentAttribution,
): WebSearchInputResult {
  const query = boundedString(body.query, 2, 500);
  if (!query) return { error: "invalid_query" };
  const provider = enumValue(body.provider, ["brave", "tavily"] as const);
  if (!provider) return { error: "invalid_provider" };
  return provider === "brave"
    ? braveWebSearchInput(body, assigned, query)
    : tavilyWebSearchInput(body, assigned, query);
}

async function assignedWebAgent(
  store: PlatformStateRepositories,
  req: Request,
  res: Response,
): Promise<WebAgentAttribution | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const body = objectBody(req);
  const agentId = validAgentId(body.agentId);
  const requestId = boundedString(body.requestId, 1, 200);
  if (!agentId) {
    res.status(400).json({ error: "invalid_agent_id" });
    return null;
  }
  if (!requestId) {
    res.status(400).json({ error: "invalid_request_id" });
    return null;
  }
  const assigned = await findAssignedUserByAgentId(store, bound.gatewayId, agentId);
  if (!assigned) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return { gatewayId: bound.gatewayId, ownerUid: assigned.uid, agentId, requestId };
}

function respondWebResearchError(res: Response, error: unknown): void {
  if (error instanceof WebResearchError) {
    res.status(error.status).json({ error: error.message, code: error.code });
    return;
  }
  logger.error("web research broker failed", { error });
  res.status(502).json({ error: "Web research provider failed", code: "provider_error" });
}

export function installAgentRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { renderAvatar, records } = deps;

  router.post("/agent/chat-search", async (req, res) => {
    const assigned = await requireAssignedChatIdentity(deps, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    const query = typeof body.query === "string" ? body.query.trim() : "";
    if (query.length < 2) {
      res.status(400).json({ error: "invalid_query" });
      return;
    }
    try {
      const payload = await deps.executeChatSearch(assigned.identity, {
        query,
        scope: body.scope === "current_channel" ? "current_channel" : "all_visible",
        limit: optionalInt(body.limit),
        currentChannelId: optionalString(body.currentChannelId),
      });
      res.json(payload);
    } catch (err) {
      await respondChatBrokerError(res, err);
    }
  });

  router.post("/agent/chat-history", async (req, res) => {
    const assigned = await requireAssignedChatIdentity(deps, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    try {
      const payload = await deps.executeChatHistory(assigned.identity, {
        channel: optionalString(body.channel),
        direction: optionalString(body.direction),
        cursor: optionalString(body.cursor),
        limit: optionalInt(body.limit),
        fromUsername: optionalString(body.fromUsername),
        currentChannelId: optionalString(body.currentChannelId),
      });
      res.json(payload);
    } catch (err) {
      await respondChatBrokerError(res, err);
    }
  });

  router.post("/agent/web-search", async (req, res) => {
    const assigned = await assignedWebAgent(deps.store, req, res);
    if (!assigned) return;
    const parsed = webSearchInput(objectBody(req), assigned);
    if ("error" in parsed) {
      res.status(400).json({ error: parsed.error });
      return;
    }
    try {
      res.json(await deps.webResearch.search(parsed.input));
    } catch (error) {
      respondWebResearchError(res, error);
    }
  });

  router.post("/agent/web-extract", async (req, res) => {
    const assigned = await assignedWebAgent(deps.store, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    const urls = httpUrls(body.urls);
    if (!urls) {
      res.status(400).json({ error: "invalid_urls" });
      return;
    }
    const query = body.query === undefined ? undefined : boundedString(body.query, 1, 500);
    if (body.query !== undefined && !query) {
      res.status(400).json({ error: "invalid_query" });
      return;
    }
    const extractDepth = enumValue(body.extractDepth, ["basic", "advanced"] as const);
    if (body.extractDepth !== undefined && !extractDepth) {
      res.status(400).json({ error: "invalid_extract_depth" });
      return;
    }
    const input: WebResearchExtractInput = {
      ...assigned,
      urls,
      ...(query ? { query } : {}),
      ...(extractDepth ? { extractDepth } : {}),
    };
    try {
      res.json(await deps.webResearch.extract(input));
    } catch (error) {
      respondWebResearchError(res, error);
    }
  });

  router.post("/agent/set-coach-identity", brokerRequestLimit(240), async (req, res) => {
    const assigned = await requireAssignedAgentWorkspace(deps, req, res);
    if (!assigned) return;
    if (!await verifyOwnerWorkspaceTurnFailClosed(deps.verifyOwnerWorkspaceTurn, {
      req,
      gatewayId: assigned.bound.gatewayId,
      agentId: assigned.agentId,
      ownerUid: assigned.uid,
      owner: assigned.userRecord,
    }, "set-coach-identity")) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const body = objectBody(req);

    const patch: { name?: string; persona?: string; emoji?: string; avatarPng?: Buffer } = {};
    const name = typeof body.name === "string" ? body.name.trim() : "";
    if (name) {
      if (name.length > 80) {
        res.status(400).json({ error: "invalid_name" });
        return;
      }
      patch.name = name;
    }
    if (body.emoji !== undefined) {
      if (!validIdentityEmoji(body.emoji)) {
        res.status(400).json({ error: "invalid_emoji" }); return;
      }
      patch.emoji = body.emoji.trim();
    }
    const vibe = typeof body.vibe === "string" ? body.vibe : body.persona;
    if (typeof vibe === "string") {
      if (vibe.length > 2000) {
        res.status(400).json({ error: "invalid_persona" });
        return;
      }
      patch.persona = vibe;
    }
    if (typeof body.avatarBase64 === "string" && body.avatarBase64) {
      const raw = Buffer.from(body.avatarBase64, "base64");
      try {
        patch.avatarPng = await renderAvatar(raw);
      } catch {
        res.status(400).json({ error: "invalid_avatar" });
        return;
      }
    }
    if (Object.keys(patch).length === 0) {
      res.status(400).json({ error: "empty_identity" });
      return;
    }

    await runBrokered(res, async () => {
      const updated = await records.agentIdentity.sync(assigned.uid, {
        name: patch.name,
        persona: patch.persona,
        ...(patch.emoji !== undefined ? { emoji: patch.emoji } : {}),
        avatarPng: patch.avatarPng,
      }, { slug: assigned.slug });
      res.json({ updated });
    });
  });
}
