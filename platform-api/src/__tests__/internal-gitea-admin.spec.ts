import express, { type RequestHandler } from "express";
import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { createInternalGiteaAdminRoutes } from "../routes/internal/gitea-admin.js";
import type { ProvisioningServiceReader } from "../routes/fleet-broker/index.js";
import { clearScopedGiteaHttpTokenCacheForTests } from "../lib/git-host.js";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";

const storeState = vi.hoisted(() => ({ current: null as unknown }));

vi.mock("@octogee/core/identity/platform-state-store", () => ({
  platformStateStore: new Proxy({}, {
    get(_target, prop) {
      return Reflect.get(storeState.current as object, prop);
    },
  }),
}));

const mockHost = vi.hoisted(() => ({
  ensureOwner: vi.fn(async () => undefined),
  ensureRepo: vi.fn(async () => undefined),
  repoExists: vi.fn(async () => true),
  archiveRepo: vi.fn(async () => undefined),
  issueHttpToken: vi.fn(async (slug: string, opts: { gatewayId: string }) => ({
    username: `ws-${slug}`,
    token: `tok-${opts.gatewayId}-${slug}`,
    authorizationHeader: `Basic ${Buffer.from(`ws-${slug}:tok-${opts.gatewayId}-${slug}`, "utf8").toString("base64")}`,
    remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
    expiresAt: Date.now() + 300_000,
  })),
}));

vi.mock("../lib/git-host.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/git-host.js")>();
  return {
    ...actual,
    gitHost: () => mockHost,
  };
});

vi.mock("@octogee/core/http/auth", () => ({
  requireInternalServiceAuth: ((_req, _res, next) => next()) as RequestHandler,
}));

function buildApp(options: {
  gatewayId?: string;
  podName?: string;
  provisioningService?: ProvisioningServiceReader | null;
} = {}) {
  const gatewayId = options.gatewayId ?? "shared-blue";
  const documents = new RecordingDocuments({
    "users/uid-acme": {
      username: "acme",
      provisioning: { openclaw: { gatewayId: "shared-blue", slug: "acme" } },
    },
    "users/uid-other": {
      username: "other",
      provisioning: { openclaw: { gatewayId: "shared-green", slug: "other" } },
    },
  });
  storeState.current = createDocumentFixtureStore(documents);
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = {
      kind: "gateway",
      gatewayId,
      tokenSource: "ksa",
      ...(options.podName ? { podName: options.podName } : {}),
    } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/gitea", createInternalGiteaAdminRoutes({
    provisioningService: options.provisioningService === undefined
      ? {
          chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
          git: vi.fn(async () => ({ ready: true as const, value: undefined })),
          agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
        }
      : options.provisioningService,
  }));
  return app;
}

beforeEach(() => {
  vi.clearAllMocks();
  clearScopedGiteaHttpTokenCacheForTests();
});

afterEach(() => {
  clearScopedGiteaHttpTokenCacheForTests();
});

describe("internal gitea-admin routes (HTTP short-lived bearer auth + single provisioning owner)", () => {
  it("issues a short-lived tenant-and-gateway-bound HTTP token with Cache-Control: no-store and caches per (gatewayId, slug)", async () => {
    const app = buildApp({ gatewayId: "shared-blue", podName: "pod-a" });

    const first = await request(app)
      .post("/internal/gitea/http-token")
      .send({ slug: "acme" })
      .expect(200);

    expect(first.headers["cache-control"]).toBe("no-store");
    expect(first.body).toMatchObject({
      username: "ws-acme",
      token: "tok-shared-blue-acme",
      authorizationHeader: expect.stringMatching(/^Basic /),
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: expect.any(Number),
    });

    const second = await request(app)
      .post("/internal/gitea/http-token")
      .send({ slug: "acme" })
      .expect(200);

    expect(second.body.token).toBe(first.body.token);
    expect(mockHost.issueHttpToken).toHaveBeenCalledTimes(1);
    expect(mockHost.issueHttpToken).toHaveBeenCalledWith("acme", expect.objectContaining({ gatewayId: "shared-blue" }));
  });

  it("refuses HTTP token issuance for a tenant not assigned to the calling gateway", async () => {
    const app = buildApp({ gatewayId: "shared-blue" });

    await request(app)
      .post("/internal/gitea/http-token")
      .send({ slug: "other" })
      .expect(403);

    expect(mockHost.issueHttpToken).not.toHaveBeenCalled();
  });

  it("rejects invalid slug on POST /internal/gitea/http-token", async () => {
    const app = buildApp({ gatewayId: "shared-blue" });

    await request(app)
      .post("/internal/gitea/http-token")
      .send({ slug: "../escape" })
      .expect(400);

    expect(mockHost.issueHttpToken).not.toHaveBeenCalled();
  });

  it("removes legacy per-pod SSH key churn endpoints (ensure-user, release-user-key, user-pubkey, user-pubkeys)", async () => {
    const app = buildApp({ gatewayId: "shared-blue", podName: "pod-a" });

    await request(app).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAAA test" }).expect(404);
    await request(app).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 AAAA test" }).expect(404);
    await request(app).get("/internal/gitea/user-pubkey").query({ slug: "acme" }).expect(404);
    await request(app).get("/internal/gitea/user-pubkeys").query({ slug: "acme" }).expect(404);
  });

  it("gates ensure-org and ensure-workspace-repo on provisioning-service with no legacy in-band Gitea fallback", async () => {
    const appNoService = buildApp({ provisioningService: null });
    await request(appNoService).post("/internal/gitea/ensure-org").send({ slug: "acme" }).expect(409);
    await request(appNoService).post("/internal/gitea/ensure-workspace-repo").send({ slug: "acme" }).expect(409);
    expect(mockHost.ensureOwner).not.toHaveBeenCalled();
    expect(mockHost.ensureRepo).not.toHaveBeenCalled();

    const gitWait = vi.fn(async () => ({ ready: true as const, value: undefined }));
    const appWithService = buildApp({
      provisioningService: {
        chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
        git: gitWait,
        agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
      },
    });
    await request(appWithService).post("/internal/gitea/ensure-org").send({ slug: "acme" }).expect(204);
    await request(appWithService).post("/internal/gitea/ensure-workspace-repo").send({ slug: "acme" }).expect(204);
    expect(gitWait).toHaveBeenCalledWith("uid-acme", null, expect.anything());
    expect(gitWait).toHaveBeenCalledWith("uid-acme", "workspace", expect.anything());
    expect(mockHost.ensureOwner).not.toHaveBeenCalled();
  });

  it("keeps repo-exists and ensure-project-repo working for assigned tenants", async () => {
    const app = buildApp();

    const exists = await request(app).get("/internal/gitea/repo-exists").query({ org: "acme", repo: "workspace" }).expect(200);
    expect(exists.body).toEqual({ exists: true });

    await request(app).post("/internal/gitea/ensure-project-repo").send({ slug: "acme", projectName: "demo" }).expect(204);
    expect(mockHost.ensureRepo).toHaveBeenCalledWith("acme", { kind: "project", projectSlug: "demo" });
  });
});
