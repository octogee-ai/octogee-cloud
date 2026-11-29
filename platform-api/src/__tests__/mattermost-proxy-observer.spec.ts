import { beforeEach, describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { Request, Response } from "express";

const forward = vi.hoisted(() => {
  process.env.MM_INTERNAL_URL = "http://mattermost.test";
  return vi.fn();
});
vi.mock("../chat-proxy/mm-proxy/rest.js", () => ({ forwardMmRest: forward }));

import { createMmRestProxyHandler } from "../routes/mattermost-proxy.js";

const req = { method: "POST", url: "/api/v4/posts", headers: { authorization: "Bearer t" } } as unknown as Request;
const res = {} as Response;

function forwardedOptions() {
  return forward.mock.calls[0]![0] as {
    captureResponse(incoming: { method?: string; url?: string }): boolean;
    onCapturedResponse(captured: { status: number; body: string }): void;
  };
}

describe("Mattermost proxy created-post observer", () => {
  beforeEach(() => forward.mockReset());

  it("does not capture created posts when the platform has no observer", () => {
    createMmRestProxyHandler(createDocumentFixtureStore({}))(req, res);

    expect(forwardedOptions().captureResponse(req)).toBe(false);
  });

  it("hands created posts to the product observer with the caller's authorization", () => {
    const handleCreatedPost = vi.fn(async () => undefined);
    const createPostObserver = vi.fn(() => ({ handleCreatedPost }));

    createMmRestProxyHandler(createDocumentFixtureStore({}), { createPostObserver })(req, res);
    const options = forwardedOptions();
    expect(options.captureResponse(req)).toBe(true);
    options.onCapturedResponse({ status: 201, body: "{}" });

    expect(handleCreatedPost).toHaveBeenCalledWith({ status: 201, body: "{}", authorization: "Bearer t" });
  });

  it("emits chat.post.created to ProductEventEmitter on 201 without leaking authorization tokens", () => {
    const emitChatPostCreated = vi.fn();

    createMmRestProxyHandler(createDocumentFixtureStore({}), undefined, { emitChatPostCreated })(req, res);
    const options = forwardedOptions();
    expect(options.captureResponse(req)).toBe(true);

    options.onCapturedResponse({
      status: 201,
      body: JSON.stringify({
        id: "post123",
        channel_id: "chan456",
        user_id: "user789",
        message: "hi there",
        type: "",
        root_id: "root000",
        props: { secret: "ignored" },
      }),
    });

    expect(emitChatPostCreated).toHaveBeenCalledOnce();
    expect(emitChatPostCreated).toHaveBeenCalledWith({
      postId: "post123",
      channelId: "chan456",
      userId: "user789",
      message: "hi there",
      type: "",
      rootId: "root000",
    });
    expect(JSON.stringify(emitChatPostCreated.mock.calls[0])).not.toContain("Bearer t");
  });

  it("ignores non-201 responses and malformed JSON when emitting chat.post.created", () => {
    const emitChatPostCreated = vi.fn();

    createMmRestProxyHandler(createDocumentFixtureStore({}), undefined, { emitChatPostCreated })(req, res);
    const options = forwardedOptions();
    options.onCapturedResponse({ status: 400, body: JSON.stringify({ id: "p1", channel_id: "c1" }) });
    options.onCapturedResponse({ status: 201, body: "not-json" });
    options.onCapturedResponse({ status: 201, body: JSON.stringify({ id: "" }) });

    expect(emitChatPostCreated).not.toHaveBeenCalled();
  });
});
