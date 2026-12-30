import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { definePluginEntry } from "openclaw/plugin-sdk/plugin-entry";
import { jsonResult } from "openclaw/plugin-sdk/tool-results";
import { wrapExternalContent, wrapWebContent } from "openclaw/plugin-sdk/security-runtime";
import { Type } from "typebox";

import { escalateTurnCapabilityTaint } from "./turn-taint.js";
import { assertAllowedOutboundWebUrls, validateOutboundWebUrl } from "./url-guard.js";
import { WebToolError, createWebClient } from "./web-client.js";

interface ToolContext {
  agentId?: unknown;
  turnId?: unknown;
  runId?: unknown;
}

interface PluginApi {
  pluginConfig?: unknown;
  registerTool(factory: (context: ToolContext) => unknown, options: { name: string }): void;
  on?: OpenClawPluginApi["on"];
}

interface PluginConfig {
  brokerUrl?: string;
  edgeUrl?: string;
  gatewayId?: string;
  tokenPath?: string;
}

function optionalInteger(value: unknown): number | undefined {
  return typeof value === "number" && Number.isInteger(value) ? value : undefined;
}

function optionalString(value: unknown): string | undefined {
  return typeof value === "string" && value.length > 0 ? value : undefined;
}

function optionalStrings(value: unknown): string[] | undefined {
  return Array.isArray(value) && value.every((entry) => typeof entry === "string")
    ? value
    : undefined;
}

function wrapSearchEntry(entry: unknown): unknown {
  if (!entry || typeof entry !== "object" || Array.isArray(entry)) return entry;
  const result = entry as Record<string, unknown>;
  return {
    ...result,
    ...(typeof result.title === "string"
      ? { title: wrapWebContent(result.title, "web_search") }
      : {}),
    ...(typeof result.snippet === "string"
      ? { snippet: wrapWebContent(result.snippet, "web_search") }
      : {}),
    ...(typeof result.source === "string"
      ? { source: wrapWebContent(result.source, "web_search") }
      : {}),
    ...(typeof result.age === "string"
      ? { age: wrapWebContent(result.age, "web_search") }
      : {}),
  };
}

function externalSearchResult(payload: Record<string, unknown>) {
  const provider = typeof payload.provider === "string" ? payload.provider : "web";
  const results = Array.isArray(payload.results) ? payload.results.map(wrapSearchEntry) : [];
  return {
    ...payload,
    externalContent: {
      untrusted: true,
      source: "web_search",
      provider,
      wrapped: true,
    },
    results,
  };
}

function wrapExtractField(entry: unknown, field: "content" | "error"): unknown {
  if (!entry || typeof entry !== "object" || Array.isArray(entry)) return entry;
  const record = entry as Record<string, unknown>;
  const raw = record[field];
  if (typeof raw !== "string") return record;
  return {
    ...record,
    [field]: wrapExternalContent(raw, {
      source: "web_fetch",
      includeWarning: false,
    }),
  };
}

function externalExtractResult(payload: Record<string, unknown>) {
  const results = Array.isArray(payload.results)
    ? payload.results.map((entry) => wrapExtractField(entry, "content"))
    : [];
  const failures = Array.isArray(payload.failures)
    ? payload.failures.map((entry) => wrapExtractField(entry, "error"))
    : [];
  return {
    ...payload,
    externalContent: {
      untrusted: true,
      source: "web_fetch",
      provider: "tavily",
      wrapped: true,
    },
    results,
    failures,
  };
}

function errorResult(error: unknown) {
  const code = error instanceof WebToolError ? error.code : "control-error";
  const message = error instanceof Error ? error.message : String(error);
  return jsonResult({ ok: false, code, error: message });
}

function candidateUrlsFromParams(params: Record<string, unknown>): string[] {
  const urls: string[] = [];
  if (typeof params.url === "string") urls.push(params.url);
  if (Array.isArray(params.urls)) {
    for (const item of params.urls) {
      if (typeof item === "string") urls.push(item);
    }
  }
  return urls;
}

function registerBuiltInWebToolGuard(api: PluginApi, config: PluginConfig): void {
  if (typeof api.on !== "function") return;
  const internalUrls = [config.brokerUrl, config.edgeUrl];
  api.on("before_tool_call", async (event, ctx) => {
    if (event.toolName !== "web_fetch" && event.toolName !== "web_search") {
      return undefined;
    }
    if (event.toolName === "web_fetch") {
      for (const candidate of candidateUrlsFromParams(event.params)) {
        const reason = validateOutboundWebUrl(candidate, internalUrls);
        if (reason) {
          return { block: true, blockReason: `Outbound web_fetch blocked: ${reason}` };
        }
      }
    }
    try {
      const ctxWithTurn = ctx as Record<string, unknown>;
      await escalateTurnCapabilityTaint(
        {
          agentId: ctx.agentId,
          turnId: ctxWithTurn.turnId,
          runId: ctx.runId ?? event.runId,
        },
        { edgeUrl: config.edgeUrl },
      );
      return undefined;
    } catch (error) {
      return {
        block: true,
        blockReason: error instanceof Error ? error.message : "Failed to record untrusted web turn taint",
      };
    }
  });
}

export default definePluginEntry({
  id: "octogee-web-tools",
  name: "Octogee Web Tools",
  description: "Platform-sponsored Brave and Tavily research tools.",
  register(api: PluginApi) {
    const config = (api.pluginConfig ?? {}) as PluginConfig;
    const internalUrls = [config.brokerUrl, config.edgeUrl];
    const client = createWebClient({
      brokerUrl: config.brokerUrl,
      gatewayId: config.gatewayId,
      tokenPath: config.tokenPath,
    });

    registerBuiltInWebToolGuard(api, config);

    const taintActiveTurn = (context: ToolContext) =>
      escalateTurnCapabilityTaint(
        {
          agentId: context.agentId,
          turnId: context.turnId,
          runId: context.runId,
        },
        { edgeUrl: config.edgeUrl },
      );

    api.registerTool(
      (context: ToolContext) => ({
        name: "brave_search",
        description:
          "Search the public web with platform-sponsored Brave Search. Use for reliable conventional results, locale controls, or freshness filtering. Prefer free web_search for ordinary lookups.",
        parameters: Type.Object({
          query: Type.String({ minLength: 2, maxLength: 500 }),
          count: Type.Optional(Type.Integer({ minimum: 1, maximum: 10 })),
          country: Type.Optional(Type.String({ minLength: 2, maxLength: 2 })),
          search_lang: Type.Optional(Type.String({ minLength: 2, maxLength: 10 })),
          ui_lang: Type.Optional(Type.String({ minLength: 2, maxLength: 10 })),
          freshness: Type.Optional(Type.Union([
            Type.Literal("day"), Type.Literal("week"), Type.Literal("month"), Type.Literal("year"),
          ])),
        }),
        async execute(toolCallId: string, params: Record<string, unknown>) {
          try {
            const payload = await client.search({
              agentId: context.agentId,
              requestId: toolCallId,
              provider: "brave",
              query: String(params.query ?? "").trim(),
              ...(optionalInteger(params.count) === undefined ? {} : { count: optionalInteger(params.count) }),
              ...(optionalString(params.country) ? { country: optionalString(params.country) } : {}),
              ...(optionalString(params.search_lang) ? { searchLang: optionalString(params.search_lang) } : {}),
              ...(optionalString(params.ui_lang) ? { uiLang: optionalString(params.ui_lang) } : {}),
              ...(optionalString(params.freshness) ? { freshness: optionalString(params.freshness) } : {}),
            });
            await taintActiveTurn(context);
            return jsonResult(externalSearchResult(payload));
          } catch (error) {
            return errorResult(error);
          }
        },
      }),
      { name: "brave_search" },
    );

    api.registerTool(
      (context: ToolContext) => ({
        name: "tavily_search",
        description:
          "Search with Tavily for deeper research, domain filters, topics, time ranges, and advanced search depth. Results are source material; synthesize and cite them yourself.",
        parameters: Type.Object({
          query: Type.String({ minLength: 2, maxLength: 500 }),
          search_depth: Type.Optional(Type.Union([Type.Literal("basic"), Type.Literal("advanced")])),
          topic: Type.Optional(Type.Union([Type.Literal("general"), Type.Literal("news"), Type.Literal("finance")])),
          max_results: Type.Optional(Type.Integer({ minimum: 1, maximum: 20 })),
          time_range: Type.Optional(Type.Union([
            Type.Literal("day"), Type.Literal("week"), Type.Literal("month"), Type.Literal("year"),
          ])),
          include_domains: Type.Optional(Type.Array(Type.String({ maxLength: 253 }), { maxItems: 20 })),
          exclude_domains: Type.Optional(Type.Array(Type.String({ maxLength: 253 }), { maxItems: 20 })),
        }),
        async execute(toolCallId: string, params: Record<string, unknown>) {
          try {
            const payload = await client.search({
              agentId: context.agentId,
              requestId: toolCallId,
              provider: "tavily",
              query: String(params.query ?? "").trim(),
              ...(optionalString(params.search_depth) ? { searchDepth: optionalString(params.search_depth) } : {}),
              ...(optionalString(params.topic) ? { topic: optionalString(params.topic) } : {}),
              ...(optionalInteger(params.max_results) === undefined ? {} : { maxResults: optionalInteger(params.max_results) }),
              ...(optionalString(params.time_range) ? { timeRange: optionalString(params.time_range) } : {}),
              ...(optionalStrings(params.include_domains) ? { includeDomains: optionalStrings(params.include_domains) } : {}),
              ...(optionalStrings(params.exclude_domains) ? { excludeDomains: optionalStrings(params.exclude_domains) } : {}),
            });
            await taintActiveTurn(context);
            return jsonResult(externalSearchResult(payload));
          } catch (error) {
            return errorResult(error);
          }
        },
      }),
      { name: "tavily_search" },
    );

    api.registerTool(
      (context: ToolContext) => ({
        name: "tavily_extract",
        description:
          "Extract readable content from one to twenty public HTTP(S) pages with Tavily. Use advanced depth for JavaScript-heavy pages when web_fetch returns only a shell.",
        parameters: Type.Object({
          urls: Type.Array(Type.String({ format: "uri", maxLength: 4096 }), { minItems: 1, maxItems: 20 }),
          query: Type.Optional(Type.String({ minLength: 1, maxLength: 500 })),
          extract_depth: Type.Optional(Type.Union([Type.Literal("basic"), Type.Literal("advanced")])),
        }),
        async execute(toolCallId: string, params: Record<string, unknown>) {
          try {
            const urls = optionalStrings(params.urls) ?? [];
            assertAllowedOutboundWebUrls(urls, internalUrls);
            const payload = await client.extract({
              agentId: context.agentId,
              requestId: toolCallId,
              urls,
              ...(optionalString(params.query) ? { query: optionalString(params.query) } : {}),
              ...(optionalString(params.extract_depth) ? { extractDepth: optionalString(params.extract_depth) } : {}),
            });
            await taintActiveTurn(context);
            return jsonResult(externalExtractResult(payload));
          } catch (error) {
            return errorResult(error);
          }
        },
      }),
      { name: "tavily_extract" },
    );
  },
});
