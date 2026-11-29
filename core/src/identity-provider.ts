import { createPublicKey, verify as cryptoVerify, type JsonWebKeyInput, type KeyObject } from "node:crypto";
import { OAuth2Client } from "google-auth-library";
import { OPERATOR_KEY_ISSUER, operatorPublicKey, verifyOperatorToken } from "./operator-token.js";

export interface VerifiedIdentity {
  readonly ownerId: string;
  readonly email: string | null;
  readonly operator: boolean;
  readonly operatorOnly?: boolean;
}

export interface IdentityProvider {
  readonly issuers: readonly string[];
  verifyBearer(token: string): Promise<VerifiedIdentity>;
}

function unverifiedIssuer(token: string): string {
  const payload = token.split(".")[1];
  if (payload === undefined) throw new Error("the bearer is not a JWT");
  const claims = JSON.parse(Buffer.from(payload, "base64url").toString("utf8")) as { iss?: unknown } | null;
  if (typeof claims?.iss !== "string") throw new Error("the bearer names no issuer");
  return claims.iss;
}

export function combineIdentityProviders(providers: readonly IdentityProvider[]): IdentityProvider {
  if (providers.length === 0) throw new Error("no identity provider is configured");
  const byIssuer = new Map(providers.flatMap((provider) => provider.issuers.map((issuer) => [issuer, provider] as const)));
  return {
    issuers: [...byIssuer.keys()],
    verifyBearer: async (token) => {
      const provider = byIssuer.get(unverifiedIssuer(token));
      if (provider === undefined) throw new Error("the bearer's issuer is not trusted");
      return provider.verifyBearer(token);
    },
  };
}

export type VerifyGoogleIdToken = (idToken: string, audience: string) => Promise<Record<string, unknown> | undefined>;

function verifyWithGoogleKeys(): VerifyGoogleIdToken {
  const client = new OAuth2Client();
  return async (idToken, audience) => {
    const ticket = await client.verifyIdToken({ idToken, audience });
    return ticket.getPayload() as Record<string, unknown> | undefined;
  };
}

export function createGoogleIdentityProvider(options: {
  readonly audience: string;
  readonly operatorEmails: readonly string[];
  readonly verify?: VerifyGoogleIdToken;
}): IdentityProvider {
  const verify = options.verify ?? verifyWithGoogleKeys();
  const operators = new Set(options.operatorEmails.map((email) => email.toLowerCase()));
  return {
    issuers: ["https://accounts.google.com", "accounts.google.com"],
    verifyBearer: async (token) => {
      const claims = await verify(token, options.audience);
      if (typeof claims?.email !== "string" || claims.email_verified !== true) {
        throw new Error("the Google token has no verified email");
      }
      const email = claims.email.toLowerCase();
      return { ownerId: email, email, operator: operators.has(email), operatorOnly: true };
    },
  };
}

export function createOperatorKeyIdentityProvider(options: {
  readonly publicKey: string;
  readonly now?: () => number;
}): IdentityProvider {
  const key = operatorPublicKey(options.publicKey);
  const now = options.now ?? Date.now;
  return {
    issuers: [OPERATOR_KEY_ISSUER],
    verifyBearer: async (token) => {
      const subject = verifyOperatorToken(token, key, now());
      return { ownerId: `operator:${subject}`, email: null, operator: true, operatorOnly: true };
    },
  };
}

export function operatorKeyIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null {
  const publicKey = env.FLEET_OPERATOR_PUBLIC_KEY?.trim() ?? "";
  return publicKey === "" ? null : createOperatorKeyIdentityProvider({ publicKey });
}

export function googleIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null {
  const audience = env.FLEET_GOOGLE_CLIENT_ID?.trim() ?? "";
  const operatorEmails = (env.FLEET_OPERATOR_EMAILS ?? "").split(",").map((email) => email.trim()).filter((email) => email !== "");
  if (audience === "" && operatorEmails.length === 0) return null;
  if (audience === "") throw new Error("FLEET_OPERATOR_EMAILS is set without FLEET_GOOGLE_CLIENT_ID");
  if (operatorEmails.length === 0) throw new Error("FLEET_GOOGLE_CLIENT_ID is set without FLEET_OPERATOR_EMAILS");
  return createGoogleIdentityProvider({ audience, operatorEmails });
}

type SupportedOidcAlg = "RS256" | "ES256";

interface CachedJwk {
  readonly kid?: string;
  readonly alg?: string;
  readonly key: KeyObject;
}

interface CachedJwks {
  readonly byKid: ReadonlyMap<string, readonly CachedJwk[]>;
  readonly all: readonly CachedJwk[];
  readonly expiresAtMs: number;
}

export interface JwksOidcIdentityProviderOptions {
  readonly issuer: string;
  readonly audience: string;
  readonly jwksUri: string;
  readonly fetchImpl?: typeof fetch;
  readonly now?: () => number;
  readonly clockSkewSeconds?: number;
  readonly defaultCacheTtlSeconds?: number;
}

const DEFAULT_JWKS_CACHE_TTL_SECONDS = 300;

function decodeJwtObjectSegment(segment: string, label: string): Record<string, unknown> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(Buffer.from(segment, "base64url").toString("utf8"));
  } catch {
    throw new Error(`the OIDC token ${label} is not valid JSON`);
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(`the OIDC token ${label} is not an object`);
  }
  return parsed as Record<string, unknown>;
}

function parseCacheControlMaxAgeMs(header: string | null, defaultTtlMs: number): number {
  if (!header) return defaultTtlMs;
  if (/\bno-store\b/i.test(header) || /\bno-cache\b/i.test(header)) return 0;
  const match = /\bmax-age\s*=\s*(\d+)\b/i.exec(header);
  if (!match) return defaultTtlMs;
  const seconds = Number(match[1]);
  return Number.isSafeInteger(seconds) && seconds >= 0 ? seconds * 1000 : defaultTtlMs;
}

function parseJwkEntry(raw: unknown): CachedJwk | null {
  if (raw === null || typeof raw !== "object" || Array.isArray(raw)) return null;
  const jwk = raw as Record<string, unknown>;
  if (typeof jwk.use === "string" && jwk.use !== "sig") return null;
  if (jwk.kty !== "RSA" && jwk.kty !== "EC") return null;
  try {
    const key = createPublicKey({ key: jwk as JsonWebKeyInput["key"], format: "jwk" });
    return {
      ...(typeof jwk.kid === "string" && jwk.kid !== "" ? { kid: jwk.kid } : {}),
      ...(typeof jwk.alg === "string" && jwk.alg !== "" ? { alg: jwk.alg } : {}),
      key,
    };
  } catch {
    return null;
  }
}

function keyMatchesAlg(entry: CachedJwk, alg: SupportedOidcAlg): boolean {
  if (entry.alg !== undefined && entry.alg !== alg) return false;
  if (alg === "RS256") return entry.key.asymmetricKeyType === "rsa";
  return entry.key.asymmetricKeyType === "ec" && entry.key.asymmetricKeyDetails?.namedCurve === "prime256v1";
}

function verifyOidcSignature(alg: SupportedOidcAlg, signingInput: Buffer, key: KeyObject, signature: Buffer): boolean {
  if (alg === "RS256") {
    return cryptoVerify("sha256", signingInput, key, signature);
  }
  return cryptoVerify("sha256", signingInput, { key, dsaEncoding: "ieee-p1363" }, signature);
}

function audienceMatches(claim: unknown, expected: string): boolean {
  if (typeof claim === "string") return claim === expected;
  if (Array.isArray(claim)) return claim.every((item) => typeof item === "string") && claim.includes(expected);
  return false;
}

function assertValidJwksUri(uri: string): void {
  let parsed: URL;
  try {
    parsed = new URL(uri);
  } catch {
    throw new Error(`invalid JWKS URI: ${JSON.stringify(uri)}`);
  }
  if (parsed.protocol !== "https:" && parsed.protocol !== "http:") {
    throw new Error(`JWKS URI must use http or https: ${JSON.stringify(uri)}`);
  }
}

export function createJwksOidcIdentityProvider(options: JwksOidcIdentityProviderOptions): IdentityProvider {
  const issuer = options.issuer.trim();
  const audience = options.audience.trim();
  const jwksUri = options.jwksUri.trim();
  if (issuer === "") throw new Error("OIDC issuer must be non-empty");
  if (audience === "") throw new Error("OIDC audience must be non-empty");
  assertValidJwksUri(jwksUri);

  const fetchImpl = options.fetchImpl ?? fetch;
  const now = options.now ?? Date.now;
  const skewMs = Math.max(0, (options.clockSkewSeconds ?? 0) * 1000);
  const defaultTtlMs = Math.max(0, (options.defaultCacheTtlSeconds ?? DEFAULT_JWKS_CACHE_TTL_SECONDS) * 1000);

  let cache: CachedJwks | null = null;
  let inFlight: Promise<CachedJwks> | null = null;

  async function fetchJwks(): Promise<CachedJwks> {
    if (inFlight) return inFlight;
    const request = (async (): Promise<CachedJwks> => {
      const response = await fetchImpl(jwksUri);
      if (!response.ok) {
        throw new Error(`failed to fetch JWKS (${response.status})`);
      }
      const body = await response.json() as { keys?: unknown };
      if (!body || !Array.isArray(body.keys)) {
        throw new Error("JWKS response contains no keys array");
      }
      const all: CachedJwk[] = [];
      const byKid = new Map<string, CachedJwk[]>();
      for (const raw of body.keys) {
        const entry = parseJwkEntry(raw);
        if (!entry) continue;
        all.push(entry);
        if (entry.kid !== undefined) {
          const list = byKid.get(entry.kid);
          if (list) list.push(entry);
          else byKid.set(entry.kid, [entry]);
        }
      }
      const ttlMs = parseCacheControlMaxAgeMs(response.headers.get("cache-control"), defaultTtlMs);
      const next: CachedJwks = { byKid, all, expiresAtMs: now() + ttlMs };
      cache = next;
      return next;
    })();
    inFlight = request;
    try {
      return await request;
    } finally {
      if (inFlight === request) inFlight = null;
    }
  }

  async function loadJwks(forceRefresh: boolean): Promise<{ jwks: CachedJwks; fromCache: boolean }> {
    if (!forceRefresh && cache !== null && now() < cache.expiresAtMs) {
      return { jwks: cache, fromCache: true };
    }
    return { jwks: await fetchJwks(), fromCache: false };
  }

  function matchingKeys(jwks: CachedJwks, alg: SupportedOidcAlg, kid: string | undefined): readonly CachedJwk[] {
    const pool = kid !== undefined ? (jwks.byKid.get(kid) ?? []) : jwks.all;
    return pool.filter((entry) => keyMatchesAlg(entry, alg));
  }

  return {
    issuers: [issuer],
    verifyBearer: async (token) => {
      const [headerB64, payloadB64, signatureB64, ...rest] = token.split(".");
      if (!headerB64 || !payloadB64 || !signatureB64 || rest.length > 0) {
        throw new Error("the bearer is not a JWT");
      }
      const header = decodeJwtObjectSegment(headerB64, "header");
      if (header.alg !== "RS256" && header.alg !== "ES256") {
        throw new Error(`unsupported OIDC signing algorithm: ${String(header.alg)}`);
      }
      const alg: SupportedOidcAlg = header.alg;
      if (header.kid !== undefined && (typeof header.kid !== "string" || header.kid === "")) {
        throw new Error("the OIDC token has an invalid kid");
      }
      const kid = header.kid;

      const signingInput = Buffer.from(`${headerB64}.${payloadB64}`, "utf8");
      const signature = Buffer.from(signatureB64, "base64url");

      let { jwks, fromCache } = await loadJwks(false);
      let candidates = matchingKeys(jwks, alg, kid);
      let verified = candidates.some((entry) => verifyOidcSignature(alg, signingInput, entry.key, signature));

      if (!verified && fromCache && (candidates.length === 0 || kid === undefined)) {
        ({ jwks } = await loadJwks(true));
        candidates = matchingKeys(jwks, alg, kid);
        verified = candidates.some((entry) => verifyOidcSignature(alg, signingInput, entry.key, signature));
      }

      if (candidates.length === 0) {
        throw new Error("no matching signing key found in JWKS");
      }
      if (!verified) {
        throw new Error("the OIDC token signature is invalid");
      }

      const claims = decodeJwtObjectSegment(payloadB64, "payload");
      if (claims.iss !== issuer) {
        throw new Error("the OIDC token has the wrong issuer");
      }
      if (!audienceMatches(claims.aud, audience)) {
        throw new Error("the OIDC token has the wrong audience");
      }
      if (typeof claims.exp !== "number" || !Number.isFinite(claims.exp)) {
        throw new Error("the OIDC token has no expiration");
      }
      const nowMs = now();
      if (claims.exp * 1000 <= nowMs - skewMs) {
        throw new Error("the OIDC token has expired");
      }
      if (claims.nbf !== undefined) {
        if (typeof claims.nbf !== "number" || !Number.isFinite(claims.nbf)) {
          throw new Error("the OIDC token has an invalid nbf claim");
        }
        if (claims.nbf * 1000 > nowMs + skewMs) {
          throw new Error("the OIDC token is not yet valid");
        }
      }
      if (typeof claims.sub !== "string" || claims.sub.trim() === "") {
        throw new Error("the OIDC token has no subject");
      }
      if (claims.email !== undefined && typeof claims.email !== "string") {
        throw new Error("the OIDC token has an invalid email claim");
      }
      if (claims.email_verified !== undefined && typeof claims.email_verified !== "boolean") {
        throw new Error("the OIDC token has an invalid email_verified claim");
      }
      const email =
        typeof claims.email === "string" && claims.email.trim() !== "" && claims.email_verified === true
          ? claims.email.trim().toLowerCase()
          : null;

      return { ownerId: claims.sub, email, operator: false };
    },
  };
}

export function oidcIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null {
  const issuer = env.FLEET_OIDC_ISSUER?.trim() ?? "";
  const audience = env.FLEET_OIDC_AUDIENCE?.trim() ?? "";
  const jwksUri = env.FLEET_OIDC_JWKS_URI?.trim() ?? "";
  if (issuer === "" && audience === "" && jwksUri === "") return null;
  if (issuer === "" || audience === "" || jwksUri === "") {
    throw new Error("FLEET_OIDC_ISSUER, FLEET_OIDC_AUDIENCE, and FLEET_OIDC_JWKS_URI must all be set together");
  }
  return createJwksOidcIdentityProvider({ issuer, audience, jwksUri });
}
