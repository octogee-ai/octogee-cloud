import { describe, expect, it } from "vitest";

import {
  VertexRequestError,
  computeVertexCost,
  parseVertexModelPrices,
  resolveVertexModel,
  translateVertexChatCompletionsRequest,
  translateVertexMessagesRequest,
  vertexModelsList,
  vertexOpenAiUpstreamUrl,
  vertexProviderConfigFromEnv,
  vertexUpstreamUrl,
} from "../vertex.js";

const PRICES_JSON = JSON.stringify({
  "claude-haiku-4-5@20251001": {
    inputPerMTok: 1,
    outputPerMTok: 5,
    cacheReadPerMTok: 0.1,
    cacheWrite5mPerMTok: 1.25,
    cacheWrite1hPerMTok: 2,
  },
  "claude-sonnet-5": {
    inputPerMTok: 2,
    outputPerMTok: 10,
    cacheReadPerMTok: 0.2,
    cacheWrite5mPerMTok: 2.5,
    cacheWrite1hPerMTok: 4,
  },
});

function env(overrides: Record<string, string | undefined>): NodeJS.ProcessEnv {
  return {
    PLATFORM_VERTEX_ENABLED: "true",
    PLATFORM_VERTEX_PROJECT_ID: "octogee-test",
    PLATFORM_VERTEX_MODEL_PRICES: PRICES_JSON,
    ...overrides,
  };
}

describe("vertexProviderConfigFromEnv", () => {
  it("returns null (provider not registered) when the enable flag is unset or false", () => {
    expect(vertexProviderConfigFromEnv({})).toBeNull();
    expect(vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_ENABLED: "false" }))).toBeNull();
    expect(vertexProviderConfigFromEnv({ PLATFORM_VERTEX_PROJECT_ID: "octogee" })).toBeNull();
  });

  it("defaults the location to global and parses the price table", () => {
    const config = vertexProviderConfigFromEnv(env({}));
    expect(config).toMatchObject({ projectId: "octogee-test", location: "global" });
    expect(Object.keys(config!.prices)).toEqual(["claude-haiku-4-5@20251001", "claude-sonnet-5"]);
    expect(vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_LOCATION: " us-east5 " }))?.location).toBe("us-east5");
  });

  it("throws at boot when enabled without a project id", () => {
    expect(() => vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_PROJECT_ID: undefined }))).toThrow(
      /PLATFORM_VERTEX_PROJECT_ID/,
    );
    expect(() => vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_PROJECT_ID: "  " }))).toThrow(
      /PLATFORM_VERTEX_PROJECT_ID/,
    );
  });

  it("throws at boot when enabled without a parseable price table", () => {
    expect(() => vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_MODEL_PRICES: undefined }))).toThrow(
      /PLATFORM_VERTEX_MODEL_PRICES/,
    );
    expect(() => vertexProviderConfigFromEnv(env({ PLATFORM_VERTEX_MODEL_PRICES: "{not json" }))).toThrow(
      /PLATFORM_VERTEX_MODEL_PRICES/,
    );
  });
});

describe("parseVertexModelPrices", () => {
  it("rejects entries missing a rate, negative rates, and an empty table", () => {
    expect(() => parseVertexModelPrices({})).toThrow(/at least one model/);
    expect(() =>
      parseVertexModelPrices({ m: { inputPerMTok: 1, outputPerMTok: 5, cacheReadPerMTok: 0.1, cacheWrite5mPerMTok: 1.25 } }),
    ).toThrow(/cacheWrite1hPerMTok/);
    expect(() =>
      parseVertexModelPrices({
        m: { inputPerMTok: -1, outputPerMTok: 5, cacheReadPerMTok: 0.1, cacheWrite5mPerMTok: 1.25, cacheWrite1hPerMTok: 2 },
      }),
    ).toThrow(/inputPerMTok/);
  });

  it("accepts an optional long-context tier", () => {
    const prices = parseVertexModelPrices({
      m: {
        inputPerMTok: 1, outputPerMTok: 5, cacheReadPerMTok: 0.1, cacheWrite5mPerMTok: 1.25, cacheWrite1hPerMTok: 2,
        longContext: { aboveInputTokens: 100_000, inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.2, cacheWrite5mPerMTok: 2.5, cacheWrite1hPerMTok: 4 },
      },
    });
    expect(prices.m.longContext?.aboveInputTokens).toBe(100_000);
  });
});

describe("resolveVertexModel", () => {
  it("accepts the catalog id, the bare alias, and the Vertex id, returning the Vertex id", () => {
    expect(resolveVertexModel("vertex/claude-haiku-4-5")).toBe("claude-haiku-4-5@20251001");
    expect(resolveVertexModel("claude-haiku-4-5")).toBe("claude-haiku-4-5@20251001");
    expect(resolveVertexModel("claude-haiku-4-5@20251001")).toBe("claude-haiku-4-5@20251001");
    expect(resolveVertexModel("claude-sonnet-5")).toBe("claude-sonnet-5");
    expect(resolveVertexModel("vertex/gemini-3.1-flash-lite")).toBe("google/gemini-3.1-flash-lite");
    expect(resolveVertexModel("gemini-3.1-flash-lite", "openai-completions")).toBe("google/gemini-3.1-flash-lite");
    expect(resolveVertexModel("google/gemini-3.1-pro-preview", "openai-completions")).toBe(
      "google/gemini-3.1-pro-preview",
    );
  });

  it("filters cross-protocol models and returns null for non-Vertex models", () => {
    expect(resolveVertexModel("gemini-3.1-flash-lite", "anthropic-messages")).toBeNull();
    expect(resolveVertexModel("claude-sonnet-5", "openai-completions")).toBeNull();
    expect(resolveVertexModel("gpt-5.4-mini")).toBeNull();
    expect(resolveVertexModel("anthropic/claude-haiku-4-5")).toBeNull();
  });
});

describe("vertexUpstreamUrl", () => {
  const config = { projectId: "octogee", location: "global", prices: {} };

  it("targets the global host and the streaming or unary rawPredict verb", () => {
    expect(vertexUpstreamUrl(config, "claude-sonnet-5", false)).toBe(
      "https://aiplatform.googleapis.com/v1/projects/octogee/locations/global/publishers/anthropic/models/claude-sonnet-5:rawPredict",
    );
    expect(vertexUpstreamUrl(config, "claude-haiku-4-5@20251001", true)).toBe(
      "https://aiplatform.googleapis.com/v1/projects/octogee/locations/global/publishers/anthropic/models/claude-haiku-4-5@20251001:streamRawPredict",
    );
  });

  it("targets the regional host for a named region", () => {
    expect(vertexUpstreamUrl({ ...config, location: "us-east5" }, "claude-sonnet-4-6", true)).toBe(
      "https://us-east5-aiplatform.googleapis.com/v1/projects/octogee/locations/us-east5/publishers/anthropic/models/claude-sonnet-4-6:streamRawPredict",
    );
  });

  it("honors an explicit base URL override for tests and proxies", () => {
    expect(vertexUpstreamUrl({ ...config, baseUrl: "https://vertex.example/" }, "claude-sonnet-5", false)).toBe(
      "https://vertex.example/v1/projects/octogee/locations/global/publishers/anthropic/models/claude-sonnet-5:rawPredict",
    );
  });
});

describe("vertexOpenAiUpstreamUrl", () => {
  const config = { projectId: "octogee", location: "global", prices: {} };

  it("targets the Vertex OpenAI chat completions endpoint on global or regional hosts", () => {
    expect(vertexOpenAiUpstreamUrl(config)).toBe(
      "https://aiplatform.googleapis.com/v1/projects/octogee/locations/global/endpoints/openapi/chat/completions",
    );
    expect(vertexOpenAiUpstreamUrl({ ...config, location: "us-central1" })).toBe(
      "https://us-central1-aiplatform.googleapis.com/v1/projects/octogee/locations/us-central1/endpoints/openapi/chat/completions",
    );
    expect(vertexOpenAiUpstreamUrl({ ...config, baseUrl: "https://vertex.example/" })).toBe(
      "https://vertex.example/v1/projects/octogee/locations/global/endpoints/openapi/chat/completions",
    );
  });
});

describe("vertexModelsList", () => {
  it("lists priced Claude and Gemini models in OpenAI list shape", () => {
    const prices = parseVertexModelPrices({
      ...JSON.parse(PRICES_JSON),
      "google/gemini-3.1-flash-lite": {
        inputPerMTok: 0.25, outputPerMTok: 1.5, cacheReadPerMTok: 0.025, cacheWrite5mPerMTok: 0, cacheWrite1hPerMTok: 0,
      },
    });
    expect(vertexModelsList(prices)).toEqual({
      object: "list",
      data: [
        { id: "claude-sonnet-5", object: "model", created: 0, owned_by: "anthropic" },
        { id: "claude-haiku-4-5", object: "model", created: 0, owned_by: "anthropic" },
        { id: "gemini-3.1-flash-lite", object: "model", created: 0, owned_by: "google" },
      ],
    });
  });
});

describe("translateVertexChatCompletionsRequest", () => {
  it("maps Gemini refs to the Vertex publisher id and enables streaming usage", () => {
    const translated = translateVertexChatCompletionsRequest({
      body: Buffer.from(JSON.stringify({
        model: "gemini-3.1-flash-lite",
        stream: true,
        reasoning_effort: "high",
        messages: [{ role: "user", content: "hi" }],
      })),
    });
    expect(translated.model).toBe("google/gemini-3.1-flash-lite");
    expect(translated.stream).toBe(true);
    expect(JSON.parse(translated.body.toString("utf8"))).toEqual({
      model: "google/gemini-3.1-flash-lite",
      stream: true,
      stream_options: { include_usage: true },
      reasoning_effort: "high",
      messages: [{ role: "user", content: "hi" }],
    });
  });

  it("rejects Claude models and non-Vertex models on chat completions", () => {
    expect(() =>
      translateVertexChatCompletionsRequest({
        body: Buffer.from(JSON.stringify({ model: "claude-sonnet-5", messages: [] })),
      }),
    ).toThrow(/claude-sonnet-5/);
    expect(() =>
      translateVertexChatCompletionsRequest({
        body: Buffer.from(JSON.stringify({ model: "gpt-5.4-mini", messages: [] })),
      }),
    ).toThrow(/gpt-5.4-mini/);
  });
});

describe("translateVertexMessagesRequest", () => {
  it("moves the model into the path, stamps anthropic_version, and keeps the rest of the body", () => {
    const translated = translateVertexMessagesRequest({
      body: Buffer.from(JSON.stringify({
        model: "claude-haiku-4-5",
        max_tokens: 64,
        stream: true,
        messages: [{ role: "user", content: [{ type: "text", text: "hi", cache_control: { type: "ephemeral" } }] }],
      })),
      betaHeader: undefined,
    });
    expect(translated.model).toBe("claude-haiku-4-5@20251001");
    expect(translated.stream).toBe(true);
    expect(JSON.parse(translated.body.toString("utf8"))).toEqual({
      anthropic_version: "vertex-2023-10-16",
      max_tokens: 64,
      stream: true,
      messages: [{ role: "user", content: [{ type: "text", text: "hi", cache_control: { type: "ephemeral" } }] }],
    });
  });

  it("carries anthropic-beta header values into the body as anthropic_beta", () => {
    const translated = translateVertexMessagesRequest({
      body: Buffer.from(JSON.stringify({ model: "claude-sonnet-5", messages: [] })),
      betaHeader: "context-1m-2025-08-07, prompt-caching-2024-07-31",
    });
    expect(translated.stream).toBe(false);
    expect(JSON.parse(translated.body.toString("utf8")).anthropic_beta).toEqual([
      "context-1m-2025-08-07",
      "prompt-caching-2024-07-31",
    ]);
  });

  it("rejects a non-JSON body, a missing model, and a model Vertex does not serve", () => {
    expect(() => translateVertexMessagesRequest({ body: Buffer.from("nope"), betaHeader: undefined })).toThrow(
      VertexRequestError,
    );
    expect(() =>
      translateVertexMessagesRequest({ body: Buffer.from(JSON.stringify({ messages: [] })), betaHeader: undefined }),
    ).toThrow(/model/);
    expect(() =>
      translateVertexMessagesRequest({
        body: Buffer.from(JSON.stringify({ model: "gpt-5.4-mini", messages: [] })),
        betaHeader: undefined,
      }),
    ).toThrow(/gpt-5.4-mini/);
  });
});

describe("computeVertexCost", () => {
  const prices = parseVertexModelPrices(JSON.parse(PRICES_JSON));

  it("prices input, output, cache reads, and 5m cache writes from the table", () => {
    const cost = computeVertexCost(prices, "claude-haiku-4-5@20251001", {
      inputTokens: 1_000_000,
      outputTokens: 200_000,
      cacheCreationInputTokens: 400_000,
      cacheReadInputTokens: 2_000_000,
    }, "5m");
    expect(cost).toEqual({
      input: 1,
      output: 1,
      cacheRead: 0.2,
      cacheWrite: 0.5,
      total: 2.7,
      pricingModel: "vertex:claude-haiku-4-5@20251001",
    });
  });

  it("prices cache writes at the 1h rate when the request used a 1h breakpoint", () => {
    const cost = computeVertexCost(prices, "claude-sonnet-5", {
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationInputTokens: 500_000,
      cacheReadInputTokens: 0,
    }, "1h");
    expect(cost.cacheWrite).toBe(2);
    expect(cost.total).toBe(2);
  });

  it("switches to the long-context tier when total input exceeds its threshold", () => {
    const tiered = parseVertexModelPrices({
      m: {
        inputPerMTok: 1, outputPerMTok: 5, cacheReadPerMTok: 0.1, cacheWrite5mPerMTok: 1.25, cacheWrite1hPerMTok: 2,
        longContext: { aboveInputTokens: 100_000, inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.2, cacheWrite5mPerMTok: 2.5, cacheWrite1hPerMTok: 4 },
      },
    });
    const usage = { inputTokens: 50_000, outputTokens: 10_000, cacheCreationInputTokens: 0, cacheReadInputTokens: 60_000 };
    expect(computeVertexCost(tiered, "m", usage, "5m").total).toBeCloseTo(0.1 + 0.1 + 0.012, 10);
    expect(computeVertexCost(tiered, "m", { ...usage, cacheReadInputTokens: 40_000 }, "5m").total).toBeCloseTo(
      0.05 + 0.05 + 0.004,
      10,
    );
  });

  it("throws instead of pricing an unlisted model at zero", () => {
    expect(() =>
      computeVertexCost(prices, "claude-opus-5", {
        inputTokens: 10, outputTokens: 1, cacheCreationInputTokens: 0, cacheReadInputTokens: 0,
      }, "5m"),
    ).toThrow(/no price entry.*claude-opus-5/);
  });
});
