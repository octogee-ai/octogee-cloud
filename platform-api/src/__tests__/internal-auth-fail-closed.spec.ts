import type { Request } from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { NO_PRODUCT_TENANT_ROUTES } from "../middleware/tenant-enforcement.js";

vi.mock("@octogee/core/identity/platform-state-store", async (importOriginal) => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return {
    ...(await importOriginal<typeof import("@octogee/core/identity/platform-state-store")>()),
    platformStateStore: createDocumentFixtureStore({
      "gateways/b-alice": {
        gatewayId: "b-alice",
        createdAt: 1,
        createdBy: "test",
        updatedAt: 1,
        updatedBy: "test",
        latestRelease: 1,
        desiredRelease: 1,
        liveRelease: 1,
        liveRevisionId: "b-alice-r1",
        trafficRevisionId: "b-alice-r1",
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
        ownerUid: "alice",
        builderSlug: "alice",
        modelBrokerLimits: null,
        preemption: null,
      },
    }),
  };
});

const {
  createPlatformApp,
  createTenantBindingScope,
  GATEWAY_CREDENTIAL_ROUTES,
  SIDECAR_BROKER_ROUTES,
} = await import("../app.js");

function serviceAccountJwt(subject: string): string {
  const segment = (value: unknown) => Buffer.from(JSON.stringify(value)).toString("base64url");
  return `${segment({ alg: "RS256", kid: "fixture" })}.${segment({ sub: subject, aud: ["octogee-api"], pad: "x".repeat(64) })}.${"s".repeat(86)}`;
}

const GLM_CONTROLLER_TOKEN = serviceAccountJwt("system:serviceaccount:octogee:octogee-glm-controller");
const GATEWAY_TOKEN = serviceAccountJwt("system:serviceaccount:octogee:octogee-gw-b-alice");

function fakeReq(path: string, opts: { token?: string; boundTenant?: Express.Request["boundTenant"] } = {}): Request {
  return {
    path,
    boundTenant: opts.boundTenant,
    get: (name: string) => (name.toLowerCase() === "x-k8s-sa-token" ? opts.token : undefined),
  } as unknown as Request;
}

describe("createTenantBindingScope fail-closed /internal/* enforcement", () => {
  const scope = createTenantBindingScope(NO_PRODUCT_TENANT_ROUTES);

  it.each([
    "/internal/fleet/assigned-users",
    "/internal/gitea/user-pubkeys",
    "/internal/byok/api-key",
    "/internal/connectors/access-token",
    "/internal/openclaw/activity/agent-identity",
    "/internal/chat-artifacts",
    "/internal/unknown-route",
  ])("enforces tenant binding on %s even when x-k8s-sa-token is omitted", (path) => {
    expect(scope.shouldAttempt(path)).toBe(true);
    expect(scope.shouldEnforce(fakeReq(path))).toBe(true);
  });

  it("exempts only the explicit self-authenticated /internal allowlist when no KSA token is presented", () => {
    for (const path of [
      "/internal/mattermost/commands/control-ui",
      "/internal/model-keys/issue",
      "/internal/model-keys/revoke",
    ]) {
      expect(scope.shouldEnforce(fakeReq(path))).toBe(false);
      expect(scope.shouldEnforce(fakeReq(path, { token: "a.b.c" }))).toBe(true);
      expect(scope.shouldEnforce(fakeReq(path, { boundTenant: { kind: "gateway", gatewayId: "b-alice" } }))).toBe(true);
    }
  });

  it("enforces tenant binding on /api/* tenant-bound routes only when a KSA token or binding is present", () => {
    const path = "/api/model-credentials/subscription/auth-state";
    expect(scope.shouldAttempt(path)).toBe(true);
    expect(scope.shouldEnforce(fakeReq(path))).toBe(false);
    expect(scope.shouldEnforce(fakeReq(path, { token: "a.b.c" }))).toBe(true);
  });
});

describe("sidecar token route separation", () => {
  const sidecarOnlyRoutes = [
    "/internal/connectors/access-token",
    "/internal/fleet/computer-home/checkpoint-url",
    "/internal/fleet/computer-home/commit",
    "/internal/fleet/computer-home/download-url",
    "/internal/fleet/computer-home/prune",
  ];

  it("places connector access-token and computer-home routes in SIDECAR_BROKER_ROUTES instead of GATEWAY_CREDENTIAL_ROUTES", () => {
    for (const route of sidecarOnlyRoutes) {
      expect(SIDECAR_BROKER_ROUTES.has(route)).toBe(true);
      expect(GATEWAY_CREDENTIAL_ROUTES.has(route)).toBe(false);
    }
  });
});

describe("createPlatformApp /internal/* fail-closed wiring", () => {
  it("fails closed with 403 on /internal/* routes when x-k8s-sa-token is omitted", async () => {
    const app = createPlatformApp({
      tenantBindingReviewer: async () => ({ authenticated: false }),
      tenantBindingSelfCheck: { inCluster: false },
    });

    const fleet = await request(app).post("/internal/fleet/assigned-users").send({ gatewayId: "b-alice" });
    const gitea = await request(app).get("/internal/gitea/user-pubkeys?slug=alice");
    const byok = await request(app).post("/internal/byok/api-key").send({ gatewayId: "b-alice" });

    expect(fleet.status).toBe(403);
    expect(fleet.body.code).toBe("tenant-enforcement");
    expect(gitea.status).toBe(403);
    expect(byok.status).toBe(403);
  });

  it("admits /internal/model-keys/issue via dedicated bearer or glm-controller KSA, and blocks gateway KSA", async () => {
    const issueToken = vi.fn();
    const revokeGatewayToken = vi.fn();
    const app = createPlatformApp({
      tenantBindingReviewer: async (token) => {
        if (token === GLM_CONTROLLER_TOKEN) {
          return {
            authenticated: true,
            namespace: "octogee",
            saName: "octogee-glm-controller",
            audiences: ["octogee-api"],
          };
        }
        if (token === GATEWAY_TOKEN) {
          return {
            authenticated: true,
            namespace: "octogee",
            saName: "octogee-gw-b-alice",
            audiences: ["octogee-api"],
            podName: "octogee-gw-b-alice-0",
            podUid: "pod-uid-1",
          };
        }
        return { authenticated: false };
      },
      tenantBindingSelfCheck: { inCluster: false },
      modelKeyIssuerBearerToken: "dedicated-bearer",
      modelKeyTokenStore: { issueToken, revokeGatewayToken } as never,
    });

    const body = {
      gatewayId: "b-alice",
      secretName: "gateway-model-key-b-alice",
      provider: "unsupported-provider",
    };

    const byBearer = await request(app)
      .post("/internal/model-keys/issue")
      .set("Authorization", "Bearer dedicated-bearer")
      .send(body);
    const byKsa = await request(app)
      .post("/internal/model-keys/issue")
      .set("x-k8s-sa-token", GLM_CONTROLLER_TOKEN)
      .send(body);
    const byGateway = await request(app)
      .post("/internal/model-keys/issue")
      .set("x-k8s-sa-token", GATEWAY_TOKEN)
      .set("Authorization", "Bearer dedicated-bearer")
      .send(body);
    const unauthenticated = await request(app)
      .post("/internal/model-keys/issue")
      .send(body);

    expect(byBearer.status).toBe(400);
    expect(byBearer.body).toEqual({ error: "unsupported provider" });
    expect(byKsa.status).toBe(400);
    expect(byKsa.body).toEqual({ error: "unsupported provider" });
    expect(byGateway.status).toBe(403);
    expect(byGateway.body.error).toContain("route is platform-only");
    expect(unauthenticated.status).toBe(401);
    expect(issueToken).not.toHaveBeenCalled();
  });
});
