import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { ModelBrokerTokenStore } from "@octogee/core/model-broker/tokens";
import { noUserAccounts } from "@octogee/core/user-account";
import { createModelKeyIssuerRoutes } from "./model-key-issuer.js";

function fixtureDeps(overrides: Partial<Parameters<typeof createModelKeyIssuerRoutes>[0]> = {}) {
  const issueToken = vi.fn(async () => ({
    token: "mbt_test_token",
    record: { expiresAt: 9_999_999 },
  }));
  const revokeGatewayToken = vi.fn(async () => ({ revoked: 1 }));
  const tokens = {
    issueToken,
    revokeGatewayToken,
  } as unknown as ModelBrokerTokenStore;
  const state = createDocumentFixtureStore({});
  const accounts = noUserAccounts;
  return {
    deps: {
      tokens,
      state,
      accounts,
      bearerToken: "issuer-secret-token",
      ...overrides,
    },
    issueToken,
    revokeGatewayToken,
  };
}

function appWith(
  boundTenant: Express.Request["boundTenant"],
  overrides: Partial<Parameters<typeof createModelKeyIssuerRoutes>[0]> = {},
) {
  const { deps, issueToken, revokeGatewayToken } = fixtureDeps(overrides);
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    if (boundTenant) req.boundTenant = boundTenant;
    next();
  });
  app.use("/internal/model-keys", createModelKeyIssuerRoutes(deps));
  return { app, issueToken, revokeGatewayToken };
}

const AUTHORIZED_PROBE_BODY = {
  gatewayId: "b-alice-1",
  secretName: "gateway-model-key-b-alice-1",
  provider: "unsupported-provider",
};

describe("createModelKeyIssuerRoutes", () => {
  it("passes the glm-controller KSA actor through authorization without a bearer token on issue and revoke", async () => {
    const { app, issueToken, revokeGatewayToken } = appWith(
      { kind: "platform", actor: "glm-controller" },
      { bearerToken: "" },
    );

    const issue = await request(app).post("/internal/model-keys/issue").send(AUTHORIZED_PROBE_BODY);
    const revoke = await request(app).post("/internal/model-keys/revoke").send(AUTHORIZED_PROBE_BODY);

    expect(issue.status).toBe(400);
    expect(issue.body).toEqual({ error: "unsupported provider" });
    expect(revoke.status).toBe(400);
    expect(revoke.body).toEqual({ error: "unsupported provider" });
    expect(issueToken).not.toHaveBeenCalled();
    expect(revokeGatewayToken).not.toHaveBeenCalled();
  });

  it("still accepts the dedicated bearer token when no KSA binding is present", async () => {
    const { app } = appWith(undefined);

    const res = await request(app)
      .post("/internal/model-keys/issue")
      .set("Authorization", "Bearer issuer-secret-token")
      .send(AUTHORIZED_PROBE_BODY);

    expect(res.status).toBe(400);
  });

  it("rejects non-glm-controller actors and unauthenticated callers without a valid bearer token", async () => {
    const { app: otherPlatform } = appWith({ kind: "platform", actor: "cron" });
    const { app: gatewayApp } = appWith({ kind: "gateway", gatewayId: "b-alice-1" });
    const { app: disabledApp } = appWith(undefined, { bearerToken: "" });

    expect((await request(otherPlatform).post("/internal/model-keys/issue").send(AUTHORIZED_PROBE_BODY)).status).toBe(401);
    expect((await request(gatewayApp).post("/internal/model-keys/issue").send(AUTHORIZED_PROBE_BODY)).status).toBe(401);
    expect((await request(disabledApp).post("/internal/model-keys/issue").send(AUTHORIZED_PROBE_BODY)).status).toBe(503);
  });
});
