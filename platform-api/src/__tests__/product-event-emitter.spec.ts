import * as crypto from "node:crypto";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createProductEventEmitter,
  productEventEmitterFromEnv,
} from "../lib/product-event-emitter.js";
import {
  VERIFIED_TENANT_HEADER,
  VERIFIED_TENANT_SIG_HEADER,
} from "../middleware/internal-upstream-proxy.js";

const SIGNING_KEY = "test-product-events-signing-key";

function verifySignature(headers: Record<string, string>, signingKey: string) {
  const encoded = headers[VERIFIED_TENANT_HEADER];
  const sig = headers[VERIFIED_TENANT_SIG_HEADER];
  expect(encoded).toBeTruthy();
  expect(sig).toBeTruthy();
  const expected = crypto.createHmac("sha256", signingKey).update(encoded, "utf8").digest("hex");
  expect(sig).toBe(expected);
  return JSON.parse(Buffer.from(encoded, "base64url").toString("utf8")) as {
    boundTenant: { kind: string; actor?: string };
    method: string;
    path: string;
    iat: number;
  };
}

describe("product event emitter", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("delivers user.provisioned with HMAC-signed octogee-api platform headers", async () => {
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response(JSON.stringify({ ok: true }), { status: 202 }));
    const emitter = createProductEventEmitter({
      webhookUrl: "http://product-api.internal:3002/",
      signingKey: SIGNING_KEY,
      fetchImpl: fetchMock,
      nowSeconds: () => 1_750_000_123,
      generateEventId: () => "evt-prov-1",
    });

    await emitter.deliver("user.provisioned", {
      uid: "uid-alice",
      slug: "alice",
      mattermostUserId: "mm-1",
      first: true,
    });

    expect(fetchMock).toHaveBeenCalledOnce();
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe("http://product-api.internal:3002/internal/events/user.provisioned");
    expect(init?.method).toBe("POST");
    const headers = init?.headers as Record<string, string>;
    expect(headers["content-type"]).toBe("application/json");
    expect(headers["x-octogee-event-id"]).toBe("evt-prov-1");
    expect(verifySignature(headers, SIGNING_KEY)).toEqual({
      boundTenant: { kind: "platform", actor: "octogee-api" },
      method: "POST",
      path: "/internal/events/user.provisioned",
      iat: 1_750_000_123,
    });
    expect(JSON.parse(String(init?.body))).toEqual({
      uid: "uid-alice",
      slug: "alice",
      mattermostUserId: "mm-1",
      first: true,
    });
  });

  it("supports budget.interrupted, connector.disconnected, and notification adapters without blocking callers", async () => {
    const fetchMock = vi.fn<typeof fetch>().mockImplementation(async () => new Response("{}", { status: 202 }));
    const emitter = createProductEventEmitter({
      webhookUrl: "http://product-api.internal:3002",
      signingKey: SIGNING_KEY,
      fetchImpl: fetchMock,
      nowSeconds: () => 1_750_000_200,
      generateEventId: () => "evt-auto",
    });

    emitter.onBudgetInterruption({
      uid: "uid-bob",
      reason: { kind: "funded_budget_exhausted", budgetId: "b-1", exhaustedAt: 1000 } as never,
    });
    await emitter.connectorDisconnected("uid-bob", "github");
    const delivery = await emitter.notifyUsers(
      {
        eventId: "sec-42",
        category: "system.security",
        title: "Notice",
        body: "Denied",
        action: { type: "navigate", path: "/settings" },
      },
      ["uid-bob"],
    );
    expect(delivery).toEqual({ failed: [] });

    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    expect(fetchMock.mock.calls.map(([u]) => u)).toEqual([
      "http://product-api.internal:3002/internal/events/budget.interrupted",
      "http://product-api.internal:3002/internal/events/connector.disconnected",
      "http://product-api.internal:3002/internal/events/notification",
    ]);
    const notifHeaders = fetchMock.mock.calls[2]![1]?.headers as Record<string, string>;
    expect(notifHeaders["x-octogee-event-id"]).toBe("sec-42");
  });

  it("keeps chat.post.created off by default and emits when includeChatPosts is enabled", async () => {
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response("{}", { status: 202 }));
    const defaultEmitter = createProductEventEmitter({
      webhookUrl: "http://product-api.internal:3002",
      signingKey: SIGNING_KEY,
      fetchImpl: fetchMock,
    });
    expect(defaultEmitter.chatPostsEnabled).toBe(false);
    defaultEmitter.emitChatPostCreated({
      postId: "post-disabled",
      channelId: "ch-1",
      userId: "mm-u1",
      message: "not sent",
    });
    expect(fetchMock).not.toHaveBeenCalled();

    const emitter = createProductEventEmitter({
      webhookUrl: "http://product-api.internal:3002",
      signingKey: SIGNING_KEY,
      includeChatPosts: true,
      fetchImpl: fetchMock,
      nowSeconds: () => 1_750_000_300,
      generateEventId: () => "evt-post-1",
    });
    expect(emitter.chatPostsEnabled).toBe(true);

    emitter.emitChatPostCreated({
      postId: "post-1",
      channelId: "ch-1",
      userId: "mm-u1",
      message: "hello world",
      type: "",
      rootId: "root-0",
    });

    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe("http://product-api.internal:3002/internal/events/chat.post.created");
    const headers = init?.headers as Record<string, string>;
    expect(headers.authorization).toBeUndefined();
    expect(verifySignature(headers, SIGNING_KEY)).toEqual({
      boundTenant: { kind: "platform", actor: "octogee-api" },
      method: "POST",
      path: "/internal/events/chat.post.created",
      iat: 1_750_000_300,
    });
    expect(JSON.parse(String(init?.body))).toEqual({
      postId: "post-1",
      channelId: "ch-1",
      userId: "mm-u1",
      message: "hello world",
      type: "",
      rootId: "root-0",
    });
  });

  it("logs non-2xx responses and transport failures without rejecting or throwing", async () => {
    const logError = vi.fn();
    const fetchMock = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(new Response("boom", { status: 500 }))
      .mockRejectedValueOnce(new Error("connect ECONNREFUSED"));
    const emitter = createProductEventEmitter({
      webhookUrl: "http://product-api.internal:3002",
      signingKey: SIGNING_KEY,
      fetchImpl: fetchMock,
      logError,
    });

    await expect(emitter.deliver("user.provisioned", { uid: "u1" })).resolves.toBeUndefined();
    await expect(emitter.deliver("connector.disconnected", { uid: "u1", connectorId: "github" })).resolves.toBeUndefined();

    expect(logError).toHaveBeenCalledTimes(2);
    expect(logError.mock.calls[0]![1]).toMatchObject({ kind: "user.provisioned", status: 500, body: "boom" });
    expect(logError.mock.calls[1]![1]).toMatchObject({
      kind: "connector.disconnected",
      error: "connect ECONNREFUSED",
    });
  });

  it("builds from env only when PRODUCT_EVENTS_WEBHOOK_URL is configured and requires signing key", () => {
    expect(productEventEmitterFromEnv({})).toBeNull();
    expect(() =>
      productEventEmitterFromEnv({ PRODUCT_EVENTS_WEBHOOK_URL: "http://product-api:3002" }),
    ).toThrow(/INTERNAL_PROXY_SIGNING_KEY/);
    expect(
      productEventEmitterFromEnv({
        PRODUCT_EVENTS_WEBHOOK_URL: "http://product-api:3002",
        INTERNAL_PROXY_SIGNING_KEY: SIGNING_KEY,
      }),
    ).not.toBeNull();
  });
});
