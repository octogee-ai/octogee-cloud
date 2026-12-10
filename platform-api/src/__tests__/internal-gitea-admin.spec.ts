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
  holdsKey: vi.fn(async () => false),
  registerKey: vi.fn(async () => undefined),
  registerKeyUnlessHeld: vi.fn(async () => undefined),
  releaseKey: vi.fn(async () => undefined),
  primaryKey: vi.fn(async () => "ssh-ed25519 AAAA primary-key"),
  listKeys: vi.fn(async () => ["ssh-ed25519 AAAA primary-key", "ssh-ed25519 BBBB secondary-key"]),
  issueHttpToken: vi.fn(async (slug: string, opts: { gatewayId: string; scopes?: readonly string[] }) => {
    const scopeTag = (opts.scopes ?? ["write:repository"]).join(",");
    return {
      username: `gw-${slug}`,
      token: `tok-${opts.gatewayId}-${slug}-${scopeTag}`,
      authorizationHeader: `Basic ${Buffer.from(`gw-${slug}:tok-${opts.gatewayId}-${slug}-${scopeTag}`, "utf8").toString("base64")}`,
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
    };
  }),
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
  allowLegacySshKeyCompat?: boolean;
} = {}) {
  const gatewayId = options.gatewayId ?? "shared-blue";
  const documents = new RecordingDocuments({
    "users/uid-acme": {
      username: "acme",
      provisioning: { openclaw: { gatewayId: "shared-blue", slug: "acme" } },
    },
    "gateways/isolated-acme": {
      gatewayId: "isolated-acme",
      createdAt: 1,
      createdBy: "test",
      updatedAt: 1,
      updatedBy: "test",
      latestRelease: 1,
      desiredRelease: 1,
      liveRelease: 1,
      liveRevisionId: "isolated-acme-r1",
      trafficRevisionId: "isolated-acme-r1",
      desiredStatus: "running",
      roll: null,
      configSchemaVersion: 1,
      profile: "isolated",
      gatewayClass: "isolated",
      imageProfile: "isolated",
      sizingTier: null,
      gcpProject: null,
      gatewayContainerSecurityContext: null,
      serviceAccountName: null,
      serviceAccount: null,
      builderAccess: null,
      ownerUid: "uid-acme",
      builderSlug: "acme",
      modelBrokerLimits: null,
      preemption: null,
      allocation: null,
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
    ...(options.allowLegacySshKeyCompat !== undefined ? { allowLegacySshKeyCompat: options.allowLegacySshKeyCompat } : {}),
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
      username: "gw-acme",
      token: "tok-shared-blue-acme-write:repository",
      authorizationHeader: expect.stringMatching(/^Basic /),
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: expect.any(Number),
      scopes: ["write:repository"],
    });

    const second = await request(app)
      .post("/internal/gitea/http-token")
      .send({ slug: "acme" })
      .expect(200);

    expect(second.body.token).toBe(first.body.token);
    expect(mockHost.issueHttpToken).toHaveBeenCalledTimes(1);
    expect(mockHost.issueHttpToken).toHaveBeenCalledWith("acme", expect.objectContaining({
      gatewayId: "shared-blue",
      scopes: ["write:repository"],
    }));

    const standbyApp = buildApp({ gatewayId: "isolated-acme", podName: "octogee-gateway-isolated-acme-0" });
    const standby = await request(standbyApp)
      .post("/internal/gitea/http-token")
      .send({ slug: "acme" })
      .expect(200);

    expect(standby.body.token).toBe("tok-isolated-acme-acme-read:repository");
    expect(standby.body.scopes).toEqual(["read:repository"]);
    expect(mockHost.issueHttpToken).toHaveBeenCalledTimes(2);
    expect(mockHost.issueHttpToken).toHaveBeenLastCalledWith("acme", expect.objectContaining({
      gatewayId: "isolated-acme",
      scopes: ["read:repository"],
    }));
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

  it("supports rolling-upgrade SSH key endpoints for draining pre-Wave-2 gateways by default", async () => {
    const gitWait = vi.fn(async () => ({ ready: true as const, value: undefined }));
    const app = buildApp({
      gatewayId: "shared-blue",
      podName: "pod-a",
      provisioningService: {
        chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
        git: gitWait,
        agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
      },
    });
    const pubKey = "ssh-ed25519 AAAA test-key";

    await request(app)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: `  ${pubKey}\n` })
      .expect(204);
    expect(gitWait).toHaveBeenCalledWith("uid-acme", null, expect.anything());
    expect(mockHost.registerKey).toHaveBeenCalledWith("acme", pubKey, "shared-blue/pod-a");

    const marked = await request(app)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey: `  ${pubKey}  `, serviceHolder: "shared-blue/pod-a" })
      .expect(200);
    expect(marked.body).toEqual({ registeredOn: "git-host" });
    expect(mockHost.registerKey).toHaveBeenLastCalledWith("acme", pubKey, "shared-blue/pod-a");

    mockHost.holdsKey.mockResolvedValueOnce(true);
    mockHost.registerKey.mockClear();
    gitWait.mockClear();
    await request(app)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey, serviceHolder: "shared-blue/pod-a" })
      .expect(200, { registeredOn: "git-host" });
    expect(gitWait).not.toHaveBeenCalled();
    expect(mockHost.registerKey).not.toHaveBeenCalled();

    const standbyApp = buildApp({ gatewayId: "isolated-acme", podName: "octogee-gateway-isolated-acme-0" });
    await request(standbyApp)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey })
      .expect(204);
    expect(mockHost.registerKeyUnlessHeld).toHaveBeenCalledWith(
      "acme",
      pubKey,
      "isolated-acme/octogee-gateway-isolated-acme-0",
    );

    const single = await request(app).get("/internal/gitea/user-pubkey").query({ slug: "acme" }).expect(200);
    expect(single.body).toEqual({ pubKey: "ssh-ed25519 AAAA primary-key" });
    const many = await request(app).get("/internal/gitea/user-pubkeys").query({ slug: "acme" }).expect(200);
    expect(many.body).toEqual({ pubKeys: ["ssh-ed25519 AAAA primary-key", "ssh-ed25519 BBBB secondary-key"] });

    await request(app)
      .post("/internal/gitea/release-user-key")
      .send({ slug: "other", pubKey })
      .expect(204);
    expect(mockHost.releaseKey).toHaveBeenCalledWith("other", pubKey, "shared-blue/pod-a");

    await request(app).post("/internal/gitea/ensure-user").send({ slug: "other", pubKey }).expect(403);
    await request(app).get("/internal/gitea/user-pubkey").query({ slug: "other" }).expect(403);
    await request(app).get("/internal/gitea/user-pubkeys").query({ slug: "other" }).expect(403);
    await request(app).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "not-a-key" }).expect(400);

    const podlessApp = buildApp({ gatewayId: "shared-blue" });
    await request(podlessApp).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey }).expect(403);
    await request(podlessApp).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey }).expect(403);
  });

  it("propagates provisioning-service pending and refused states on POST /internal/gitea/ensure-user", async () => {
    const pubKey = "ssh-ed25519 AAAA test-key";
    const pendingApp = buildApp({
      gatewayId: "shared-blue",
      podName: "pod-a",
      provisioningService: {
        chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
        git: vi.fn(async () => ({ ready: false as const, reason: "GitRepositoryFailed", retryAfterSeconds: 7 })),
        agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
      },
    });
    const pendingRes = await request(pendingApp)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey, serviceHolder: "shared-blue/pod-a" })
      .expect(503);
    expect(pendingRes.headers["retry-after"]).toBe("7");
    expect(pendingRes.body).toEqual({ error: "provisioning_pending", reason: "GitRepositoryFailed" });

    const refusedApp = buildApp({
      gatewayId: "shared-blue",
      podName: "pod-a",
      provisioningService: {
        chat: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
        git: vi.fn(async () => ({ ready: false as const, reason: "UserBeingErased", retryAfterSeconds: 5, refused: true as const })),
        agentChatToken: vi.fn(async () => ({ ready: false as const, reason: "Unused", retryAfterSeconds: 5 })),
      },
    });
    const refusedRes = await request(refusedApp)
      .post("/internal/gitea/ensure-user")
      .send({ slug: "acme", pubKey, serviceHolder: "shared-blue/pod-a" })
      .expect(422);
    expect(refusedRes.body).toEqual({ error: "provisioning_refused", reason: "UserBeingErased" });
    expect(mockHost.registerKey).not.toHaveBeenCalled();
  });

  it("disables legacy per-pod SSH key endpoints when GITEA_LEGACY_SSH_KEY_COMPAT is false", async () => {
    const previous = process.env.GITEA_LEGACY_SSH_KEY_COMPAT;
    process.env.GITEA_LEGACY_SSH_KEY_COMPAT = "false";
    try {
      const app = buildApp({ gatewayId: "shared-blue", podName: "pod-a" });
      const ensureRes = await request(app).post("/internal/gitea/ensure-user").send({ slug: "acme", pubKey: "ssh-ed25519 AAAA test" });
      const releaseRes = await request(app).post("/internal/gitea/release-user-key").send({ slug: "acme", pubKey: "ssh-ed25519 AAAA test" });
      const pubkeyRes = await request(app).get("/internal/gitea/user-pubkey").query({ slug: "acme" });
      const pubkeysRes = await request(app).get("/internal/gitea/user-pubkeys").query({ slug: "acme" });
      expect([ensureRes.status, releaseRes.status, pubkeyRes.status, pubkeysRes.status]).toEqual([404, 404, 404, 404]);
      await request(app).post("/internal/gitea/http-token").send({ slug: "acme" }).expect(200);
    } finally {
      if (previous === undefined) delete process.env.GITEA_LEGACY_SSH_KEY_COMPAT;
      else process.env.GITEA_LEGACY_SSH_KEY_COMPAT = previous;
    }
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
