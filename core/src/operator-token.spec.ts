import { createPrivateKey, generateKeyPairSync, sign } from "node:crypto";
import { afterEach, describe, expect, it } from "vitest";
import { createOperatorKeyIdentityProvider } from "./identity-provider.js";
import {
  operatorPublicKey,
  operatorTokenAudienceFromEnvironment,
  signOperatorToken,
  verifyOperatorToken,
} from "./operator-token.js";

function makeKeys() {
  const { publicKey, privateKey } = generateKeyPairSync("ed25519");
  return {
    publicKeyPem: publicKey.export({ type: "spki", format: "pem" }).toString(),
    privateKeyPem: privateKey.export({ type: "pkcs8", format: "pem" }).toString(),
    publicKeyObject: operatorPublicKey(publicKey.export({ type: "spki", format: "pem" }).toString()),
  };
}

function decodeClaims(token: string): Record<string, unknown> {
  const [, payload] = token.split(".");
  return JSON.parse(Buffer.from(payload!, "base64url").toString("utf8")) as Record<string, unknown>;
}

describe("operator token audience binding", () => {
  const now = 1_800_000_000_000;
  const keys = makeKeys();
  const savedAudience = process.env.FLEET_OPERATOR_TOKEN_AUDIENCE;

  afterEach(() => {
    if (savedAudience === undefined) {
      delete process.env.FLEET_OPERATOR_TOKEN_AUDIENCE;
    } else {
      process.env.FLEET_OPERATOR_TOKEN_AUDIENCE = savedAudience;
    }
  });

  it("embeds aud when audience is provided and omits it otherwise", () => {
    const bound = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "prod", now: () => now });
    expect(decodeClaims(bound).aud).toBe("prod");

    const unbound = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", now: () => now });
    expect(decodeClaims(unbound).aud).toBeUndefined();
  });

  it("refuses to sign a token with an empty or whitespace audience", () => {
    expect(() =>
      signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "   ", now: () => now }),
    ).toThrow("empty audience");
  });

  it("rejects a test token replayed against prod", () => {
    const testToken = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "test", now: () => now });
    expect(() => verifyOperatorToken(testToken, keys.publicKeyObject, now, { audience: "prod" })).toThrow("audience");
    expect(() =>
      verifyOperatorToken(testToken, keys.publicKeyObject, now, { env: { FLEET_OPERATOR_TOKEN_AUDIENCE: "prod" } }),
    ).toThrow("audience");
  });

  it("rejects an unbound token when FLEET_OPERATOR_TOKEN_AUDIENCE is configured", () => {
    const unbound = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", now: () => now });
    expect(() => verifyOperatorToken(unbound, keys.publicKeyObject, now, { audience: "prod" })).toThrow("no audience");
    expect(() =>
      verifyOperatorToken(unbound, keys.publicKeyObject, now, { env: { FLEET_OPERATOR_TOKEN_AUDIENCE: "prod" } }),
    ).toThrow("no audience");
  });

  it("accepts a token whose aud matches the configured audience", () => {
    const prodToken = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "prod", now: () => now });
    expect(verifyOperatorToken(prodToken, keys.publicKeyObject, now, { audience: "prod" })).toBe("ada");
    expect(verifyOperatorToken(prodToken, keys.publicKeyObject, now, { env: { FLEET_OPERATOR_TOKEN_AUDIENCE: "prod" } })).toBe("ada");
  });

  it("enforces process.env.FLEET_OPERATOR_TOKEN_AUDIENCE through createOperatorKeyIdentityProvider", async () => {
    process.env.FLEET_OPERATOR_TOKEN_AUDIENCE = "prod";
    const identity = createOperatorKeyIdentityProvider({ publicKey: keys.publicKeyPem, now: () => now });
    const testToken = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "test", now: () => now });
    const prodToken = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "prod", now: () => now });

    await expect(identity.verifyBearer(testToken)).rejects.toThrow("audience");
    await expect(identity.verifyBearer(prodToken)).resolves.toEqual({
      ownerId: "operator:ada",
      email: null,
      operator: true,
      operatorOnly: true,
    });
  });

  it("fails closed when audience verification is unconfigured, including tokens carrying a foreign aud", () => {
    delete process.env.FLEET_OPERATOR_TOKEN_AUDIENCE;
    const unbound = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", now: () => now });
    const foreign = signOperatorToken({ privateKey: keys.privateKeyPem, subject: "ada", audience: "test", now: () => now });
    expect(() => verifyOperatorToken(unbound, keys.publicKeyObject, now, { env: {} })).toThrow("not configured");
    expect(() => verifyOperatorToken(unbound, keys.publicKeyObject, now, { env: { FLEET_OPERATOR_TOKEN_AUDIENCE: "   " } })).toThrow("not configured");
    expect(() => verifyOperatorToken(foreign, keys.publicKeyObject, now, { env: {} })).toThrow("audience");
    expect(() => verifyOperatorToken(foreign, keys.publicKeyObject, now, { env: {}, allowUnboundAudience: true })).toThrow("audience");
    expect(verifyOperatorToken(unbound, keys.publicKeyObject, now, { env: {}, allowUnboundAudience: true })).toBe("ada");
  });

  it("reads FLEET_OPERATOR_TOKEN_AUDIENCE from the environment", () => {
    expect(operatorTokenAudienceFromEnvironment({})).toBeUndefined();
    expect(operatorTokenAudienceFromEnvironment({ FLEET_OPERATOR_TOKEN_AUDIENCE: "  " })).toBeUndefined();
    expect(operatorTokenAudienceFromEnvironment({ FLEET_OPERATOR_TOKEN_AUDIENCE: " prod " })).toBe("prod");
  });

  it.each([
    ["empty string", ""],
    ["whitespace", "   "],
    ["array", ["prod"]],
    ["number", 42],
  ])("rejects a signed token with malformed %s aud claim", (_label, badAud) => {
    const issuedAt = Math.floor(now / 1000);
    const header = Buffer.from(JSON.stringify({ alg: "EdDSA", typ: "JWT" })).toString("base64url");
    const payload = Buffer.from(
      JSON.stringify({ iss: "octogee-operator-key", sub: "ada", aud: badAud, iat: issuedAt, exp: issuedAt + 600 }),
    ).toString("base64url");
    const sig = sign(null, Buffer.from(`${header}.${payload}`), createPrivateKey(keys.privateKeyPem)).toString("base64url");
    const token = `${header}.${payload}.${sig}`;

    expect(() => verifyOperatorToken(token, keys.publicKeyObject, now, { env: {} })).toThrow("invalid audience");
    expect(() => verifyOperatorToken(token, keys.publicKeyObject, now, { audience: "prod" })).toThrow("invalid audience");
  });
});
