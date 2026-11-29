import { generateKeyPairSync, sign } from "node:crypto";
import type { Request, Response as ExpressResponse } from "express";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import {
  installUserIdentityProvider,
  requireAuthenticatedUid,
  requireRecentAuthentication,
} from "@octogee/core/http/auth";
import { createJwksOidcIdentityProvider, JwksUnavailableError } from "@octogee/core/identity-provider";
import {
  agentChannelPurpose,
  defaultAgentChannelPurpose,
  installAgentChannelPurpose,
} from "@octogee/core/mattermost/agent-channel-purpose";
import { isUserCredentialRejected } from "@octogee/core/user-identity-provider";
import {
  configureAgentChannelPurposeFromEnv,
  createOidcUserIdentityProvider,
  looksLikeJwt,
  userIdentityProviderFromEnv,
} from "../lib/oidc-user-identity-provider.js";

function makeSignedRs256Jwt(payload: Record<string, unknown>, kid = "key-1") {
  const { publicKey, privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
  const jwk = { ...publicKey.export({ format: "jwk" }), kid, use: "sig", alg: "RS256" };
  const headerB64 = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT", kid })).toString("base64url");
  const payloadB64 = Buffer.from(JSON.stringify(payload)).toString("base64url");
  const signingInput = `${headerB64}.${payloadB64}`;
  const sigB64 = sign("sha256", Buffer.from(signingInput, "utf8"), privateKey).toString("base64url");
  return { token: `${signingInput}.${sigB64}`, jwk };
}

describe("OIDC user identity provider and stock boot config", () => {
  afterEach(() => {
    installAgentChannelPurpose(defaultAgentChannelPurpose);
  });

  it("detects JWT format accurately", () => {
    expect(looksLikeJwt("aaa.bbb.ccc")).toBe(true);
    expect(looksLikeJwt("plain-mattermost-session-token")).toBe(false);
    expect(looksLikeJwt("only.two")).toBe(false);
    expect(looksLikeJwt("has space.bbb.ccc")).toBe(false);
  });

  it("verifies valid OIDC JWTs, extracts auth_time, and falls back to Mattermost for opaque tokens", async () => {
    const nowSec = Math.floor(Date.now() / 1000);
    const { token, jwk } = makeSignedRs256Jwt({
      iss: "https://issuer.example.test/proj-1",
      aud: "proj-1",
      sub: "uid-oidc-1",
      auth_time: nowSec - 15,
      exp: nowSec + 300,
    });
    const jwksFetch = vi.fn<typeof fetch>().mockResolvedValue(
      new Response(JSON.stringify({ keys: [jwk] }), { status: 200 }),
    );
    const oidcProvider = createJwksOidcIdentityProvider({
      issuer: "https://issuer.example.test/proj-1",
      audience: "proj-1",
      jwksUri: "https://issuer.example.test/jwks.json",
      fetchImpl: jwksFetch,
    });
    const fallbackVerifyBearer = vi.fn(async (raw: string) => ({ uid: `mm:${raw}`, authTime: null }));
    const store = createDocumentFixtureStore({
      "users/uid-oidc-1": {
        username: "ada",
        workspaceId: "ada",
        provisioning: { openclaw: { slug: "ada", gatewayId: "shared-0" } },
      },
    });
    const provider = createOidcUserIdentityProvider({
      oidcProvider,
      fallbackVerifyBearer,
      store,
    });

    await expect(provider.verifyBearer(token)).resolves.toEqual({
      uid: "uid-oidc-1",
      authTime: nowSec - 15,
    });
    expect(fallbackVerifyBearer).not.toHaveBeenCalled();

    await expect(provider.verifyBearer("opaque-mm-session-token")).resolves.toEqual({
      uid: "mm:opaque-mm-session-token",
      authTime: null,
    });
    expect(fallbackVerifyBearer).toHaveBeenCalledWith("opaque-mm-session-token");

    const loaded = await provider.loadUser("uid-oidc-1");
    expect(loaded).toMatchObject({ workspaceId: "ada" });
  });

  it("wraps invalid JWT failures (including messages mentioning network or TypeError) as UserCredentialRejected and propagates JwksUnavailableError", async () => {
    const store = createDocumentFixtureStore({});
    const fallbackVerifyBearer = vi.fn(async () => ({ uid: "mm-user", authTime: null }));

    const rejectingProvider = createOidcUserIdentityProvider({
      oidcProvider: {
        issuers: ["https://issuer.example.test"],
        verifyBearer: async () => {
          throw new Error("the OIDC token failed network-scope claim check");
        },
      },
      fallbackVerifyBearer,
      store,
    });

    await expect(rejectingProvider.verifyBearer("aaa.bbb.ccc")).rejects.toSatisfy(
      (err: unknown) => isUserCredentialRejected(err),
    );

    const typeErrorProvider = createOidcUserIdentityProvider({
      oidcProvider: {
        issuers: ["https://issuer.example.test"],
        verifyBearer: async () => {
          throw new TypeError("malformed jwt claim type");
        },
      },
      fallbackVerifyBearer,
      store,
    });

    await expect(typeErrorProvider.verifyBearer("aaa.bbb.ccc")).rejects.toSatisfy(
      (err: unknown) => isUserCredentialRejected(err),
    );

    const unavailableProvider = createOidcUserIdentityProvider({
      oidcProvider: createJwksOidcIdentityProvider({
        issuer: "https://issuer.example.test",
        audience: "proj-1",
        jwksUri: "https://issuer.example.test/jwks.json",
        fetchImpl: vi.fn<typeof fetch>().mockResolvedValue(new Response("down", { status: 503 })),
      }),
      fallbackVerifyBearer,
      store,
    });

    const header = Buffer.from(JSON.stringify({ alg: "RS256", kid: "k1" })).toString("base64url");
    const payload = Buffer.from(JSON.stringify({ sub: "u1" })).toString("base64url");
    await expect(unavailableProvider.verifyBearer(`${header}.${payload}.sig`)).rejects.toSatisfy(
      (err: unknown) => err instanceof JwksUnavailableError && !isUserCredentialRejected(err),
    );

    const invokeMiddleware = async (
      mw: (req: Request, res: ExpressResponse, next: () => void) => void,
      req: Partial<Request>,
    ): Promise<{ status: number | null; body: unknown; nextCalled: boolean }> =>
      new Promise((resolve) => {
        let statusCode: number | null = null;
        const res = {
          status(code: number) {
            statusCode = code;
            return res;
          },
          json(body: unknown) {
            resolve({ status: statusCode, body, nextCalled: false });
            return res;
          },
        } as unknown as ExpressResponse;
        mw(req as Request, res, () => resolve({ status: statusCode, body: null, nextCalled: true }));
      });

    installUserIdentityProvider(unavailableProvider);
    const unavailableResult = await invokeMiddleware(requireAuthenticatedUid, {
      headers: { authorization: `Bearer ${header}.${payload}.sig` },
    });
    expect(unavailableResult.status).toBe(503);
    expect(unavailableResult.nextCalled).toBe(false);

    const nowSec = Math.floor(Date.now() / 1000);
    const { token: noAuthTimeToken, jwk: noAuthTimeJwk } = makeSignedRs256Jwt({
      iss: "https://issuer.example.test/proj-1",
      aud: "proj-1",
      sub: "uid-no-authtime",
      exp: nowSec + 300,
    });
    const noAuthTimeProvider = createOidcUserIdentityProvider({
      oidcProvider: createJwksOidcIdentityProvider({
        issuer: "https://issuer.example.test/proj-1",
        audience: "proj-1",
        jwksUri: "https://issuer.example.test/jwks.json",
        fetchImpl: vi.fn<typeof fetch>().mockResolvedValue(
          new Response(JSON.stringify({ keys: [noAuthTimeJwk] }), { status: 200 }),
        ),
      }),
      fallbackVerifyBearer,
      store,
    });
    await expect(noAuthTimeProvider.verifyBearer(noAuthTimeToken)).resolves.toEqual({
      uid: "uid-no-authtime",
      authTime: null,
    });
    installUserIdentityProvider(noAuthTimeProvider);
    const reqForRecent: Partial<Request> = {
      headers: { authorization: `Bearer ${noAuthTimeToken}` },
    };
    const authResult = await invokeMiddleware(requireAuthenticatedUid, reqForRecent);
    expect(authResult.nextCalled).toBe(true);
    const recentResult = await invokeMiddleware(requireRecentAuthentication, reqForRecent);
    expect(recentResult.status).toBe(403);
    expect(recentResult.nextCalled).toBe(false);
  });

  it("validates partial USER_OIDC_* env vars and installs fallback when unset", () => {
    const store = createDocumentFixtureStore({});
    expect(() =>
      userIdentityProviderFromEnv({ USER_OIDC_ISSUER: "https://issuer.example.test" }, store),
    ).toThrow(/USER_OIDC_ISSUER, USER_OIDC_AUDIENCE, and USER_OIDC_JWKS_URI/);

    const fallbackOnly = userIdentityProviderFromEnv({ MM_INTERNAL_URL: "http://mm.test" }, store);
    expect(fallbackOnly).toBeDefined();

    const withOidc = userIdentityProviderFromEnv(
      {
        MM_INTERNAL_URL: "http://mm.test",
        USER_OIDC_ISSUER: "https://issuer.example.test",
        USER_OIDC_AUDIENCE: "proj-1",
        USER_OIDC_JWKS_URI: "https://issuer.example.test/jwks.json",
      },
      store,
    );
    expect(withOidc).toBeDefined();
  });

  it("configures agent channel purpose template from AGENT_CHANNEL_PURPOSE_TEMPLATE", () => {
    expect(configureAgentChannelPurposeFromEnv({})).toBe(false);
    expect(
      configureAgentChannelPurposeFromEnv({
        AGENT_CHANNEL_PURPOSE_TEMPLATE: "Direct conversation with ${ownerLabel}'s assistant",
      }),
    ).toBe(true);
    expect(agentChannelPurpose("Ada")).toBe("Direct conversation with Ada's assistant");
  });
});
