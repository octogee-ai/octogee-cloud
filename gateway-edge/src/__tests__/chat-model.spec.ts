import express from "express";
import { rateLimit } from "express-rate-limit";
import request from "supertest";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { chatModel } from "../routes/chat-model.js";

const native = vi.hoisted(() => ({
  brokerFetch: vi.fn(),
  open: vi.fn(),
  call: vi.fn(),
  dispose: vi.fn(),
  close: vi.fn(),
}));

vi.mock("@octogee/core/internal-fetch", () => ({ internalFetch: native.brokerFetch }));
vi.mock("@octogee/core/http-candidates/chat-proxy/openclaw/authenticated-upstream", () => ({ openAuthenticatedUpstream: native.open }));
vi.mock("@octogee/core/http-candidates/chat-proxy/openclaw/bridge-upstream-rpc", () => ({ attachUpstreamRpcClient: () => native }));

const gatewayId = "gw-alice";
const channelId = "c".repeat(26);
const threadRootPostId = "t".repeat(26);
const expectedAgentId = "octogee-alice-coach";
const sessionKey = "agent:" + expectedAgentId + ":mattermost:direct:" + "u".repeat(26) + ":thread:" + threadRootPostId;
const scope = { ownerUid: "alice", gatewayId, channelId, threadRootPostId, expectedAgentId, sessionKey };
const path = "/api/g/" + gatewayId + "/chat-model?channelId=" + channelId + "&threadRootPostId=" + threadRootPostId;
const testRateLimit = rateLimit({ windowMs: 60_000, limit: 100 });
const app = express();
app.use(express.json());
app.use((req, _res, next) => { req.uid = "alice"; next(); });
app.get("/api/g/:gatewayId/chat-model", testRateLimit, chatModel);
app.post("/api/g/:gatewayId/chat-model", testRateLimit, chatModel);

beforeEach(() => {
  vi.resetAllMocks();
  vi.stubEnv("GATEWAY_ID", gatewayId);
  vi.stubEnv("OPENCLAW_RUNTIME_BROKER_URL", "http://octogee-api:3001");
  native.brokerFetch.mockResolvedValue(Response.json(scope));
  native.open.mockResolvedValue({ close: native.close });
});

afterEach(() => vi.unstubAllEnvs());

it("reads only the configured catalog and model of the server-resolved conversation", async () => {
  native.call.mockImplementation(async (method: string) => method === "models.list"
    ? { ok: true, result: { models: [{ id: "gpt-a", name: "GPT A", provider: "openai", available: true }] } }
    : { ok: true, result: { session: { model: "gpt-a", modelProvider: "openai", modelOverrideSource: "default" } } });
  const res = await request(app).get(path).expect(200);
  expect(res.body).toEqual({
    agentId: expectedAgentId, model: "openai/gpt-a", inherited: true, locked: false, thinkingLevel: null, fastMode: null,
    options: [{ value: "openai/gpt-a", label: "GPT A", provider: "openai", disabled: false }],
  });
  expect(native.brokerFetch).toHaveBeenCalledExactlyOnceWith(
    "http://octogee-api:3001/internal/openclaw/activity/conversation-access",
    expect.objectContaining({ method: "POST", body: JSON.stringify({ gatewayId, uid: "alice", channelId, threadRootPostId }) }),
    expect.objectContaining({ requireProjectedToken: true }),
  );
  expect(native.call.mock.calls).toEqual([
    ["models.list", { view: "configured", agentId: expectedAgentId, sessionKey }],
    ["sessions.describe", { key: sessionKey, agentId: expectedAgentId }],
  ]);
  expect(native.dispose).toHaveBeenCalledOnce();
  expect(native.close).toHaveBeenCalledOnce();
});

it("targets the authorized session and projects the Gateway's reset receipt", async () => {
  native.call
    .mockResolvedValueOnce({ ok: true, result: { entry: { systemPromptReport: "internal" } } })
    .mockResolvedValueOnce({ ok: true, result: {
      session: { model: "gpt-a", modelProvider: "openai", thinkingDefault: "low", effectiveFastMode: false },
    } });
  const res = await request(app).post(path).send({ model: null, key: "agent:other:main", label: "unexpected" }).expect(200);
  expect(native.call.mock.calls).toEqual([
    ["sessions.patch", { key: sessionKey, agentId: expectedAgentId, model: null }],
    ["sessions.describe", { key: sessionKey, agentId: expectedAgentId }],
  ]);
  expect(res.body).toEqual({ model: "openai/gpt-a", inherited: true, locked: false, thinkingLevel: "low", fastMode: false });
});

it("denies a workspace member's mutation before connecting to OpenClaw", async () => {
  native.brokerFetch.mockResolvedValue(Response.json({ ...scope, ownerUid: "workspace-owner" }));
  await request(app).post(path).send({ model: "openai/gpt-a" }).expect(403);
  expect(native.open).not.toHaveBeenCalled();
});

it("commits a preset as one scoped patch and reports actual speed and reasoning", async () => {
  native.call
    .mockResolvedValueOnce({ ok: true, result: { entry: {} } })
    .mockResolvedValueOnce({ ok: true, result: {
      session: { model: "gpt-b", modelProvider: "openai", modelOverrideSource: "user", thinkingLevel: "high", effectiveFastMode: false },
    } });
  const patch = { model: "openai/gpt-b", thinkingLevel: "high", fastMode: false };
  const res = await request(app).post(path).send(patch).expect(200);
  expect(native.call).toHaveBeenNthCalledWith(1, "sessions.patch", { key: sessionKey, agentId: expectedAgentId, ...patch });
  expect(res.body).toMatchObject({ model: patch.model, inherited: false, thinkingLevel: "high", fastMode: false });
});
