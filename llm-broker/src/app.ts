import { once } from "node:events";
import * as crypto from "node:crypto";
import express, { type Request, type Response as ExpressResponse, type NextFunction } from "express";
import { rateLimit } from "express-rate-limit";

import type {
  ModelBrokerProviderKeyResolver,
  ModelBrokerProviderKey,
  ModelBrokerProviderKeySource,
} from "./provider-keys.js";
import type {
  ModelBrokerProvider,
  ModelBrokerTokenLookup,
  ModelBrokerTokenRecord,
  ModelBrokerTokenStore,
} from "@octogee/core/model-broker/tokens";
import type { FundedBudgetInterruptionHandler } from "@octogee/core/model-broker/budget";
import {
  MissingOwnerModelBrokerGrantError,
  type LiveOwnerGrantResolver,
  type OwnerModelBrokerGrant,
} from "@octogee/core/model-broker/limits";
import {
  estimateModelBrokerCost,
  isUnknownAnthropicPricingModel,
  isUnknownOpenAiPricingModel,
  isUnknownOpenRouterPricingModel,
  mergeAnthropicUsage,
  normalizeAnthropicUsage,
  resolvedChargeUsd,
  resolveRecordedCost,
  totalTokens,
  windowOwnerKey,
  type AnthropicCacheWriteTtl,
  type AnthropicTokenUsage,
  type ModelBrokerUsageRecordInput,
  type ModelBrokerUsageStore,
} from "@octogee/core/model-broker/usage";
import type { ResolvedHouseModel } from "@octogee/shared/types/platform-config";
import {
  InFlightSpendReservationTracker,
  estimateRequestReservationUsd,
  spendWindowGate,
  type DegradeOutcome,
  type GateDecision,
  type GateDecisionAllowed,
  type GateDecisionDenied,
  type InFlightSpendReservation,
  type RailGateContext,
} from "@octogee/core/model-broker/gate";
import {
  CHARGE_AT_COST,
  type ModelBrokerRail,
  type ModelBrokerRailRegistry,
  type RailCharge,
  type RailMeter,
} from "@octogee/core/model-broker/rails";
import type { ModelBrokerOwnerAccessResolver, ModelBrokerOwnerResolver } from "./owner-access.js";
import { modelCatalogEntryFor, modelCatalogForProvider } from "@octogee/shared/types/model-catalog";
import {
  VertexRequestError,
  computeVertexCost,
  translateVertexChatCompletionsRequest,
  translateVertexMessagesRequest,
  vertexModelsList,
  vertexOpenAiUpstreamUrl,
  vertexUpstreamUrl,
  type VertexModelPriceTable,
  type VertexProviderConfig,
} from "./vertex.js";

export interface VertexBrokerConfig extends VertexProviderConfig {
  accessToken: () => Promise<string>;
}

export interface PreAuthRateLimitConfig {
  capacity?: number;
  refillPerSecond?: number;
  invalidCapacity?: number;
  invalidRefillPerSecond?: number;
  maxBuckets?: number;
}

export interface LlmBrokerAppDeps {
  store: Pick<
    ModelBrokerTokenStore,
    | "lookupToken"
    | "lookupTokenUncached"
    | "hasValidCachedToken"
    | "invalidateToken"
    | "invalidateTokenHash"
  >;
  usageStore?: ModelBrokerUsageStore;
  providerKeys: Partial<Record<ModelBrokerProvider, string | undefined>>;
  providerKeyResolver?: ModelBrokerProviderKeyResolver;
  vertex?: VertexBrokerConfig;
  upstreamBaseUrl?: string;
  providerUpstreamBaseUrls?: Partial<Record<ModelBrokerProvider, string | undefined>>;
  houseModel?: string;
  providerHouseModels?: Partial<Record<ModelBrokerProvider, string | undefined>>;
  vertexGeminiHouseModel?: string;
  resolveHouseModel?: () => Promise<ResolvedHouseModel | null>;
  requireHouseModelProvider?: boolean;
  fetchImpl?: typeof fetch;
  upstreamHeaderTimeoutMs?: number;
  now?: () => number;
  bodyLimit?: string;
  onMeteringError?: (err: unknown) => void;
  resolveGrant?: LiveOwnerGrantResolver;
  requireOwnerGrants?: boolean;
  resolveOwnerAccess?: ModelBrokerOwnerAccessResolver | ModelBrokerOwnerResolver;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
  onBudgetInterruption?: FundedBudgetInterruptionHandler;
  rails: ModelBrokerRailRegistry;
  controlRouter?: express.Router;
  inFlightReservations?: InFlightSpendReservationTracker;
  hotPathCacheTtlMs?: number;
  hotPathCacheMaxEntries?: number;
  preAuthRateLimit?: PreAuthRateLimitConfig;
}

const DEFAULT_ANTHROPIC_UPSTREAM_BASE_URL = "https://api.anthropic.com";
const DEFAULT_OPENROUTER_UPSTREAM_BASE_URL = "https://openrouter.ai/api";
const DEFAULT_OPENAI_UPSTREAM_BASE_URL = "https://api.openai.com";
const DEFAULT_HOUSE_MODEL = "claude-haiku-4-5";
const DEFAULT_OPENROUTER_HOUSE_MODEL = "z-ai/glm-5.2";
const DEFAULT_OPENAI_HOUSE_MODEL = "gpt-6-luna";
const DEFAULT_VERTEX_HOUSE_MODEL = "claude-haiku-4-5@20251001";
const DEFAULT_VERTEX_GEMINI_HOUSE_MODEL = "gemini-3.1-flash-lite";
const PLATFORM_OPENAI_EMBEDDING_MODEL = "text-embedding-3-small";
const DEFAULT_BODY_LIMIT = "32mb";
const DEFAULT_UPSTREAM_HEADER_TIMEOUT_MS = 120_000;
const MAX_SSE_METERING_BUFFER_CHARS = 1_000_000;
const DEFAULT_PRE_AUTH_CAPACITY = 300;
const DEFAULT_PRE_AUTH_REFILL_PER_SECOND = 100;
const DEFAULT_PRE_AUTH_INVALID_CAPACITY = 30;
const DEFAULT_PRE_AUTH_INVALID_REFILL_PER_SECOND = 1;
const DEFAULT_PRE_AUTH_MAX_BUCKETS = 10_000;
const CHARS_PER_FALLBACK_TOKEN = 4;
const TOKEN_GATEWAY_PREFIX_RE = /^ogk_([a-zA-Z0-9-]+)_/;

class UpstreamHeaderTimeoutError extends Error {
  constructor() {
    super("llm broker upstream timed out");
    this.name = "UpstreamHeaderTimeoutError";
  }
}

class ClientDisconnectedError extends Error {
  constructor() {
    super("llm broker client disconnected");
    this.name = "ClientDisconnectedError";
  }
}

interface TokenBucketState {
  tokens: number;
  updatedAt: number;
}

class BoundedTokenBucket {
  private readonly capacity: number;
  private readonly refillPerSecond: number;
  private readonly maxBuckets: number;
  private readonly buckets = new Map<string, TokenBucketState>();

  constructor(input: { capacity: number; refillPerSecond: number; maxBuckets: number }) {
    this.capacity = Math.max(1, input.capacity);
    this.refillPerSecond = Math.max(0.001, input.refillPerSecond);
    this.maxBuckets = Math.max(1, Math.floor(input.maxBuckets));
  }

  private refill(key: string, nowMs: number): TokenBucketState {
    const existing = this.buckets.get(key);
    if (!existing) {
      return { tokens: this.capacity, updatedAt: nowMs };
    }
    const elapsedSeconds = Math.max(0, (nowMs - existing.updatedAt) / 1_000);
    return {
      tokens: Math.min(this.capacity, existing.tokens + elapsedSeconds * this.refillPerSecond),
      updatedAt: nowMs,
    };
  }

  private store(key: string, state: TokenBucketState): void {
    if (this.buckets.has(key)) {
      this.buckets.delete(key);
    } else if (this.buckets.size >= this.maxBuckets) {
      const oldest = this.buckets.keys().next().value;
      if (oldest !== undefined) this.buckets.delete(oldest);
    }
    this.buckets.set(key, state);
  }

  retryAfterSeconds(key: string, nowMs: number): number | null {
    const state = this.refill(key, nowMs);
    if (state.tokens >= 1) return null;
    return Math.max(1, Math.ceil((1 - state.tokens) / this.refillPerSecond));
  }

  take(key: string, nowMs: number): { allowed: boolean; retryAfterSeconds: number } {
    const state = this.refill(key, nowMs);
    if (state.tokens < 1) {
      this.store(key, state);
      return {
        allowed: false,
        retryAfterSeconds: Math.max(1, Math.ceil((1 - state.tokens) / this.refillPerSecond)),
      };
    }
    this.store(key, { tokens: state.tokens - 1, updatedAt: nowMs });
    return { allowed: true, retryAfterSeconds: 0 };
  }
}

const ALLOWED_ANTHROPIC_ENDPOINTS = new Set([
  "GET /v1/models",
  "POST /v1/messages",
  "POST /v1/messages/count_tokens",
]);

const CHAT_COMPLETIONS_PATH = "/v1/chat/completions";

const ALLOWED_OPENROUTER_ENDPOINTS = new Set([
  "GET /v1/models",
  `POST ${CHAT_COMPLETIONS_PATH}`,
]);

const ALLOWED_VERTEX_ENDPOINTS = new Set([
  "GET /v1/models",
  "POST /v1/messages",
  `POST ${CHAT_COMPLETIONS_PATH}`,
]);

const ALLOWED_OPENAI_MODEL_ENDPOINTS = new Set([
  "GET /v1/models",
  `POST ${CHAT_COMPLETIONS_PATH}`,
  "POST /v1/responses",
]);

const ALLOWED_OPENAI_EMBEDDING_ENDPOINTS = new Set([
  "POST /v1/embeddings",
]);

const ALLOWED_LLM_ENDPOINTS = new Set([
  ...ALLOWED_ANTHROPIC_ENDPOINTS,
  ...ALLOWED_OPENROUTER_ENDPOINTS,
  ...ALLOWED_OPENAI_MODEL_ENDPOINTS,
  ...ALLOWED_OPENAI_EMBEDDING_ENDPOINTS,
]);

const FORBIDDEN_RESPONSE_HEADERS = new Set([
  "connection",
  "content-encoding",
  "content-length",
  "keep-alive",
  "proxy-authenticate",
  "proxy-authorization",
  "te",
  "trailer",
  "transfer-encoding",
  "upgrade",
]);

const PASSTHROUGH_REQUEST_HEADERS = new Set([
  "accept",
  "anthropic-beta",
  "anthropic-version",
  "content-type",
  "user-agent",
]);

function trimTrailingSlash(value: string): string {
  let out = value.trim();
  while (out.endsWith("/")) out = out.slice(0, -1);
  return out;
}

function configuredString(...values: (string | undefined)[]): string {
  for (const value of values) {
    const trimmed = value?.trim();
    if (trimmed) return trimmed;
  }
  return "";
}

function authToken(req: Request): string {
  const xApiKey = req.get("x-api-key");
  if (xApiKey?.trim()) return xApiKey.trim();
  const auth = req.get("authorization") ?? "";
  const [scheme, ...rest] = auth.split(" ");
  if (scheme?.toLowerCase() !== "bearer") return "";
  return rest.join(" ").trim();
}

function requestUrl(req: Request): URL {
  return new URL(req.originalUrl, "https://llm-broker.local");
}

function allowedEndpoint(req: Request, url: URL): boolean {
  return ALLOWED_LLM_ENDPOINTS.has(`${req.method.toUpperCase()} ${url.pathname}`);
}

const ALLOWED_ENDPOINTS_BY_PROVIDER: Record<ModelBrokerProvider, ReadonlySet<string>> = {
  anthropic: ALLOWED_ANTHROPIC_ENDPOINTS,
  vertex: ALLOWED_VERTEX_ENDPOINTS,
  openai: ALLOWED_OPENAI_MODEL_ENDPOINTS,
  meta: new Set(["POST /v1/responses"]),
  openrouter: ALLOWED_OPENROUTER_ENDPOINTS,
};

function providerAllowedEndpoint(
  record: ModelBrokerTokenRecord,
  req: Request,
  url: URL,
): boolean {
  const key = `${req.method.toUpperCase()} ${url.pathname}`;
  return record.purpose === "embeddings"
    ? record.provider === "openai" &&
        ALLOWED_OPENAI_EMBEDDING_ENDPOINTS.has(key)
    : ALLOWED_ENDPOINTS_BY_PROVIDER[record.provider].has(key);
}

function upstreamHeaders(req: Request, apiKey: string, provider: ModelBrokerProvider): Headers {
  const headers = new Headers();
  for (const [name, value] of Object.entries(req.headers)) {
    const lower = name.toLowerCase();
    if (!PASSTHROUGH_REQUEST_HEADERS.has(lower)) continue;
    if (Array.isArray(value)) {
      headers.set(name, value.join(", "));
    } else if (typeof value === "string") {
      headers.set(name, value);
    }
  }
  if (provider === "anthropic") {
    headers.set("x-api-key", apiKey);
  } else {
    headers.set("authorization", `Bearer ${apiKey}`);
  }
  return headers;
}

function vertexUpstreamHeaders(req: Request, accessToken: string): Headers {
  const headers = new Headers();
  const accept = req.get("accept");
  if (accept) headers.set("accept", accept);
  headers.set("content-type", "application/json");
  headers.set("authorization", `Bearer ${accessToken}`);
  return headers;
}

function providerConfigured(deps: LlmBrokerAppDeps, provider: ModelBrokerProvider): boolean {
  return provider === "vertex" ? Boolean(deps.vertex) : Boolean(deps.providerKeys[provider]);
}

async function resolveProviderKey(input: {
  record: ModelBrokerTokenRecord;
  providerKeys: Partial<Record<ModelBrokerProvider, string | undefined>>;
  providerKeyResolver?: ModelBrokerProviderKeyResolver;
  vertex?: VertexBrokerConfig;
  bypassCache?: boolean;
}): Promise<ModelBrokerProviderKey | null> {
  if (input.record.provider === "vertex") {
    if (!input.vertex) return null;
    return { apiKey: await input.vertex.accessToken(), source: "platform" };
  }
  if (input.providerKeyResolver) {
    return input.providerKeyResolver({
      provider: input.record.provider,
      record: input.record,
      bypassCache: input.bypassCache,
    });
  }
  const apiKey = input.providerKeys[input.record.provider]?.trim();
  return apiKey ? { apiKey, source: "platform" } : null;
}

type ProviderKeyResolution =
  | { key: ModelBrokerProviderKey }
  | { refusal: "no_key_configured" | "key_resolution_failed" };

async function resolveProviderKeyForRequest(input: {
  record: ModelBrokerTokenRecord;
  providerKeys: Partial<Record<ModelBrokerProvider, string | undefined>>;
  providerKeyResolver?: ModelBrokerProviderKeyResolver;
  vertex?: VertexBrokerConfig;
  bypassCache?: boolean;
  onError: (err: unknown) => void;
}): Promise<ProviderKeyResolution> {
  try {
    const key = await resolveProviderKey({
      record: input.record,
      providerKeys: input.providerKeys,
      providerKeyResolver: input.providerKeyResolver,
      vertex: input.vertex,
      bypassCache: input.bypassCache,
    });
    return key ? { key } : { refusal: "no_key_configured" };
  } catch (err) {
    input.onError(err);
    return { refusal: "key_resolution_failed" };
  }
}

function isEventStream(upstream: globalThis.Response): boolean {
  return (upstream.headers.get("content-type") ?? "").toLowerCase().includes("text/event-stream");
}

function isJson(upstream: globalThis.Response): boolean {
  return (upstream.headers.get("content-type") ?? "").toLowerCase().includes("application/json");
}

function shouldMeter(
  provider: ModelBrokerProvider,
  req: Request,
  url: URL,
  upstream: globalThis.Response,
): boolean {
  if (req.method.toUpperCase() !== "POST" || !upstream.ok) return false;
  if (provider === "anthropic") return url.pathname === "/v1/messages";
  if (provider === "vertex") {
    return url.pathname === "/v1/messages" || url.pathname === CHAT_COMPLETIONS_PATH;
  }
  return (
    url.pathname === CHAT_COMPLETIONS_PATH ||
    (provider === "openai" && ["/v1/embeddings", "/v1/responses"].includes(url.pathname)) ||
    (provider === "meta" && url.pathname === "/v1/responses")
  );
}

function positiveFiniteNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value > 0 ? value : null;
}

function parseMaxOutputTokens(record: Record<string, unknown> | null): number | null {
  return (
    positiveFiniteNumber(record?.max_tokens) ??
    positiveFiniteNumber(record?.max_output_tokens) ??
    positiveFiniteNumber(record?.max_completion_tokens)
  );
}

function readRequestMetadata(body: unknown): {
  model: string | null;
  cacheWriteTtl: AnthropicCacheWriteTtl;
  maxOutputTokens: number | null;
  bodyBytes: number;
} {
  if (!Buffer.isBuffer(body)) {
    return { model: null, cacheWriteTtl: "5m", maxOutputTokens: null, bodyBytes: 0 };
  }
  try {
    const parsed = JSON.parse(body.toString("utf8")) as unknown;
    const record = objectRecord(parsed);
    const model = record?.model;
    return {
      model: typeof model === "string" && model ? model : null,
      cacheWriteTtl: containsOneHourCacheControl(parsed) ? "1h" : "5m",
      maxOutputTokens: parseMaxOutputTokens(record),
      bodyBytes: body.byteLength,
    };
  } catch {
    return { model: null, cacheWriteTtl: "5m", maxOutputTokens: null, bodyBytes: body.byteLength };
  }
}

// Body rewrites preserve the rest of the request (messages, cache_control
// breakpoints, tools): degrade swaps only the top-level `model`; OpenRouter
// chat completions additionally get `usage: {include: true}` so the response
// carries the upstream's own USD accounting — the broker meters that reported
// cost instead of a static table estimate. Returns null on a non-JSON body so
// the caller forwards the original bytes unchanged.
function rewriteRequestBody(input: {
  body: unknown;
  degradeModel: string | null;
  includeOpenRouterUsage: boolean;
}): Buffer | null {
  if (!Buffer.isBuffer(input.body)) return null;
  if (!input.degradeModel && !input.includeOpenRouterUsage) return null;
  try {
    const parsed = JSON.parse(input.body.toString("utf8")) as unknown;
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
    const record = parsed as Record<string, unknown>;
    if (input.degradeModel) record.model = input.degradeModel;
    if (input.includeOpenRouterUsage) record.usage = { include: true };
    return Buffer.from(JSON.stringify(record), "utf8");
  } catch {
    return null;
  }
}

function containsOneHourCacheControl(value: unknown): boolean {
  const stack = [value];
  const seen = new Set<object>();
  while (stack.length) {
    const current = stack.pop();
    if (!current || typeof current !== "object") continue;
    if (seen.has(current)) continue;
    seen.add(current);
    if (Array.isArray(current)) {
      stack.push(...current);
      continue;
    }
    const record = current as Record<string, unknown>;
    const cacheControl = record.cache_control;
    if (cacheControl && typeof cacheControl === "object" && !Array.isArray(cacheControl)) {
      const ttl = (cacheControl as Record<string, unknown>).ttl;
      if (ttl === "1h") return true;
    }
    stack.push(...Object.values(record));
  }
  return false;
}

// Anthropic reports one aggregate cache-creation counter even when a request
// mixes 5m and 1h breakpoints. Pricing all cache creation at 1h when any 1h
// breakpoint appears deliberately over-counts until we have per-block usage.

function copyResponseHeaders(upstream: globalThis.Response, res: ExpressResponse): void {
  upstream.headers.forEach((value, key) => {
    if (!FORBIDDEN_RESPONSE_HEADERS.has(key.toLowerCase())) {
      res.setHeader(key, value);
    }
  });
}

async function writeChunk(
  res: ExpressResponse,
  chunk: Uint8Array,
  signal?: AbortSignal,
): Promise<void> {
  if (signal?.aborted || res.destroyed || res.writableEnded) {
    throw signal?.reason ?? new ClientDisconnectedError();
  }
  if (!res.write(Buffer.from(chunk))) {
    await once(res, "drain", signal ? { signal } : undefined);
  }
}

const ANTHROPIC_USAGE_FIELDS = [
  "input_tokens",
  "output_tokens",
  "cache_creation_input_tokens",
  "cache_read_input_tokens",
] as const;

function invalidAnthropicUsageFields(value: unknown): string[] {
  if (!value || typeof value !== "object" || Array.isArray(value)) return [];
  const data = value as Record<string, unknown>;
  return ANTHROPIC_USAGE_FIELDS.filter((field) => {
    if (!(field in data)) return false;
    const raw = data[field];
    return typeof raw !== "number" || !Number.isFinite(raw) || raw < 0;
  });
}

interface AnthropicPayloadExtraction {
  usage: AnthropicTokenUsage | null;
  model: string | null;
  messageId: string | null;
  invalidUsageFields: string[];
  reportedCostUsd: number | null;
}

type PayloadUsageExtractor = (payload: unknown) => AnthropicPayloadExtraction;

function objectRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

function nonEmptyString(value: unknown): string | null {
  return typeof value === "string" && value ? value : null;
}

function extractAnthropicPayloadUsage(payload: unknown): AnthropicPayloadExtraction {
  const data = objectRecord(payload);
  if (!data) {
    return { usage: null, model: null, messageId: null, invalidUsageFields: [], reportedCostUsd: null };
  }
  const message = objectRecord(data.message);
  const model = data.model ?? message?.model;
  const messageId = data.id ?? message?.id;
  const rawUsage = data.usage ?? message?.usage;
  return {
    usage: normalizeAnthropicUsage(rawUsage),
    model: nonEmptyString(model),
    messageId: nonEmptyString(messageId),
    invalidUsageFields: invalidAnthropicUsageFields(rawUsage),
    reportedCostUsd: null,
  };
}

const OPENAI_USAGE_FIELDS = [
  "prompt_tokens",
  "completion_tokens",
  "total_tokens",
] as const;

function invalidOpenAiUsageFields(value: unknown, fields: readonly string[] = OPENAI_USAGE_FIELDS): string[] {
  if (!value || typeof value !== "object" || Array.isArray(value)) return [];
  const data = value as Record<string, unknown>;
  return fields.filter((field) => {
    if (!(field in data)) return false;
    const raw = data[field];
    return typeof raw !== "number" || !Number.isFinite(raw) || raw < 0;
  });
}

function numberOrZero(value: unknown): number {
  return typeof value === "number" && Number.isFinite(value) && value > 0 ? value : 0;
}

function openAiOutputTokens(data: Record<string, unknown>, includeReasoningTokens: boolean): number {
  const completionTokens = numberOrZero(data.completion_tokens);
  if (!includeReasoningTokens) return completionTokens;
  const completionDetails = objectRecord(data.completion_tokens_details);
  const reasoningTokens = numberOrZero(completionDetails?.reasoning_tokens);
  const promptTokens = numberOrZero(data.prompt_tokens);
  const totalTokenCount = numberOrZero(data.total_tokens);
  const completionIncludesReasoning =
    totalTokenCount > 0 && reasoningTokens > 0 && promptTokens + completionTokens >= totalTokenCount;
  return completionIncludesReasoning ? completionTokens : completionTokens + reasoningTokens;
}

function normalizeOpenAiUsage(
  value: unknown,
  options?: { includeReasoningTokens?: boolean },
): AnthropicTokenUsage | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const data = value as Record<string, unknown>;
  const details = objectRecord(data.prompt_tokens_details);
  const promptTokens = numberOrZero(data.prompt_tokens);
  const cachedTokens = Math.min(promptTokens, numberOrZero(details?.cached_tokens));
  const usage = {
    inputTokens: promptTokens - cachedTokens,
    outputTokens: openAiOutputTokens(data, options?.includeReasoningTokens === true),
    cacheCreationInputTokens: 0,
    cacheReadInputTokens: cachedTokens,
  };
  return totalTokens(usage) > 0 ? usage : null;
}

function reportedUsageCostUsd(rawUsage: Record<string, unknown> | null): number | null {
  const cost = rawUsage?.cost;
  return typeof cost === "number" && Number.isFinite(cost) && cost >= 0 ? cost : null;
}

function extractOpenRouterPayloadUsage(payload: unknown): AnthropicPayloadExtraction {
  const data = objectRecord(payload);
  if (!data) {
    return { usage: null, model: null, messageId: null, invalidUsageFields: [], reportedCostUsd: null };
  }
  const rawUsage = data.usage;
  return {
    usage: normalizeOpenAiUsage(rawUsage),
    model: nonEmptyString(data.model),
    messageId: nonEmptyString(data.id),
    invalidUsageFields: invalidOpenAiUsageFields(rawUsage),
    reportedCostUsd: reportedUsageCostUsd(objectRecord(rawUsage)),
  };
}

function extractOpenAiResponsesUsage(payload: unknown): AnthropicPayloadExtraction {
  const data = objectRecord(payload);
  const response = objectRecord(data?.response) ?? data;
  const rawUsage = objectRecord(response?.usage);
  const details = objectRecord(rawUsage?.input_tokens_details);
  const chatUsage = rawUsage ? {
    prompt_tokens: rawUsage.input_tokens,
    completion_tokens: rawUsage.output_tokens,
    total_tokens: rawUsage.total_tokens,
    prompt_tokens_details: details,
  } : null;
  const invalidUsageFields = [
    ...invalidOpenAiUsageFields(rawUsage, ["input_tokens", "output_tokens", "total_tokens"]),
    ...invalidOpenAiUsageFields(details, ["cached_tokens"]).map((field) => `input_tokens_details.${field}`),
  ];
  return {
    usage: normalizeOpenAiUsage(chatUsage),
    model: nonEmptyString(response?.model),
    messageId: nonEmptyString(response?.id),
    invalidUsageFields,
    reportedCostUsd: null,
  };
}

function extractVertexChatCompletionsUsage(payload: unknown): AnthropicPayloadExtraction {
  const data = objectRecord(payload);
  if (!data) {
    return { usage: null, model: null, messageId: null, invalidUsageFields: [], reportedCostUsd: null };
  }
  const rawUsage = objectRecord(data.usage);
  const promptDetails = objectRecord(rawUsage?.prompt_tokens_details);
  const completionDetails = objectRecord(rawUsage?.completion_tokens_details);
  const invalidUsageFields = [
    ...invalidOpenAiUsageFields(rawUsage),
    ...invalidOpenAiUsageFields(promptDetails, ["cached_tokens"]).map(
      (field) => `prompt_tokens_details.${field}`,
    ),
    ...invalidOpenAiUsageFields(completionDetails, ["reasoning_tokens"]).map(
      (field) => `completion_tokens_details.${field}`,
    ),
  ];
  return {
    usage: normalizeOpenAiUsage(rawUsage, { includeReasoningTokens: true }),
    model: nonEmptyString(data.model),
    messageId: nonEmptyString(data.id),
    invalidUsageFields,
    reportedCostUsd: null,
  };
}

function usageExtractor(provider: ModelBrokerProvider, pathname: string): PayloadUsageExtractor {
  if ((provider === "openai" || provider === "meta") && pathname === "/v1/responses") return extractOpenAiResponsesUsage;
  if (provider === "vertex") {
    return pathname === CHAT_COMPLETIONS_PATH
      ? extractVertexChatCompletionsUsage
      : extractAnthropicPayloadUsage;
  }
  return provider === "anthropic" ? extractAnthropicPayloadUsage : extractOpenRouterPayloadUsage;
}

const PROVIDER_LABELS: Record<ModelBrokerProvider, string> = {
  anthropic: "Anthropic",
  vertex: "Vertex AI",
  openai: "OpenAI",
  meta: "Meta",
  openrouter: "OpenRouter",
};

function providerLabel(provider: ModelBrokerProvider): string {
  return PROVIDER_LABELS[provider];
}

function isUnknownPricingModel(provider: ModelBrokerProvider, pricingModel: string): boolean {
  if (provider === "anthropic" || provider === "vertex") return isUnknownAnthropicPricingModel(pricingModel);
  if (provider === "openai") return isUnknownOpenAiPricingModel(pricingModel);
  if (provider === "meta") return pricingModel !== "meta:muse-ember-1.0";
  return isUnknownOpenRouterPricingModel(pricingModel);
}

function stringLengthSum(record: Record<string, unknown>, keys: readonly string[]): number {
  let chars = 0;
  for (const key of keys) {
    const value = record[key];
    if (typeof value === "string") chars += value.length;
  }
  return chars;
}

function toolCallArgumentChars(toolCalls: unknown): number {
  if (!Array.isArray(toolCalls)) return 0;
  let chars = 0;
  for (const call of toolCalls) {
    const fn = objectRecord(objectRecord(call)?.function);
    if (typeof fn?.arguments === "string") chars += fn.arguments.length;
  }
  return chars;
}

function choiceDeltaChars(choices: unknown): number {
  if (!Array.isArray(choices)) return 0;
  let chars = 0;
  for (const choice of choices) {
    const choiceDelta = objectRecord(objectRecord(choice)?.delta);
    if (!choiceDelta) continue;
    chars += stringLengthSum(choiceDelta, ["content", "reasoning", "reasoning_content"]);
    chars += toolCallArgumentChars(choiceDelta.tool_calls);
  }
  return chars;
}

function emittedDeltaCharsFromPayload(payload: unknown): number {
  const data = objectRecord(payload);
  if (!data) return 0;
  let chars = 0;
  if (typeof data.delta === "string") {
    chars += data.delta.length;
  } else {
    const delta = objectRecord(data.delta);
    if (delta) chars += stringLengthSum(delta, ["text", "thinking", "partial_json"]);
  }
  return chars + choiceDeltaChars(data.choices);
}

class SseUsageCollector {
  private readonly decoder = new TextDecoder();
  private buffered = "";
  private bufferOverflowed = false;
  usage: AnthropicTokenUsage | null = null;
  model: string | null = null;
  messageId: string | null = null;
  invalidUsageFields: string[] = [];
  reportedCostUsd: number | null = null;
  emittedOutputChars = 0;
  receivedBytes = 0;

  constructor(private readonly extractPayloadUsage: PayloadUsageExtractor) {}

  push(chunk: Uint8Array): void {
    this.receivedBytes += chunk.byteLength;
    if (this.bufferOverflowed) return;
    this.buffered += this.decoder.decode(chunk, { stream: true });
    if (this.buffered.length > MAX_SSE_METERING_BUFFER_CHARS) {
      this.bufferOverflowed = true;
      this.buffered = "";
      throw new Error("LLM broker SSE metering buffer exceeded cap");
    }
    this.processCompleteEvents();
  }

  finish(): void {
    if (this.bufferOverflowed) return;
    this.buffered += this.decoder.decode();
    const trailing = this.buffered.trim();
    if (trailing) this.processEvent(trailing);
    this.buffered = "";
  }

  toMeteredUsage(options: { aborted: boolean; requestBodyBytes: number }): MeteredUsage {
    if (!options.aborted) {
      return {
        usage: this.usage,
        model: this.model,
        messageId: this.messageId,
        reportedCostUsd: this.reportedCostUsd,
      };
    }
    let estimatedOutputTokens = 0;
    if (this.emittedOutputChars > 0) {
      estimatedOutputTokens = Math.max(1, Math.ceil(this.emittedOutputChars / CHARS_PER_FALLBACK_TOKEN));
    } else if (this.receivedBytes > 0) {
      estimatedOutputTokens = Math.max(1, Math.ceil(this.receivedBytes / CHARS_PER_FALLBACK_TOKEN));
    }
    const estimatedInputTokens = options.requestBodyBytes > 0
      ? Math.max(1, Math.ceil(options.requestBodyBytes / CHARS_PER_FALLBACK_TOKEN))
      : 0;

    let usage = this.usage;
    if (usage) {
      const promptTokens =
        usage.inputTokens + usage.cacheCreationInputTokens + usage.cacheReadInputTokens;
      usage = {
        inputTokens: promptTokens === 0 && estimatedInputTokens > 0 ? estimatedInputTokens : usage.inputTokens,
        outputTokens: Math.max(usage.outputTokens, estimatedOutputTokens),
        cacheCreationInputTokens: usage.cacheCreationInputTokens,
        cacheReadInputTokens: usage.cacheReadInputTokens,
      };
    } else if (estimatedOutputTokens > 0) {
      usage = {
        inputTokens: estimatedInputTokens,
        outputTokens: estimatedOutputTokens,
        cacheCreationInputTokens: 0,
        cacheReadInputTokens: 0,
      };
    }

    return {
      usage,
      model: this.model,
      messageId: this.messageId,
      reportedCostUsd: this.reportedCostUsd,
    };
  }

  private processCompleteEvents(): void {
    const parts = this.buffered.split(/\r?\n\r?\n/);
    this.buffered = parts.pop() ?? "";
    for (const part of parts) this.processEvent(part);
  }

  private processEvent(raw: string): void {
    const data = raw
      .split(/\r?\n/)
      .filter((line) => line.startsWith("data:"))
      .map((line) => line.slice("data:".length).trimStart())
      .join("\n")
      .trim();
    if (!data || data === "[DONE]") return;
    try {
      const parsed = JSON.parse(data) as unknown;
      this.emittedOutputChars += emittedDeltaCharsFromPayload(parsed);
      const extracted = this.extractPayloadUsage(parsed);
      this.usage = mergeAnthropicUsage(this.usage, extracted.usage);
      if (extracted.model) this.model = extracted.model;
      if (extracted.messageId) this.messageId = extracted.messageId;
      if (extracted.reportedCostUsd !== null) this.reportedCostUsd = extracted.reportedCostUsd;
      this.invalidUsageFields.push(...extracted.invalidUsageFields);
    } catch {
      return;
    }
  }
}

function collectSseUsageChunk(
  collector: SseUsageCollector | null,
  chunk: Uint8Array,
  onError: (err: unknown) => void,
): SseUsageCollector | null {
  if (!collector) return null;
  try {
    collector.push(chunk);
  } catch (err) {
    onError(err);
  }
  return collector;
}

function finishSseUsageCollection(
  collector: SseUsageCollector | null,
  onError: (err: unknown) => void,
): SseUsageCollector | null {
  if (!collector) return null;
  try {
    collector.finish();
  } catch (err) {
    onError(err);
  }
  return collector;
}

interface MeteringContext {
  req: Request;
  url: URL;
  record: ModelBrokerTokenRecord;
  requestId: string;
  requestModel: string | null;
  requestBodyBytes: number;
  cacheWriteTtl: AnthropicCacheWriteTtl;
  usageStore?: ModelBrokerUsageStore;
  providerKey: ModelBrokerProviderKey;
  degraded: boolean;
  now: () => number;
  onMeteringError: (err: unknown) => void;
  countsTowardSpendWindow: boolean;
  charge: RailCharge;
  fundedBudget?: NonNullable<OwnerModelBrokerGrant["fundedBudget"]>;
  vertexPricing?: { model: string; prices: VertexModelPriceTable };
  railId: string;
  railLogFields: Record<string, unknown>;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
}

// The metered outcome of one proxied call, collected identically from a
// buffered JSON body (AnthropicPayloadExtraction) or a streamed SSE tee
// (SseUsageCollector).
interface MeteredUsage {
  usage: AnthropicTokenUsage | null;
  model: string | null;
  messageId: string | null;
  reportedCostUsd: number | null;
}

function meteredModel(ctx: MeteringContext, metered: MeteredUsage): string {
  return ctx.vertexPricing?.model ?? metered.model ?? ctx.requestModel ?? "unknown";
}

function resolveReportedCost(
  ctx: MeteringContext,
  model: string,
  usage: AnthropicTokenUsage,
  upstreamReportedCostUsd: number | null,
): number | null | undefined {
  if (!ctx.vertexPricing) return upstreamReportedCostUsd;
  try {
    return computeVertexCost(ctx.vertexPricing.prices, model, usage, ctx.cacheWriteTtl).total;
  } catch (err) {
    ctx.onMeteringError(err);
    return undefined;
  }
}

async function recordUsage(
  ctx: MeteringContext,
  upstream: globalThis.Response,
  metered: MeteredUsage,
): Promise<void> {
  const { usage } = metered;
  if (!ctx.usageStore || !usage || totalTokens(usage) <= 0) return;
  const model = meteredModel(ctx, metered);
  const reportedCostUsd = resolveReportedCost(ctx, model, usage, metered.reportedCostUsd);
  if (reportedCostUsd === undefined) return;
  const cost = estimateModelBrokerCost(ctx.record.provider, model, usage, ctx.cacheWriteTtl);
  const unknownPricing = isUnknownPricingModel(ctx.record.provider, cost.pricingModel);
  // A reported upstream cost makes the table irrelevant for this call — only a
  // genuine fallback to estimates is worth an alert.
  if (unknownPricing && reportedCostUsd === null) {
    ctx.onMeteringError(
      new Error(`llm-broker used fallback pricing for unknown ${providerLabel(ctx.record.provider)} model: ${model}`),
    );
  }
  const upstreamId = metered.messageId;
  const input: ModelBrokerUsageRecordInput = {
    eventId: usageEventId(ctx.record, upstreamId, ctx.requestId),
    requestId: ctx.requestId,
    upstreamId,
    provider: ctx.record.provider,
    gatewayId: ctx.record.gatewayId,
    ownerUid: ctx.record.ownerUid,
    agentId: ctx.record.trace?.agentId ?? null,
    brokerTokenHash: ctx.record.tokenHash,
    brokerTokenSecretName: ctx.record.secretName,
    providerKeySource: ctx.providerKey.source,
    providerKeySecretName: ctx.providerKey.secretName ?? null,
    degraded: ctx.degraded,
    model,
    usage,
    cacheWriteTtl: ctx.cacheWriteTtl,
    method: ctx.req.method.toUpperCase(),
    path: ctx.url.pathname,
    upstreamStatus: upstream.status,
    now: ctx.now(),
    countsTowardSpendWindow: ctx.countsTowardSpendWindow,
    priceMultiplier: ctx.charge.priceMultiplier,
    balanceDebit: ctx.charge.balanceDebit,
    fundedBudget: ctx.fundedBudget,
    reportedCostUsd,
    usageKind:
      ctx.record.purpose === "embeddings" ? "embedding" : "model",
  };
  try {
    await ctx.usageStore.recordUsage(input);
  } catch (err) {
    ctx.onMeteringError(err);
    return;
  }
  const recordedCost = resolveRecordedCost(input, ctx.cacheWriteTtl);
  ctx.log?.("llm-broker usage recorded", {
    requestId: ctx.requestId,
    gatewayId: ctx.record.gatewayId,
    ownerUid: ctx.record.ownerUid,
    provider: ctx.record.provider,
    keySource: ctx.providerKey.source,
    rail: ctx.railId,
    ...ctx.railLogFields,
    model,
    degraded: ctx.degraded,
    totalTokens: totalTokens(usage),
    costUsd: recordedCost.total,
    chargeUsd: resolvedChargeUsd(input, recordedCost),
    balanceDebited: ctx.charge.balanceDebit !== null,
    countsTowardSpendWindow: ctx.countsTowardSpendWindow,
  });
}

function usageEventId(
  record: ModelBrokerTokenRecord,
  upstreamId: string | null,
  requestId: string,
): string {
  if (!upstreamId) return requestId;
  return `${record.provider}_${record.gatewayId}_${crypto
    .createHash("sha256")
    .update(upstreamId, "utf8")
    .digest("hex")}`;
}

interface PreflightGateInput {
  req: Request;
  url: URL;
  record: ModelBrokerTokenRecord;
  grant: OwnerModelBrokerGrant;
  rail: ModelBrokerRail;
  source: ModelBrokerProviderKeySource;
  usageStore?: ModelBrokerUsageStore;
  now: () => number;
  onMeteringError: (err: unknown) => void;
}

async function rateWindowDenial(
  input: PreflightGateInput,
  requestsPerMinute: number,
): Promise<GateDecisionDenied | null> {
  if (!input.usageStore?.reserveRateWindow) {
    return { allowed: false, status: 503, error: "model broker rate gate unavailable" };
  }
  const rate = await input.usageStore.reserveRateWindow({
    gatewayId: input.record.gatewayId,
    ownerUid: input.record.ownerUid,
    ...(input.record.purpose === "embeddings"
      ? { scope: "embedding" as const }
      : {}),
    now: input.now(),
  });
  return rate.requestCount > requestsPerMinute
    ? { allowed: false, status: 429, error: "model broker rate limit exceeded", retryAfterSeconds: 60 }
    : null;
}

function gateDecisionName(gate: GateDecisionAllowed): string {
  if (gate.decision !== null) return gate.decision;
  if (!gate.degrade) return "forward";
  return `degrade_${gate.degradeReason ?? "budget"}`;
}

type GateLogger = (decision: string, served: GateDecisionAllowed | null, extra: Record<string, unknown>) => void;

function deniedDecisionName(gate: GateDecisionDenied): string {
  if (gate.budgetInterruption === "awaiting_increase") return "denied_waiting";
  if (gate.budgetInterruption === "exhausted") return "denied_exhausted";
  if (gate.status === 402) return "denied_no_token_path";
  if (gate.status === 429) return "rate_limited";
  return "gate_unavailable";
}

function sendGateDenied(
  res: ExpressResponse,
  gate: GateDecisionDenied,
  logGate: GateLogger,
): void {
  if (gate.retryAfterSeconds) {
    res.setHeader("retry-after", String(gate.retryAfterSeconds));
  }
  logGate(deniedDecisionName(gate), null, {
    status: gate.status,
    error: gate.error,
    budgetInterruption: gate.budgetInterruption,
    budgetChargeUsd: gate.budgetChargeUsd,
  });
  res.status(gate.status).json({ error: gate.error });
}

async function grantForRecord(
  deps: LlmBrokerAppDeps,
  record: ModelBrokerTokenRecord,
  nowMs: number,
  requireStoredGrant: boolean,
): Promise<OwnerModelBrokerGrant> {
  if (record.purpose === "embeddings" || !deps.resolveGrant) {
    return {
      limits: record.limits,
      policy: record.policy,
      rail: deps.rails.defaultRailId,
      fundedBudget: null,
    };
  }
  return deps.resolveGrant({
    gatewayId: record.gatewayId,
    ownerUid: record.ownerUid,
    now: nowMs,
    ...(requireStoredGrant ? { requireStoredGrant } : {}),
  });
}

const GATE_PASS: GateDecisionAllowed = {
  allowed: true,
  degrade: false,
  degradeReason: null,
  houseModelDial: false,
  decision: null,
  windowCostUsd: null,
  weekCostUsd: null,
  balanceUsd: null,
  budgetFunded: false,
  budgetChargeUsd: null,
};

function railGateContext(input: PreflightGateInput): RailGateContext {
  return {
    grant: input.grant,
    gatewayId: input.record.gatewayId,
    ownerUid: input.record.ownerUid ?? null,
    usageStore: input.usageStore,
    now: input.now,
  };
}

async function degradeStateForGrant(
  input: PreflightGateInput,
  spendWindowUsd: number | null,
  spendWeekUsd: number | null,
): Promise<DegradeOutcome> {
  const ctx = railGateContext(input);
  const railOutcome = await input.rail.gate(ctx, { spendWindowUsd, spendWeekUsd });
  if (railOutcome) return railOutcome;
  if (spendWindowUsd !== null || spendWeekUsd !== null) {
    const spend = await spendWindowGate(ctx, spendWindowUsd, spendWeekUsd);
    if ("allowed" in spend) return { kind: "denied", decision: spend };
    if (spend.degrade && input.grant.policy.houseFallback === false) {
      return input.rail.budgetExhausted(ctx);
    }
    return {
      kind: "state",
      degrade: spend.degrade,
      degradeReason: spend.degrade ? "budget" : null,
      windowCostUsd: spend.windowCostUsd,
      weekCostUsd: spend.weekCostUsd,
      balanceUsd: null,
    };
  }
  return {
    kind: "state",
    degrade: false,
    degradeReason: null,
    windowCostUsd: null,
    weekCostUsd: null,
    balanceUsd: null,
  };
}

function requiresPreflightGate(input: PreflightGateInput): boolean {
  if (input.source === "owner_model_credential") return false;
  if (input.req.method.toUpperCase() === "GET" && input.url.pathname === "/v1/models") return false;
  const { grant } = input;
  const spendWindowUsd = grant.limits.spendWindowUsd;
  const spendWeekUsd = grant.limits.spendWeekUsd;
  const requestsPerMinute = grant.limits.requestsPerMinute;
  return input.rail.requiresGate(grant, input.record.ownerUid ?? null) ||
    spendWindowUsd !== null || spendWeekUsd !== null || requestsPerMinute !== null;
}

async function preflightGate(input: PreflightGateInput): Promise<GateDecision> {
  if (!requiresPreflightGate(input)) return GATE_PASS;
  const { grant } = input;
  const spendWindowUsd = grant.limits.spendWindowUsd;
  const spendWeekUsd = grant.limits.spendWeekUsd;
  const requestsPerMinute = grant.limits.requestsPerMinute;
  try {
    const outcome = await degradeStateForGrant(input, spendWindowUsd, spendWeekUsd);
    if (outcome.kind === "denied") return outcome.decision;
    if (requestsPerMinute !== null) {
      const denial = await rateWindowDenial(input, requestsPerMinute);
      if (denial) return denial;
    }
    const { degrade, degradeReason, windowCostUsd, weekCostUsd, balanceUsd } = outcome;
    return {
      allowed: true,
      degrade,
      degradeReason,
      houseModelDial: outcome.houseModelDial === true,
      decision: outcome.decision ?? null,
      windowCostUsd,
      weekCostUsd,
      balanceUsd,
      budgetFunded: outcome.budgetFunded === true,
      budgetChargeUsd: outcome.budgetChargeUsd ?? null,
    };
  } catch (err) {
    input.onMeteringError(err);
    return { allowed: false, status: 503, error: "model broker limit check failed" };
  }
}

function attachClientDisconnectAbort(res: ExpressResponse): {
  signal: AbortSignal;
  cleanup: () => void;
} {
  const controller = new AbortController();
  const onClose = (): void => {
    if (!res.writableEnded) {
      controller.abort(new ClientDisconnectedError());
    }
  };
  res.on("close", onClose);
  return {
    signal: controller.signal,
    cleanup: () => {
      res.off("close", onClose);
    },
  };
}

function isClientDisconnectError(err: unknown, signal?: AbortSignal): boolean {
  return err instanceof ClientDisconnectedError || Boolean(signal?.aborted);
}

async function readNextChunkWithAbort(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  signal?: AbortSignal,
): Promise<ReadableStreamReadResult<Uint8Array>> {
  if (!signal) return reader.read();
  if (signal.aborted) {
    throw signal.reason ?? new ClientDisconnectedError();
  }
  let onAbort: (() => void) | undefined;
  const abortPromise = new Promise<never>((_resolve, reject) => {
    onAbort = () => reject(signal.reason ?? new ClientDisconnectedError());
    signal.addEventListener("abort", onAbort, { once: true });
  });
  try {
    return await Promise.race([reader.read(), abortPromise]);
  } finally {
    if (onAbort) signal.removeEventListener("abort", onAbort);
  }
}

async function writeBufferedUpstreamResponse(
  upstream: globalThis.Response,
  res: ExpressResponse,
  metering?: MeteringContext,
  clientSignal?: AbortSignal,
): Promise<void> {
  if (clientSignal?.aborted || res.destroyed) {
    await upstream.body?.cancel(clientSignal?.reason ?? new ClientDisconnectedError()).catch(() => undefined);
    return;
  }
  res.status(upstream.status);
  copyResponseHeaders(upstream, res);
  let text: string;
  try {
    text = await upstream.text();
  } catch (err) {
    if (isClientDisconnectError(err, clientSignal)) return;
    throw err;
  }
  if (!res.destroyed && !res.writableEnded) {
    res.end(text);
  }
  if (metering && isJson(upstream)) {
    try {
      const extracted = usageExtractor(metering.record.provider, metering.url.pathname)(JSON.parse(text) as unknown);
      if (extracted.invalidUsageFields.length) {
        metering.onMeteringError(
          new Error(`${providerLabel(metering.record.provider)} usage contained invalid fields: ${extracted.invalidUsageFields.join(",")}`),
        );
      }
      await recordUsage(metering, upstream, extracted);
    } catch {
      return;
    }
  }
}

async function finalizeStreamMetering(
  metering: MeteringContext | undefined,
  upstream: globalThis.Response,
  collector: SseUsageCollector | null,
  completedNormally: boolean,
): Promise<void> {
  const finished = finishSseUsageCollection(
    collector,
    metering?.onMeteringError ?? (() => undefined),
  );
  if (!metering || !finished) return;
  if (finished.invalidUsageFields.length) {
    metering.onMeteringError(
      new Error(`${providerLabel(metering.record.provider)} usage contained invalid fields: ${finished.invalidUsageFields.join(",")}`),
    );
  }
  await recordUsage(
    metering,
    upstream,
    finished.toMeteredUsage({
      aborted: !completedNormally,
      requestBodyBytes: metering.requestBodyBytes,
    }),
  );
}

async function pumpUpstreamStream(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  res: ExpressResponse,
  initialCollector: SseUsageCollector | null,
  onMeteringError: (err: unknown) => void,
  clientSignal?: AbortSignal,
): Promise<{ collector: SseUsageCollector | null; completedNormally: boolean }> {
  let collector = initialCollector;
  while (true) {
    const { done, value } = await readNextChunkWithAbort(reader, clientSignal);
    if (done) return { collector, completedNormally: true };
    if (value) {
      collector = collectSseUsageChunk(collector, value, onMeteringError);
      await writeChunk(res, value, clientSignal);
    }
  }
}

function endResponseIfOpen(res: ExpressResponse): void {
  if (!res.destroyed && !res.writableEnded) res.end();
}

async function cancelOnAbort(
  target: { cancel(reason?: unknown): Promise<void> } | null | undefined,
  clientSignal?: AbortSignal,
): Promise<void> {
  if (!target) return;
  await target.cancel(clientSignal?.reason ?? new ClientDisconnectedError()).catch(() => undefined);
}

async function writeStreamingUpstreamResponse(
  upstream: globalThis.Response,
  res: ExpressResponse,
  metering?: MeteringContext,
  clientSignal?: AbortSignal,
): Promise<void> {
  if (clientSignal?.aborted || res.destroyed) {
    await cancelOnAbort(upstream.body, clientSignal);
    return;
  }
  res.status(upstream.status);
  copyResponseHeaders(upstream, res);
  if (!upstream.body) {
    endResponseIfOpen(res);
    return;
  }
  const onMeteringError = metering?.onMeteringError ?? (() => undefined);
  let collector = metering ? new SseUsageCollector(usageExtractor(metering.record.provider, metering.url.pathname)) : null;
  const reader = upstream.body.getReader();
  let completedNormally = false;
  try {
    const result = await pumpUpstreamStream(reader, res, collector, onMeteringError, clientSignal);
    collector = result.collector;
    completedNormally = result.completedNormally;
    endResponseIfOpen(res);
  } catch (err) {
    if (!isClientDisconnectError(err, clientSignal)) throw err;
  } finally {
    if (!completedNormally) await cancelOnAbort(reader, clientSignal);
    reader.releaseLock();
    await finalizeStreamMetering(metering, upstream, collector, completedNormally);
  }
}

async function writeUpstreamResponse(
  upstream: globalThis.Response,
  res: ExpressResponse,
  metering?: MeteringContext,
  clientSignal?: AbortSignal,
): Promise<void> {
  if (isEventStream(upstream)) {
    await writeStreamingUpstreamResponse(upstream, res, metering, clientSignal);
  } else {
    await writeBufferedUpstreamResponse(upstream, res, metering, clientSignal);
  }
}

function defaultHouseModelForRequest(args: {
  provider: ModelBrokerProvider;
  pathname: string;
  houseModels: Record<ModelBrokerProvider, string>;
  vertexGeminiHouseModel: string;
}): string {
  if (args.provider === "vertex" && args.pathname === CHAT_COMPLETIONS_PATH) {
    return args.vertexGeminiHouseModel;
  }
  return args.houseModels[args.provider];
}

function vertexDialMatchesEndpoint(dial: ResolvedHouseModel, pathname: string): boolean {
  const entry = modelCatalogEntryFor("vertex", dial.upstreamModelId);
  const api = entry?.api ?? "anthropic-messages";
  return pathname === CHAT_COMPLETIONS_PATH
    ? api === "openai-completions"
    : api === "anthropic-messages";
}

async function effectiveHouseModel(args: {
  gate: GateDecisionAllowed;
  provider: ModelBrokerProvider;
  pathname: string;
  houseModels: Record<ModelBrokerProvider, string>;
  vertexGeminiHouseModel: string;
  resolveHouseModel: LlmBrokerAppDeps["resolveHouseModel"];
  requireHouseModelProvider?: boolean | undefined;
  onError: (err: unknown) => void;
}): Promise<string | GateDecisionDenied> {
  const houseModel = defaultHouseModelForRequest(args);
  if (!args.gate.degrade || !args.gate.houseModelDial) return houseModel;
  let dial: ResolvedHouseModel | null | undefined;
  try {
    dial = await args.resolveHouseModel?.();
  } catch (err) {
    args.onError(err);
  }
  if (
    dial?.provider === args.provider &&
    (args.provider !== "vertex" || vertexDialMatchesEndpoint(dial, args.pathname))
  ) {
    return dial.upstreamModelId;
  }
  if (!args.requireHouseModelProvider) return houseModel;
  if (!dial) return { allowed: false, status: 503, error: "Allowance model temporarily unavailable" };
  return { allowed: false, status: 402, error: "Use the configured allowance model for this request" };
}

async function logAndForwardAllowed(args: {
  req: Request;
  res: ExpressResponse;
  url: URL;
  record: ModelBrokerTokenRecord;
  providerKey: ModelBrokerProviderKey;
  gate: GateDecisionAllowed;
  fetchImpl: typeof fetch;
  upstreamBaseUrl: string;
  vertex?: VertexBrokerConfig;
  houseModels: Record<ModelBrokerProvider, string>;
  vertexGeminiHouseModel: string;
  resolveHouseModel: LlmBrokerAppDeps["resolveHouseModel"];
  requireHouseModelProvider?: boolean | undefined;
  requestModel: string | null;
  logGate: GateLogger;
  rail: ModelBrokerRail;
  grant: OwnerModelBrokerGrant;
  fundedBudget: OwnerModelBrokerGrant["fundedBudget"];
  usageStore?: ModelBrokerUsageStore;
  upstreamHeaderTimeoutMs: number;
  now: () => number;
  onMeteringError: (err: unknown) => void;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
}): Promise<void> {
  const { gate, record } = args;
  const houseModel = await effectiveHouseModel({
    gate,
    provider: record.provider,
    pathname: args.url.pathname,
    houseModels: args.houseModels,
    vertexGeminiHouseModel: args.vertexGeminiHouseModel,
    resolveHouseModel: args.resolveHouseModel,
    requireHouseModelProvider: args.requireHouseModelProvider,
    onError: args.onMeteringError,
  });
  if (typeof houseModel !== "string") {
    sendGateDenied(args.res, houseModel, args.logGate);
    return;
  }
  if (args.req.method.toUpperCase() === "POST") {
    args.logGate(gateDecisionName(gate), gate, {
      effectiveModel: gate.degrade ? houseModel : args.requestModel,
      windowCostUsd: gate.windowCostUsd,
      weekCostUsd: gate.weekCostUsd,
      balanceUsd: gate.balanceUsd,
      budgetChargeUsd: gate.budgetChargeUsd,
    });
  }
  await forwardAllowed({ ...args, houseModel });
}

function degradeModelForRequest(
  gate: GateDecisionAllowed,
  url: URL,
  houseModel: string,
): string | null {
  return gate.degrade && url.pathname !== "/v1/embeddings" ? houseModel : null;
}

function includeOpenRouterUsageForRequest(
  record: ModelBrokerTokenRecord,
  req: Request,
  url: URL,
): boolean {
  return (
    record.provider === "openrouter" &&
    req.method.toUpperCase() === "POST" &&
    url.pathname === CHAT_COMPLETIONS_PATH
  );
}

function meteringContextFor(args: {
  req: Request;
  url: URL;
  record: ModelBrokerTokenRecord;
  requestId: string;
  requestModel: string | null;
  requestBodyBytes: number;
  cacheWriteTtl: AnthropicCacheWriteTtl;
  usageStore?: ModelBrokerUsageStore;
  providerKey: ModelBrokerProviderKey;
  gate: GateDecisionAllowed;
  now: () => number;
  onMeteringError: (err: unknown) => void;
  meter: RailMeter;
  budgetFunded: boolean;
  fundedBudget: OwnerModelBrokerGrant["fundedBudget"];
  vertexPricing?: MeteringContext["vertexPricing"];
  rail: ModelBrokerRail;
  grant: OwnerModelBrokerGrant;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
}): MeteringContext {
  const { providerKey, gate, meter, budgetFunded } = args;
  const railMetered = args.record.purpose !== "embeddings" && providerKey.source !== "owner_model_credential";
  return {
    req: args.req,
    url: args.url,
    record: args.record,
    requestId: args.requestId,
    requestModel: args.requestModel,
    requestBodyBytes: args.requestBodyBytes,
    cacheWriteTtl: args.cacheWriteTtl,
    usageStore: args.usageStore,
    providerKey,
    degraded: gate.degrade,
    now: args.now,
    onMeteringError: args.onMeteringError,
    countsTowardSpendWindow: railMetered && !budgetFunded && meter.countsTowardSpendWindow,
    charge: railMetered ? meter.charge : CHARGE_AT_COST,
    ...(budgetFunded && args.fundedBudget
      ? { fundedBudget: args.fundedBudget }
      : {}),
    ...(args.vertexPricing ? { vertexPricing: args.vertexPricing } : {}),
    railId: args.grant.rail,
    railLogFields: args.rail.logFields(args.grant, gate),
    log: args.log,
  };
}

interface UpstreamCall {
  url: string;
  headers: Headers;
  body: unknown;
  requestModel: string | null;
  vertexPricing?: MeteringContext["vertexPricing"];
}

class VertexUnpricedModelError extends Error {
  constructor(model: string) {
    super(`vertex price table has no price entry for model ${model}`);
    this.name = "VertexUnpricedModelError";
  }
}

function vertexUpstreamCall(args: {
  req: Request;
  url: URL;
  vertex: VertexBrokerConfig;
  accessToken: string;
  body: unknown;
}): UpstreamCall {
  const isChatCompletions = args.url.pathname === CHAT_COMPLETIONS_PATH;
  const translated = isChatCompletions
    ? translateVertexChatCompletionsRequest({ body: args.body })
    : translateVertexMessagesRequest({
        body: args.body,
        betaHeader: args.req.get("anthropic-beta"),
      });
  if (!args.vertex.prices[translated.model]) throw new VertexUnpricedModelError(translated.model);
  return {
    url: isChatCompletions
      ? vertexOpenAiUpstreamUrl(args.vertex)
      : vertexUpstreamUrl(args.vertex, translated.model, translated.stream),
    headers: vertexUpstreamHeaders(args.req, args.accessToken),
    body: translated.body,
    requestModel: translated.model,
    vertexPricing: { model: translated.model, prices: args.vertex.prices },
  };
}

function metaResponsesBody(body: unknown): Buffer {
  const input = JSON.parse(String(body));
  return Buffer.from(JSON.stringify({
    ...input,
    store: false,
    reasoning: { effort: "max" },
    include: ["reasoning.encrypted_content"],
  }));
}

function upstreamCallFor(args: {
  req: Request;
  url: URL;
  record: ModelBrokerTokenRecord;
  providerKey: ModelBrokerProviderKey;
  upstreamBaseUrl: string;
  vertex?: VertexBrokerConfig;
  body: unknown;
}): UpstreamCall {
  if (args.record.provider === "vertex") {
    if (!args.vertex) throw new Error("vertex upstream is not configured");
    return vertexUpstreamCall({
      req: args.req,
      url: args.url,
      vertex: args.vertex,
      accessToken: args.providerKey.apiKey,
      body: args.body,
    });
  }
  return {
    url: `${args.upstreamBaseUrl}${args.url.pathname}${args.url.search}`,
    headers: upstreamHeaders(args.req, args.providerKey.apiKey, args.record.provider),
    body: args.record.provider === "meta" ? metaResponsesBody(args.body) : args.body,
    requestModel: readRequestMetadata(args.body).model,
  };
}

function sendVertexRequestRejection(
  res: ExpressResponse,
  err: unknown,
  onMeteringError: (err: unknown) => void,
): boolean {
  if (err instanceof VertexRequestError) {
    res.status(400).json({ error: err.message });
    return true;
  }
  if (err instanceof VertexUnpricedModelError) {
    onMeteringError(err);
    res.status(503).json({ error: err.message });
    return true;
  }
  return false;
}

async function forwardAllowed(args: {
  req: Request;
  res: ExpressResponse;
  url: URL;
  record: ModelBrokerTokenRecord;
  providerKey: ModelBrokerProviderKey;
  gate: GateDecisionAllowed;
  fetchImpl: typeof fetch;
  upstreamBaseUrl: string;
  vertex?: VertexBrokerConfig;
  houseModel: string;
  rail: ModelBrokerRail;
  grant: OwnerModelBrokerGrant;
  fundedBudget: OwnerModelBrokerGrant["fundedBudget"];
  usageStore?: ModelBrokerUsageStore;
  upstreamHeaderTimeoutMs: number;
  now: () => number;
  onMeteringError: (err: unknown) => void;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
}): Promise<void> {
  const { req, res, url, record, providerKey, gate } = args;
  if (
    record.provider === "vertex" &&
    req.method.toUpperCase() === "GET" &&
    url.pathname === "/v1/models"
  ) {
    if (!args.vertex) {
      res.status(503).json({ error: "vertex upstream is not configured" });
      return;
    }
    res.json(vertexModelsList(args.vertex.prices));
    return;
  }
  const meter = args.rail.meter({ grant: args.grant, gate, ownerUid: record.ownerUid ?? null });
  const rewrittenBody = rewriteRequestBody({
    body: req.body,
    degradeModel: degradeModelForRequest(gate, url, args.houseModel),
    includeOpenRouterUsage: includeOpenRouterUsageForRequest(record, req, url),
  });
  const effectiveBody = rewrittenBody ?? req.body;
  let call: UpstreamCall;
  try {
    call = upstreamCallFor({
      req,
      url,
      record,
      providerKey,
      upstreamBaseUrl: args.upstreamBaseUrl,
      vertex: args.vertex,
      body: effectiveBody,
    });
  } catch (err) {
    if (sendVertexRequestRejection(res, err, args.onMeteringError)) return;
    throw err;
  }
  const body =
    req.method === "GET" || req.method === "HEAD"
      ? undefined
      : (call.body as unknown as BodyInit);
  const metadata = readRequestMetadata(effectiveBody);
  const requestId = crypto.randomUUID();
  const disconnect = attachClientDisconnectAbort(res);
  try {
    let upstream: globalThis.Response;
    try {
      upstream = await fetchAndLogUpstream({
        fetchImpl: args.fetchImpl,
        url: call.url,
        init: {
          method: req.method,
          headers: Object.fromEntries(call.headers.entries()),
          body,
          redirect: "manual",
        },
        timeoutMs: args.upstreamHeaderTimeoutMs,
        clientSignal: disconnect.signal,
        now: args.now,
        log: args.log,
        fields: {
          gatewayId: record.gatewayId,
          ownerUid: record.ownerUid,
          provider: record.provider,
          path: url.pathname,
          requestId,
          requestModel: call.requestModel,
        },
      });
    } catch (err) {
      if (isClientDisconnectError(err, disconnect.signal)) return;
      throw err;
    }
    const metering: MeteringContext | undefined = shouldMeter(record.provider, req, url, upstream)
      ? meteringContextFor({
          req,
          url,
          record,
          requestId,
          requestModel: call.requestModel,
          requestBodyBytes: metadata.bodyBytes,
          cacheWriteTtl: metadata.cacheWriteTtl,
          usageStore: args.usageStore,
          providerKey,
          gate,
          now: args.now,
          onMeteringError: args.onMeteringError,
          meter,
          budgetFunded: gate.budgetFunded,
          fundedBudget: args.fundedBudget,
          vertexPricing: call.vertexPricing,
          rail: args.rail,
          grant: args.grant,
          log: args.log,
        })
      : undefined;
    await writeUpstreamResponse(upstream, res, metering, disconnect.signal);
  } finally {
    disconnect.cleanup();
  }
}

async function fetchAndLogUpstream(args: {
  fetchImpl: typeof fetch;
  url: string;
  init: RequestInit;
  timeoutMs: number;
  clientSignal?: AbortSignal;
  now: () => number;
  log?: (msg: string, fields?: Record<string, unknown>) => void;
  fields: Record<string, unknown>;
}): Promise<globalThis.Response> {
  const startedAt = args.now();
  args.log?.("llm-broker upstream request", args.fields);
  let upstream: globalThis.Response;
  try {
    upstream = await fetchUpstreamHeaders(args);
  } catch (err) {
    args.log?.("llm-broker upstream failed", {
      ...args.fields,
      durationMs: args.now() - startedAt,
      ...thrownUpstreamFailureFields(err, args.timeoutMs),
    });
    throw err;
  }
  args.log?.(upstream.ok ? "llm-broker upstream headers" : "llm-broker upstream failed", {
    ...args.fields,
    upstreamStatus: upstream.status,
    durationMs: args.now() - startedAt,
  });
  return upstream;
}

function thrownUpstreamFailureFields(err: unknown, timeoutMs: number): Record<string, unknown> {
  if (err instanceof UpstreamHeaderTimeoutError) return { errorName: err.name, timeoutMs };
  const errorCode = stringErrorCode(err) ?? stringErrorCode(err instanceof Error ? err.cause : undefined);
  return {
    errorName: err instanceof Error ? err.name : typeof err,
    ...(errorCode ? { errorCode } : {}),
  };
}

function stringErrorCode(value: unknown): string | undefined {
  if (!value || typeof value !== "object" || !("code" in value)) return undefined;
  return typeof value.code === "string" ? value.code : undefined;
}

async function fetchUpstreamHeaders(args: {
  fetchImpl: typeof fetch;
  url: string;
  init: RequestInit;
  timeoutMs: number;
  clientSignal?: AbortSignal;
}): Promise<globalThis.Response> {
  if (args.clientSignal?.aborted) {
    throw args.clientSignal.reason ?? new ClientDisconnectedError();
  }
  const timeoutController = new AbortController();
  const signal = args.clientSignal
    ? AbortSignal.any([timeoutController.signal, args.clientSignal])
    : timeoutController.signal;
  const timeoutError = new UpstreamHeaderTimeoutError();
  let timeout: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_resolve, reject) => {
    timeout = setTimeout(() => {
      timeoutController.abort(timeoutError);
      reject(timeoutError);
    }, args.timeoutMs);
  });
  let onClientAbort: (() => void) | undefined;
  const clientAborted = args.clientSignal
    ? new Promise<never>((_resolve, reject) => {
        onClientAbort = () => reject(args.clientSignal?.reason ?? new ClientDisconnectedError());
        args.clientSignal?.addEventListener("abort", onClientAbort, { once: true });
      })
    : null;
  try {
    const racers: Array<Promise<globalThis.Response>> = [
      args.fetchImpl(args.url, { ...args.init, signal }),
      deadline,
    ];
    if (clientAborted) racers.push(clientAborted);
    return await Promise.race(racers);
  } finally {
    if (timeout) clearTimeout(timeout);
    if (onClientAbort && args.clientSignal) {
      args.clientSignal.removeEventListener("abort", onClientAbort);
    }
  }
}

function reportBrokerResolutionError(deps: LlmBrokerAppDeps, error: unknown): void {
  deps.onMeteringError?.(error);
}

const BROKER_TOKEN_REJECTION_BODY: Partial<Record<ModelBrokerTokenLookup["outcome"], string>> = {
  expired: "broker token expired",
  revoked: "broker token revoked",
};

function rejectBrokerToken(
  deps: LlmBrokerAppDeps,
  res: ExpressResponse,
  url: URL,
  lookup: ModelBrokerTokenLookup,
): void {
  const rejection = lookup.outcome === "valid" ? "uncapped" : lookup.outcome;
  deps.log?.(
    `broker token rejected: ${rejection}`,
    lookup.outcome === "unknown"
      ? { path: url.pathname }
      : {
          path: url.pathname,
          gatewayId: lookup.record.gatewayId,
          ownerUid: lookup.record.ownerUid,
          provider: lookup.record.provider,
          expiresAt: lookup.record.expiresAt,
        },
  );
  res.status(401).json({
    error: BROKER_TOKEN_REJECTION_BODY[lookup.outcome] ?? "invalid broker token",
  });
}

async function authorizeBrokerOwner(
  deps: LlmBrokerAppDeps,
  record: ModelBrokerTokenRecord,
  res: ExpressResponse,
  bypassCache: boolean,
): Promise<ModelBrokerTokenRecord | null> {
  if (!deps.resolveOwnerAccess) return record;
  try {
    const access = await deps.resolveOwnerAccess({
      gatewayId: record.gatewayId,
      ownerUid: record.ownerUid,
      traceSource: record.trace?.source ?? null,
      secretName: record.secretName,
      bypassCache,
    });
    if (access) {
      if (!deps.requireOwnerGrants || record.purpose !== "model") return record;
      const ownerUid = typeof access === "string" ? access : record.ownerUid;
      if (ownerUid) return { ...record, ownerUid };
    }
    deps.resolveOwnerAccess.invalidate?.(record.gatewayId, record.ownerUid);
    deps.providerKeyResolver?.invalidate?.(record.gatewayId, record.ownerUid);
    res.status(403).json({ error: "model broker owner is not active" });
    return null;
  } catch (error) {
    reportBrokerResolutionError(deps, error);
    res.status(503).json({ error: "model broker owner resolution failed" });
    return null;
  }
}

async function resolveGrantForBrokerRequest(
  deps: LlmBrokerAppDeps,
  record: ModelBrokerTokenRecord,
  now: number,
  res: ExpressResponse,
  providerKey: ModelBrokerProviderKey,
): Promise<OwnerModelBrokerGrant | null> {
  const requireStoredGrant = deps.requireOwnerGrants === true && record.purpose === "model" &&
    record.ownerUid !== null && providerKey.source === "platform";
  try {
    return await grantForRecord(deps, record, now, requireStoredGrant);
  } catch (error) {
    if (error instanceof MissingOwnerModelBrokerGrantError) {
      deps.log?.("llm-broker owner grant missing", { ownerUid: record.ownerUid, gatewayId: record.gatewayId, provider: record.provider });
      res.status(403).json({ error: error.message });
      return null;
    }
    reportBrokerResolutionError(deps, error);
    res.status(503).json({ error: "model broker grant resolution failed" });
    return null;
  }
}

async function providerKeyForBrokerRequest(
  deps: LlmBrokerAppDeps,
  request: { url: URL; record: ModelBrokerTokenRecord; requestModel: string | null },
  res: ExpressResponse,
): Promise<ModelBrokerProviderKey | null> {
  const { url, record, requestModel } = request;
  const resolution = await resolveProviderKeyForRequest({
    record,
    providerKeys: deps.providerKeys,
    providerKeyResolver: deps.providerKeyResolver,
    vertex: deps.vertex,
    onError: deps.onMeteringError ?? (() => undefined),
  });
  if ("key" in resolution) return resolution.key;
  deps.log?.("llm-broker provider refused", {
    gatewayId: record.gatewayId,
    ownerUid: record.ownerUid,
    provider: record.provider,
    path: url.pathname,
    requestModel,
    status: 503,
    reason: resolution.refusal,
  });
  res.status(503).json({ error: `${record.provider} upstream is not configured` });
  return null;
}

interface BrokerRequestHandlerOptions {
  deps: LlmBrokerAppDeps;
  rails: ModelBrokerRailRegistry;
  fetchImpl: typeof fetch;
  upstreamBaseUrls: Record<ModelBrokerProvider, string>;
  houseModels: Record<ModelBrokerProvider, string>;
  vertexGeminiHouseModel: string;
  now: () => number;
  upstreamHeaderTimeoutMs: number;
  reservations: InFlightSpendReservationTracker;
  onInvalidToken: (req: Request) => void;
}

interface ResolvedBrokerRequest {
  url: URL;
  record: ModelBrokerTokenRecord;
  requestModel: string | null;
  requestMetadata: ReturnType<typeof readRequestMetadata>;
  providerKey: ModelBrokerProviderKey;
  grant: OwnerModelBrokerGrant;
  rail: ModelBrokerRail;
}

async function lookupBrokerToken(
  deps: LlmBrokerAppDeps,
  rawToken: string,
  nowMs: number,
  bypassCache: boolean,
): Promise<ModelBrokerTokenLookup> {
  if (bypassCache && deps.store.lookupTokenUncached) {
    return deps.store.lookupTokenUncached(rawToken, nowMs);
  }
  return deps.store.lookupToken(rawToken, nowMs);
}

async function authorizeBrokerCredential(
  deps: LlmBrokerAppDeps,
  req: Request,
  res: ExpressResponse,
  now: () => number,
  options: {
    bypassCache: boolean;
    onInvalidToken?: (req: Request) => void;
  },
): Promise<ModelBrokerTokenRecord | null> {
  const rawToken = authToken(req);
  const nowMs = now();
  const lookup = await lookupBrokerToken(deps, rawToken, nowMs, options.bypassCache);
  if (lookup.outcome !== "valid" || lookup.record.capped !== true) {
    if (rawToken) deps.store.invalidateToken?.(rawToken);
    if (lookup.outcome !== "unknown") {
      deps.store.invalidateTokenHash?.(lookup.record.tokenHash);
      deps.resolveOwnerAccess?.invalidate?.(lookup.record.gatewayId, lookup.record.ownerUid);
      deps.providerKeyResolver?.invalidate?.(lookup.record.gatewayId, lookup.record.ownerUid);
    }
    options.onInvalidToken?.(req);
    rejectBrokerToken(deps, res, requestUrl(req), lookup);
    return null;
  }
  const authorized = await authorizeBrokerOwner(deps, lookup.record, res, options.bypassCache);
  if (!authorized) {
    deps.store.invalidateTokenHash?.(lookup.record.tokenHash);
    return null;
  }
  return authorized;
}

function authorizeBrokerCatalog(deps: LlmBrokerAppDeps, now: () => number) {
  return async (req: Request, res: ExpressResponse, next: NextFunction): Promise<void> => {
    res.setHeader("cache-control", "no-store");
    try {
      const record = await authorizeBrokerCredential(deps, req, res, now, {
        bypassCache: true,
      });
      if (!record) return;
      if (record.purpose !== "model") {
        res.status(403).json({ error: "model catalog requires a model credential" });
        return;
      }
      res.locals.catalogCredential = record;
      next();
    } catch (error) {
      reportBrokerResolutionError(deps, error);
      res.status(503).json({ error: "model catalog unavailable" });
    }
  };
}

function createBrokerCatalogHandler(deps: LlmBrokerAppDeps, now: () => number) {
  return async (req: Request, res: ExpressResponse): Promise<void> => {
    const record: ModelBrokerTokenRecord = res.locals.catalogCredential;
    try {
      const configured = record.provider === "vertex"
        ? providerConfigured(deps, "vertex")
        : "key" in await resolveProviderKeyForRequest({
            record,
            providerKeys: deps.providerKeys,
            providerKeyResolver: deps.providerKeyResolver,
            bypassCache: true,
            onError: (error) => reportBrokerResolutionError(deps, error),
          });
      if (!await authorizeBrokerCredential(deps, req, res, now, { bypassCache: true })) return;
      if (!configured) {
        res.status(503).json({ error: `${record.provider} upstream is not configured` });
        return;
      }
      res.json({
        schemaVersion: 1,
        provider: record.provider,
        purpose: record.purpose,
        agentId: record.trace?.agentId ?? null,
        providerCredentialConfigured: true,
        admission: "request-time",
        routes: Array.from(ALLOWED_ENDPOINTS_BY_PROVIDER[record.provider], (route) => {
          const [method, path] = route.split(" ");
          return { method, path };
        }),
        models: modelCatalogForProvider(record.provider),
      });
    } catch (error) {
      reportBrokerResolutionError(deps, error);
      res.status(503).json({ error: "model catalog unavailable" });
    }
  };
}

async function resolveBrokerRequest(
  options: BrokerRequestHandlerOptions,
  req: Request,
  res: ExpressResponse,
): Promise<ResolvedBrokerRequest | null> {
  const { deps, now } = options;
  const url = requestUrl(req);
  if (!allowedEndpoint(req, url)) {
    res.status(404).json({ error: "unsupported LLM broker endpoint" });
    return null;
  }
  const record = await authorizeBrokerCredential(deps, req, res, now, {
    bypassCache: false,
    onInvalidToken: options.onInvalidToken,
  });
  if (!record) return null;
  if (!providerAllowedEndpoint(record, req, url)) {
    res.status(404).json({ error: "unsupported LLM broker endpoint" });
    return null;
  }
  const requestMetadata = readRequestMetadata(req.body);
  const requestModel = requestMetadata.model;
  if (record.provider === "meta") {
    if (requestModel !== "muse-ember-1.0") {
      res.status(400).json({ error: "unsupported Meta model" });
      return null;
    }
    const body = JSON.parse(String(req.body));
    if (body.previous_response_id != null || body.conversation != null || body.background === true) {
      res.status(400).json({ error: "Meta broker requires stateless Responses requests" });
      return null;
    }
  }
  if (record.purpose === "embeddings" && requestModel !== PLATFORM_OPENAI_EMBEDDING_MODEL) {
    res.status(400).json({ error: "unsupported embedding model" });
    return null;
  }
  const providerKey = await providerKeyForBrokerRequest(deps, { url, record, requestModel }, res);
  if (!providerKey) return null;
  const grant = await resolveGrantForBrokerRequest(deps, record, now(), res, providerKey);
  if (!grant) return null;
  let rail: ModelBrokerRail;
  try {
    rail = options.rails.rail(grant.rail);
  } catch (error) {
    reportBrokerResolutionError(deps, error);
    res.status(503).json({ error: "model broker rail unavailable" });
    return null;
  }
  return { url, record, requestModel, requestMetadata, providerKey, grant, rail };
}

function brokerGateLogger(
  deps: LlmBrokerAppDeps,
  context: ResolvedBrokerRequest,
): GateLogger {
  const { record, providerKey, grant, requestModel, url } = context;
  return (decision, served, extra) => {
    deps.log?.("llm-broker gate", {
      decision,
      gatewayId: record.gatewayId,
      ownerUid: record.ownerUid,
      provider: record.provider,
      purpose: record.purpose,
      path: url.pathname,
      keySource: providerKey.source,
      spendWindowUsd: grant.limits.spendWindowUsd,
      spendWeekUsd: grant.limits.spendWeekUsd,
      requestsPerMinute: grant.limits.requestsPerMinute,
      rail: grant.rail,
      ...context.rail.logFields(grant, served),
      requestModel,
      ...extra,
    });
  };
}

async function reportBudgetGateDenial(
  deps: LlmBrokerAppDeps,
  record: ModelBrokerTokenRecord,
  gate: GateDecisionDenied,
): Promise<void> {
  if (!gate.budgetInterruption || !record.ownerUid || !deps.onBudgetInterruption) return;
  try {
    await deps.onBudgetInterruption({
      uid: record.ownerUid,
      reason: gate.budgetInterruption,
    });
  } catch (error) {
    reportBrokerResolutionError(deps, error);
  }
}

function reservationForAllowedRequest(args: {
  reservations: InFlightSpendReservationTracker;
  ownerKey: string;
  record: ModelBrokerTokenRecord;
  providerKey: ModelBrokerProviderKey;
  grant: OwnerModelBrokerGrant;
  rail: ModelBrokerRail;
  gate: GateDecisionAllowed;
  projectedChargeUsd: number;
}): InFlightSpendReservation | null {
  if (args.projectedChargeUsd <= 0) return null;
  if (args.record.purpose === "embeddings" || args.providerKey.source === "owner_model_credential") {
    return null;
  }
  const meter = args.rail.meter({
    grant: args.grant,
    gate: args.gate,
    ownerUid: args.record.ownerUid ?? null,
  });
  if (meter.charge.balanceDebit) {
    return args.reservations.reserve({
      ownerKey: args.ownerKey,
      amountUsd: args.projectedChargeUsd * meter.charge.priceMultiplier,
      balanceDebit: meter.charge.balanceDebit,
    });
  }
  if (args.gate.budgetFunded && args.grant.fundedBudget) {
    return args.reservations.reserve({
      ownerKey: args.ownerKey,
      amountUsd: args.projectedChargeUsd,
      fundedBudgetLedgerKey: args.grant.fundedBudget.ledgerKey,
    });
  }
  if (
    !args.gate.budgetFunded &&
    meter.countsTowardSpendWindow &&
    (args.grant.limits.spendWindowUsd !== null || args.grant.limits.spendWeekUsd !== null)
  ) {
    return args.reservations.reserve({
      ownerKey: args.ownerKey,
      amountUsd: args.projectedChargeUsd,
    });
  }
  return null;
}

function createBrokerRequestHandler(options: BrokerRequestHandlerOptions) {
  const { requireOwnerGrants, resolveGrant, resolveOwnerAccess } = options.deps;
  if (requireOwnerGrants && (!resolveGrant || !resolveOwnerAccess)) {
    throw new Error("model broker owner grant enforcement requires grant and owner resolution");
  }
  return async (req: Request, res: ExpressResponse, next: NextFunction): Promise<void> => {
    let reservation: InFlightSpendReservation | null = null;
    try {
      const context = await resolveBrokerRequest(options, req, res);
      if (!context) return;
      const { deps, fetchImpl, upstreamBaseUrls, houseModels, vertexGeminiHouseModel, now, upstreamHeaderTimeoutMs } = options;
      const { url, record, requestModel, requestMetadata, providerKey, grant } = context;
      const logGate = brokerGateLogger(deps, context);
      const ownerKey = windowOwnerKey({ gatewayId: record.gatewayId, ownerUid: record.ownerUid });
      const projectedChargeUsd =
        req.method.toUpperCase() === "POST"
          ? estimateRequestReservationUsd({
              provider: record.provider,
              model: requestModel,
              bodyBytes: requestMetadata.bodyBytes,
              maxOutputTokens: requestMetadata.maxOutputTokens,
              cacheWriteTtl: requestMetadata.cacheWriteTtl,
              purpose: record.purpose,
            })
          : 0;
      const admission = await options.reservations.runSerialized(ownerKey, async () => {
        const gate = await preflightGate({
          req,
          url,
          record,
          grant,
          rail: context.rail,
          source: providerKey.source,
          usageStore: options.reservations.wrapUsageStore(deps.usageStore, projectedChargeUsd),
          now,
          onMeteringError: deps.onMeteringError ?? (() => undefined),
        });
        if (!gate.allowed) {
          return { gate, reservation: null as InFlightSpendReservation | null };
        }
        const held = reservationForAllowedRequest({
          reservations: options.reservations,
          ownerKey,
          record,
          providerKey,
          grant,
          rail: context.rail,
          gate,
          projectedChargeUsd,
        });
        return { gate, reservation: held };
      });
      reservation = admission.reservation;
      if (!admission.gate.allowed) {
        await reportBudgetGateDenial(deps, record, admission.gate);
        sendGateDenied(res, admission.gate, logGate);
        return;
      }
      await logAndForwardAllowed({
        req,
        res,
        url,
        record,
        providerKey,
        gate: admission.gate,
        fetchImpl,
        upstreamBaseUrl: upstreamBaseUrls[record.provider],
        vertex: deps.vertex,
        houseModels,
        vertexGeminiHouseModel,
        resolveHouseModel: deps.resolveHouseModel,
        requireHouseModelProvider: deps.requireHouseModelProvider,
        requestModel,
        logGate,
        rail: context.rail,
        grant,
        fundedBudget: grant.fundedBudget,
        usageStore: deps.usageStore,
        upstreamHeaderTimeoutMs,
        now,
        onMeteringError: deps.onMeteringError ?? (() => undefined),
        log: deps.log,
      });
    } catch (err) {
      next(err);
    } finally {
      reservation?.release();
    }
  };
}

function clientIpKey(req: Request): string {
  return req.ip || req.socket?.remoteAddress || "unknown";
}

function claimedGatewayPrefix(token: string): string | null {
  const match = TOKEN_GATEWAY_PREFIX_RE.exec(token);
  return match ? match[1] : null;
}

function createPreAuthPostRateLimiter(
  deps: Pick<LlmBrokerAppDeps, "store" | "preAuthRateLimit">,
  now: () => number,
) {
  const config = deps.preAuthRateLimit;
  const maxBuckets = config?.maxBuckets ?? DEFAULT_PRE_AUTH_MAX_BUCKETS;
  const ipRequestBucket = new BoundedTokenBucket({
    capacity: config?.capacity ?? DEFAULT_PRE_AUTH_CAPACITY,
    refillPerSecond: config?.refillPerSecond ?? DEFAULT_PRE_AUTH_REFILL_PER_SECOND,
    maxBuckets,
  });
  const gatewayRequestBucket = new BoundedTokenBucket({
    capacity: config?.capacity ?? DEFAULT_PRE_AUTH_CAPACITY,
    refillPerSecond: config?.refillPerSecond ?? DEFAULT_PRE_AUTH_REFILL_PER_SECOND,
    maxBuckets,
  });
  const invalidAuthBucket = new BoundedTokenBucket({
    capacity: config?.invalidCapacity ?? DEFAULT_PRE_AUTH_INVALID_CAPACITY,
    refillPerSecond: config?.invalidRefillPerSecond ?? DEFAULT_PRE_AUTH_INVALID_REFILL_PER_SECOND,
    maxBuckets,
  });

  const middleware = (req: Request, res: ExpressResponse, next: NextFunction): void => {
    const url = requestUrl(req);
    if (!allowedEndpoint(req, url)) {
      res.status(404).json({ error: "unsupported LLM broker endpoint" });
      return;
    }
    if (req.method.toUpperCase() !== "POST") {
      next();
      return;
    }
    const nowMs = now();
    const ipKey = clientIpKey(req);
    const token = authToken(req);
    const knownValidToken = token.length > 0 && deps.store.hasValidCachedToken?.(token, nowMs) === true;
    if (!knownValidToken) {
      const invalidRetryAfter = invalidAuthBucket.retryAfterSeconds(ipKey, nowMs);
      if (invalidRetryAfter !== null) {
        res.setHeader("retry-after", String(invalidRetryAfter));
        res.status(429).json({ error: "too many invalid broker authentication attempts" });
        return;
      }
    }
    const ipDecision = ipRequestBucket.take(ipKey, nowMs);
    if (!ipDecision.allowed) {
      res.setHeader("retry-after", String(ipDecision.retryAfterSeconds));
      res.status(429).json({ error: "model broker pre-auth rate limit exceeded" });
      return;
    }
    if (!token) {
      invalidAuthBucket.take(ipKey, nowMs);
      res.status(401).json({ error: "invalid broker token" });
      return;
    }
    const gatewayPrefix = claimedGatewayPrefix(token);
    if (gatewayPrefix) {
      const gwDecision = gatewayRequestBucket.take(`${ipKey}\0${gatewayPrefix}`, nowMs);
      if (!gwDecision.allowed) {
        res.setHeader("retry-after", String(gwDecision.retryAfterSeconds));
        res.status(429).json({ error: "model broker pre-auth rate limit exceeded" });
        return;
      }
    }
    next();
  };

  const recordInvalidToken = (req: Request): void => {
    invalidAuthBucket.take(clientIpKey(req), now());
  };

  return { middleware, recordInvalidToken };
}

export function createLlmBrokerApp(deps: LlmBrokerAppDeps): express.Express {
  const app = express();
  const fetchImpl = deps.fetchImpl ?? fetch;
  const upstreamBaseUrls: Record<ModelBrokerProvider, string> = {
    anthropic: trimTrailingSlash(
      configuredString(
        deps.providerUpstreamBaseUrls?.anthropic,
        deps.upstreamBaseUrl,
        DEFAULT_ANTHROPIC_UPSTREAM_BASE_URL,
      ),
    ),
    openrouter: trimTrailingSlash(
      configuredString(
        deps.providerUpstreamBaseUrls?.openrouter,
        DEFAULT_OPENROUTER_UPSTREAM_BASE_URL,
      ),
    ),
    openai: trimTrailingSlash(
      configuredString(
        deps.providerUpstreamBaseUrls?.openai,
        DEFAULT_OPENAI_UPSTREAM_BASE_URL,
      ),
    ),
    vertex: "",
    meta: "https://api.meta.ai",
  };
  const houseModels: Record<ModelBrokerProvider, string> = {
    anthropic: configuredString(
      deps.providerHouseModels?.anthropic,
      deps.houseModel,
      DEFAULT_HOUSE_MODEL,
    ),
    openrouter: configuredString(
      deps.providerHouseModels?.openrouter,
      DEFAULT_OPENROUTER_HOUSE_MODEL,
    ),
    openai: configuredString(
      deps.providerHouseModels?.openai,
      DEFAULT_OPENAI_HOUSE_MODEL,
    ),
    vertex: configuredString(
      deps.providerHouseModels?.vertex,
      DEFAULT_VERTEX_HOUSE_MODEL,
    ),
    meta: "muse-ember-1.0",
  };
  const vertexGeminiHouseModel = configuredString(
    deps.vertexGeminiHouseModel,
    DEFAULT_VERTEX_GEMINI_HOUSE_MODEL,
  );
  const now = deps.now ?? Date.now;
  const upstreamHeaderTimeoutMs =
    deps.upstreamHeaderTimeoutMs ?? DEFAULT_UPSTREAM_HEADER_TIMEOUT_MS;
  const reservations = deps.inFlightReservations ?? new InFlightSpendReservationTracker();
  const preAuth = createPreAuthPostRateLimiter(deps, now);

  app.disable("x-powered-by");

  app.get("/healthz", (_req, res) => {
    res.json({
      status: "ok",
      service: "llm-broker",
      providers: {
        anthropic: providerConfigured(deps, "anthropic"),
        openrouter: providerConfigured(deps, "openrouter"),
        openai: providerConfigured(deps, "openai"),
        vertex: providerConfigured(deps, "vertex"),
        meta: providerConfigured(deps, "meta"),
      },
    });
  });

  app.get("/v1/catalog", rateLimit({
    windowMs: 60_000, limit: 2400, standardHeaders: false, legacyHeaders: false,
    skipSuccessfulRequests: true,
    requestWasSuccessful: (_req, res) => Boolean(res.locals.catalogCredential),
  }), authorizeBrokerCatalog(deps, now), rateLimit({
    windowMs: 60_000, limit: 120, standardHeaders: "draft-7", legacyHeaders: false,
    keyGenerator: (_req, res) => {
      const record: ModelBrokerTokenRecord = res.locals.catalogCredential;
      return JSON.stringify([record.gatewayId, record.ownerUid]);
    },
    message: { error: "model catalog rate limit exceeded" },
  }), createBrokerCatalogHandler(deps, now));

  if (deps.controlRouter) {
    app.use("/v1", deps.controlRouter);
  }

  app.use(
    "/v1",
    rateLimit({
      windowMs: 60_000,
      limit: 60_000,
      standardHeaders: false,
      legacyHeaders: false,
    }),
    preAuth.middleware,
    express.raw({ type: "*/*", limit: deps.bodyLimit ?? DEFAULT_BODY_LIMIT }),
    createBrokerRequestHandler({
      deps,
      rails: deps.rails,
      fetchImpl,
      upstreamBaseUrls,
      houseModels,
      vertexGeminiHouseModel,
      now,
      upstreamHeaderTimeoutMs,
      reservations,
      onInvalidToken: preAuth.recordInvalidToken,
    }),
  );

  app.use((err: Error, _req: Request, res: ExpressResponse, _next: NextFunction) => {
    if (res.headersSent) return;
    if (err instanceof UpstreamHeaderTimeoutError) {
      res.status(504).json({ error: err.message });
      return;
    }
    res.status(502).json({ error: "llm broker upstream failure", message: err.message });
  });

  return app;
}
