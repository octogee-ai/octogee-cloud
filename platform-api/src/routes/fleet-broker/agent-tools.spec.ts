import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";
const AGENT_ID = "octogee-alice-coach";
const CHAT_REQUEST = { workspaceSlug: "alice", agentId: AGENT_ID, siteUrl: "https://chat.example.test" };

function fixture(ownerTurn = true) {
  const executeChatSearch = vi.fn(async () => ({ results: ["search"] }));
  const executeChatHistory = vi.fn(async () => ({ posts: ["history"] }));
  const resolveChatIdentity = vi.fn(async () => ({
    lane: "workspace" as const,
    pat: "pat-alice",
    defaultAgentMmUserId: "mm-coach",
    unread: { pat: "pat-unread", mmUserId: "mm-alice" },
  }));
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store: createDocumentFixtureStore({
      "users/uid-alice": { provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice", agentIds: [AGENT_ID] } } },
      "users/uid-bob": { provisioning: { openclaw: { gatewayId: "shared-green", slug: "bob", agentIds: ["octogee-bob-coach"] } } },
    }),
    now: () => 5_000,
    verifyOwnerWorkspaceTurn: async () => ownerTurn,
    executeChatSearch,
    executeChatHistory,
    resolveChatIdentity,
  }));
  return { app, executeChatSearch, executeChatHistory, resolveChatIdentity };
}

const post = (app: express.Express, path: string, body: Record<string, unknown>) =>
  request(app).post(`/internal/fleet/agent/${path}`).send(body);

describe("agent chat tools", () => {
  it.each(["chat-search", "chat-history"])("%s validates the caller before resolving a chat identity", async (path) => {
    const f = fixture();
    const answers = [];
    for (const body of [
      { ...CHAT_REQUEST, workspaceSlug: "" },
      { ...CHAT_REQUEST, agentId: "" },
      { ...CHAT_REQUEST, siteUrl: "chat.example.test" },
      { ...CHAT_REQUEST, workspaceSlug: "bob", agentId: "octogee-bob-coach" },
      { ...CHAT_REQUEST, agentId: "octogee-bob-coach" },
    ]) {
      const res = await post(f.app, path, { ...body, query: "deploy" });
      answers.push([res.status, res.body]);
    }

    expect(answers).toEqual([
      [400, { error: "invalid_workspace_slug" }],
      [400, { error: "invalid_agent_id" }],
      [400, { error: "invalid_site_url" }],
      [403, { error: "forbidden" }],
      [403, { error: "forbidden" }],
    ]);
    expect(f.resolveChatIdentity).not.toHaveBeenCalled();
  });

  it.each(["chat-search", "chat-history"])("%s refuses an agent turn the owner did not start", async (path) => {
    const f = fixture(false);

    const res = await post(f.app, path, { ...CHAT_REQUEST, query: "deploy" });

    expect([res.status, res.body]).toEqual([403, { error: "forbidden" }]);
    expect(f.resolveChatIdentity).not.toHaveBeenCalled();
  });

  it("searches as the assigned agent's chat identity", async () => {
    const f = fixture();

    expect((await post(f.app, "chat-search", { ...CHAT_REQUEST, query: "d" })).body).toEqual({ error: "invalid_query" });
    const res = await post(f.app, "chat-search", { ...CHAT_REQUEST, query: " deploy ", scope: "current_channel", limit: 5 });

    expect([res.status, res.body]).toEqual([200, { results: ["search"] }]);
    expect(f.resolveChatIdentity).toHaveBeenCalledWith(expect.anything(), { uid: "uid-alice", slug: "alice", agentId: AGENT_ID });
    expect(f.executeChatSearch).toHaveBeenCalledWith(
      {
        pat: "pat-alice",
        defaultAgentMmUserId: "mm-coach",
        unread: { pat: "pat-unread", mmUserId: "mm-alice" },
        slug: "alice",
        siteUrl: CHAT_REQUEST.siteUrl,
      },
      { query: "deploy", scope: "current_channel", limit: 5, currentChannelId: undefined },
    );
  });

  it("reads history as the assigned agent's chat identity", async () => {
    const f = fixture();

    const res = await post(f.app, "chat-history", { ...CHAT_REQUEST, channel: "town-square", limit: 20 });

    expect([res.status, res.body]).toEqual([200, { posts: ["history"] }]);
    expect(f.executeChatHistory).toHaveBeenCalledWith(
      expect.objectContaining({ pat: "pat-alice", slug: "alice" }),
      { channel: "town-square", direction: undefined, cursor: undefined, limit: 20, fromUsername: undefined, currentChannelId: undefined },
    );
  });
});
