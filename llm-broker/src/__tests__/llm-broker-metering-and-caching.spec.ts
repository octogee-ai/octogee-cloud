import * as http from "node:http";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { userAccountFromData, type UserAccountReader } from "@octogee/core/user-account";
import type { FundedBudget } from "@octogee/core/model-broker/budget";
import {
  createModelBrokerRailRegistry,
  operatorRail,
  operatorRailRegistry,
  type ModelBrokerRail,
} from "@octogee/core/model-broker/rails";
import {
  InMemoryModelBrokerTokenStore,
  createCachedModelBrokerTokenStore,
  createModelBrokerTokenStore,
} from "@octogee/core/model-broker/tokens";
import { InMemoryModelBrokerUsageStore } from "@octogee/core/model-broker/usage";

import { createLlmBrokerApp } from "../app.js";
import { createModelBrokerOwnerAccessResolver } from "../owner-access.js";
import { createPlatformLlmBrokerApp } from "../platform-app.js";
import { createModelBrokerProviderKeyResolver } from "../provider-keys.js";

function gatewayRoot(gatewayId: string, gatewayClass: "shared" | "isolated"): Record<string, unknown> {
  const isolated = gatewayClass === "isolated";
  return {
    gatewayId,
    createdAt: 1,
    createdBy: "test",
    updatedAt: 1,
    updatedBy: "test",
    latestRelease: 1,
    desiredRelease: 1,
    liveRelease: 1,
    desiredStatus: "running",
    configSchemaVersion: 1,
    profile: isolated ? "isolated" : null,
    gatewayClass,
    imageProfile: isolated ? "isolated" : "standard",
    sizingTier: null,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: null,
    ownerUid: isolated ? "uid-alice" : null,
    builderSlug: isolated ? "alice" : null,
    modelBrokerLimits: null,
    preemption: null,
  };
}

describe("P1-4a: client-disconnect stream billing and upstream abort", () => {
  it("aborts upstream generation immediately and records fallback usage when client disconnects mid-stream", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      limits: { spendWindowUsd: 10 },
      now: 1_000,
    });

    let upstreamAborted = false;
    let resolveAborted!: () => void;
    const abortedPromise = new Promise<void>((resolve) => {
      resolveAborted = resolve;
    });
    let streamController!: ReadableStreamDefaultController<Uint8Array>;
    const encoder = new TextEncoder();

    const fetchImpl = vi.fn(async (_url: string | URL | Request, init?: RequestInit) => {
      init?.signal?.addEventListener(
        "abort",
        () => {
          upstreamAborted = true;
          resolveAborted();
        },
        { once: true },
      );
      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          streamController = controller;
          controller.enqueue(
            encoder.encode(
              `event: message_start\ndata: ${JSON.stringify({
                type: "message_start",
                message: {
                  id: "msg_abort_1",
                  model: "claude-sonnet-4-6",
                  usage: { input_tokens: 1_000, output_tokens: 1 },
                },
              })}\n\n`,
            ),
          );
          controller.enqueue(
            encoder.encode(
              `event: content_block_delta\ndata: ${JSON.stringify({
                type: "content_block_delta",
                delta: { type: "text_delta", text: "A".repeat(4_000) },
              })}\n\n`,
            ),
          );
        },
      });
      return new Response(body, {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      });
    });

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: { anthropic: "sk-ant-test" },
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 5_000,
    });

    const server = http.createServer(app);
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    try {
      const address = server.address();
      if (!address || typeof address === "string") throw new Error("expected tcp address");

      await new Promise<void>((resolve, reject) => {
        const req = http.request(
          {
            host: "127.0.0.1",
            port: address.port,
            path: "/v1/messages",
            method: "POST",
            headers: {
              "content-type": "application/json",
              "x-api-key": issued.token,
            },
          },
          (res) => {
            let received = "";
            res.on("data", (chunk: Buffer) => {
              received += chunk.toString("utf8");
              if (received.includes("content_block_delta")) {
                req.destroy();
                res.destroy();
                resolve();
              }
            });
            res.on("error", () => resolve());
          },
        );
        req.on("error", (err) => {
          if ((err as NodeJS.ErrnoException).code === "ECONNRESET") resolve();
          else reject(err);
        });
        req.end(
          JSON.stringify({
            model: "claude-sonnet-4-6",
            stream: true,
            messages: [{ role: "user", content: "hello" }],
          }),
        );
      });

      await abortedPromise;
      expect(upstreamAborted).toBe(true);
      try {
        streamController.error(new Error("aborted"));
      } catch {
      }

      await vi.waitFor(() => {
        expect(usageStore.events).toHaveLength(1);
      });
      expect(usageStore.events[0]).toMatchObject({
        upstreamId: "msg_abort_1",
        ownerUid: "uid-alice",
      });
      expect(Number(usageStore.events[0].costUsd)).toBeGreaterThan(0);
      expect((usageStore.events[0].usage as { outputTokens: number }).outputTokens).toBeGreaterThanOrEqual(1_000);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it("synthesizes fallback input/output usage when an OpenAI SSE stream aborts before its final usage chunk", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "openai",
      secretName: "agent-model-token-openai-shared-1-uid-alice",
      limits: { spendWindowUsd: 10 },
      now: 1_000,
    });

    const encoder = new TextEncoder();
    const fetchImpl = vi.fn(async (_url: string | URL | Request, init?: RequestInit) => {
      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          init?.signal?.addEventListener(
            "abort",
            () => {
              try {
                controller.error(new Error("client aborted"));
              } catch {
              }
            },
            { once: true },
          );
          controller.enqueue(
            encoder.encode(
              `data: ${JSON.stringify({
                id: "chatcmpl_abort_1",
                model: "gpt-5.4-mini",
                choices: [{ delta: { content: "B".repeat(2_000) } }],
              })}\n\n`,
            ),
          );
        },
      });
      return new Response(body, {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      });
    });

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: { openai: "sk-openai-test" },
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 5_000,
    });

    const server = http.createServer(app);
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    try {
      const address = server.address();
      if (!address || typeof address === "string") throw new Error("expected tcp address");

      await new Promise<void>((resolve) => {
        const req = http.request(
          {
            host: "127.0.0.1",
            port: address.port,
            path: "/v1/chat/completions",
            method: "POST",
            headers: {
              "content-type": "application/json",
              authorization: `Bearer ${issued.token}`,
            },
          },
          (res) => {
            res.on("data", () => {
              req.destroy();
              res.destroy();
              resolve();
            });
            res.on("error", () => resolve());
          },
        );
        req.on("error", () => resolve());
        req.end(
          JSON.stringify({
            model: "gpt-5.4-mini",
            stream: true,
            messages: [{ role: "user", content: "X".repeat(4_000) }],
          }),
        );
      });

      await vi.waitFor(() => {
        expect(usageStore.events).toHaveLength(1);
      });
      expect(Number(usageStore.events[0].costUsd)).toBeGreaterThan(0);
      expect((usageStore.events[0].usage as { inputTokens: number }).inputTokens).toBeGreaterThanOrEqual(1_000);
      expect((usageStore.events[0].usage as { outputTokens: number }).outputTokens).toBeGreaterThanOrEqual(500);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });
});

describe("P1-4b: concurrent check-then-debit cap bypass prevention", () => {
  it("blocks simultaneous long-context requests from exceeding spendWindowUsd and releases holds after completion", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      limits: { spendWindowUsd: 1.0, spendWeekUsd: 5.0, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: false },
      now: 1_000,
    });

    const releaseGate: Array<() => void> = [];
    const fetchImpl = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releaseGate.push(() =>
            resolve(
              new Response(
                JSON.stringify({
                  id: `msg_${releaseGate.length}`,
                  model: "claude-opus-4-6",
                  usage: { input_tokens: 10_000, output_tokens: 100 },
                }),
                { status: 200, headers: { "content-type": "application/json" } },
              ),
            ),
          );
        }),
    );

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: { anthropic: "sk-ant-test" },
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 10_000,
    });

    const longPrompt = "Z".repeat(400_000);
    const body = {
      model: "claude-opus-4-6",
      max_tokens: 4_000,
      messages: [{ role: "user", content: longPrompt }],
    };

    const pending = Array.from({ length: 5 }, () =>
      request(app)
        .post("/v1/messages")
        .buffer(true)
        .set("x-api-key", issued.token)
        .send(body)
        .then((res) => res),
    );

    await vi.waitFor(() => {
      expect(releaseGate.length).toBeGreaterThanOrEqual(1);
    });
    await new Promise((resolve) => setTimeout(resolve, 25));

    expect(fetchImpl).toHaveBeenCalledTimes(1);
    for (const finish of releaseGate.splice(0)) finish();

    const responses = await Promise.all(pending);
    expect(responses.filter((r) => r.status === 200)).toHaveLength(1);
    expect(responses.filter((r) => r.status === 402)).toHaveLength(4);

    const followUp = request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send(body)
      .then((res) => res);
    await vi.waitFor(() => {
      expect(releaseGate.length).toBe(1);
    });
    for (const finish of releaseGate.splice(0)) finish();
    const followUpRes = await followUp;
    expect(followUpRes.status).toBe(200);
  });

  it("blocks simultaneous requests from blowing past fundedBudget.hardCapUsd", async () => {
    const budget: FundedBudget = {
      ownerUid: "uid-alice",
      ledgerCollection: "fundedBudgets",
      ledgerKey: "uid-alice_budget",
      ledgerBinding: { grantId: "g1" },
      ledgerRetentionMs: 60_000,
      expiresAtMs: 1_000_000,
      capUsd: 1.0,
      hardCapUsd: 1.0,
      nextCapIncreaseAtMs: null,
      logFields: {},
    };
    const usageStore = new InMemoryModelBrokerUsageStore();
    usageStore.fundedBudgetLedgers.set(budget.ledgerKey, {
      ownerUid: "uid-alice",
      grantId: "g1",
      chargeUsd: 0.2,
      requestCount: 1,
      totalTokens: 100,
      updatedAt: 1_000,
    });
    const fundedRail: ModelBrokerRail = {
      ...operatorRail,
      id: "funded",
      requiresGate: () => true,
      gate: async (ctx) => {
        const ledger = await ctx.usageStore?.readFundedBudgetLedger?.(budget);
        if (!ledger) return { kind: "denied", decision: { allowed: false, status: 503, error: "missing" } };
        if (ledger.chargeUsd >= budget.hardCapUsd) {
          return {
            kind: "denied",
            decision: { allowed: false, status: 402, error: "exhausted", budgetInterruption: "exhausted" },
          };
        }
        return {
          kind: "state",
          degrade: false,
          degradeReason: null,
          windowCostUsd: null,
          weekCostUsd: null,
          balanceUsd: null,
          budgetFunded: true,
          budgetChargeUsd: ledger.chargeUsd,
        };
      },
    };
    const rails = createModelBrokerRailRegistry({
      rails: [operatorRail, fundedRail],
      defaultRailId: "operator",
    });

    const store = new InMemoryModelBrokerTokenStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      now: 1_000,
    });
    const releaseGate: Array<() => void> = [];
    const fetchImpl = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releaseGate.push(() =>
            resolve(
              new Response(
                JSON.stringify({
                  id: `msg_fb_${releaseGate.length}`,
                  model: "claude-opus-4-6",
                  usage: { input_tokens: 100_000, output_tokens: 10 },
                }),
                { status: 200, headers: { "content-type": "application/json" } },
              ),
            ),
          );
        }),
    );

    const app = createLlmBrokerApp({
      rails,
      store,
      usageStore,
      providerKeys: { anthropic: "sk-ant-test" },
      resolveGrant: async () => ({
        limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
        policy: { freeTier: false, houseFallback: false },
        rail: "funded",
        fundedBudget: budget,
      }),
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 10_000,
    });

    const body = {
      model: "claude-opus-4-6",
      max_tokens: 2_000,
      messages: [{ role: "user", content: "Q".repeat(400_000) }],
    };

    const pending = Array.from({ length: 4 }, () =>
      request(app)
        .post("/v1/messages")
        .buffer(true)
        .set("x-api-key", issued.token)
        .send(body)
        .then((res) => res),
    );

    await vi.waitFor(() => {
      expect(releaseGate.length).toBeGreaterThanOrEqual(1);
    });
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(fetchImpl).toHaveBeenCalledTimes(1);
    for (const finish of releaseGate) finish();

    const responses = await Promise.all(pending);
    expect(responses.filter((r) => r.status === 200)).toHaveLength(1);
    expect(responses.filter((r) => r.status === 402)).toHaveLength(3);
  });

  it("allows a single sequential max_tokens=64000 turn on $0.40 remaining while blocking concurrent turn #2", async () => {
    const store = new InMemoryModelBrokerTokenStore();
    const usageStore = new InMemoryModelBrokerUsageStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      limits: { spendWindowUsd: 0.4, spendWeekUsd: null, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: false },
      now: 1_000,
    });

    const releaseGate: Array<() => void> = [];
    const fetchImpl = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releaseGate.push(() =>
            resolve(
              new Response(
                JSON.stringify({
                  id: `msg_seq_${releaseGate.length}`,
                  model: "claude-opus-4-6",
                  usage: { input_tokens: 1_000, output_tokens: 100 },
                }),
                { status: 200, headers: { "content-type": "application/json" } },
              ),
            ),
          );
        }),
    );

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore,
      providerKeys: { anthropic: "sk-ant-test" },
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 10_000,
    });

    const body = {
      model: "claude-opus-4-6",
      max_tokens: 64_000,
      messages: [{ role: "user", content: "hello" }],
    };

    const first = request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send(body)
      .then((res) => res);
    await vi.waitFor(() => {
      expect(releaseGate).toHaveLength(1);
    });

    const second = await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send(body);
    expect(second.status).toBe(402);

    releaseGate.shift()!();
    expect((await first).status).toBe(200);
  });

  it("bounds concurrent streams against prepaid readBalance holds without overdraft", async () => {
    const balanceRef = { collection: "creditBalances", ownerUid: "uid-alice" };
    const usageStore = new InMemoryModelBrokerUsageStore();
    usageStore.setBalance(balanceRef, 0.7);
    const prepaidRail: ModelBrokerRail = {
      ...operatorRail,
      id: "prepaid",
      requiresGate: () => true,
      gate: async (ctx) => {
        const balance = await ctx.usageStore?.readBalance?.(balanceRef);
        if (balance === undefined || balance <= 0) {
          return {
            kind: "denied",
            decision: { allowed: false, status: 402, error: "insufficient credits" },
          };
        }
        return {
          kind: "state",
          degrade: false,
          degradeReason: null,
          windowCostUsd: null,
          weekCostUsd: null,
          balanceUsd: balance,
        };
      },
      meter: () => ({
        countsTowardSpendWindow: false,
        charge: { priceMultiplier: 1.25, balanceDebit: balanceRef },
      }),
    };
    const rails = createModelBrokerRailRegistry({
      rails: [operatorRail, prepaidRail],
      defaultRailId: "operator",
    });

    const store = new InMemoryModelBrokerTokenStore();
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-alice",
      now: 1_000,
    });
    const releaseGate: Array<() => void> = [];
    const fetchImpl = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releaseGate.push(() =>
            resolve(
              new Response(
                JSON.stringify({
                  id: `msg_bal_${releaseGate.length}`,
                  model: "claude-opus-4-6",
                  usage: { input_tokens: 10_000, output_tokens: 10 },
                }),
                { status: 200, headers: { "content-type": "application/json" } },
              ),
            ),
          );
        }),
    );

    const app = createLlmBrokerApp({
      rails,
      store,
      usageStore,
      providerKeys: { anthropic: "sk-ant-test" },
      resolveGrant: async () => ({
        limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
        policy: { freeTier: false, houseFallback: false },
        rail: "prepaid",
        fundedBudget: null,
      }),
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => 10_000,
    });

    const body = {
      model: "claude-opus-4-6",
      max_tokens: 4_000,
      messages: [{ role: "user", content: "M".repeat(400_000) }],
    };

    const pending = Array.from({ length: 4 }, () =>
      request(app)
        .post("/v1/messages")
        .buffer(true)
        .set("x-api-key", issued.token)
        .send(body)
        .then((res) => res),
    );
    await vi.waitFor(() => {
      expect(releaseGate.length).toBeGreaterThanOrEqual(1);
    });
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(fetchImpl).toHaveBeenCalledTimes(1);
    for (const finish of releaseGate.splice(0)) finish();

    const responses = await Promise.all(pending);
    expect(responses.filter((r) => r.status === 200)).toHaveLength(1);
    expect(responses.filter((r) => r.status === 402)).toHaveLength(3);
  });
});

describe("P1-4c: shared agent token assignment verification", () => {
  it("denies a shared agent token when the owner has moved to another gateway", async () => {
    const docs: Record<string, Record<string, unknown>> = {
      "gateways/shared-1": gatewayRoot("shared-1", "shared"),
      "gateways/shared-2": gatewayRoot("shared-2", "shared"),
      "users/uid-alice": {
        username: "alice",
        accountLifecycle: { status: "active" },
        provisioning: { openclaw: { gatewayId: "shared-1" } },
      },
    };
    let clock = 10_000;
    const state = createDocumentFixtureStore(docs);
    const resolve = createModelBrokerOwnerAccessResolver(state, {
      cacheTtlMs: 30_000,
      now: () => clock,
    });

    await expect(
      resolve({
        gatewayId: "shared-1",
        ownerUid: "uid-alice",
        traceSource: "shared_agent_model_token",
        secretName: "agent-model-token-shared-1-uid-alice",
      }),
    ).resolves.toBe(true);

    docs["users/uid-alice"] = {
      username: "alice",
      accountLifecycle: { status: "active" },
      provisioning: { openclaw: { gatewayId: "shared-2" } },
    };
    clock += 31_000;

    await expect(
      resolve({
        gatewayId: "shared-1",
        ownerUid: "uid-alice",
        traceSource: "shared_agent_model_token",
        secretName: "agent-model-token-shared-1-uid-alice",
      }),
    ).resolves.toBe(false);
    await expect(
      resolve({
        gatewayId: "shared-2",
        ownerUid: "uid-alice",
        traceSource: "shared_agent_model_token",
        secretName: "agent-model-token-shared-2-uid-alice",
      }),
    ).resolves.toBe(true);
  });
});

describe("Performance & DoS: 30s SHA-256 LRU hot-path cache and pre-auth rate limiter", () => {
  it("eliminates PostgreSQL and SecretStore queries on warm turns across token, owner, grant, and provider-key resolution", async () => {
    let clock = 100_000;
    const state = createDocumentFixtureStore({
      "gateways/alice": gatewayRoot("alice", "isolated"),
      "users/uid-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "alice" } },
      },
      "modelCredentials/uid-alice": {
        uid: "uid-alice",
        active: true,
        provider: "anthropic",
        mode: "api_key",
        status: "active",
        reasonCode: "ok",
        secretName: "byok-alice-anthropic",
        fingerprint: null,
        keyHash: null,
        baseUrl: null,
        model: null,
        addedAt: 1,
        lastUsedAt: null,
      },
    });
    const issued = await createModelBrokerTokenStore(state).issueToken({
      gatewayId: "alice",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "agent-model-token-alice-uid-alice",
      ttlSeconds: 3_600,
      now: clock,
    });

    const tokenGetSpy = vi.spyOn(state.access.modelBrokerTokens, "get");
    const userGetSpy = vi.spyOn(state.users.records, "get");
    const credGetSpy = vi.spyOn(state.users.modelCredentials, "get");
    const gatewayGetSpy = vi.spyOn(state.gateways.roots, "get");
    const readSecret = vi.fn(async () => "sk-ant-byok-owner");
    const accountGet = vi.fn(async (uid: string) => userAccountFromData(uid, { username: "alice" }));
    const accounts: UserAccountReader = {
      get: accountGet,
      getMany: async () => new Map(),
      list: async () => new Map(),
    };

    const app = createPlatformLlmBrokerApp({
      env: { ANTHROPIC_API_KEY: "sk-ant-platform" },
      state,
      accounts,
      usageStore: new InMemoryModelBrokerUsageStore(),
      readSecret,
      logger: { info: () => undefined, error: () => undefined },
      fetchImpl: vi.fn(async () =>
        new Response(
          JSON.stringify({
            id: `msg_${Math.random()}`,
            model: "claude-sonnet-4-6",
            usage: { input_tokens: 10, output_tokens: 5 },
          }),
          { status: 200, headers: { "content-type": "application/json" } },
        ),
      ) as unknown as typeof fetch,
      now: () => clock,
    });

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send({ model: "claude-sonnet-4-6", messages: [{ role: "user", content: "turn 1" }] })
      .expect(200);

    const coldTokenCalls = tokenGetSpy.mock.calls.length;
    const coldUserCalls = userGetSpy.mock.calls.length;
    const coldCredCalls = credGetSpy.mock.calls.length;
    const coldGatewayCalls = gatewayGetSpy.mock.calls.length;
    const coldSecretCalls = readSecret.mock.calls.length;
    const coldAccountCalls = accountGet.mock.calls.length;

    clock += 5_000;
    for (let i = 0; i < 4; i++) {
      await request(app)
        .post("/v1/messages")
        .buffer(true)
        .set("x-api-key", issued.token)
        .send({ model: "claude-sonnet-4-6", messages: [{ role: "user", content: `turn ${i + 2}` }] })
        .expect(200);
    }

    expect(tokenGetSpy.mock.calls.length).toBe(coldTokenCalls);
    expect(userGetSpy.mock.calls.length).toBe(coldUserCalls);
    expect(credGetSpy.mock.calls.length).toBe(coldCredCalls);
    expect(gatewayGetSpy.mock.calls.length).toBe(coldGatewayCalls);
    expect(readSecret.mock.calls.length).toBe(coldSecretCalls);
    expect(accountGet.mock.calls.length).toBe(coldAccountCalls);
  });

  it("caches provider-key resolution for 30s without repeating DB or SecretStore reads on warm turns", async () => {
    let clock = 50_000;
    const state = createDocumentFixtureStore({
      "gateways/alice": gatewayRoot("alice", "isolated"),
      "users/uid-alice": {
        username: "alice",
        provisioning: { openclaw: { slug: "alice", gatewayId: "alice" } },
      },
      "modelCredentials/uid-alice": {
        uid: "uid-alice",
        active: true,
        provider: "anthropic",
        mode: "api_key",
        status: "active",
        reasonCode: "ok",
        secretName: "byok-alice-anthropic",
        fingerprint: null,
        keyHash: null,
        baseUrl: null,
        model: null,
        addedAt: 1,
        lastUsedAt: null,
      },
    });
    const readSecret = vi.fn(async () => "sk-ant-byok");
    const gatewayGetSpy = vi.spyOn(state.gateways.roots, "get");
    const resolver = createModelBrokerProviderKeyResolver({
      store: state,
      platformKeys: { anthropic: "sk-ant-platform" },
      readSecret,
      cacheTtlMs: 30_000,
      now: () => clock,
    });
    const record = {
      tokenHash: "hash-1",
      gatewayId: "alice",
      ownerUid: "uid-alice",
      provider: "anthropic" as const,
      purpose: "model" as const,
      capped: true as const,
      secretName: "gateway-model-key-alice",
      createdAt: 1,
      expiresAt: null,
      limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: true },
      trace: null,
      revoked: false,
    };

    const first = await resolver({ provider: "anthropic", record });
    const afterCold = gatewayGetSpy.mock.calls.length;
    clock += 10_000;
    const second = await resolver({ provider: "anthropic", record });

    expect(first).toEqual({
      apiKey: "sk-ant-byok",
      source: "owner_model_credential",
      secretName: "byok-alice-anthropic",
    });
    expect(second).toEqual(first);
    expect(readSecret).toHaveBeenCalledTimes(1);
    expect(gatewayGetSpy.mock.calls.length).toBe(afterCold);
  });

  it("rate-limits invalid-token floods and rejects missing tokens BEFORE buffering large bodies or hitting PostgreSQL", async () => {
    let clock = 10_000;
    const lookupToken = vi.fn(async () => ({ outcome: "unknown" as const }));
    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store: { lookupToken },
      providerKeys: { anthropic: "sk-ant-test" },
      bodyLimit: "1kb",
      now: () => clock,
      preAuthRateLimit: {
        capacity: 10,
        refillPerSecond: 1,
        invalidCapacity: 2,
        invalidRefillPerSecond: 0.5,
      },
    });

    await request(app)
      .post("/v1/messages")
      .send("x".repeat(4_096))
      .expect(401);
    expect(lookupToken).toHaveBeenCalledTimes(0);

    await request(app)
      .post("/v1/messages")
      .set("x-api-key", "ogk_bad_token_1")
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(401);
    expect(lookupToken).toHaveBeenCalledTimes(1);

    const limited = await request(app)
      .post("/v1/messages")
      .set("x-api-key", "ogk_bad_token_2")
      .send("x".repeat(4_096))
      .expect(429);
    expect(limited.headers["retry-after"]).toBeDefined();
    expect(lookupToken).toHaveBeenCalledTimes(1);

    clock += 4_000;
    await request(app)
      .post("/v1/messages")
      .set("x-api-key", "ogk_bad_token_3")
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(401);
    expect(lookupToken).toHaveBeenCalledTimes(2);
  });

  it("evicts cached token immediately on local revokeGatewayToken within the 30s TTL", async () => {
    let clock = 20_000;
    const rawStore = new InMemoryModelBrokerTokenStore();
    const lookupSpy = vi.spyOn(rawStore, "lookupToken");
    const store = createCachedModelBrokerTokenStore(rawStore, { ttlMs: 30_000, now: () => clock });
    const issued = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "gateway-model-key-shared-1",
      now: clock,
    });

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore: new InMemoryModelBrokerUsageStore(),
      providerKeys: { anthropic: "sk-ant-test" },
      fetchImpl: vi.fn(async () =>
        new Response(
          JSON.stringify({ id: "msg_rev_1", model: "claude-sonnet-4-6", usage: { input_tokens: 10, output_tokens: 2 } }),
          { status: 200, headers: { "content-type": "application/json" } },
        ),
      ) as unknown as typeof fetch,
      now: () => clock,
    });

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(200);
    clock += 1_000;
    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(200);
    expect(lookupSpy).toHaveBeenCalledTimes(1);

    clock += 1_000;
    await store.revokeGatewayToken({
      gatewayId: "shared-1",
      ownerUid: "uid-alice",
      provider: "anthropic",
      secretName: "gateway-model-key-shared-1",
      now: clock,
    });

    await request(app)
      .post("/v1/messages")
      .buffer(true)
      .set("x-api-key", issued.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(401);
  });

  it("keeps healthy sibling users on a shared pod IP unblocked during an invalid-token flood and isolates spoofed gateway prefixes per IP", async () => {
    const clock = 30_000;
    const rawStore = new InMemoryModelBrokerTokenStore();
    const store = createCachedModelBrokerTokenStore(rawStore, { ttlMs: 30_000, now: () => clock });
    const sibling = await store.issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-sibling",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-sibling",
      now: clock,
    });

    const app = createLlmBrokerApp({
      rails: operatorRailRegistry(),
      store,
      usageStore: new InMemoryModelBrokerUsageStore(),
      providerKeys: { anthropic: "sk-ant-test" },
      fetchImpl: vi.fn(async () =>
        new Response(
          JSON.stringify({ id: `msg_sib_${Math.random()}`, model: "claude-sonnet-4-6", usage: { input_tokens: 10, output_tokens: 2 } }),
          { status: 200, headers: { "content-type": "application/json" } },
        ),
      ) as unknown as typeof fetch,
      now: () => clock,
      preAuthRateLimit: {
        capacity: 10,
        refillPerSecond: 1,
        invalidCapacity: 2,
        invalidRefillPerSecond: 0.1,
      },
    });
    app.set("trust proxy", true);

    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", sibling.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(200);

    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", "ogk_shared-1_revoked_1")
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(401);
    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", "ogk_shared-1_revoked_2")
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(401);

    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", "ogk_shared-1_revoked_3")
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(429);

    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", sibling.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(200);

    for (let i = 0; i < 10; i++) {
      await request(app)
        .post("/v1/messages")
        .set("x-forwarded-for", "203.0.113.9")
        .set("x-api-key", `ogk_shared-1_spoof_${i}`)
        .send({ model: "claude-sonnet-4-6", messages: [] });
    }

    await request(app)
      .post("/v1/messages")
      .set("x-forwarded-for", "10.0.0.5")
      .set("x-api-key", sibling.token)
      .send({ model: "claude-sonnet-4-6", messages: [] })
      .expect(200);
  });
});
