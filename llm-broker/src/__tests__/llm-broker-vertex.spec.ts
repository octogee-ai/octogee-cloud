import request from "supertest";
import { describe, expect, it, vi } from "vitest";

import { createLlmBrokerApp, type LlmBrokerAppDeps } from "../app.js";
import { InMemoryModelBrokerTokenStore } from "@octogee/core/model-broker/tokens";
import { InMemoryModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import { parseVertexModelPrices } from "../vertex.js";
import { operatorRailRegistry } from "@octogee/core/model-broker/rails";

const PRICES = parseVertexModelPrices({
  "claude-haiku-4-5@20251001": {
    inputPerMTok: 1, outputPerMTok: 5, cacheReadPerMTok: 0.1, cacheWrite5mPerMTok: 1.25, cacheWrite1hPerMTok: 2,
  },
  "claude-sonnet-5": {
    inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.2, cacheWrite5mPerMTok: 2.5, cacheWrite1hPerMTok: 4,
  },
  "google/gemini-3.1-flash-lite": {
    inputPerMTok: 0.25, outputPerMTok: 1.5, cacheReadPerMTok: 0.025, cacheWrite5mPerMTok: 0, cacheWrite1hPerMTok: 0,
  },
  "google/gemini-3.5-flash": {
    inputPerMTok: 1.5, outputPerMTok: 9, cacheReadPerMTok: 0.15, cacheWrite5mPerMTok: 0, cacheWrite1hPerMTok: 0,
  },
  "google/gemini-3.1-pro-preview": {
    inputPerMTok: 2, outputPerMTok: 12, cacheReadPerMTok: 0.2, cacheWrite5mPerMTok: 0, cacheWrite1hPerMTok: 0,
    longContext: {
      aboveInputTokens: 200_000,
      inputPerMTok: 4, outputPerMTok: 18, cacheReadPerMTok: 0.4, cacheWrite5mPerMTok: 0, cacheWrite1hPerMTok: 0,
    },
  },
});

function vertexDeps(overrides: Partial<NonNullable<LlmBrokerAppDeps["vertex"]>> = {}): NonNullable<LlmBrokerAppDeps["vertex"]> {
  return {
    projectId: "octogee-test",
    location: "global",
    prices: PRICES,
    accessToken: vi.fn(async () => "ya29.adc-token"),
    ...overrides,
  };
}

async function vertexToken(store: InMemoryModelBrokerTokenStore, spendWindowUsd: number | null = null): Promise<string> {
  const issued = await store.issueToken({
    gatewayId: "jack",
    ownerUid: "uid-jack",
    provider: "vertex",
    secretName: "agent-model-token-vertex-jack",
    limits: { spendWindowUsd },
    now: 1_000,
    randomBytes: (size) => Buffer.alloc(size, 7),
  });
  return issued.token;
}

function jsonUpstream(body: unknown): Response {
  return new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });
}

describe("llm broker vertex rail", () => {
  it("reports the rail unregistered and refuses vertex tokens when no vertex config is supplied", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: { anthropic: "sk-ant-platform" },
      fetchImpl: fetchMock as unknown as typeof fetch,
    });
    const token = await vertexToken(store);

    const health = await request(app).get("/healthz").expect(200);
    expect(health.body.providers).toMatchObject({ anthropic: true, vertex: false });
    const res = await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-sonnet-5", messages: [] })
      .expect(503);
    expect(res.body).toEqual({ error: "vertex upstream is not configured" });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("registers the rail from config and lists its catalog without an upstream call", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const vertex = vertexDeps();
    const app = createLlmBrokerApp({ rails: operatorRailRegistry(), store, providerKeys: {}, vertex });
    const token = await vertexToken(store);

    const health = await request(app).get("/healthz").expect(200);
    expect(health.body.providers).toMatchObject({ anthropic: false, vertex: true });
    const catalog = await request(app).get("/v1/catalog").set("x-api-key", token).expect(200);
    expect(catalog.body.provider).toBe("vertex");
    expect(catalog.body.routes).toEqual([
      { method: "GET", path: "/v1/models" },
      { method: "POST", path: "/v1/messages" },
      { method: "POST", path: "/v1/chat/completions" },
    ]);
    expect(catalog.body.models.map((m: { id: string }) => m.id)).toEqual(
      expect.arrayContaining(["vertex/claude-sonnet-5", "vertex/gemini-3.1-flash-lite"]),
    );
    expect(vertex.accessToken).not.toHaveBeenCalled();
  });

  it("translates a Messages call onto the Vertex endpoint with an ADC bearer and meters table cost", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "msg_vertex_1",
      model: "claude-sonnet-5",
      usage: {
        input_tokens: 1_000_000,
        output_tokens: 100_000,
        cache_creation_input_tokens: 200_000,
        cache_read_input_tokens: 500_000,
      },
    }));
    const vertex = vertexDeps();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex,
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 10_000,
    });
    const token = await vertexToken(store);

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .set("anthropic-version", "2023-06-01")
      .set("anthropic-beta", "context-1m-2025-08-07")
      .send({ model: "vertex/claude-sonnet-5", max_tokens: 8, messages: [{ role: "user", content: "hi" }] })
      .expect(200);

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe(
      "https://aiplatform.googleapis.com/v1/projects/octogee-test/locations/global/publishers/anthropic/models/claude-sonnet-5:rawPredict",
    );
    expect(init.headers).toMatchObject({
      authorization: "Bearer ya29.adc-token",
      "content-type": "application/json",
    });
    expect(init.headers).not.toHaveProperty("anthropic-beta");
    expect(init.headers).not.toHaveProperty("anthropic-version");
    expect(init.headers).not.toHaveProperty("x-api-key");
    expect(JSON.parse(init.body as string)).toEqual({
      anthropic_version: "vertex-2023-10-16",
      anthropic_beta: ["context-1m-2025-08-07"],
      max_tokens: 8,
      messages: [{ role: "user", content: "hi" }],
    });

    expect(usageStore.events).toHaveLength(1);
    expect(usageStore.events[0]).toMatchObject({
      upstreamId: "msg_vertex_1",
      provider: "vertex",
      gatewayId: "jack",
      ownerUid: "uid-jack",
      providerKeySource: "platform",
      model: "claude-sonnet-5",
      path: "/v1/messages",
      totalTokens: 1_800_000,
      costUsd: 2 + 1 + 0.1 + 0.5,
      pricing: { source: "provider_reported" },
      countsTowardSpendWindow: true,
    });
  });

  it("streams through streamRawPredict and prices the teed SSE usage, 1h cache writes included", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const encoder = new TextEncoder();
    const fetchMock = vi.fn(async () =>
      new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(encoder.encode(
              'event: message_start\ndata: {"type":"message_start","message":{"id":"msg_s","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":100000,"output_tokens":0,"cache_creation_input_tokens":400000,"cache_read_input_tokens":0}}}\n\n',
            ));
            controller.enqueue(encoder.encode(
              'event: message_delta\ndata: {"type":"message_delta","usage":{"output_tokens":200000}}\n\n',
            ));
            controller.close();
          },
        }),
        { status: 200, headers: { "content-type": "text/event-stream" } },
      ),
    );
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 10_000,
    });
    const token = await vertexToken(store);

    const res = await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({
        model: "claude-haiku-4-5",
        stream: true,
        system: [{ type: "text", text: "rules", cache_control: { type: "ephemeral", ttl: "1h" } }],
        messages: [],
      })
      .expect(200);

    expect(res.headers["content-type"]).toContain("text/event-stream");
    expect(res.text).toContain('"type":"message_delta"');
    const [url] = fetchMock.mock.calls[0] as unknown as [string];
    expect(url).toMatch(/models\/claude-haiku-4-5@20251001:streamRawPredict$/);
    expect(usageStore.events).toHaveLength(1);
    expect(usageStore.events[0]).toMatchObject({
      model: "claude-haiku-4-5@20251001",
      usage: { inputTokens: 100_000, outputTokens: 200_000, cacheCreationInputTokens: 400_000 },
      costUsd: 0.1 + 1 + 0.8,
      pricing: { cacheWriteTtl: "1h", source: "provider_reported" },
    });
  });

  it("refuses a catalog model with no price entry before any upstream call", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const onMeteringError = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      onMeteringError,
    });
    const token = await vertexToken(store);

    const res = await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-opus-5", messages: [] })
      .expect(503);
    expect(res.body.error).toMatch(/no price entry.*claude-opus-5/);
    expect(fetchMock).not.toHaveBeenCalled();
    expect(onMeteringError).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringMatching(/claude-opus-5/) }));
  });

  it("rejects mismatched protocol models and unsupported Vertex endpoints before upstream calls", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
    });
    const token = await vertexToken(store);

    const unsupported = await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gpt-5.4-mini", messages: [] })
      .expect(400);
    expect(unsupported.body.error).toMatch(/gpt-5.4-mini/);
    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.1-flash-lite", messages: [] })
      .expect(400);
    await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-sonnet-5", messages: [] })
      .expect(400);
    await request(app)
      .post("/v1/responses")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.1-flash-lite", input: "hi" })
      .expect(404);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("serves GET /v1/models locally for priced Vertex models", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
    });
    const token = await vertexToken(store);

    const res = await request(app).get("/v1/models").set("x-api-key", token).expect(200);
    expect(res.body).toEqual({
      object: "list",
      data: [
        { id: "claude-sonnet-5", object: "model", created: 0, owned_by: "anthropic" },
        { id: "claude-haiku-4-5", object: "model", created: 0, owned_by: "anthropic" },
        { id: "gemini-3.1-flash-lite", object: "model", created: 0, owned_by: "google" },
        { id: "gemini-3.5-flash", object: "model", created: 0, owned_by: "google" },
        { id: "gemini-3.1-pro-preview", object: "model", created: 0, owned_by: "google" },
      ],
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("proxies Vertex Gemini chat completions, counts reasoning_tokens without double-counting cached_tokens, and applies longContext rates", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "gem_resp_1",
      model: "google/gemini-3.1-pro-preview",
      choices: [{ finish_reason: "stop", index: 0, message: { role: "assistant", content: "OK" } }],
      usage: {
        prompt_tokens: 250_000,
        completion_tokens: 10_000,
        completion_tokens_details: { reasoning_tokens: 90_000 },
        prompt_tokens_details: { cached_tokens: 50_000 },
        total_tokens: 350_000,
      },
    }));
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 10_000,
    });
    const token = await vertexToken(store);

    await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("authorization", `Bearer ${token}`)
      .send({ model: "gemini-3.1-pro-preview", messages: [{ role: "user", content: "hi" }] })
      .expect(200);

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe(
      "https://aiplatform.googleapis.com/v1/projects/octogee-test/locations/global/endpoints/openapi/chat/completions",
    );
    expect(init.headers).toMatchObject({
      authorization: "Bearer ya29.adc-token",
      "content-type": "application/json",
    });
    expect(JSON.parse(init.body as string)).toEqual({
      model: "google/gemini-3.1-pro-preview",
      messages: [{ role: "user", content: "hi" }],
    });

    expect(usageStore.events).toHaveLength(1);
    expect(usageStore.events[0]).toMatchObject({
      upstreamId: "gem_resp_1",
      provider: "vertex",
      model: "google/gemini-3.1-pro-preview",
      path: "/v1/chat/completions",
      usage: {
        inputTokens: 200_000,
        outputTokens: 100_000,
        cacheReadInputTokens: 50_000,
        cacheCreationInputTokens: 0,
      },
      totalTokens: 350_000,
      pricing: { source: "provider_reported" },
      countsTowardSpendWindow: true,
    });
    expect(usageStore.events[0].costUsd).toBeCloseTo(0.8 + 1.8 + 0.02, 8);
  });

  it("does not double-count reasoning_tokens when completion_tokens already equals total output", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "gem_resp_inc",
      model: "google/gemini-3.1-flash-lite",
      choices: [{ finish_reason: "stop", index: 0, message: { role: "assistant", content: "OK" } }],
      usage: {
        prompt_tokens: 1_000,
        completion_tokens: 400,
        completion_tokens_details: { reasoning_tokens: 300 },
        total_tokens: 1_400,
      },
    }));
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 10_000,
    });
    const token = await vertexToken(store);

    await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.1-flash-lite", messages: [{ role: "user", content: "hi" }] })
      .expect(200);

    expect(usageStore.events).toHaveLength(1);
    expect(usageStore.events[0]).toMatchObject({
      usage: { inputTokens: 1_000, outputTokens: 400, cacheReadInputTokens: 0 },
      totalTokens: 1_400,
    });
  });

  it("streams Vertex Gemini chat completions with include_usage and captures omitted completion_tokens alongside reasoning_tokens", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const encoder = new TextEncoder();
    const fetchMock = vi.fn(async () =>
      new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(encoder.encode(
              'data: {"id":"gem_s1","model":"google/gemini-3.5-flash","choices":[{"delta":{"role":"assistant","content":""},"index":0}]}\n\n',
            ));
            controller.enqueue(encoder.encode(
              'data: {"id":"gem_s1","model":"google/gemini-3.5-flash","choices":[{"finish_reason":"length","index":0,"delta":{}}],"usage":{"prompt_tokens":200000,"prompt_tokens_details":{"cached_tokens":100000},"completion_tokens_details":{"reasoning_tokens":50000},"total_tokens":250000}}\n\n',
            ));
            controller.enqueue(encoder.encode("data: [DONE]\n\n"));
            controller.close();
          },
        }),
        { status: 200, headers: { "content-type": "text/event-stream" } },
      ),
    );
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 10_000,
    });
    const token = await vertexToken(store);

    const res = await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.5-flash", stream: true, messages: [{ role: "user", content: "hi" }] })
      .expect(200);

    expect(res.headers["content-type"]).toContain("text/event-stream");
    const [, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(JSON.parse(init.body as string)).toMatchObject({
      model: "google/gemini-3.5-flash",
      stream: true,
      stream_options: { include_usage: true },
    });
    expect(usageStore.events).toHaveLength(1);
    expect(usageStore.events[0]).toMatchObject({
      upstreamId: "gem_s1",
      model: "google/gemini-3.5-flash",
      usage: { inputTokens: 100_000, outputTokens: 50_000, cacheReadInputTokens: 100_000 },
      totalTokens: 250_000,
      pricing: { source: "provider_reported" },
    });
    expect(usageStore.events[0].costUsd).toBeCloseTo(0.15 + 0.45 + 0.015, 8);
  });

  it("refuses unpriced Vertex Gemini models with 503 before any upstream call", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const onMeteringError = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      onMeteringError,
    });
    const token = await vertexToken(store);

    const res = await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.8-flash", messages: [{ role: "user", content: "hi" }] })
      .expect(503);
    expect(res.body.error).toMatch(/no price entry.*google\/gemini-3\.8-flash/);
    expect(fetchMock).not.toHaveBeenCalled();
    expect(onMeteringError).toHaveBeenCalledOnce();
  });

  it("degrades an exhausted window on chat completions onto the Vertex Gemini house model", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    await usageStore.recordUsage({
      eventId: "seed-gem",
      requestId: "seed-gem",
      provider: "vertex",
      gatewayId: "jack",
      ownerUid: "uid-jack",
      model: "google/gemini-3.5-flash",
      usage: { inputTokens: 1_000_000, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
      reportedCostUsd: 1.5,
      method: "POST",
      path: "/v1/chat/completions",
      upstreamStatus: 200,
      now: 12_000,
    });
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "gem_degraded",
      model: "google/gemini-3.1-flash-lite",
      usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
    }));
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 12_000,
    });
    const token = await vertexToken(store, 1);

    await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.5-flash", messages: [{ role: "user", content: "hi" }] })
      .expect(200);

    const [, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(JSON.parse(init.body as string).model).toBe("google/gemini-3.1-flash-lite");
    expect(usageStore.events.find((e) => e.upstreamId === "gem_degraded")).toMatchObject({
      degraded: true,
      countsTowardSpendWindow: false,
      model: "google/gemini-3.1-flash-lite",
    });
  });

  it("honors a Vertex Gemini houseModelDial on chat completions and refuses mismatched protocol dials", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    await usageStore.recordUsage({
      eventId: "seed-dial",
      requestId: "seed-dial",
      provider: "vertex",
      gatewayId: "jack",
      ownerUid: "uid-jack",
      model: "google/gemini-3.5-flash",
      usage: { inputTokens: 1_000_000, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
      reportedCostUsd: 2,
      method: "POST",
      path: "/v1/chat/completions",
      upstreamStatus: 200,
      now: 12_000,
    });
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "gem_dial",
      model: "google/gemini-3.1-flash-lite",
      usage: { prompt_tokens: 4, completion_tokens: 2, total_tokens: 6 },
    }));
    const app = createLlmBrokerApp({
      rails: {
        defaultRailId: "free",
        rail: () => ({
          requiresGate: () => true,
          gate: async () => ({
            kind: "state",
            degrade: true,
            degradeReason: "free",
            houseModelDial: true,
            windowCostUsd: null,
            weekCostUsd: null,
            balanceUsd: null,
          }),
          budgetExhausted: () => ({ kind: "denied", decision: { allowed: false, status: 402, error: "exhausted" } }),
          meter: () => ({ countsTowardSpendWindow: false, charge: { balanceDebit: null, priceMultiplier: 1 } }),
          allowance: async () => ({ limitUsd: null, spentUsd: 0, remainingUsd: null }),
          throttle: async () => null,
          logFields: () => ({}),
        }),
      } as never,
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      requireHouseModelProvider: true,
      resolveHouseModel: async () => ({
        ref: "platform-vertex/gemini-3.1-flash-lite",
        provider: "vertex",
        upstreamModelId: "gemini-3.1-flash-lite",
      }),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 12_000,
    });
    const token = await vertexToken(store, 1);

    await request(app)
      .post("/v1/chat/completions")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "gemini-3.5-flash", messages: [] })
      .expect(200);
    expect(JSON.parse((fetchMock.mock.calls[0] as unknown as [string, RequestInit])[1].body as string).model).toBe(
      "google/gemini-3.1-flash-lite",
    );

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-sonnet-5", messages: [] })
      .expect(402);
  });

  it("degrades an exhausted window onto the Vertex house model", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    await usageStore.recordUsage({
      eventId: "seed",
      requestId: "seed",
      provider: "vertex",
      gatewayId: "jack",
      ownerUid: "uid-jack",
      model: "claude-sonnet-5",
      usage: { inputTokens: 1_000_000, outputTokens: 0, cacheCreationInputTokens: 0, cacheReadInputTokens: 0 },
      reportedCostUsd: 2,
      method: "POST",
      path: "/v1/messages",
      upstreamStatus: 200,
      now: 12_000,
    });
    const fetchMock = vi.fn(async () => jsonUpstream({
      id: "msg_degraded",
      model: "claude-haiku-4-5",
      usage: { input_tokens: 5, output_tokens: 2 },
    }));
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: {},
      vertex: vertexDeps(),
      fetchImpl: fetchMock as unknown as typeof fetch,
      now: () => 12_000,
    });
    const token = await vertexToken(store, 1);

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-sonnet-5", messages: [] })
      .expect(200);

    const [url] = fetchMock.mock.calls[0] as unknown as [string];
    expect(url).toMatch(/models\/claude-haiku-4-5@20251001:rawPredict$/);
    expect(usageStore.events.find((e) => e.upstreamId === "msg_degraded")).toMatchObject({
      degraded: true,
      countsTowardSpendWindow: false,
      model: "claude-haiku-4-5@20251001",
    });
  });

  it("fails closed when the ADC access token cannot be minted", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const fetchMock = vi.fn();
    const onMeteringError = vi.fn();
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      providerKeys: {},
      vertex: vertexDeps({ accessToken: vi.fn(async () => { throw new Error("metadata server unreachable"); }) }),
      fetchImpl: fetchMock as unknown as typeof fetch,
      onMeteringError,
    });
    const token = await vertexToken(store);

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", token)
      .send({ model: "claude-sonnet-5", messages: [] })
      .expect(503);
    expect(fetchMock).not.toHaveBeenCalled();
    expect(onMeteringError).toHaveBeenCalledWith(expect.objectContaining({ message: "metadata server unreachable" }));
  });
});
