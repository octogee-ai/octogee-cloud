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
      return await provider.verifyBearer(token);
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
  readonly audience?: string;
  readonly env?: Readonly<Record<string, string | undefined>>;
  readonly allowUnboundAudience?: boolean;
  readonly now?: () => number;
}): IdentityProvider {
  const key = operatorPublicKey(options.publicKey);
  const now = options.now ?? Date.now;
  return {
    issuers: [OPERATOR_KEY_ISSUER],
    verifyBearer: async (token) => {
      const subject = verifyOperatorToken(token, key, now(), {
        ...("audience" in options ? { audience: options.audience } : {}),
        ...(options.env !== undefined ? { env: options.env } : {}),
        ...(options.allowUnboundAudience !== undefined
          ? { allowUnboundAudience: options.allowUnboundAudience }
          : {}),
      });
      return { ownerId: `operator:${subject}`, email: null, operator: true, operatorOnly: true };
    },
  };
}

export function operatorKeyIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null {
  const publicKey = env.FLEET_OPERATOR_PUBLIC_KEY?.trim() ?? "";
  return publicKey === "" ? null : createOperatorKeyIdentityProvider({ publicKey, env });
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
  readonly forcedRefreshCooldownMs?: number;
}

const DEFAULT_JWKS_CACHE_TTL_SECONDS = 300;
const DEFAULT_JWKS_FORCED_REFRESH_COOLDOWN_MS = 30_000;
const LOOPBACK_JWKS_HOSTS = new Set(["localhost", "127.0.0.1", "[::1]"]);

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
  if (parsed.protocol === "https:") return;
  if (parsed.protocol === "http:" && LOOPBACK_JWKS_HOSTS.has(parsed.hostname.toLowerCase())) return;
  throw new Error(`JWKS URI must use https (or http for loopback hosts): ${JSON.stringify(uri)}`);
}

interface ParsedOidcJwt {
  readonly alg: SupportedOidcAlg;
  readonly kid: string | undefined;
  readonly payloadB64: string;
  readonly signingInput: Buffer;
  readonly signature: Buffer;
}

function parseAndValidateJwtEnvelope(token: string): ParsedOidcJwt {
  const [headerB64, payloadB64, signatureB64, ...rest] = token.split(".");
  if (!headerB64 || !payloadB64 || !signatureB64 || rest.length > 0) {
    throw new Error("the bearer is not a JWT");
  }
  const header = decodeJwtObjectSegment(headerB64, "header");
  if (header.alg !== "RS256" && header.alg !== "ES256") {
    throw new Error(`unsupported OIDC signing algorithm: ${String(header.alg)}`);
  }
  if (header.kid !== undefined && (typeof header.kid !== "string" || header.kid === "")) {
    throw new Error("the OIDC token has an invalid kid");
  }
  return {
    alg: header.alg,
    kid: header.kid,
    payloadB64,
    signingInput: Buffer.from(`${headerB64}.${payloadB64}`, "utf8"),
    signature: Buffer.from(signatureB64, "base64url"),
  };
}

function selectMatchingJwks(jwks: CachedJwks, alg: SupportedOidcAlg, kid: string | undefined): readonly CachedJwk[] {
  const pool = kid !== undefined ? (jwks.byKid.get(kid) ?? []) : jwks.all;
  return pool.filter((entry) => keyMatchesAlg(entry, alg));
}

function verifySignatureAgainstCandidates(parsed: ParsedOidcJwt, candidates: readonly CachedJwk[]): boolean {
  return candidates.some((entry) => verifyOidcSignature(parsed.alg, parsed.signingInput, entry.key, parsed.signature));
}

interface OidcClaimContext {
  readonly issuer: string;
  readonly audience: string;
  readonly nowMs: number;
  readonly skewMs: number;
}

function validateOidcTimeClaims(claims: Record<string, unknown>, nowMs: number, skewMs: number): void {
  if (typeof claims.exp !== "number" || !Number.isFinite(claims.exp)) {
    throw new Error("the OIDC token has no expiration");
  }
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
}

function resolveVerifiedOidcEmail(claims: Record<string, unknown>): string | null {
  if (claims.email !== undefined && typeof claims.email !== "string") {
    throw new Error("the OIDC token has an invalid email claim");
  }
  if (claims.email_verified !== undefined && typeof claims.email_verified !== "boolean") {
    throw new Error("the OIDC token has an invalid email_verified claim");
  }
  if (typeof claims.email === "string" && claims.email.trim() !== "" && claims.email_verified === true) {
    return claims.email.trim().toLowerCase();
  }
  return null;
}

function validateOidcClaims(payloadB64: string, context: OidcClaimContext): VerifiedIdentity {
  const claims = decodeJwtObjectSegment(payloadB64, "payload");
  if (claims.iss !== context.issuer) {
    throw new Error("the OIDC token has the wrong issuer");
  }
  if (!audienceMatches(claims.aud, context.audience)) {
    throw new Error("the OIDC token has the wrong audience");
  }
  validateOidcTimeClaims(claims, context.nowMs, context.skewMs);
  if (typeof claims.sub !== "string" || claims.sub.trim() === "") {
    throw new Error("the OIDC token has no subject");
  }
  const email = resolveVerifiedOidcEmail(claims);
  return { ownerId: claims.sub, email, operator: false };
}

export class JwksUnavailableError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options);
    this.name = "JwksUnavailableError";
  }
}

async function fetchAndParseJwks(
  jwksUri: string,
  fetchImpl: typeof fetch,
  defaultTtlMs: number,
  now: () => number,
): Promise<{ jwks: CachedJwks; fetchedAtMs: number }> {
  let response: Response;
  try {
    response = await fetchImpl(jwksUri);
  } catch (error) {
    throw new JwksUnavailableError(
      `failed to fetch JWKS: ${error instanceof Error ? error.message : String(error)}`,
      { cause: error },
    );
  }
  if (!response.ok) {
    throw new JwksUnavailableError(`failed to fetch JWKS (${response.status})`);
  }
  let body: { keys?: unknown };
  try {
    body = (await response.json()) as { keys?: unknown };
  } catch (error) {
    throw new JwksUnavailableError("JWKS response is not valid JSON", { cause: error });
  }
  if (!body || !Array.isArray(body.keys)) {
    throw new JwksUnavailableError("JWKS response contains no keys array");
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
  const fetchedAtMs = now();
  return { jwks: { byKid, all, expiresAtMs: fetchedAtMs + ttlMs }, fetchedAtMs };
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
  const forcedRefreshCooldownMs = Math.max(
    0,
    options.forcedRefreshCooldownMs ?? DEFAULT_JWKS_FORCED_REFRESH_COOLDOWN_MS,
  );

  let cache: CachedJwks | null = null;
  let lastFetchAtMs: number | null = null;
  let inFlight: Promise<CachedJwks> | null = null;

  async function runJwksFetch(): Promise<CachedJwks> {
    lastFetchAtMs = now();
    const { jwks, fetchedAtMs } = await fetchAndParseJwks(jwksUri, fetchImpl, defaultTtlMs, now);
    cache = jwks;
    lastFetchAtMs = fetchedAtMs;
    return jwks;
  }

  async function fetchJwks(): Promise<CachedJwks> {
    if (inFlight !== null) return await inFlight;
    const request = runJwksFetch();
    inFlight = request;
    try {
      return await request;
    } finally {
      inFlight = null;
    }
  }

  async function loadJwks(forceRefresh: boolean): Promise<{ jwks: CachedJwks; fromCache: boolean }> {
    if (!forceRefresh && cache !== null && now() < cache.expiresAtMs) {
      return { jwks: cache, fromCache: true };
    }
    return { jwks: await fetchJwks(), fromCache: false };
  }

  function canForceRefresh(): boolean {
    return lastFetchAtMs === null || now() - lastFetchAtMs >= forcedRefreshCooldownMs;
  }

  return {
    issuers: [issuer],
    verifyBearer: async (token) => {
      const parsed = parseAndValidateJwtEnvelope(token);
      const initial = await loadJwks(false);
      let candidates = selectMatchingJwks(initial.jwks, parsed.alg, parsed.kid);
      let verified = verifySignatureAgainstCandidates(parsed, candidates);

      if (!verified && initial.fromCache && (candidates.length === 0 || parsed.kid === undefined) && canForceRefresh()) {
        const refreshed = await loadJwks(true);
        candidates = selectMatchingJwks(refreshed.jwks, parsed.alg, parsed.kid);
        verified = verifySignatureAgainstCandidates(parsed, candidates);
      }

      if (candidates.length === 0) {
        throw new Error("no matching signing key found in JWKS");
      }
      if (!verified) {
        throw new Error("the OIDC token signature is invalid");
      }

      return validateOidcClaims(parsed.payloadB64, {
        issuer,
        audience,
        nowMs: now(),
        skewMs,
      });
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
