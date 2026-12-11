import express from "express";
import request from "supertest";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { PlatformStateStore } from "@octogee/core/platform-state";

const h = vi.hoisted(() => ({
  store: null as unknown as PlatformStateStore,
  ownerLock: vi.fn((_uid: string, work: () => Promise<unknown>, _contention?: string) => work()),
  secretExists: vi.fn(),
  writeSecret: vi.fn(),
  deleteSecret: vi.fn(),
  addSecretVersionIfExists: vi.fn(),
  triggerSync: vi.fn(),
  errors: [] as unknown[],
}));

vi.mock("@octogee/core/http/auth", () => ({
  requireAuth: (req: express.Request, _res: express.Response, next: express.NextFunction) => {
    Object.assign(req, { uid: "uid-ada", user: { username: "ada" } });
    next();
  },
  requireInternalServiceAuth: (_req: express.Request, _res: express.Response, next: express.NextFunction) => next(),
}));
vi.mock("@octogee/core/identity/platform-state-store", () => ({
  withSubscriptionOwner: h.ownerLock,
  get platformStateStore() { return h.store; },
}));
vi.mock("@octogee/core/secret-store", () => ({
  secretExists: h.secretExists,
  writeSecret: h.writeSecret,
  deleteSecret: h.deleteSecret,
  addSecretVersionIfExists: h.addSecretVersionIfExists,
}));
vi.mock("@octogee/core/gateway-live-release", () => ({
  readGatewayAuthorizationInStore: async () => ({
    kind: "durable",
    config: { gatewayClass: "isolated" },
    gateway: { desiredStatus: "running" },
  }),
}));
vi.mock("../lib/byot-sync-trigger.js", () => ({ triggerGatewayModelCredentialSync: h.triggerSync }));

const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
const { default: routes } = await import("../routes/byosub.js");
const { codexRuntimeConfig, googlePlanRuntimeConfig } = await import("@octogee/core/model-credential-materializer");
const { SubscriptionModelPinError } = await import("../lib/subscription-model-pins.js");

const COACH = "octogee-ada-coach";
const PROJECT_AGENT = "octogee-ada-site";
const CODEX = JSON.stringify({ auth_mode: "chatgpt", tokens: { access_token: "a", refresh_token: "r" } });
const GOOGLE_PLAN = JSON.stringify({
  type: "oauth",
  provider: "google",
  access: "ya29.plan",
  refresh: "1//plan",
  expires: 1_900_000_000_000,
  email: "ada@example.com",
  accountId: "sub-ada",
  subscriptionType: "google-ai-ultra",
  dpop: { jwk: { kty: "EC", crv: "P-256", x: "x", y: "y", d: "d" }, nonce: "n1" },
});

function app(boundGatewayId = "gw-ada") {
  const a = express();
  a.use(express.json());
  a.use((req, _res, next) => {
    Object.assign(req, { boundTenant: { kind: "gateway", gatewayId: boundGatewayId } });
    next();
  });
  a.use(routes);
  a.use((err: unknown, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
    h.errors.push(err);
    res.status(500).json({ error: "capture failed" });
  });
  return a;
}

function ada(accountLifecycle?: Record<string, unknown>, agentIds: readonly string[] = [COACH]) {
  return {
    username: "ada",
    ...(accountLifecycle ? { accountLifecycle } : {}),
    provisioning: { openclaw: { slug: "ada", gatewayId: "gw-ada", status: "complete", agentIds } },
  };
}

function failCoachPinOnce() {
  const put = h.store.users.agentModels.put.bind(h.store.users.agentModels);
  let failed = false;
  vi.spyOn(h.store.users.agentModels, "put").mockImplementation(async (selection) => {
    if (selection.agentId === COACH && !failed) {
      failed = true;
      throw new Error("store unavailable");
    }
    return put(selection);
  });
}

async function startFlow(flowId = "flow-1", createdAt = Date.now()) {
  await h.store.users.subscriptionFlows.create({
    flowId,
    uid: "uid-ada",
    gatewayId: "gw-ada",
    agentId: COACH,
    provider: "openai",
    modelCredentialProvider: "openai-codex",
    createdAt,
    expireAt: Date.now() + 600_000,
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.restoreAllMocks();
  h.errors.length = 0;
  h.secretExists.mockResolvedValue(false);
  h.writeSecret.mockResolvedValue(undefined);
  h.deleteSecret.mockResolvedValue(undefined);
  h.store = createDocumentFixtureStore({ "users/uid-ada": ada() });
});

describe("subscription capture on the platform store", () => {
  it("stores the credential, connects the provider, consumes the flow and pins the coach", async () => {
    await startFlow();

    const res = await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);

    expect(res.body).toEqual({ ok: true, secretName: "byosub-uid-ada-openai" });
    expect(h.ownerLock).toHaveBeenLastCalledWith("uid-ada", expect.any(Function), "wait");
    expect(h.writeSecret).toHaveBeenCalledWith(expect.objectContaining({ name: "byosub-uid-ada-openai", value: CODEX }));
    expect(await h.store.users.modelCredentials.get("uid-ada")).toMatchObject({
      active: true, provider: "openai-codex", mode: "oauth", status: "active", secretName: "byosub-uid-ada-openai",
    });
    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([
      { provider: "openai", modelCredentialProvider: "openai-codex", status: "connected", gatewayId: "gw-ada", flowId: "flow-1" },
    ]);
    expect(await h.store.users.subscriptionFlows.get("flow-1")).toMatchObject({
      consumedAt: expect.any(Number), captureClaimId: null, captureClaimedAt: null, modelPinnedAt: expect.any(Number),
    });
    expect(await h.store.users.agentModels.list("uid-ada")).toMatchObject([
      { agentId: COACH, primary: codexRuntimeConfig().model },
    ]);
    expect(h.triggerSync).toHaveBeenCalledOnce();
  });

  it("replays a consumed flow without rewriting the secret or the user's later pick", async () => {
    await startFlow();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);
    await h.store.users.agentModels.put({ uid: "uid-ada", agentId: COACH, primary: "anthropic/claude-opus-5", fallbacks: [], updatedAt: 2 });
    h.writeSecret.mockClear();

    const res = await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);

    expect(res.body).toMatchObject({ ok: true, alreadyConsumed: true });
    expect(h.writeSecret).not.toHaveBeenCalled();
    expect(await h.store.users.agentModels.list("uid-ada")).toMatchObject([{ agentId: COACH, primary: "anthropic/claude-opus-5" }]);
  });

  it("re-reads the consumed state when a concurrent callback completes while waiting", async () => {
    await startFlow();
    const pending = await h.store.users.subscriptionFlows.get("flow-1");
    const capture = () => request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX });
    await capture().expect(200);
    vi.spyOn(h.store.users.subscriptionFlows, "get").mockResolvedValueOnce(pending);
    expect((await capture().expect(200)).body).toMatchObject({ alreadyConsumed: true });
    expect(h.writeSecret).toHaveBeenCalledTimes(1);
  });

  it("replays a consumed flow without restoring a pick the user reset", async () => {
    await startFlow();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);
    await h.store.users.agentModels.delete("uid-ada", COACH);

    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);

    expect(await h.store.users.agentModels.list("uid-ada")).toEqual([]);
  });

  it("fails a capture whose pin failed after the credential committed and leaves the flow unpinned", async () => {
    await startFlow();
    failCoachPinOnce();

    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(500);

    expect(h.errors).toEqual([expect.any(SubscriptionModelPinError)]);
    expect(await h.store.users.modelCredentials.get("uid-ada")).toMatchObject({ active: true, provider: "openai-codex" });
    expect(await h.store.users.subscriptionFlows.get("flow-1")).toMatchObject({ consumedAt: expect.any(Number), modelPinnedAt: null });
  });

  it("fills only agents without a pick when a capture whose pin failed is retried", async () => {
    h.store = createDocumentFixtureStore({ "users/uid-ada": ada(undefined, [COACH, PROJECT_AGENT]) });
    await startFlow();
    failCoachPinOnce();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(500);
    await h.store.users.agentModels.put({ uid: "uid-ada", agentId: PROJECT_AGENT, primary: "anthropic/claude-opus-5", fallbacks: [], updatedAt: 2 });

    const res = await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);

    expect(res.body).toMatchObject({ ok: true, alreadyConsumed: true });
    expect(await h.store.users.agentModels.list("uid-ada")).toMatchObject([
      { agentId: COACH, primary: codexRuntimeConfig().model },
      { agentId: PROJECT_AGENT, primary: "anthropic/claude-opus-5" },
    ]);
    expect(await h.store.users.subscriptionFlows.get("flow-1")).toMatchObject({ modelPinnedAt: expect.any(Number) });
  });

  it("refuses a flow another capture already claimed, before writing the secret", async () => {
    await startFlow();
    await h.store.users.subscriptionFlows.update("flow-1", { captureClaimId: "other", captureClaimedAt: 1 });

    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(500);

    expect(h.writeSecret).not.toHaveBeenCalled();
    expect(await h.store.users.modelCredentials.get("uid-ada")).toBeNull();
  });

  it("refuses a capture for an owner whose account no longer allows access", async () => {
    h.store = createDocumentFixtureStore({ "users/uid-ada": ada({ status: "deletion_scheduled" }) });
    await startFlow();

    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(500);

    expect(h.writeSecret).not.toHaveBeenCalled();
    expect(await h.store.users.subscriptionFlows.get("flow-1")).toMatchObject({ captureClaimId: null, consumedAt: null });
  });

  it("refuses a flow bound to another gateway", async () => {
    await startFlow();

    await request(app("gw-other")).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(403);

    expect(h.writeSecret).not.toHaveBeenCalled();
  });
});

describe("subscription link status on the platform store", () => {
  beforeEach(async () => {
    await startFlow();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);
  });

  const rejectedLogin = (observedAt: unknown) => ({ gatewayId: "gw-ada", agentId: COACH, provider: "openai", state: "needs_reauth", observedAt });

  it("marks a connected provider as needing reauth and shows it on the connection", async () => {
    await request(app()).post("/auth-state").send(rejectedLogin(Date.now() + 1_000)).expect(200);

    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([{ provider: "openai", status: "needs_reauth" }]);
    expect(h.ownerLock).toHaveBeenLastCalledWith("uid-ada", expect.any(Function), "wait");
    const connection = await request(app()).get("/connection").expect(200);
    expect(connection.body).toMatchObject({
      connected: false,
      gatewayId: "gw-ada",
      providers: { openai: { status: "needs_reauth", connected: false } },
    });
  });

  it("ignores a rejection observed before the provider was last connected", async () => {
    const [link] = await h.store.users.subscriptionLinks.list("uid-ada");

    const res = await request(app()).post("/auth-state").send(rejectedLogin(link!.updatedAt - 1)).expect(200);

    expect(res.body).toEqual({ ok: true, noop: true });
    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([{ provider: "openai", status: "connected" }]);
  });

  it.each([undefined, "soon", Number.NaN])("refuses a rejection without a usable observedAt (%s)", async (observedAt) => {
    await request(app()).post("/auth-state").send(rejectedLogin(observedAt)).expect(400);

    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([{ provider: "openai", status: "connected" }]);
  });

  it("reconnecting a provider that needs reauth marks it connected again", async () => {
    await startFlow("flow-2", Date.now() - 100);
    await request(app()).post("/auth-state").send(rejectedLogin(Date.now() + 1_000)).expect(200);

    await request(app()).post("/capture").send({ flowId: "flow-2", credential: CODEX }).expect(200);

    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([{ provider: "openai", status: "connected" }]);
  });

  it("rotates the stored codex credential through the connected provider's secret", async () => {
    h.addSecretVersionIfExists.mockResolvedValue({ ok: true });

    const res = await request(app()).post("/sync-back").send({ gatewayId: "gw-ada", agentId: COACH, provider: "openai", credential: CODEX }).expect(200);

    expect(res.body).toEqual({ ok: true, secretName: "byosub-uid-ada-openai" });
    expect(h.ownerLock).toHaveBeenLastCalledWith("uid-ada", expect.any(Function), "wait");
    expect(h.addSecretVersionIfExists).toHaveBeenCalledWith("byosub-uid-ada-openai", CODEX);
  });

  it("disconnecting the last provider drops the credential and its pinned picks", async () => {
    await request(app()).post("/disconnect").send({ provider: "openai" }).expect(200);

    expect(await h.store.users.modelCredentials.get("uid-ada")).toBeNull();
    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([{ provider: "openai", status: "disconnected" }]);
    expect(await h.store.users.agentModels.list("uid-ada")).toEqual([]);
    expect((await request(app()).get("/connection").expect(200)).body).toMatchObject({ connected: false, providers: {} });
  });
});

describe("builder stored subscription controls", () => {
  it.each(["openai", "anthropic"])("checks and deletes only the signed-in owner's %s credential, including detached copies", async (provider) => {
    const secret = `byosub-uid-ada-${provider}`;
    const saved = new Set([secret, "byosub-other-openai"]);
    h.secretExists.mockImplementation(async name => saved.has(name));
    h.deleteSecret.mockImplementation(async name => ({ deleted: saved.delete(name) }));
    const body = { provider, uid: "other", secretName: "byosub-other-openai" };
    const check = () => request(app()).post("/verify").send(body);
    expect((await check().expect(200)).body).toEqual({ provider, linked: false, stored: true, checkedAt: expect.any(Number) });
    await request(app()).post("/revoke").send(body).expect(200);
    expect((await check().expect(200)).body).toMatchObject({ linked: false, stored: false });
    await request(app()).post("/revoke").send(body).expect(200);
    expect([...saved]).toEqual(["byosub-other-openai"]);
  });

  it("prevents a previously issued sign-in from restoring a revoked subscription", async () => {
    await startFlow();
    await request(app()).post("/revoke").send({ provider: "openai" }).expect(200);
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(400);
    expect(h.writeSecret).not.toHaveBeenCalled();
  });

  it("keeps a second subscription and rejects a consumed sign-in replay after revoke", async () => {
    await startFlow();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);
    h.secretExists.mockResolvedValue(true);
    expect((await request(app()).post("/verify").send({ provider: "openai" }).expect(200)).body)
      .toMatchObject({ stored: true, linked: true });
    await h.store.users.subscriptionLinks.put({
      uid: "uid-ada", provider: "anthropic", modelCredentialProvider: "claude-cli", status: "connected",
      gatewayId: "gw-ada", flowId: null, reason: null, updatedAt: 1,
    });
    h.secretExists.mockResolvedValue(false);
    h.triggerSync.mockClear();
    await request(app()).post("/revoke").send({ provider: "openai" }).expect(200);
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(400);
    expect(await h.store.users.modelCredentials.get("uid-ada")).toMatchObject({ provider: "claude-cli", active: true });
    expect(h.deleteSecret).toHaveBeenCalledExactlyOnceWith("byosub-uid-ada-openai");
    expect(h.deleteSecret).toHaveBeenCalledBefore(h.triggerSync);
    const link = (await h.store.users.subscriptionLinks.list("uid-ada")).find(row => row.provider === "openai")!;
    await startFlow("new-sign-in", link.updatedAt + 1);
    await request(app()).post("/capture").send({ flowId: "new-sign-in", credential: CODEX }).expect(200);
  });

  it("retains an independently selected API key", async () => {
    await startFlow();
    await request(app()).post("/capture").send({ flowId: "flow-1", credential: CODEX }).expect(200);
    const selected = (await h.store.users.modelCredentials.get("uid-ada"))!;
    await h.store.users.modelCredentials.put({ ...selected, mode: "api_key", provider: "openai", secretName: "own-key" });
    await request(app()).post("/revoke").send({ provider: "openai" }).expect(200);
    expect(await h.store.users.modelCredentials.get("uid-ada")).toMatchObject({ mode: "api_key", secretName: "own-key" });
  });

  it("reports verification and deletion failures", async () => {
    h.secretExists.mockRejectedValueOnce(new Error("store unavailable"));
    await request(app()).post("/verify").send({ provider: "anthropic" }).expect(500);
    h.deleteSecret.mockRejectedValueOnce(new Error("store unavailable"));
    await request(app()).post("/revoke").send({ provider: "anthropic" }).expect(500);
    await request(app()).post("/verify").send({ provider: "unsupported" }).expect(400);
    expect(h.errors).toHaveLength(2);
    expect(h.triggerSync).not.toHaveBeenCalled();
  });

  it("captures, syncs back, marks needs_reauth, verifies, and disconnects a google subscription", async () => {
    await h.store.users.subscriptionFlows.create({
      flowId: "flow-google-1",
      uid: "uid-ada",
      gatewayId: "gw-ada",
      agentId: COACH,
      provider: "google",
      modelCredentialProvider: "google-plan",
      createdAt: Date.now(),
      expireAt: Date.now() + 600_000,
    });

    const captureRes = await request(app())
      .post("/capture")
      .send({ flowId: "flow-google-1", credential: GOOGLE_PLAN })
      .expect(200);
    expect(captureRes.body).toEqual({ ok: true, secretName: "byosub-uid-ada-google" });
    expect(h.writeSecret).toHaveBeenCalledWith(
      expect.objectContaining({ name: "byosub-uid-ada-google", value: GOOGLE_PLAN }),
    );
    expect(await h.store.users.modelCredentials.get("uid-ada")).toMatchObject({
      active: true,
      provider: "google-plan",
      mode: "oauth",
      status: "active",
      secretName: "byosub-uid-ada-google",
    });
    expect(await h.store.users.agentModels.list("uid-ada")).toMatchObject([
      { agentId: COACH, primary: googlePlanRuntimeConfig().model },
    ]);

    const connectionRes = await request(app()).get("/connection").expect(200);
    expect(connectionRes.body).toMatchObject({
      connected: true,
      providers: {
        google: {
          connected: true,
          provider: "google",
          status: "connected",
          modelCredentialProvider: "google-plan",
        },
      },
    });

    h.addSecretVersionIfExists.mockResolvedValue({ ok: true });
    await request(app())
      .post("/sync-back")
      .send({ gatewayId: "gw-ada", agentId: COACH, provider: "google", credential: GOOGLE_PLAN })
      .expect(200);
    expect(h.addSecretVersionIfExists).toHaveBeenCalledWith("byosub-uid-ada-google", GOOGLE_PLAN);

    await request(app())
      .post("/auth-state")
      .send({
        gatewayId: "gw-ada",
        agentId: COACH,
        provider: "google",
        state: "needs_reauth",
        observedAt: Date.now() + 1_000,
      })
      .expect(200);
    expect(await h.store.users.subscriptionLinks.list("uid-ada")).toMatchObject([
      { provider: "google", status: "needs_reauth" },
    ]);

    h.secretExists.mockResolvedValue(true);
    expect((await request(app()).post("/verify").send({ provider: "google" }).expect(200)).body).toMatchObject({
      provider: "google",
      linked: true,
      stored: true,
    });

    await request(app()).post("/disconnect").send({ provider: "google" }).expect(200);
    expect(await h.store.users.modelCredentials.get("uid-ada")).toBeNull();
    expect(await h.store.users.agentModels.list("uid-ada")).toEqual([]);
  });
});
