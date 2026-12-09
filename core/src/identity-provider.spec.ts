import { generateKeyPairSync, sign as cryptoSign, type KeyObject } from "node:crypto";
import { describe, expect, it, vi } from "vitest";
import {
  combineIdentityProviders,
  createGoogleIdentityProvider,
  createJwksOidcIdentityProvider,
  createOperatorKeyIdentityProvider,
  googleIdentityFromEnvironment,
  oidcIdentityFromEnvironment,
  operatorKeyIdentityFromEnvironment,
  type IdentityProvider,
} from "./identity-provider.js";
import { signOperatorToken } from "./operator-token.js";

function bearerFrom(claims: unknown): string {
  return `header.${Buffer.from(JSON.stringify(claims)).toString("base64url")}.signature`;
}

function provider(issuer: string, ownerId: string): IdentityProvider {
  return { issuers: [issuer], verifyBearer: vi.fn(async () => ({ ownerId, email: null, operator: false })) };
}

describe("combining identity providers", () => {
  it("hands a bearer to the provider that trusts its issuer", async () => {
    const google = provider("https://accounts.google.com", "from-google");
    const firebase = provider("https://securetoken.google.com/demo", "from-firebase");
    const identity = await combineIdentityProviders([google, firebase]).verifyBearer(bearerFrom({ iss: "https://securetoken.google.com/demo" }));
    expect(identity.ownerId).toBe("from-firebase");
    expect(google.verifyBearer).not.toHaveBeenCalled();
  });

  it.each([
    ["an issuer no provider trusts", bearerFrom({ iss: "https://evil.example" }), "not trusted"],
    ["a bearer naming no issuer", bearerFrom({ sub: "ada" }), "names no issuer"],
    ["a bearer that is not a JWT", "opaque", "not a JWT"],
  ])("refuses %s", async (_name, bearer, message) => {
    const only = provider("https://accounts.google.com", "ada");
    await expect(combineIdentityProviders([only]).verifyBearer(bearer)).rejects.toThrow(message);
    expect(only.verifyBearer).not.toHaveBeenCalled();
  });

  it("refuses to run with no provider at all", () => {
    expect(() => combineIdentityProviders([])).toThrow("no identity provider");
  });
});

describe("Google sign-in", () => {
  function google(claims: Record<string, unknown> | undefined) {
    const verify = vi.fn(async () => claims);
    return { verify, identity: createGoogleIdentityProvider({ audience: "client-id", operatorEmails: ["Ada@Example.com"], verify }) };
  }

  it("grants the operator role to a listed verified email, whatever its case", async () => {
    const { identity, verify } = google({ email: "ADA@example.com", email_verified: true });
    await expect(identity.verifyBearer("token")).resolves.toEqual({ ownerId: "ada@example.com", email: "ada@example.com", operator: true, operatorOnly: true });
    expect(verify).toHaveBeenCalledWith("token", "client-id");
  });

  it("does not grant the operator role to an email that is not listed", async () => {
    const { identity } = google({ email: "grace@example.com", email_verified: true });
    await expect(identity.verifyBearer("token")).resolves.toEqual({ ownerId: "grace@example.com", email: "grace@example.com", operator: false, operatorOnly: true });
  });

  it.each([
    ["unverified", { email: "ada@example.com", email_verified: false }],
    ["missing", { sub: "123" }],
    ["absent from an empty payload", undefined],
  ])("refuses a token whose email is %s", async (_name, claims) => {
    await expect(google(claims).identity.verifyBearer("token")).rejects.toThrow("no verified email");
  });

  it("lets a rejected signature surface", async () => {
    const verify = vi.fn(async () => { throw new Error("Wrong recipient"); });
    const identity = createGoogleIdentityProvider({ audience: "client-id", operatorEmails: ["ada@example.com"], verify });
    await expect(identity.verifyBearer("token")).rejects.toThrow("Wrong recipient");
  });
});

describe("Google sign-in settings", () => {
  it("is absent when neither setting is present", () => {
    expect(googleIdentityFromEnvironment({})).toBeNull();
  });

  it("reads the client and a comma-separated operator list", () => {
    expect(googleIdentityFromEnvironment({ FLEET_GOOGLE_CLIENT_ID: "client", FLEET_OPERATOR_EMAILS: "ada@example.com, grace@example.com" })?.issuers)
      .toContain("https://accounts.google.com");
  });

  it.each([
    [{ FLEET_GOOGLE_CLIENT_ID: "client" }, "without FLEET_OPERATOR_EMAILS"],
    [{ FLEET_OPERATOR_EMAILS: "ada@example.com" }, "without FLEET_GOOGLE_CLIENT_ID"],
  ])("refuses half a configuration %j", (env, message) => {
    expect(() => googleIdentityFromEnvironment(env)).toThrow(message);
  });
});

describe("operator key sign-in", () => {
  const pem = (key: { export(options: { type: "spki" | "pkcs8"; format: "pem" }): string | Buffer }, type: "spki" | "pkcs8") =>
    key.export({ type, format: "pem" }).toString();
  function keys() {
    const { publicKey, privateKey } = generateKeyPairSync("ed25519");
    return { publicKey: pem(publicKey, "spki"), privateKey: pem(privateKey, "pkcs8") };
  }
  const now = 1_800_000_000_000;
  const operator = keys();
  const identity = createOperatorKeyIdentityProvider({ publicKey: operator.publicKey, audience: "test", now: () => now });
  const sign = (overrides: Partial<Parameters<typeof signOperatorToken>[0]> = {}) =>
    signOperatorToken({ privateKey: operator.privateKey, subject: "ada", audience: "test", now: () => now, ...overrides });

  function tamper(token: string, claims: Record<string, unknown>): string {
    const [header, payload, signature] = token.split(".");
    const original = JSON.parse(Buffer.from(payload!, "base64url").toString("utf8")) as Record<string, unknown>;
    return `${header}.${Buffer.from(JSON.stringify({ ...original, ...claims })).toString("base64url")}.${signature}`;
  }

  it("grants the operator role to a token signed by the operator key", async () => {
    await expect(identity.verifyBearer(sign())).resolves.toEqual({ ownerId: "operator:ada", email: null, operator: true, operatorOnly: true });
  });

  it("is reached through the combined providers by its issuer", async () => {
    await expect(combineIdentityProviders([provider("https://accounts.google.com", "x"), identity]).verifyBearer(sign()))
      .resolves.toMatchObject({ operator: true });
  });

  it.each([
    ["signed by another key", () => sign({ privateKey: keys().privateKey }), "signature"],
    ["with altered claims", () => tamper(sign(), { sub: "eve" }), "signature"],
    ["that has expired", () => sign({ now: () => now - 3_600_000 }), "expired"],
    ["that lives longer than an hour", () => sign({ lifetimeSeconds: 7200 }), "longer than an hour"],
    ["issued more than a minute from now", () => sign({ now: () => now + 61_000 }), "issued in the future"],
    ["issued a year from now", () => sign({ now: () => now + 365 * 86_400_000 }), "issued in the future"],
    ["that is not a JWT", () => "opaque", "not a JWT"],
  ])("refuses a token %s", async (_name, token, message) => {
    await expect(identity.verifyBearer(token())).rejects.toThrow(message);
  });

  it("accepts a token issued within a minute of clock skew ahead", async () => {
    await expect(identity.verifyBearer(sign({ now: () => now + 60_000 }))).resolves.toMatchObject({ operator: true });
  });

  it("refuses to sign a token that names no operator", () => {
    expect(() => sign({ subject: "" })).toThrow("names no operator");
  });

  it("refuses a public key that is not Ed25519", () => {
    const { publicKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
    expect(() => createOperatorKeyIdentityProvider({ publicKey: pem(publicKey, "spki") })).toThrow("Ed25519");
  });

  it("is configured by FLEET_OPERATOR_PUBLIC_KEY and absent without it", () => {
    expect(operatorKeyIdentityFromEnvironment({})).toBeNull();
    expect(operatorKeyIdentityFromEnvironment({ FLEET_OPERATOR_PUBLIC_KEY: operator.publicKey })?.issuers).toEqual(["octogee-operator-key"]);
  });
});

describe("JWKS OIDC sign-in", () => {
  const ISSUER = "https://oidc.example/tenant";
  const AUDIENCE = "fleet-client";
  const JWKS_URI = "https://oidc.example/tenant/.well-known/jwks.json";
  const BASE_NOW = 1_800_000_000_000;
  const BASE_NOW_SEC = Math.floor(BASE_NOW / 1000);

  function rsaKey(kid: string) {
    const { publicKey, privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
    const jwk = { ...publicKey.export({ format: "jwk" }), kid, use: "sig", alg: "RS256" };
    return { kid, jwk, privateKey };
  }

  function ecKey(kid: string) {
    const { publicKey, privateKey } = generateKeyPairSync("ec", { namedCurve: "prime256v1" });
    const jwk = { ...publicKey.export({ format: "jwk" }), kid, use: "sig", alg: "ES256" };
    return { kid, jwk, privateKey };
  }

  function signJwt(
    alg: "RS256" | "ES256",
    privateKey: KeyObject,
    claims: Record<string, unknown>,
    headerOverrides: Record<string, unknown> = {},
  ): string {
    const header = Buffer.from(JSON.stringify({ typ: "JWT", alg, ...headerOverrides })).toString("base64url");
    const payload = Buffer.from(JSON.stringify(claims)).toString("base64url");
    const signingInput = Buffer.from(`${header}.${payload}`, "utf8");
    const sig = alg === "RS256"
      ? cryptoSign("sha256", signingInput, privateKey)
      : cryptoSign("sha256", signingInput, { key: privateKey, dsaEncoding: "ieee-p1363" });
    return `${header}.${payload}.${sig.toString("base64url")}`;
  }

  function validClaims(overrides: Record<string, unknown> = {}): Record<string, unknown> {
    return {
      iss: ISSUER,
      aud: AUDIENCE,
      sub: "uid-ada",
      email: "Ada@Example.com",
      email_verified: true,
      iat: BASE_NOW_SEC - 60,
      exp: BASE_NOW_SEC + 3600,
      ...overrides,
    };
  }

  function jwksFetch(jwksList: Array<{ keys: unknown[]; cacheControl?: string }>) {
    let call = 0;
    return vi.fn(async () => {
      const entry = jwksList[Math.min(call, jwksList.length - 1)]!;
      call += 1;
      const headers = new Headers({ "content-type": "application/json" });
      if (entry.cacheControl !== undefined) headers.set("cache-control", entry.cacheControl);
      return new Response(JSON.stringify({ keys: entry.keys }), { status: 200, headers });
    });
  }

  it("verifies a valid RS256 token and normalizes a verified email", async () => {
    const k1 = rsaKey("rsa-1");
    const fetchImpl = jwksFetch([{ keys: [k1.jwk], cacheControl: "public, max-age=600" }]);
    const oidc = createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: JWKS_URI,
      fetchImpl,
      now: () => BASE_NOW,
    });

    const token = signJwt("RS256", k1.privateKey, validClaims(), { kid: k1.kid });
    await expect(oidc.verifyBearer(token)).resolves.toEqual({
      ownerId: "uid-ada",
      email: "ada@example.com",
      operator: false,
    });
    expect(fetchImpl).toHaveBeenCalledTimes(1);
    expect(fetchImpl).toHaveBeenCalledWith(JWKS_URI);

    await expect(combineIdentityProviders([oidc]).verifyBearer(token)).resolves.toMatchObject({
      ownerId: "uid-ada",
      email: "ada@example.com",
    });
    expect(fetchImpl).toHaveBeenCalledTimes(1);
  });

  it("verifies a valid ES256 token with array audience and omits unverified email", async () => {
    const k1 = ecKey("ec-1");
    const fetchImpl = jwksFetch([{ keys: [k1.jwk] }]);
    const oidc = createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: JWKS_URI,
      fetchImpl,
      now: () => BASE_NOW,
    });

    const unverifiedToken = signJwt(
      "ES256",
      k1.privateKey,
      validClaims({ aud: ["other", AUDIENCE], email: "ada@example.com", email_verified: false }),
      { kid: k1.kid },
    );
    await expect(oidc.verifyBearer(unverifiedToken)).resolves.toEqual({
      ownerId: "uid-ada",
      email: null,
      operator: false,
    });

    const noEmailToken = signJwt(
      "ES256",
      k1.privateKey,
      { iss: ISSUER, aud: AUDIENCE, sub: "uid-no-email", exp: BASE_NOW_SEC + 300 },
      { kid: k1.kid },
    );
    await expect(oidc.verifyBearer(noEmailToken)).resolves.toEqual({
      ownerId: "uid-no-email",
      email: null,
      operator: false,
    });
  });

  it("refuses wrong issuer, wrong audience, expired, future nbf, missing sub, bad signature, and unsupported alg", async () => {
    const k1 = rsaKey("rsa-1");
    const other = rsaKey("rsa-1");
    const fetchImpl = jwksFetch([{ keys: [k1.jwk], cacheControl: "max-age=600" }]);
    const oidc = createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: JWKS_URI,
      fetchImpl,
      now: () => BASE_NOW,
    });

    await expect(oidc.verifyBearer(signJwt("RS256", k1.privateKey, validClaims({ iss: "https://other.example" }), { kid: k1.kid })))
      .rejects.toThrow("wrong issuer");
    await expect(oidc.verifyBearer(signJwt("RS256", k1.privateKey, validClaims({ aud: "other-aud" }), { kid: k1.kid })))
      .rejects.toThrow("wrong audience");
    await expect(oidc.verifyBearer(signJwt("RS256", k1.privateKey, validClaims({ exp: BASE_NOW_SEC - 1 }), { kid: k1.kid })))
      .rejects.toThrow("expired");
    await expect(oidc.verifyBearer(signJwt("RS256", k1.privateKey, validClaims({ nbf: BASE_NOW_SEC + 10 }), { kid: k1.kid })))
      .rejects.toThrow("not yet valid");
    await expect(oidc.verifyBearer(signJwt("RS256", k1.privateKey, validClaims({ sub: "   " }), { kid: k1.kid })))
      .rejects.toThrow("no subject");
    await expect(oidc.verifyBearer(signJwt("RS256", other.privateKey, validClaims(), { kid: k1.kid })))
      .rejects.toThrow("signature is invalid");

    const noneHeader = Buffer.from(JSON.stringify({ alg: "none", typ: "JWT" })).toString("base64url");
    const payload = Buffer.from(JSON.stringify(validClaims())).toString("base64url");
    await expect(oidc.verifyBearer(`${noneHeader}.${payload}.sig`)).rejects.toThrow("unsupported OIDC signing algorithm");
  });

  it("refreshes JWKS on key rotation (kid miss) after cooldown and when Cache-Control max-age expires", async () => {
    const k1 = rsaKey("key-v1");
    const k2 = ecKey("key-v2");
    let currentNow = BASE_NOW;
    const fetchImpl = jwksFetch([
      { keys: [k1.jwk], cacheControl: "public, max-age=60" },
      { keys: [k1.jwk, k2.jwk], cacheControl: "public, max-age=60" },
      { keys: [k2.jwk], cacheControl: "public, max-age=60" },
    ]);
    const oidc = createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: JWKS_URI,
      fetchImpl,
      now: () => currentNow,
    });

    const t1 = signJwt("RS256", k1.privateKey, validClaims(), { kid: k1.kid });
    await expect(oidc.verifyBearer(t1)).resolves.toMatchObject({ ownerId: "uid-ada" });
    expect(fetchImpl).toHaveBeenCalledTimes(1);

    currentNow += 30_000;
    const t2 = signJwt("ES256", k2.privateKey, validClaims({ sub: "uid-rotated" }), { kid: k2.kid });
    await expect(oidc.verifyBearer(t2)).resolves.toMatchObject({ ownerId: "uid-rotated" });
    expect(fetchImpl).toHaveBeenCalledTimes(2);

    currentNow += 61_000;
    await expect(oidc.verifyBearer(t2)).resolves.toMatchObject({ ownerId: "uid-rotated" });
    expect(fetchImpl).toHaveBeenCalledTimes(3);

    await expect(oidc.verifyBearer(t1)).rejects.toThrow("no matching signing key");
  });

  it("rate-limits forced JWKS refreshes on unknown kid within the cooldown window and refetches once cooldown elapses", async () => {
    const k1 = rsaKey("key-v1");
    const k2 = ecKey("key-v2");
    let currentNow = BASE_NOW;
    const fetchImpl = jwksFetch([
      { keys: [k1.jwk], cacheControl: "public, max-age=600" },
      { keys: [k1.jwk, k2.jwk], cacheControl: "public, max-age=600" },
    ]);
    const oidc = createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: JWKS_URI,
      fetchImpl,
      now: () => currentNow,
      forcedRefreshCooldownMs: 30_000,
    });

    const t1 = signJwt("RS256", k1.privateKey, validClaims(), { kid: k1.kid });
    await expect(oidc.verifyBearer(t1)).resolves.toMatchObject({ ownerId: "uid-ada" });
    expect(fetchImpl).toHaveBeenCalledTimes(1);

    const unknown1 = signJwt("ES256", k2.privateKey, validClaims({ sub: "uid-a" }), { kid: "unknown-1" });
    const unknown2 = signJwt("ES256", k2.privateKey, validClaims({ sub: "uid-b" }), { kid: "unknown-2" });
    const rotated = signJwt("ES256", k2.privateKey, validClaims({ sub: "uid-rotated" }), { kid: k2.kid });

    await expect(oidc.verifyBearer(unknown1)).rejects.toThrow("no matching signing key");
    currentNow += 10_000;
    await expect(oidc.verifyBearer(unknown2)).rejects.toThrow("no matching signing key");
    currentNow += 19_999;
    await expect(oidc.verifyBearer(rotated)).rejects.toThrow("no matching signing key");
    expect(fetchImpl).toHaveBeenCalledTimes(1);

    currentNow += 1;
    await expect(oidc.verifyBearer(rotated)).resolves.toMatchObject({ ownerId: "uid-rotated" });
    expect(fetchImpl).toHaveBeenCalledTimes(2);
  });

  it("rejects plain http JWKS URIs for non-loopback hosts and accepts https and loopback http", () => {
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "http://example.com/jwks",
    })).toThrow("must use https");
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "http://localhost.evil.example/jwks",
    })).toThrow("must use https");
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "https://oidc.example/jwks",
    })).not.toThrow();
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "http://127.0.0.1:8080/jwks",
    })).not.toThrow();
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "http://localhost:8080/jwks",
    })).not.toThrow();
    expect(() => createJwksOidcIdentityProvider({
      issuer: ISSUER,
      audience: AUDIENCE,
      jwksUri: "http://[::1]:8080/jwks",
    })).not.toThrow();
  });

  it("reads FLEET_OIDC_* settings and refuses partial configuration", () => {
    expect(oidcIdentityFromEnvironment({})).toBeNull();
    expect(oidcIdentityFromEnvironment({
      FLEET_OIDC_ISSUER: ISSUER,
      FLEET_OIDC_AUDIENCE: AUDIENCE,
      FLEET_OIDC_JWKS_URI: JWKS_URI,
    })?.issuers).toEqual([ISSUER]);
    expect(() => oidcIdentityFromEnvironment({ FLEET_OIDC_ISSUER: ISSUER })).toThrow("must all be set together");
    expect(() => oidcIdentityFromEnvironment({ FLEET_OIDC_ISSUER: ISSUER, FLEET_OIDC_AUDIENCE: AUDIENCE }))
      .toThrow("must all be set together");
  });
});
