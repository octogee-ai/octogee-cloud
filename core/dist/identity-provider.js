import { createPublicKey, verify as cryptoVerify } from "node:crypto";
import { OAuth2Client } from "google-auth-library";
import { OPERATOR_KEY_ISSUER, operatorPublicKey, verifyOperatorToken } from "./operator-token.js";
function unverifiedIssuer(token) {
    const payload = token.split(".")[1];
    if (payload === undefined)
        throw new Error("the bearer is not a JWT");
    const claims = JSON.parse(Buffer.from(payload, "base64url").toString("utf8"));
    if (typeof claims?.iss !== "string")
        throw new Error("the bearer names no issuer");
    return claims.iss;
}
export function combineIdentityProviders(providers) {
    if (providers.length === 0)
        throw new Error("no identity provider is configured");
    const byIssuer = new Map(providers.flatMap((provider) => provider.issuers.map((issuer) => [issuer, provider])));
    return {
        issuers: [...byIssuer.keys()],
        verifyBearer: async (token) => {
            const provider = byIssuer.get(unverifiedIssuer(token));
            if (provider === undefined)
                throw new Error("the bearer's issuer is not trusted");
            return await provider.verifyBearer(token);
        },
    };
}
function verifyWithGoogleKeys() {
    const client = new OAuth2Client();
    return async (idToken, audience) => {
        const ticket = await client.verifyIdToken({ idToken, audience });
        return ticket.getPayload();
    };
}
export function createGoogleIdentityProvider(options) {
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
export function createOperatorKeyIdentityProvider(options) {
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
export function operatorKeyIdentityFromEnvironment(env) {
    const publicKey = env.FLEET_OPERATOR_PUBLIC_KEY?.trim() ?? "";
    return publicKey === "" ? null : createOperatorKeyIdentityProvider({ publicKey, env });
}
export function googleIdentityFromEnvironment(env) {
    const audience = env.FLEET_GOOGLE_CLIENT_ID?.trim() ?? "";
    const operatorEmails = (env.FLEET_OPERATOR_EMAILS ?? "").split(",").map((email) => email.trim()).filter((email) => email !== "");
    if (audience === "" && operatorEmails.length === 0)
        return null;
    if (audience === "")
        throw new Error("FLEET_OPERATOR_EMAILS is set without FLEET_GOOGLE_CLIENT_ID");
    if (operatorEmails.length === 0)
        throw new Error("FLEET_GOOGLE_CLIENT_ID is set without FLEET_OPERATOR_EMAILS");
    return createGoogleIdentityProvider({ audience, operatorEmails });
}
const DEFAULT_JWKS_CACHE_TTL_SECONDS = 300;
const DEFAULT_JWKS_FORCED_REFRESH_COOLDOWN_MS = 30_000;
const LOOPBACK_JWKS_HOSTS = new Set(["localhost", "127.0.0.1", "[::1]"]);
function decodeJwtObjectSegment(segment, label) {
    let parsed;
    try {
        parsed = JSON.parse(Buffer.from(segment, "base64url").toString("utf8"));
    }
    catch {
        throw new Error(`the OIDC token ${label} is not valid JSON`);
    }
    if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
        throw new Error(`the OIDC token ${label} is not an object`);
    }
    return parsed;
}
function parseCacheControlMaxAgeMs(header, defaultTtlMs) {
    if (!header)
        return defaultTtlMs;
    if (/\bno-store\b/i.test(header) || /\bno-cache\b/i.test(header))
        return 0;
    const match = /\bmax-age\s*=\s*(\d+)\b/i.exec(header);
    if (!match)
        return defaultTtlMs;
    const seconds = Number(match[1]);
    return Number.isSafeInteger(seconds) && seconds >= 0 ? seconds * 1000 : defaultTtlMs;
}
function parseJwkEntry(raw) {
    if (raw === null || typeof raw !== "object" || Array.isArray(raw))
        return null;
    const jwk = raw;
    if (typeof jwk.use === "string" && jwk.use !== "sig")
        return null;
    if (jwk.kty !== "RSA" && jwk.kty !== "EC")
        return null;
    try {
        const key = createPublicKey({ key: jwk, format: "jwk" });
        return {
            ...(typeof jwk.kid === "string" && jwk.kid !== "" ? { kid: jwk.kid } : {}),
            ...(typeof jwk.alg === "string" && jwk.alg !== "" ? { alg: jwk.alg } : {}),
            key,
        };
    }
    catch {
        return null;
    }
}
function keyMatchesAlg(entry, alg) {
    if (entry.alg !== undefined && entry.alg !== alg)
        return false;
    if (alg === "RS256")
        return entry.key.asymmetricKeyType === "rsa";
    return entry.key.asymmetricKeyType === "ec" && entry.key.asymmetricKeyDetails?.namedCurve === "prime256v1";
}
function verifyOidcSignature(alg, signingInput, key, signature) {
    if (alg === "RS256") {
        return cryptoVerify("sha256", signingInput, key, signature);
    }
    return cryptoVerify("sha256", signingInput, { key, dsaEncoding: "ieee-p1363" }, signature);
}
function audienceMatches(claim, expected) {
    if (typeof claim === "string")
        return claim === expected;
    if (Array.isArray(claim))
        return claim.every((item) => typeof item === "string") && claim.includes(expected);
    return false;
}
function assertValidJwksUri(uri) {
    let parsed;
    try {
        parsed = new URL(uri);
    }
    catch {
        throw new Error(`invalid JWKS URI: ${JSON.stringify(uri)}`);
    }
    if (parsed.protocol === "https:")
        return;
    if (parsed.protocol === "http:" && LOOPBACK_JWKS_HOSTS.has(parsed.hostname.toLowerCase()))
        return;
    throw new Error(`JWKS URI must use https (or http for loopback hosts): ${JSON.stringify(uri)}`);
}
function parseAndValidateJwtEnvelope(token) {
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
function selectMatchingJwks(jwks, alg, kid) {
    const pool = kid !== undefined ? (jwks.byKid.get(kid) ?? []) : jwks.all;
    return pool.filter((entry) => keyMatchesAlg(entry, alg));
}
function verifySignatureAgainstCandidates(parsed, candidates) {
    return candidates.some((entry) => verifyOidcSignature(parsed.alg, parsed.signingInput, entry.key, parsed.signature));
}
function validateOidcTimeClaims(claims, nowMs, skewMs) {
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
function resolveVerifiedOidcEmail(claims) {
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
function validateOidcClaims(payloadB64, context) {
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
    constructor(message, options) {
        super(message, options);
        this.name = "JwksUnavailableError";
    }
}
async function fetchAndParseJwks(jwksUri, fetchImpl, defaultTtlMs, now) {
    let response;
    try {
        response = await fetchImpl(jwksUri);
    }
    catch (error) {
        throw new JwksUnavailableError(`failed to fetch JWKS: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
    }
    if (!response.ok) {
        throw new JwksUnavailableError(`failed to fetch JWKS (${response.status})`);
    }
    let body;
    try {
        body = (await response.json());
    }
    catch (error) {
        throw new JwksUnavailableError("JWKS response is not valid JSON", { cause: error });
    }
    if (!body || !Array.isArray(body.keys)) {
        throw new JwksUnavailableError("JWKS response contains no keys array");
    }
    const all = [];
    const byKid = new Map();
    for (const raw of body.keys) {
        const entry = parseJwkEntry(raw);
        if (!entry)
            continue;
        all.push(entry);
        if (entry.kid !== undefined) {
            const list = byKid.get(entry.kid);
            if (list)
                list.push(entry);
            else
                byKid.set(entry.kid, [entry]);
        }
    }
    const ttlMs = parseCacheControlMaxAgeMs(response.headers.get("cache-control"), defaultTtlMs);
    const fetchedAtMs = now();
    return { jwks: { byKid, all, expiresAtMs: fetchedAtMs + ttlMs }, fetchedAtMs };
}
export function createJwksOidcIdentityProvider(options) {
    const issuer = options.issuer.trim();
    const audience = options.audience.trim();
    const jwksUri = options.jwksUri.trim();
    if (issuer === "")
        throw new Error("OIDC issuer must be non-empty");
    if (audience === "")
        throw new Error("OIDC audience must be non-empty");
    assertValidJwksUri(jwksUri);
    const fetchImpl = options.fetchImpl ?? fetch;
    const now = options.now ?? Date.now;
    const skewMs = Math.max(0, (options.clockSkewSeconds ?? 0) * 1000);
    const defaultTtlMs = Math.max(0, (options.defaultCacheTtlSeconds ?? DEFAULT_JWKS_CACHE_TTL_SECONDS) * 1000);
    const forcedRefreshCooldownMs = Math.max(0, options.forcedRefreshCooldownMs ?? DEFAULT_JWKS_FORCED_REFRESH_COOLDOWN_MS);
    let cache = null;
    let lastFetchAtMs = null;
    let inFlight = null;
    async function runJwksFetch() {
        lastFetchAtMs = now();
        const { jwks, fetchedAtMs } = await fetchAndParseJwks(jwksUri, fetchImpl, defaultTtlMs, now);
        cache = jwks;
        lastFetchAtMs = fetchedAtMs;
        return jwks;
    }
    async function fetchJwks() {
        if (inFlight !== null)
            return await inFlight;
        const request = runJwksFetch();
        inFlight = request;
        try {
            return await request;
        }
        finally {
            inFlight = null;
        }
    }
    async function loadJwks(forceRefresh) {
        if (!forceRefresh && cache !== null && now() < cache.expiresAtMs) {
            return { jwks: cache, fromCache: true };
        }
        return { jwks: await fetchJwks(), fromCache: false };
    }
    function canForceRefresh() {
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
export function oidcIdentityFromEnvironment(env) {
    const issuer = env.FLEET_OIDC_ISSUER?.trim() ?? "";
    const audience = env.FLEET_OIDC_AUDIENCE?.trim() ?? "";
    const jwksUri = env.FLEET_OIDC_JWKS_URI?.trim() ?? "";
    if (issuer === "" && audience === "" && jwksUri === "")
        return null;
    if (issuer === "" || audience === "" || jwksUri === "") {
        throw new Error("FLEET_OIDC_ISSUER, FLEET_OIDC_AUDIENCE, and FLEET_OIDC_JWKS_URI must all be set together");
    }
    return createJwksOidcIdentityProvider({ issuer, audience, jwksUri });
}
