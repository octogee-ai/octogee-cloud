import express, { type RequestHandler } from "express";
import request from "supertest";
import { afterEach, describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { clearScopedGiteaHttpTokenCacheForTests } from "../lib/git-host.js";
import { createInternalGiteaAdminRoutes } from "../routes/internal/gitea-admin.js";
import { createFleetBrokerRoutes, type ProvisioningServiceReader } from "../routes/fleet-broker/index.js";
import { NO_BROKER_RECORDS } from "../lib/broker-records.js";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";

const storeState = vi.hoisted(() => ({ current: null as unknown }));
const mockHost = vi.hoisted(() => ({
  registerKey: vi.fn(async () => { throw new Error("SSH key registration must not be called"); }),
  listKeys: vi.fn(async () => { throw new Error("SSH key listing must not be called"); }),
  releaseKey: vi.fn(async () => { throw new Error("SSH key release must not be called"); }),
  issueHttpToken: vi.fn(async (slug: string, opts: { gatewayId: string }) => ({
    username: `ws-${slug}`,
    token: `http-tok-${opts.gatewayId}-${slug}`,
    authorizationHeader: `Basic ${Buffer.from(`ws-${slug}:http-tok-${opts.gatewayId}-${slug}`, "utf8").toString("base64")}`,
    remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
    expiresAt: Date.now() + 300_000,
  })),
}));

vi.mock("@octogee/core/identity/platform-state-store", () => ({
  platformStateStore: new Proxy({}, {
    get(_target, prop) {
      return Reflect.get(storeState.current as object, prop);
    },
  }),
}));

vi.mock("../lib/git-host.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/git-host.js")>();
  return { ...actual, gitHost: () => mockHost };
});

vi.mock("@octogee/core/http/auth", () => ({
  requireInternalServiceAuth: ((_req, _res, next) => next()) as RequestHandler,
}));

function buildApp(gatewayId: string, assignedGatewayId: string) {
  const documents = new RecordingDocuments({
    "users/uid-alice": {
      username: "alice",
      provisioning: { openclaw: { gatewayId: assignedGatewayId, slug: "alice" } },
    },
  });
  const store = createDocumentFixtureStore(documents);
  storeState.current = store;
  const provisioningService: ProvisioningServiceReader = {
    chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 1 })),
    git: vi.fn(async () => ({ ready: true as const, value: undefined })),
    agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 1 })),
  };
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId, podName: `${gatewayId}-pod-0`, tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, records: NO_BROKER_RECORDS, provisioningService }));
  app.use("/internal/gitea", createInternalGiteaAdminRoutes({ provisioningService }));
  return app;
}

afterEach(() => {
  vi.clearAllMocks();
  clearScopedGiteaHttpTokenCacheForTests();
});

describe("pod rollouts and user moves use short-lived Git HTTP bearer auth with zero SSH key churn", () => {
  it("issues distinct gateway-bound HTTP tokens across gateway move and denies the old gateway with 403", async () => {
    const oldGw = buildApp("shared-blue", "shared-blue");
    const first = await request(oldGw).post("/internal/gitea/http-token").send({ slug: "alice" }).expect(200);
    expect(first.body.token).toBe("http-tok-shared-blue-alice");

    const newGw = buildApp("shared-green", "shared-green");
    const second = await request(newGw).post("/internal/gitea/http-token").send({ slug: "alice" }).expect(200);
    expect(second.body.token).toBe("http-tok-shared-green-alice");

    const staleOldGw = buildApp("shared-blue", "shared-green");
    await request(staleOldGw).post("/internal/gitea/http-token").send({ slug: "alice" }).expect(403);

    expect(mockHost.registerKey).not.toHaveBeenCalled();
    expect(mockHost.listKeys).not.toHaveBeenCalled();
    expect(mockHost.releaseKey).not.toHaveBeenCalled();
  });
});
