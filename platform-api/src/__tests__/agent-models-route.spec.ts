import express from "express";
import request from "supertest";
import { beforeEach, expect, it, vi } from "vitest";
import { SIMPLE_MODEL_TIERS } from "@octogee/shared/types/agent-models";
import type { PlatformStateStore } from "@octogee/core/platform-state";

const h = vi.hoisted(() => ({
  modelAccess: "catalog",
  gatewayClass: "isolated",
  triggerSync: vi.fn(),
  store: null as unknown as PlatformStateStore,
}));

vi.mock("@octogee/core/http/auth", () => ({
  requireAuthenticatedUid: (req: express.Request, _res: express.Response, next: express.NextFunction) => {
    Object.assign(req, { uid: "alice-uid", user: { username: "alice", provisioning: { openclaw: { gatewayId: "alice" } } } });
    next();
  },
  requireActiveAccount: (_req: express.Request, _res: express.Response, next: express.NextFunction) => next(),
}));
vi.mock("@octogee/core/identity/platform-state-store", () => ({
  get platformStateStore() { return h.store; },
}));
vi.mock("@octogee/core/gateway-live-release", () => ({ readGatewayAuthorizationInStore: async () => ({ kind: "durable", config: { gatewayClass: h.gatewayClass } }) }));
vi.mock("../lib/byot-sync-trigger.js", () => ({ triggerGatewayModelCredentialSync: h.triggerSync }));
vi.mock("@octogee/shared/types/user-entitlements", () => ({
  userEntitlements: () => ({ policy: () => ({ modelAccess: h.modelAccess }), previousImageFields: () => ({}), pickInputs: () => ({}) }),
}));

const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
const { default: routes, createAgentModelRoutes } = await import("../routes/agent-models.js");
const app = express();
app.use(express.json());
app.use(routes);

const coach = "octogee-alice-coach";
const projectCoach = "octogee-alice-proj-demo-coach";
const coachModel = { primary: SIMPLE_MODEL_TIERS.everyday.ref, fallbacks: [] };
const projectModel = { primary: SIMPLE_MODEL_TIERS.hard.ref, fallbacks: [] };

async function selections() {
  return (await h.store.users.agentModels.list("alice-uid")).map(({ agentId, primary, fallbacks }) => ({ agentId, primary, fallbacks }));
}

beforeEach(async () => {
  vi.clearAllMocks();
  h.modelAccess = "catalog";
  h.gatewayClass = "isolated";
  h.store = createDocumentFixtureStore(new Map());
  await h.store.users.modelCredentials.put({
    uid: "alice-uid", active: true, provider: "anthropic", mode: "api_key", status: "active", reasonCode: "ok",
    secretName: "byok-alice-anthropic", fingerprint: null, keyHash: null, baseUrl: null, model: null,
    addedAt: 1, lastUsedAt: null,
  });
  await h.store.users.agentModels.put({ uid: "alice-uid", agentId: coach, ...coachModel, updatedAt: 1 });
  await h.store.users.agentModels.put({ uid: "alice-uid", agentId: projectCoach, ...projectModel, updatedAt: 1 });
});

it.each(["put", "delete"] as const)("rejects a model %s for another account before writing or syncing", async method => {
  await request(app)[method]("/octogee-bob-coach").send(coachModel).expect(403);
  expect(await selections()).toEqual([
    { agentId: coach, ...coachModel },
    { agentId: projectCoach, ...projectModel },
  ]);
  expect(h.triggerSync).not.toHaveBeenCalled();
});

it("updates one coach selection and syncs the project coach's existing selection too", async () => {
  const selection = { primary: SIMPLE_MODEL_TIERS.errands.ref, fallbacks: [] };
  await request(app).put(`/${coach}`).send(selection).expect(200);
  expect(await selections()).toEqual([
    { agentId: coach, ...selection },
    { agentId: projectCoach, ...projectModel },
  ]);
  expect(h.triggerSync.mock.calls[0]?.[0].userData.systemConfig).toEqual({
    byot: { provider: "anthropic" },
    agentModels: { [coach]: selection, [projectCoach]: projectModel },
  });
});

it("deletes exactly one agent selection and syncs the other selections", async () => {
  await request(app).delete(`/${coach}`).expect(200);
  expect(await selections()).toEqual([{ agentId: projectCoach, ...projectModel }]);
  expect(h.triggerSync.mock.calls[0]?.[0].userData.systemConfig.agentModels).toEqual({ [projectCoach]: projectModel });
});

it("lists the store's selections", async () => {
  const res = await request(app).get("/").expect(200);

  expect(res.body.selections).toEqual({ [coach]: coachModel, [projectCoach]: projectModel });
});

it.each([
  ["isolated", false, 402],
  ["shared", true, 402],
  ["isolated", true, 200],
] as const)("enforces house-only selection on %s with subscription=%s", async (gatewayClass, connected, status) => {
  h.modelAccess = "house_only";
  h.gatewayClass = gatewayClass;
  if (connected) await h.store.users.subscriptionLinks.put({
    uid: "alice-uid", provider: "openai", modelCredentialProvider: "openai-codex",
    status: "connected", gatewayId: "alice", flowId: null, reason: null, updatedAt: 1,
  });
  const res = await request(app).get("/").expect(200);
  expect(res.body.modelAccess).toBe(status === 200 ? "catalog" : "house_only");
  if (status === 402) expect(res.body.lockedModel).toMatchObject({ ref: expect.any(String) });
  else expect(res.body.lockedModel).toBeUndefined();
  await request(app).put(`/${coach}`).send(coachModel).expect(status);
  expect(h.triggerSync).toHaveBeenCalledTimes(status === 200 ? 1 : 0);
});

it("uses hosted policy for agent model reads and refuses locked or unavailable writes", async () => {
  const modelAccess = vi.fn()
    .mockResolvedValueOnce("house_only")
    .mockResolvedValueOnce("house_only")
    .mockRejectedValueOnce(new Error("Unavailable"))
    .mockResolvedValueOnce("catalog");
  const hosted = express();
  hosted.use(express.json());
  hosted.use(createAgentModelRoutes(modelAccess));

  const result = await request(hosted).get("/").expect(200);
  expect(result.body).toMatchObject({ modelAccess: "house_only", lockedModel: { ref: expect.any(String) } });
  await request(hosted).put(`/${coach}`).send(projectModel).expect(402);
  await request(hosted).delete(`/${coach}`).expect(503);
  expect(h.triggerSync).not.toHaveBeenCalled();
  expect(await selections()).toContainEqual({ agentId: coach, ...coachModel });

  await request(hosted).put(`/${coach}`).send(projectModel).expect(200);
  expect(await selections()).toContainEqual({ agentId: coach, ...projectModel });
  expect(modelAccess.mock.calls).toEqual([["alice-uid"], ["alice-uid"], ["alice-uid"], ["alice-uid"]]);
});

it("exposes Google AI Plan subscription models when connected and lets house-only users pick them", async () => {
  h.modelAccess = "house_only";
  h.gatewayClass = "isolated";
  await h.store.users.subscriptionLinks.put({
    uid: "alice-uid",
    provider: "google",
    modelCredentialProvider: "google-plan",
    status: "connected",
    gatewayId: "alice",
    flowId: null,
    reason: null,
    updatedAt: 1,
  });

  const res = await request(app).get("/").expect(200);
  expect(res.body.byosub).toBe(true);
  expect(res.body.modelAccess).toBe("catalog");
  expect(res.body.subscriptionProviders).toEqual(["google"]);
  const googleSubModels = (res.body.catalog as Array<{ ref: string; provider: string; billing: string; label: string }>).filter(
    (entry) => entry.billing === "subscription" && entry.provider === "google",
  );
  expect(googleSubModels.map((entry) => entry.ref)).toEqual([
    "google/gemini-4-hydrogen",
    "google/gemini-4-neon",
    "google/gemini-4-carbon",
    "google/gemini-3.5-flash-lite",
    "google/gemini-flash-lite-latest",
  ]);
  expect(googleSubModels[0].label).toBe("Gemini 4 Hydrogen");

  await request(app).put(`/${coach}`).send({ primary: "google/gemini-4-neon", fallbacks: [] }).expect(200);
  expect(await selections()).toContainEqual({ agentId: coach, primary: "google/gemini-4-neon", fallbacks: [] });
});
