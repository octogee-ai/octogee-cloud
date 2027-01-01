import { describe, expect, it, vi } from "vitest";
import { registerFinalReplyNotifications } from "../final-reply-notifications.js";

const channelId = "c".repeat(26);
const messageId = "m".repeat(26);
const sessionKey = `agent:octogee-alice-coach:mattermost:channel:${channelId}`;
const event = { to: `channel:${channelId}`, content: "Do not trust hook text", success: true,
  isFinalReply: true, messageId, sessionKey };
const context = { channelId: "mattermost", accountId: "alice-coach", sessionKey,
  conversationId: `channel:${channelId}` };

function setup() {
  let hook: (event: any, context: any) => Promise<void>;
  const relay = { publishFinalReply: vi.fn(async () => undefined) };
  const logger = { error: vi.fn(), info: vi.fn() };
  const api = {
    on: vi.fn((name, handler) => {
      if (name === "message_sent") hook = handler;
      else throw new Error(`unexpected hook: ${String(name)}`);
    }),
    logger,
  };
  registerFinalReplyNotifications(api as never, () => relay);
  return {
    relay,
    logger,
    emit: async (e = event, c = context) => hook(e, c),
  };
}

describe("native final reply hook", () => {
  it("relays only delivered IDs and routing from the native final reply hook", async () => {
    const h = setup();
    await h.emit();
    expect(h.relay.publishFinalReply).toHaveBeenCalledExactlyOnceWith({
      schemaVersion: 1, accountId: "alice-coach", sessionKey, to: event.to, messageId,
    });
  });

  it("takes the session from the hook context when the event names none", async () => {
    const h = setup();
    await h.emit({ ...event, sessionKey: undefined } as never);
    expect(h.relay.publishFinalReply).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ sessionKey }));
  });

  it("logs a relay failure without logging message content", async () => {
    const h = setup();
    h.relay.publishFinalReply.mockRejectedValueOnce(new Error("reply relay returned 503"));
    await h.emit();
    expect(h.logger.error).toHaveBeenCalledExactlyOnceWith(
      '[final-reply] {"phase":"relay","result":"failed","code":"relay_http","status":503}',
    );
    expect(h.logger.error).not.toHaveBeenCalledWith(expect.stringContaining(event.content));
  });
});

function diagnostics(h: ReturnType<typeof setup>) {
  return h.logger.info.mock.calls.map(([line]) => JSON.parse(line.slice("[final-reply] ".length)));
}

describe("native final reply diagnostics", () => {
  it.each(["full", "setup-runtime"])("records %s registration after the native hook is installed", registrationMode => {
    const logger = { info: vi.fn(), error: vi.fn() };
    const on = vi.fn();
    registerFinalReplyNotifications({ registrationMode, on, logger } as never,
      () => ({ publishFinalReply: vi.fn() }));
    expect(on.mock.invocationCallOrder[0]).toBeLessThan(logger.info.mock.invocationCallOrder[0]!);
    expect(logger.info).toHaveBeenCalledExactlyOnceWith(
      `[final-reply] {"phase":"registration","result":"registered","mode":"${registrationMode}"}`,
    );
  });

  it.each(["discovery", "tool-discovery", "setup-only", "cli-metadata"])(
    "records skipped %s registration without creating a transport", registrationMode => {
      const logger = { info: vi.fn(), error: vi.fn() };
      const on = vi.fn();
      const createRelay = vi.fn();
      registerFinalReplyNotifications({ registrationMode, on, logger } as never, createRelay);
      expect(createRelay).not.toHaveBeenCalled();
      expect(on).not.toHaveBeenCalled();
      expect(logger.info).toHaveBeenCalledExactlyOnceWith(`[final-reply] ${JSON.stringify({
        phase: "registration", result: "skipped", mode: registrationMode,
      })}`);
    },
  );

  const delivered = {
    phase: "decision", deliverySucceeded: true, classification: "final", hasAccountId: true,
    hasSessionKey: true, hasMessageId: true, sessionMatches: true, conversationMatches: true,
  };
  it.each([
    [{ success: false }, {}, { deliverySucceeded: false, decision: "ignored_delivery" }],
    [{ isFinalReply: undefined }, {}, { classification: "unclassified", decision: "ignored_unclassified" }],
    [{ isFinalReply: undefined, runId: "run-1" }, {}, { classification: "unclassified", decision: "ignored_unclassified" }],
    [{ isFinalReply: false }, {}, { classification: "nonfinal", decision: "ignored_nonfinal" }],
    [{ messageId: undefined }, {}, { hasMessageId: false, decision: "missing_binding" }],
    [{ sessionKey: undefined }, { sessionKey: undefined }, { hasSessionKey: false, decision: "missing_binding" }],
    [{}, { accountId: undefined }, { hasAccountId: false, decision: "missing_binding" }],
    [{ sessionKey: "private-other-session" }, {}, { sessionMatches: false, decision: "binding_mismatch" }],
    [{}, { sessionKey: "private-other-session" }, { sessionMatches: false, decision: "binding_mismatch" }],
    [{}, { conversationId: "channel:foreign" }, { conversationMatches: false, decision: "binding_mismatch" }],
    [{}, { conversationId: "private-other-channel" }, { conversationMatches: false, decision: "binding_mismatch" }],
    [
      { success: false, isFinalReply: false, messageId: undefined }, { conversationId: "private-other-channel" },
      { deliverySucceeded: false, classification: "nonfinal", hasMessageId: false, conversationMatches: false, decision: "ignored_delivery" },
    ],
    [
      { messageId: undefined }, { conversationId: "private-other-channel" },
      { hasMessageId: false, conversationMatches: false, decision: "missing_binding" },
    ],
  ])("does not relay the event %j in the context %j and records why", async (eventPatch, contextPatch, record) => {
    const h = setup();
    await h.emit({ ...event, ...eventPatch } as typeof event, { ...context, ...contextPatch } as typeof context);
    expect(h.relay.publishFinalReply).not.toHaveBeenCalled();
    expect(diagnostics(h).slice(1)).toEqual([{ ...delivered, ...record }]);
  });

  it("records a relay start and acceptance without content or binding values", async () => {
    const h = setup();
    await h.emit();
    expect(diagnostics(h)).toEqual([
      { phase: "registration", result: "registered", mode: "unspecified" },
      { ...delivered, decision: "relay_started" },
      { phase: "relay", result: "accepted" },
    ]);
    const output = JSON.stringify(h.logger.info.mock.calls);
    for (const value of [event.to, event.content, messageId, sessionKey, context.accountId]) {
      expect(output).not.toContain(value);
    }
  });

  it("records relay failure without serializing an unsafe exception", async () => {
    const h = setup();
    const secret = "token=private-token transcript=private-transcript";
    h.relay.publishFinalReply.mockRejectedValueOnce(new Error(secret));
    await h.emit();
    expect(h.logger.error).toHaveBeenCalledExactlyOnceWith(
      '[final-reply] {"phase":"relay","result":"failed","code":"relay_failed"}',
    );
    expect(JSON.stringify([h.logger.info.mock.calls, h.logger.error.mock.calls])).not.toContain(secret);
    expect(diagnostics(h)).not.toContainEqual({ phase: "relay", result: "accepted" });
  });

  it.each([
    new Error("reply relay returned 503 token=private-token"),
    new Error("reply relay returned 999"),
    "private-thrown-value",
    { message: "private-thrown-message", token: "private-token" },
  ])("does not expose unexpected relay errors %j", async error => {
    const h = setup();
    h.relay.publishFinalReply.mockRejectedValueOnce(error);
    await h.emit();
    expect(h.logger.error).toHaveBeenCalledExactlyOnceWith(
      '[final-reply] {"phase":"relay","result":"failed","code":"relay_failed"}',
    );
  });

  it("neither relays nor logs deliveries of another channel", async () => {
    const h = setup();
    await h.emit(event, { ...context, channelId: "slack" });
    expect(h.relay.publishFinalReply).not.toHaveBeenCalled();
    expect(diagnostics(h)).toEqual([{ phase: "registration", result: "registered", mode: "unspecified" }]);
  });

  it("normalizes unexpected registration modes instead of logging their values", () => {
    const logger = { info: vi.fn(), error: vi.fn() };
    registerFinalReplyNotifications({ registrationMode: "private-unexpected-mode", on: vi.fn(), logger } as never,
      () => ({ publishFinalReply: vi.fn() }));
    expect(logger.info).toHaveBeenCalledExactlyOnceWith(
      '[final-reply] {"phase":"registration","result":"registered","mode":"unknown"}',
    );
  });
});
